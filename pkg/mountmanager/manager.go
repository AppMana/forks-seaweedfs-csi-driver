package mountmanager

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/seaweedfs/seaweedfs/weed/glog"
)

var startWeedMount = startWeedMountProcess

// statfsTimeout bounds the statfs that tells a mount served by another weed
// mount process from a dead one when a weed mount process has exited.
var statfsTimeout = 2 * time.Second

// Manager owns weed mount processes and exposes helpers to start and stop them.
//
// Mounts are keyed by target path, so a volume can be mounted at several
// targets at once, each by its own weed mount process. Operations on one
// volume are serialized, and so are operations on one target; the volume
// lock is always taken before the target lock. A mount can move to another
// weed binary in place; see replace.
type Manager struct {
	weedBinary string

	// procRoot is where process file descriptors are read from.
	procRoot string

	// mu guards mounts and the process and successor of every entry. Those
	// two change only while the volume lock and the target lock of the entry
	// are held as well, and mu is always taken after them.
	mu          sync.Mutex
	mounts      map[string]*mountEntry // keyed by the cleaned target path
	volumeLocks *keyMutex
	targetLocks *keyMutex

	// flags caches which flags weedBinary's mount command defines.
	flagsMu   sync.Mutex
	flags     *weedMountFlags
	flagsPath string
	flagsInfo os.FileInfo

	replaceState
}

// Config configures a Manager instance.
type Config struct {
	WeedBinary string
}

// NewManager returns a Manager ready to accept mount requests.
func NewManager(cfg Config) *Manager {
	binary := cfg.WeedBinary
	if binary == "" {
		binary = DefaultWeedBinary
	}
	binary = normalizeWeedBinary(binary)
	return &Manager{
		weedBinary:  binary,
		procRoot:    "/proc",
		mounts:      make(map[string]*mountEntry),
		volumeLocks: newKeyMutex(),
		targetLocks: newKeyMutex(),
	}
}

// mountFlags returns the flags weed mount defines, or nil if they cannot be
// read, in which case the mount arguments pass through unfiltered and a
// weed mount that rejects one fails with its own usage error.
func (m *Manager) mountFlags() *weedMountFlags {
	m.flagsMu.Lock()
	defer m.flagsMu.Unlock()
	probeTarget := m.weedBinary
	var info os.FileInfo
	if resolved, resolvedInfo, err := resolveWeedBinary(m.weedBinary); err == nil {
		probeTarget, info = resolved, resolvedInfo
	}
	if m.flags != nil && m.flagsPath == probeTarget && (info == nil || m.flagsInfo == nil || sameBinary(m.flagsInfo, info)) {
		return m.flags
	}
	flags, err := probeWeedMountFlags(probeTarget)
	if err != nil {
		glog.Warningf("cannot read the flags weed mount defines; passing mount arguments through unfiltered: %v", err)
		return nil
	}
	glog.Infof("weed mount (%s) defines %d flags", flags.version, len(flags.defined))
	m.flags, m.flagsPath, m.flagsInfo = flags, probeTarget, info
	return flags
}

// Mount starts a weed mount process using the provided request. Mounting a
// volume again at the target where it is mounted is a no-op. A volume can
// also be mounted at other targets, but each of its mounts needs its own
// local socket and cache directory.
func (m *Manager) Mount(req *MountRequest) (*MountResponse, error) {
	if req == nil {
		return nil, errors.New("mount request is nil")
	}
	if err := validateMountRequest(req); err != nil {
		return nil, err
	}
	target := filepath.Clean(req.TargetPath)

	volumeLock := m.volumeLocks.get(req.VolumeID)
	volumeLock.Lock()
	defer volumeLock.Unlock()
	targetLock := m.targetLocks.get(target)
	targetLock.Lock()
	defer targetLock.Unlock()

	if entry := m.getMount(target); entry != nil {
		select {
		case <-entry.process.exited:
			if s := liveSuccessor(entry); s != nil {
				return nil, errTakeoverInProgress(target, s)
			}
			glog.Warningf("volume %s previous weed mount process at %s has exited; replacing stale entry with a fresh mount", entry.volumeID, target)
			<-entry.process.done
			m.removeMount(target, entry)
		default:
			if entry.volumeID != req.VolumeID {
				return nil, fmt.Errorf("target %s is already mounted by volume %s", target, entry.volumeID)
			}
			if entry.process.takingOver.Load() {
				return nil, errTakeoverInProgress(target, entry.process)
			}
			if entry.successor != nil && liveSuccessor(entry) == nil {
				return nil, errTakeoverInProgress(target, entry.process)
			}
			glog.Infof("volume %s already mounted at %s", req.VolumeID, target)
			return &MountResponse{LocalSocket: entry.localSocket}, nil
		}
	}

	if err := m.reclaimResources(req); err != nil {
		return nil, err
	}

	entry, err := m.startMount(req, target)
	if err != nil {
		return nil, err
	}

	m.mu.Lock()
	m.mounts[target] = entry
	m.mu.Unlock()

	go m.watchProcessExit(target, entry, entry.process)

	glog.Infof("started weed mount process for volume %s at %s", req.VolumeID, target)
	return &MountResponse{LocalSocket: entry.localSocket}, nil
}

func (m *Manager) reclaimResources(req *MountRequest) error {
	socket := filepath.Clean(req.LocalSocket)
	cacheDir := filepath.Clean(req.CacheDir)

	type staleMount struct {
		target string
		entry  *mountEntry
	}
	var stale []staleMount

	m.mu.Lock()
	for target, entry := range m.mounts {
		var resource string
		switch {
		case filepath.Clean(entry.localSocket) == socket:
			resource = "local socket " + socket
		case filepath.Clean(entry.cacheDir) == cacheDir:
			resource = "cache dir " + cacheDir
		default:
			continue
		}
		select {
		case <-entry.process.exited:
			if liveSuccessor(entry) == nil {
				stale = append(stale, staleMount{target: target, entry: entry})
				continue
			}
			m.mu.Unlock()
			return fmt.Errorf("volume %s mounted at %s already uses %s; each mount needs its own local socket and cache dir", entry.volumeID, target, resource)
		default:
			m.mu.Unlock()
			return fmt.Errorf("volume %s mounted at %s already uses %s; each mount needs its own local socket and cache dir", entry.volumeID, target, resource)
		}
	}
	m.mu.Unlock()

	for _, s := range stale {
		glog.Warningf("volume %s previous weed mount process at %s has exited; dropping its entry to reuse its local socket and cache dir", s.entry.volumeID, s.target)
		<-s.entry.process.done
		m.removeMount(s.target, s.entry)
	}
	return nil
}

func (m *Manager) watchProcessExit(target string, entry *mountEntry, process *weedMountProcess) {
	<-process.done
	volumeLock := m.volumeLocks.get(entry.volumeID)
	volumeLock.Lock()
	defer volumeLock.Unlock()
	targetLock := m.targetLocks.get(target)
	targetLock.Lock()
	defer targetLock.Unlock()

	m.mu.Lock()
	if m.mounts[target] != entry || entry.process != process {
		m.mu.Unlock()
		return
	}
	if s := liveSuccessor(entry); s != nil {
		m.mu.Unlock()
		if process.handedOver && servesHandover(s) {
			m.promoteServing(target, entry, process, s)
		}
		return
	}
	delete(m.mounts, target)
	m.mu.Unlock()
	glog.Infof("removed mount entry for volume %s at %s after weed mount process exited", entry.volumeID, target)
}

// Unmount terminates the weed mount process at the requested target.
func (m *Manager) Unmount(req *UnmountRequest) (*UnmountResponse, error) {
	if req == nil {
		return nil, errors.New("unmount request is nil")
	}
	if req.VolumeID == "" {
		return nil, errors.New("volumeId is required")
	}

	volumeLock := m.volumeLocks.get(req.VolumeID)
	volumeLock.Lock()
	defer volumeLock.Unlock()

	target := req.TargetPath
	if target == "" {
		targets := m.targetsOf(req.VolumeID)
		switch len(targets) {
		case 0:
			glog.Infof("volume %s not mounted", req.VolumeID)
			return &UnmountResponse{}, nil
		case 1:
			target = targets[0]
		default:
			return nil, fmt.Errorf("volume %s is mounted at %s; the unmount request must name the targetPath", req.VolumeID, strings.Join(targets, ", "))
		}
	}
	target = filepath.Clean(target)

	targetLock := m.targetLocks.get(target)
	targetLock.Lock()
	defer targetLock.Unlock()

	entry := m.getMount(target)
	if entry == nil {
		glog.Infof("volume %s not mounted at %s", req.VolumeID, target)
		return &UnmountResponse{}, nil
	}
	if entry.volumeID != req.VolumeID {
		if req.TargetPath == "" {
			glog.Infof("volume %s not mounted", req.VolumeID)
			return &UnmountResponse{}, nil
		}
		return nil, fmt.Errorf("target %s is mounted by volume %s, not %s", target, entry.volumeID, req.VolumeID)
	}

	successor := entry.successor
	if successor != nil {
		if err := successor.stop(); err != nil {
			return nil, err
		}
	}

	if err := entry.process.stop(); err != nil {
		return nil, err
	}
	if successor != nil && entry.process.handedOver && !answersHandover(entry.process.handoverSocket) {
		unmountAfterExit(target)
	}

	if err := os.RemoveAll(entry.cacheDir); err != nil {
		glog.Warningf("failed to remove cache dir %s for volume %s: %v", entry.cacheDir, req.VolumeID, err)
	}

	m.removeMount(target, entry)

	glog.Infof("stopped weed mount process for volume %s at %s", req.VolumeID, target)
	return &UnmountResponse{}, nil
}

// Mounted reports whether this service runs a weed mount process for the
// volume at the target.
func (m *Manager) Mounted(req *MountedRequest) (*MountedResponse, error) {
	if req == nil {
		return nil, errors.New("mounted request is nil")
	}
	if req.VolumeID == "" {
		return nil, errors.New("volumeId is required")
	}
	if req.TargetPath == "" {
		return nil, errors.New("targetPath is required")
	}

	volumeLock := m.volumeLocks.get(req.VolumeID)
	volumeLock.Lock()
	defer volumeLock.Unlock()

	entry := m.getMount(filepath.Clean(req.TargetPath))
	if entry == nil || entry.volumeID != req.VolumeID {
		return &MountedResponse{}, nil
	}
	select {
	case <-entry.process.exited:
		if liveSuccessor(entry) != nil {
			return &MountedResponse{TakingOver: true}, nil
		}
		return &MountedResponse{}, nil
	default:
		if entry.process.takingOver.Load() {
			return &MountedResponse{TakingOver: true}, nil
		}
		if entry.successor != nil && liveSuccessor(entry) == nil {
			return &MountedResponse{TakingOver: true}, nil
		}
		return &MountedResponse{Mounted: true}, nil
	}
}

// List returns the mounts the service holds.
func (m *Manager) List(*ListRequest) (*ListResponse, error) {
	resp := &ListResponse{Mounts: []ListedMount{}}
	if binary, _, err := resolveWeedBinary(m.weedBinary); err == nil {
		resp.WeedBinary = binary
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for target, entry := range m.mounts {
		listed := ListedMount{VolumeID: entry.volumeID, TargetPath: target, WeedBinary: entry.process.binary}
		select {
		case <-entry.process.exited:
			successor := liveSuccessor(entry)
			if successor == nil {
				continue
			}
			listed.WeedBinary, listed.Replacing = successor.binary, true
		default:
			listed.Replacing = liveSuccessor(entry) != nil
		}
		resp.Mounts = append(resp.Mounts, listed)
	}
	slices.SortFunc(resp.Mounts, func(a, b ListedMount) int { return strings.Compare(a.TargetPath, b.TargetPath) })
	return resp, nil
}

func errTakeoverInProgress(target string, process *weedMountProcess) error {
	return fmt.Errorf("a takeover of %s (weed mount pid %d) is still in progress", target, process.cmd.Process.Pid)
}

func liveSuccessor(entry *mountEntry) *weedMountProcess {
	s := entry.successor
	if s == nil {
		return nil
	}
	select {
	case <-s.exited:
		return nil
	default:
		return s
	}
}

func (m *Manager) getMount(target string) *mountEntry {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.mounts[target]
}

func (m *Manager) targetsOf(volumeID string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var targets []string
	for target, entry := range m.mounts {
		if entry.volumeID == volumeID {
			targets = append(targets, target)
		}
	}
	slices.Sort(targets)
	return targets
}

func (m *Manager) removeMount(target string, entry *mountEntry) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.mounts[target] != entry {
		return false
	}
	delete(m.mounts, target)
	return true
}

func (m *Manager) startMount(req *MountRequest, target string) (*mountEntry, error) {
	args := req.MountArgs
	if len(args) == 0 {
		return nil, errors.New("mountArgs is required")
	}
	// Drop optional flags weed does not define and refuse required ones before
	// touching the target.
	if flags := m.mountFlags(); flags != nil {
		filtered, err := filterMountArgs(req.VolumeID, args, flags, req.RequiredFlags)
		if err != nil {
			return nil, err
		}
		args = filtered
	}

	if err := ensureTargetClean(target); err != nil {
		return nil, err
	}

	cacheDir := req.CacheDir
	if cacheDir == "" {
		return nil, errors.New("cacheDir is required")
	}
	if err := os.MkdirAll(cacheDir, 0755); err != nil {
		return nil, fmt.Errorf("creating cache dir: %w", err)
	}

	localSocket := req.LocalSocket
	if localSocket == "" {
		return nil, errors.New("localSocket is required")
	}

	process, err := startWeedMount(m.weedBinary, args, target, req.VolumeID, localSocket)
	if err != nil {
		return nil, err
	}
	removeUnheldInstanceCaches(cacheDir, m.procRoot)

	return &mountEntry{
		volumeID:    req.VolumeID,
		targetPath:  target,
		cacheDir:    cacheDir,
		localSocket: localSocket,
		args:        slices.Clone(args),
		process:     process,
	}, nil
}

func validateMountRequest(req *MountRequest) error {
	if req.VolumeID == "" {
		return errors.New("volumeId is required")
	}
	if req.TargetPath == "" {
		return errors.New("targetPath is required")
	}
	if req.CacheDir == "" {
		return errors.New("cacheDir is required")
	}
	if req.LocalSocket == "" {
		return errors.New("localSocket is required")
	}
	if len(req.MountArgs) == 0 {
		return errors.New("mountArgs is required")
	}
	return nil
}

type mountEntry struct {
	volumeID    string
	targetPath  string
	cacheDir    string
	localSocket string
	args        []string
	process     *weedMountProcess
	successor   *weedMountProcess
}

type weedMountProcess struct {
	cmd            *exec.Cmd
	target         string
	output         []*logForwarder
	exited         chan struct{}
	exitErr        error
	done           chan struct{}
	takingOver     atomic.Bool
	handedOver     bool
	handoverSocket string
	statfs         func(string) error
	statfsWait     time.Duration
	tail           *outputTail
	binary         string
	binaryInfo     os.FileInfo

	platformProcess
}

const weedOutputWaitDelay = 3 * time.Second

func newWeedCommand(command string, args []string, volumeID string) (*exec.Cmd, []*logForwarder) {
	cmd := exec.Command(command, args...)
	stdout := newLogForwarder(volumeID, "stdout")
	stderr := newLogForwarder(volumeID, "stderr")
	tail := &outputTail{}
	stdout.outTail, stderr.outTail = tail, tail
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.WaitDelay = weedOutputWaitDelay
	return cmd, []*logForwarder{stdout, stderr}
}

func startWeedMountProcess(command string, args []string, target string, volumeID string, localSocket string) (*weedMountProcess, error) {
	process, err := spawnWeedMount(command, "", args, target, volumeID, localSocket, false)
	if err != nil {
		return nil, err
	}

	if err := waitForMount(target, 10*time.Second, process); err != nil {
		if stopErr := process.stop(); stopErr != nil {
			glog.Warningf("[%s] failed to stop mount process after mount wait failure: %v", volumeID, stopErr)
		}
		return nil, err
	}

	return process, nil
}

func formatEarlyExitError(path string, process *weedMountProcess) error {
	tail := process.tail.String()
	if process.exitErr != nil {
		if tail != "" {
			return fmt.Errorf("weed mount exited before %s was mounted (%w):\n%s", path, process.exitErr, tail)
		}
		return fmt.Errorf("weed mount exited before %s was mounted: %w", path, process.exitErr)
	}
	if tail != "" {
		return fmt.Errorf("weed mount exited before %s was mounted:\n%s", path, tail)
	}
	return fmt.Errorf("weed mount exited before %s was mounted", path)
}

// resolveWeedBinary returns the file that command names, as an absolute path:
// a name without a slash is looked up in PATH, and symlinks are resolved.
func resolveWeedBinary(command string) (string, os.FileInfo, error) {
	path, err := exec.LookPath(command)
	if err != nil {
		return "", nil, err
	}
	if path, err = filepath.EvalSymlinks(path); err != nil {
		return "", nil, err
	}
	if path, err = filepath.Abs(path); err != nil {
		return "", nil, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", nil, err
	}
	return path, info, nil
}

func spawnWeedMount(command, binary string, args []string, target string, volumeID string, localSocket string, takingOver bool) (*weedMountProcess, error) {
	var info os.FileInfo
	var err error
	if binary == "" {
		binary, info, err = resolveWeedBinary(command)
	} else {
		info, err = os.Stat(binary)
	}
	if err != nil {
		return nil, fmt.Errorf("starting weed mount: %w", err)
	}
	cmd, output := newWeedCommand(binary, args, volumeID)
	cmd.Args[0] = command
	configureCmd(cmd)

	glog.V(0).Infof("[%s] Starting weed mount: %s (%s) %s", volumeID, command, binary, strings.Join(args, " "))

	process := &weedMountProcess{
		cmd:        cmd,
		target:     target,
		output:     output,
		exited:     make(chan struct{}),
		done:       make(chan struct{}),
		tail:       output[0].outTail,
		binary:     binary,
		binaryInfo: info,
	}
	if localSocket != "" {
		process.handoverSocket = HandoverSocketPath(localSocket)
	}
	process.statfs, process.statfsWait = statfsFn, statfsTimeout
	process.takingOver.Store(takingOver)

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("starting weed mount: %w", err)
	}
	if err := process.afterStart(); err != nil {
		glog.Warningf("[%s] post-start process supervision setup failed: %v", volumeID, err)
	}

	go process.wait()
	return process, nil
}

func (p *weedMountProcess) wait() {
	err := p.cmd.Wait()
	p.exitErr = err
	for _, f := range p.output {
		f.flush()
	}
	if err != nil {
		glog.Errorf("weed mount exit (pid: %d, target: %s): %v", p.cmd.Process.Pid, p.target, err)
	} else {
		glog.Infof("weed mount exit (pid: %d, target: %s)", p.cmd.Process.Pid, p.target)
	}

	p.releaseProcessResources()
	close(p.exited)

	time.Sleep(100 * time.Millisecond)
	p.handedOver = p.servedByAnother(err)
	switch {
	case p.handedOver:
		glog.Infof("weed mount (pid: %d) exited and another weed mount process serves %s now: not unmounting it", p.cmd.Process.Pid, p.target)
	case p.takingOver.Load():
		glog.Warningf("weed mount (pid: %d) exited while taking over %s; leaving the mount alone", p.cmd.Process.Pid, p.target)
	default:
		unmountAfterExit(p.target)
	}

	close(p.done)
}

func (p *weedMountProcess) stopWithGracefulSignal(sendSignal func()) error {
	select {
	case <-p.exited:
	default:
		sendSignal()
	}

	select {
	case <-p.done:
		return nil
	case <-time.After(5 * time.Second):
	}

	select {
	case <-p.exited:
	default:
		if err := p.cmd.Process.Kill(); err != nil {
			glog.Warningf("killing weed mount failed: %v", err)
		}
	}

	select {
	case <-p.done:
		return nil
	case <-time.After(weedOutputWaitDelay + time.Second):
		return errors.New("timed out waiting for weed mount to stop")
	}
}

func (p *weedMountProcess) servedByAnother(exitErr error) bool {
	if p.handoverSocket != "" && answersHandover(p.handoverSocket) {
		return true
	}
	statfs, wait := p.statfs, p.statfsWait
	if statfs == nil {
		statfs, wait = statfsFn, statfsTimeout
	}
	return exitErr == nil && liveMount(p.target, statfs, wait)
}

func servesHandover(process *weedMountProcess) bool {
	listener, err := handoverListenerPid(process.handoverSocket)
	return err == nil && listener == process.cmd.Process.Pid
}

func answersHandover(socket string) bool {
	conn, err := net.DialTimeout("unix", socket, time.Second)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

const (
	logLineHead = 60 << 10
	logLineTail = 4 << 10
)

type logForwarder struct {
	volumeID string
	stream   string
	logf     func(format string, args ...interface{})

	outTail *outputTail

	mu      sync.Mutex
	head    []byte
	tail    []byte
	dropped int
}

func newLogForwarder(volumeID, stream string) *logForwarder {
	return &logForwarder{volumeID: volumeID, stream: stream, logf: glog.Infof}
}

func (f *logForwarder) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := len(p)
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			f.add(p)
			break
		}
		f.add(p[:i])
		f.emit()
		p = p[i+1:]
	}
	return n, nil
}

func (f *logForwarder) add(b []byte) {
	if room := logLineHead - len(f.head); room > 0 {
		if len(b) <= room {
			f.head = append(f.head, b...)
			return
		}
		f.head = append(f.head, b[:room]...)
		b = b[room:]
	}
	if len(b) >= logLineTail {
		f.dropped += len(f.tail) + len(b) - logLineTail
		f.tail = append(f.tail[:0], b[len(b)-logLineTail:]...)
		return
	}
	f.tail = append(f.tail, b...)
	if extra := len(f.tail) - logLineTail; extra > 0 {
		f.dropped += extra
		f.tail = f.tail[:copy(f.tail, f.tail[extra:])]
	}
}

func (f *logForwarder) emit() {
	head, tail := f.head, f.tail
	if len(tail) > 0 {
		tail = bytes.TrimSuffix(tail, []byte{'\r'})
	} else {
		head = bytes.TrimSuffix(head, []byte{'\r'})
	}
	if f.dropped > 0 {
		f.logf("[%s] %s: %s ...[%d bytes not logged]... %s", f.volumeID, f.stream, head, f.dropped, tail)
	} else {
		f.logf("[%s] %s: %s%s", f.volumeID, f.stream, head, tail)
	}
	if f.outTail != nil {
		f.outTail.add(fmt.Sprintf("%s%s", head, tail))
	}
	f.head, f.tail, f.dropped = f.head[:0], f.tail[:0], 0
}

func (f *logForwarder) flush() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.head) > 0 || len(f.tail) > 0 || f.dropped > 0 {
		f.emit()
	}
}

const outputTailLines = 10

type outputTail struct {
	mu    sync.Mutex
	lines []string
}

func (t *outputTail) add(line string) {
	const maxLine = 2 << 10
	if len(line) > maxLine {
		line = line[:maxLine/2] + " ... " + line[len(line)-maxLine/2:]
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.lines = append(t.lines, line)
	if len(t.lines) > outputTailLines {
		t.lines = t.lines[len(t.lines)-outputTailLines:]
	}
}

func (t *outputTail) String() string {
	if t == nil {
		return ""
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.Join(t.lines, "\n")
}
