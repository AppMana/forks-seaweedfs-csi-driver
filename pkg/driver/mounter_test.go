package driver

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/seaweedfs/seaweedfs-csi-driver/pkg/mountmanager"
)

// The unmount request names the mount's target, so a mount service that
// holds several mounts of the volume stops the right one.
func TestMountServiceUnmountNamesTheTarget(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "mount.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	unmounts := make(chan mountmanager.UnmountRequest, 1)
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/mount":
			fmt.Fprint(w, "{}")
		case "/unmount":
			var req mountmanager.UnmountRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			unmounts <- req
			fmt.Fprint(w, "{}")
		default:
			http.NotFound(w, r)
		}
	})}
	t.Cleanup(func() { server.Close() })
	go server.Serve(listener)

	driver := &SeaweedFsDriver{mountEndpoint: "unix://" + socket, CacheDir: t.TempDir(), volumeSocketDir: t.TempDir()}
	mounter, err := newMounter("/buckets/pvc-1", false, driver, nil)
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "globalmount")
	unmounter, err := mounter.Mount(target)
	if err != nil {
		t.Fatalf("mount: %v", err)
	}
	if err := unmounter.Unmount(); err != nil {
		t.Fatalf("unmount: %v", err)
	}
	if got := <-unmounts; got.VolumeID != "/buckets/pvc-1" || got.TargetPath != target {
		t.Fatalf("unmount request %+v, want volume /buckets/pvc-1 at %s", got, target)
	}
}

func TestBuildMountArgsIncludesInitialCollectionQuota(t *testing.T) {
	mounter := &mountServiceMounter{
		driver:   &SeaweedFsDriver{},
		volumeID: "/buckets/pvc-1234",
		volContext: map[string]string{
			volumeCapacityKey: "5368709120",
		},
	}

	args, err := mounter.buildMountArgs(
		"/staging",
		"/cache",
		"/socket",
		[]string{"filer:8888"},
	)
	if err != nil {
		t.Fatalf("buildMountArgs: %v", err)
	}
	if !slices.Contains(args, "-collectionQuotaMB=5120") {
		t.Fatalf("mount args do not contain initial quota: %v", args)
	}
}

func TestBuildMountArgsUsesLogicalDiskUsageForQuota(t *testing.T) {
	mounter := &mountServiceMounter{
		driver:     &SeaweedFsDriver{},
		volumeID:   "/buckets/test-volume",
		volContext: map[string]string{},
	}

	args, err := mounter.buildMountArgs(
		"/staging",
		"/cache",
		"/socket",
		[]string{"filer:8888"},
	)
	if err != nil {
		t.Fatalf("buildMountArgs: %v", err)
	}
	if !slices.Contains(args, "-df.logical=true") {
		t.Fatalf("mount args do not enable logical disk usage: %v", args)
	}
}

func TestInitialCollectionQuotaMBRoundsUp(t *testing.T) {
	if got, want := initialCollectionQuotaMB("1048577"), "2"; got != want {
		t.Fatalf("initialCollectionQuotaMB = %q, want %q", got, want)
	}
}

func TestInitialCollectionQuotaMBDisablesOneByteSentinel(t *testing.T) {
	if got := initialCollectionQuotaMB("1"); got != "" {
		t.Fatalf("initialCollectionQuotaMB = %q, want empty", got)
	}
}

// TestBuildMountArgsReaderCacheMode is a regression test for the
// readerCacheMode passthrough: a StorageClass/PVC "readerCacheMode"
// parameter (surfaced into VolumeContext) must reach weed mount as a
// -readerCacheMode=<value> flag, and when unset must be omitted entirely
// (letting weed mount's own CLI default, "auto", apply) rather than being
// passed as an empty string.
func TestBuildMountArgsReaderCacheMode(t *testing.T) {
	newMounterUnderTest := func(volumeContext map[string]string) *mountServiceMounter {
		return &mountServiceMounter{
			driver: &SeaweedFsDriver{
				ConcurrentReaders: 128,
				ConcurrentWriters: 128,
			},
			volumeID:   "/buckets/test-volume",
			volContext: volumeContext,
		}
	}

	t.Run("unset omits the flag", func(t *testing.T) {
		m := newMounterUnderTest(map[string]string{})
		args, err := m.buildMountArgs("/mnt/target", "/var/cache/seaweedfs/abc", "unix:///tmp/sock", []string{"localhost:8888"})
		if err != nil {
			t.Fatalf("buildMountArgs: %v", err)
		}
		for _, a := range args {
			if strings.HasPrefix(a, "-readerCacheMode=") {
				t.Fatalf("expected -readerCacheMode to be omitted when unset, got %q", a)
			}
		}
	})

	t.Run("StorageClass parameter reaches weed mount argv", func(t *testing.T) {
		m := newMounterUnderTest(map[string]string{"readerCacheMode": "sequential"})
		args, err := m.buildMountArgs("/mnt/target", "/var/cache/seaweedfs/abc", "unix:///tmp/sock", []string{"localhost:8888"})
		if err != nil {
			t.Fatalf("buildMountArgs: %v", err)
		}
		found := false
		for _, a := range args {
			if a == "-readerCacheMode=sequential" {
				found = true
			}
		}
		if !found {
			t.Fatalf("expected -readerCacheMode=sequential in args, got %v", args)
		}
	})
}

func TestBuildMountArgsWinFspOptions(t *testing.T) {
	m := &mountServiceMounter{
		driver: &SeaweedFsDriver{
			ConcurrentReaders: 128,
			ConcurrentWriters: 128,
		},
		volumeID: "/buckets/test-volume",
		volContext: map[string]string{
			"winfspOptions": "FileInfoTimeout=60000,DirInfoTimeout=60000",
		},
	}

	args, err := m.buildMountArgs("/mnt/target", "/var/cache/seaweedfs/abc", "unix:///tmp/sock", []string{"localhost:8888"})
	if err != nil {
		t.Fatalf("buildMountArgs: %v", err)
	}

	want := "-winfspOptions=FileInfoTimeout=60000,DirInfoTimeout=60000"
	for _, arg := range args {
		if arg == want {
			return
		}
	}
	t.Fatalf("expected %q in args, got %v", want, args)
}

func TestBuildMountArgsPreservesExtraArgs(t *testing.T) {
	extra := []string{"-debug", "-debug.port=6062", "-readerCacheSizeMB=256", "-memoryLimitMB=768", "-volumeName=name with spaces"}
	mounter := &mountServiceMounter{driver: &SeaweedFsDriver{MountExtraArgs: extra}, volumeID: "/buckets/test", readOnly: true}
	args, err := mounter.buildMountArgs("/staging", "/cache", "/socket", []string{"filer:8888"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(args[len(args)-len(extra):], extra) {
		t.Fatalf("extra args changed: %v", args)
	}
	for _, required := range []string{"-dir=/staging", "-localSocket=/socket", "-readOnly"} {
		if !slices.Contains(args, required) {
			t.Errorf("missing %s in %v", required, args)
		}
	}
}

func TestBuildMountArgsRejectsManagedOrPositionalExtraArgs(t *testing.T) {
	for _, arg := range []string{"", "mount", "--", "-", "-debug.port 6062", "---debug", "-dir=/other", "-readOnly=false", "-filer.path=/other", "-collectionQuotaMB=0"} {
		mounter := &mountServiceMounter{driver: &SeaweedFsDriver{MountExtraArgs: []string{arg}}, volumeID: "/buckets/test"}
		if _, err := mounter.buildMountArgs("/staging", "/cache", "/socket", []string{"filer:8888"}); err == nil {
			t.Errorf("accepted %q", arg)
		}
	}
}

func TestBuildMountArgsDataCenterFromVolumeContext(t *testing.T) {
	mounter := &mountServiceMounter{
		driver:   &SeaweedFsDriver{},
		volumeID: "/buckets/pvc-test",
		volContext: map[string]string{
			"dataLocality": "write_preferlocaldc",
			"dataCenter":   "dc1",
		},
	}
	args, err := mounter.buildMountArgs("/staging", "/cache", "/socket", []string{"filer:8888"})
	if err != nil {
		t.Fatalf("buildMountArgs with context dataCenter: %v", err)
	}
	if !slices.Contains(args, "-dataCenter=dc1") {
		t.Fatalf("mount args missing -dataCenter=dc1: %v", args)
	}
}

// The write buffer cap bounds the dirty data a close() or fsync() can find,
// so a flush drains within the mount's request deadline. The node default
// applies unless the volume sets its own.
func TestBuildMountArgsWriteBufferSize(t *testing.T) {
	for _, tc := range []struct {
		name       string
		nodeMB     int
		volContext map[string]string
		want       string
	}{
		{name: "node default", nodeMB: 1024, volContext: map[string]string{}, want: "-writeBufferSizeMB=1024"},
		{name: "volume override", nodeMB: 1024, volContext: map[string]string{"writeBufferSizeMB": "256"}, want: "-writeBufferSizeMB=256"},
		{name: "unset", nodeMB: 0, volContext: map[string]string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &mountServiceMounter{
				driver:     &SeaweedFsDriver{WriteBufferSizeMB: tc.nodeMB},
				volumeID:   "/buckets/pvc-1234",
				volContext: tc.volContext,
			}
			args, err := m.buildMountArgs("/staging", "/cache", "/socket", []string{"filer:8888"})
			if err != nil {
				t.Fatalf("buildMountArgs: %v", err)
			}
			var got []string
			for _, arg := range args {
				if strings.HasPrefix(arg, "-writeBufferSizeMB=") {
					got = append(got, arg)
				}
			}
			if tc.want == "" && len(got) != 0 || tc.want != "" && !slices.Equal(got, []string{tc.want}) {
				t.Fatalf("writeBufferSizeMB args = %v, want %q", got, tc.want)
			}
		})
	}
}

func TestBuildMountArgsWholeCacheAndSharedChunkDir(t *testing.T) {
	cacheBase := filepath.FromSlash("/srv/seaweedfs-cache")
	m := &mountServiceMounter{
		driver: &SeaweedFsDriver{
			CacheCapacityMB: 10240,
			CacheDir:        cacheBase,
		},
		volumeID: "/buckets/pvc-shared",
		volContext: map[string]string{
			"wholeCacheCapacityMB": "51200",
			"readerCacheSizeMB":    "512",
		},
	}
	args, err := m.buildMountArgs("/staging", filepath.Join(cacheBase, "abc"), "/socket", []string{"filer:8888"})
	if err != nil {
		t.Fatalf("buildMountArgs: %v", err)
	}
	for _, want := range []string{
		"-cacheCapacityMB=10240",
		"-wholeCacheCapacityMB=51200",
		"-sharedChunkCacheDir=" + filepath.Join(cacheBase, "chunks"),
		"-readerCacheSizeMB=512",
	} {
		if !slices.Contains(args, want) {
			t.Fatalf("missing %s in %v", want, args)
		}
	}
}

// The shared chunk cache is a node-local directory under the node's cache
// base. A StorageClass is cluster-wide and serves Linux and Windows nodes
// alike, so a path in the volume context (a Linux path on a Windows node, or
// a directory outside the cache base the orphan sweep manages) never decides
// where it lives.
func TestBuildMountArgsSharedChunkDirIgnoresVolumeContext(t *testing.T) {
	cacheBase := filepath.FromSlash("/srv/seaweedfs-cache")
	m := &mountServiceMounter{
		driver:   &SeaweedFsDriver{CacheDir: cacheBase},
		volumeID: "/buckets/pvc-shared",
		volContext: map[string]string{
			"sharedChunkCacheDir": "/var/cache/seaweedfs/chunks",
		},
	}
	args, err := m.buildMountArgs("/staging", filepath.Join(cacheBase, "abc"), "/socket", []string{"filer:8888"})
	if err != nil {
		t.Fatalf("buildMountArgs: %v", err)
	}
	want := "-sharedChunkCacheDir=" + filepath.Join(cacheBase, "chunks")
	var got []string
	for _, arg := range args {
		if strings.HasPrefix(arg, "-sharedChunkCacheDir=") {
			got = append(got, arg)
		}
	}
	if len(got) != 1 || got[0] != want {
		t.Fatalf("sharedChunkCacheDir args = %v, want [%s]", got, want)
	}
}
