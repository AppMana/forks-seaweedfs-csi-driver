//go:build linux

package mountmanager

import (
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"k8s.io/mount-utils"
)

// withSleepProcesses makes Mount start a sleep process instead of weed,
// so stop(), wait() and the exit watcher run as they do in production.
// It returns the number of processes started.
func withSleepProcesses(t *testing.T) *atomic.Int32 {
	t.Helper()
	if _, err := exec.LookPath("sleep"); err != nil {
		t.Skip("needs the sleep command")
	}
	restoreMounter := withFakeMounter("", mount.NewFakeMounter(nil), func(string) error { return nil })
	origStart := startWeedMount

	var started atomic.Int32
	var mu sync.Mutex
	var processes []*weedMountProcess
	startWeedMount = func(_ string, _ []string, target string, _ string, _ string) (*weedMountProcess, error) {
		cmd := exec.Command("sleep", "60")
		if err := cmd.Start(); err != nil {
			return nil, err
		}
		p := &weedMountProcess{cmd: cmd, target: target, exited: make(chan struct{}), done: make(chan struct{})}
		go p.wait()
		started.Add(1)
		mu.Lock()
		processes = append(processes, p)
		mu.Unlock()
		return p, nil
	}

	t.Cleanup(func() {
		// wait() uses kubeMounter, so let every process finish before
		// the fakes are restored.
		mu.Lock()
		defer mu.Unlock()
		for _, p := range processes {
			_ = p.cmd.Process.Kill()
			<-p.done
		}
		startWeedMount = origStart
		restoreMounter()
	})
	return &started
}

func newMountRequest(dir, volumeID, name string) *MountRequest {
	return &MountRequest{
		VolumeID:    volumeID,
		TargetPath:  filepath.Join(dir, name, "target"),
		CacheDir:    filepath.Join(dir, name, "cache"),
		LocalSocket: filepath.Join(dir, name+".sock"),
		MountArgs:   []string{"mount"},
	}
}

func running(entry *mountEntry) bool {
	select {
	case <-entry.process.exited:
		return false
	default:
		return true
	}
}

func TestMountVolumeAtSeveralTargets(t *testing.T) {
	started := withSleepProcesses(t)
	m := NewManager(Config{})
	dir := t.TempDir()
	first := newMountRequest(dir, "vol-1", "a")
	second := newMountRequest(dir, "vol-1", "b")
	firstAgain := *first
	firstAgain.TargetPath += "/"

	for _, req := range []*MountRequest{first, second, &firstAgain} {
		resp, err := m.Mount(req)
		if err != nil {
			t.Fatalf("mount at %s: %v", req.TargetPath, err)
		}
		if resp.LocalSocket != req.LocalSocket {
			t.Fatalf("mount at %s answered socket %s, want %s", req.TargetPath, resp.LocalSocket, req.LocalSocket)
		}
	}
	if n := started.Load(); n != 2 {
		t.Fatalf("started %d weed mounts, want 2: mounting a volume again at its target must be a no-op", n)
	}

	if _, err := m.Unmount(&UnmountRequest{VolumeID: "vol-1", TargetPath: first.TargetPath}); err != nil {
		t.Fatalf("unmount %s: %v", first.TargetPath, err)
	}
	if m.getMount(first.TargetPath) != nil {
		t.Fatal("unmounted mount is still tracked")
	}
	if _, err := os.Stat(first.CacheDir); !os.IsNotExist(err) {
		t.Fatalf("cache dir of the unmounted mount was not removed: %v", err)
	}
	remaining := m.getMount(second.TargetPath)
	if remaining == nil || !running(remaining) {
		t.Fatal("unmounting one target stopped the volume's other mount")
	}
	if _, err := os.Stat(second.CacheDir); err != nil {
		t.Fatalf("cache dir of the other mount: %v", err)
	}

	if _, err := m.Unmount(&UnmountRequest{VolumeID: "vol-1"}); err != nil {
		t.Fatalf("unmount by volume: %v", err)
	}
	if m.getMount(second.TargetPath) != nil || running(remaining) {
		t.Fatal("unmount by volume did not stop the remaining mount")
	}
}

func TestMountRefusesSharedSocketOrCacheDir(t *testing.T) {
	started := withSleepProcesses(t)
	m := NewManager(Config{})
	dir := t.TempDir()
	first := newMountRequest(dir, "vol-1", "a")
	if _, err := m.Mount(first); err != nil {
		t.Fatalf("mount: %v", err)
	}

	sharedSocket := newMountRequest(dir, "vol-1", "b")
	sharedSocket.LocalSocket = first.LocalSocket
	sharedCache := newMountRequest(dir, "vol-1", "c")
	sharedCache.CacheDir = first.CacheDir
	for _, req := range []*MountRequest{sharedSocket, sharedCache} {
		if _, err := m.Mount(req); err == nil {
			t.Fatalf("mount at %s sharing the running mount's socket or cache dir succeeded", req.TargetPath)
		}
		if m.getMount(req.TargetPath) != nil {
			t.Fatalf("refused mount at %s is tracked", req.TargetPath)
		}
	}
	if n := started.Load(); n != 1 {
		t.Fatalf("started %d weed mounts, want 1", n)
	}
	if entry := m.getMount(first.TargetPath); entry == nil || !running(entry) {
		t.Fatal("refused mounts disturbed the running mount")
	}
}

func TestMountRefusesTargetOfAnotherVolume(t *testing.T) {
	started := withSleepProcesses(t)
	m := NewManager(Config{})
	dir := t.TempDir()
	first := newMountRequest(dir, "vol-1", "a")
	if _, err := m.Mount(first); err != nil {
		t.Fatalf("mount: %v", err)
	}

	other := newMountRequest(dir, "vol-2", "b")
	other.TargetPath = first.TargetPath
	if _, err := m.Mount(other); err == nil {
		t.Fatal("mounting another volume at a mounted target succeeded")
	}
	if entry := m.getMount(first.TargetPath); entry == nil || entry.volumeID != "vol-1" || !running(entry) {
		t.Fatal("the mount at the target was replaced or stopped")
	}
	if n := started.Load(); n != 1 {
		t.Fatalf("started %d weed mounts, want 1", n)
	}
}

func TestUnmountWithoutTargetNeedsASingleMount(t *testing.T) {
	withSleepProcesses(t)
	m := NewManager(Config{})
	dir := t.TempDir()

	if _, err := m.Unmount(&UnmountRequest{VolumeID: "vol-1"}); err != nil {
		t.Fatalf("unmounting a volume that is not mounted: %v", err)
	}

	first := newMountRequest(dir, "vol-1", "a")
	second := newMountRequest(dir, "vol-1", "b")
	for _, req := range []*MountRequest{first, second} {
		if _, err := m.Mount(req); err != nil {
			t.Fatalf("mount at %s: %v", req.TargetPath, err)
		}
	}
	if _, err := m.Unmount(&UnmountRequest{VolumeID: "vol-1"}); err == nil {
		t.Fatal("unmount without a target succeeded for a volume mounted at two targets")
	}
	for _, req := range []*MountRequest{first, second} {
		if entry := m.getMount(req.TargetPath); entry == nil || !running(entry) {
			t.Fatalf("ambiguous unmount stopped the mount at %s", req.TargetPath)
		}
	}
}

func TestUnmountRefusesAnotherVolumesMount(t *testing.T) {
	withSleepProcesses(t)
	m := NewManager(Config{})
	first := newMountRequest(t.TempDir(), "vol-1", "a")
	if _, err := m.Mount(first); err != nil {
		t.Fatalf("mount: %v", err)
	}

	if _, err := m.Unmount(&UnmountRequest{VolumeID: "vol-2", TargetPath: first.TargetPath}); err == nil {
		t.Fatal("unmounting another volume's target succeeded")
	}
	if entry := m.getMount(first.TargetPath); entry == nil || !running(entry) {
		t.Fatal("the mount was stopped by an unmount for another volume")
	}
}

func TestMountDropsExitedMountSharingItsResources(t *testing.T) {
	started := withSleepProcesses(t)
	m := NewManager(Config{})
	dir := t.TempDir()
	old := newMountRequest(dir, "vol-1", "a")
	dead := &weedMountProcess{target: old.TargetPath, exited: make(chan struct{}), done: make(chan struct{})}
	close(dead.exited)
	m.mounts[old.TargetPath] = &mountEntry{
		volumeID:    "vol-1",
		targetPath:  old.TargetPath,
		cacheDir:    old.CacheDir,
		localSocket: old.LocalSocket,
		process:     dead,
	}
	go func() {
		time.Sleep(50 * time.Millisecond)
		close(dead.done)
	}()

	req := newMountRequest(dir, "vol-1", "b")
	req.LocalSocket, req.CacheDir = old.LocalSocket, old.CacheDir
	if _, err := m.Mount(req); err != nil {
		t.Fatalf("mount reusing an exited mount's socket and cache dir: %v", err)
	}
	if m.getMount(old.TargetPath) != nil {
		t.Fatal("the exited mount is still tracked")
	}
	if entry := m.getMount(req.TargetPath); entry == nil || !running(entry) {
		t.Fatal("the new mount is not running")
	}
	if n := started.Load(); n != 1 {
		t.Fatalf("started %d weed mounts, want 1", n)
	}
}

func TestMountedTellsTheServicesOwnMounts(t *testing.T) {
	withSleepProcesses(t)
	m := NewManager(Config{})
	dir := t.TempDir()
	req := newMountRequest(dir, "vol-1", "a")
	mounted := func(volumeID, target string) bool {
		t.Helper()
		resp, err := m.Mounted(&MountedRequest{VolumeID: volumeID, TargetPath: target})
		if err != nil {
			t.Fatalf("mounted %s at %s: %v", volumeID, target, err)
		}
		return resp.Mounted
	}

	if mounted("vol-1", req.TargetPath) {
		t.Fatal("a target that was never mounted is reported as mounted")
	}
	if _, err := m.Mount(req); err != nil {
		t.Fatalf("mount: %v", err)
	}
	if !mounted("vol-1", req.TargetPath+"/") {
		t.Fatal("the running mount is not reported")
	}
	if mounted("vol-2", req.TargetPath) {
		t.Fatal("the mount is reported for another volume")
	}
	if mounted("vol-1", filepath.Join(dir, "elsewhere")) {
		t.Fatal("the mount is reported at another target")
	}

	entry := m.getMount(req.TargetPath)
	_ = entry.process.cmd.Process.Kill()
	<-entry.process.exited
	if mounted("vol-1", req.TargetPath) {
		t.Fatal("an exited mount is reported as mounted")
	}

	for _, bad := range []*MountedRequest{nil, {TargetPath: req.TargetPath}, {VolumeID: "vol-1"}} {
		if _, err := m.Mounted(bad); err == nil {
			t.Fatalf("accepted the incomplete request %+v", bad)
		}
	}
}
