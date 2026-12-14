package driver

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/seaweedfs/seaweedfs-csi-driver/pkg/datalocality"
	"github.com/seaweedfs/seaweedfs-csi-driver/pkg/k8s"
	"github.com/seaweedfs/seaweedfs-csi-driver/pkg/mountmanager"
	"github.com/seaweedfs/seaweedfs/weed/glog"
	"golang.org/x/net/context"
	"google.golang.org/grpc"
)

func NewNodeServer(n *SeaweedFsDriver) *NodeServer {
	ns := &NodeServer{
		Driver:         n,
		volumeMutexes:  NewKeyMutex(),
		stopCh:         make(chan struct{}),
		mounterFactory: newMounter,
		capacityFn: func(volumeID string) (int64, error) {
			return k8s.GetVolumeCapacity(n.name, volumeID)
		},
		nodeLabelsFn:      k8s.GetNodeLabels,
		podVolumeMountsFn: platformPodVolumeMounts(n.name),
		isHealthyFn:       isStagingPathHealthy,
		healthProbeFn:     stagingPathHealth,
		cleanupStagingFn:  cleanupStaleStagingPath,
		detachStagingFn:   detachDeadMountPoint,
		unmountFn:         unmountVolume,
		bindMountFn:       defaultBindMount,
		volumeUnmounterFn: func(volumeID string) (Unmounter, error) {
			client, err := mountmanager.NewClient(n.mountEndpoint)
			if err != nil {
				return nil, err
			}
			return &mountServiceUnmounter{client: client, volumeID: volumeID}, nil
		},
	}
	if err := ns.restoreMountState(currentFuseMounts); err != nil {
		glog.Warningf("mount state: could not restore mount tracking: %v", err)
	}
	ns.recoverStagedVolumesFromDisk(n.StagingScanDir)
	ns.removeOrphanCacheDirs()
	n.startInitialCacheSizeRefresh()
	ns.startHealthMonitor(defaultHealthCheckInterval)
	ns.startCacheSweeper(cacheSweepInterval)
	ns.startOrphanSweeper(defaultOrphanSweepInterval)
	ns.startTakeoverLoop(takeoverInterval)
	return ns
}

// removeOrphanCacheDirs deletes cache directories that no mount can still be
// using. A directory is kept when its volume is staged on this node, is being
// staged, or when a weed mount process accepts connections on the volume's
// local socket. The shared chunk cache is always kept.
func (ns *NodeServer) removeOrphanCacheDirs() {
	if ns.Driver.CacheDir == "" {
		return
	}
	cacheBase := filepath.Clean(ns.Driver.CacheDir)
	if cacheBase == filepath.Clean(os.TempDir()) {
		return
	}
	// Deleting a large cache takes long; only moving it aside needs the
	// lock, so stages wait for the decision, not for the deletion.
	detached, swept := ns.detachOrphanCacheDirs(cacheBase)
	if !swept {
		glog.V(1).Infof("cache sweep skipped: a volume is being staged")
		return
	}
	for _, dir := range detached {
		if err := os.RemoveAll(dir); err != nil {
			glog.Warningf("error removing orphan cache dir %s: %v", dir, err)
		}
	}
}

// removingCachePrefix names a cache directory the sweep moved aside for
// deletion; one whose deletion failed is retried by the next sweep.
const removingCachePrefix = ".removing-"

// detachOrphanCacheDirs renames every orphaned cache directory under
// cacheBase aside and returns the paths to delete. While a volume is being
// staged it does nothing and reports false: waiting for the lock would hold
// up every stage that comes after it (a waiting writer blocks new readers).
func (ns *NodeServer) detachOrphanCacheDirs(cacheBase string) ([]string, bool) {
	if !ns.cacheMu.TryLock() {
		return nil, false
	}
	defer ns.cacheMu.Unlock()
	keep := map[string]struct{}{}
	ns.volumes.Range(func(key, _ any) bool {
		keep[filepath.Base(GetCacheDir(cacheBase, key.(string)))] = struct{}{}
		return true
	})
	entries, err := os.ReadDir(cacheBase)
	if err != nil {
		if !os.IsNotExist(err) {
			glog.Warningf("cannot read cache dir %s: %v", cacheBase, err)
		}
		return nil, true
	}
	var detached []string
	for _, e := range entries {
		name := e.Name()
		if name == sharedChunkCacheDirName {
			// Preserve the shared node-wide read chunk cache directory across mounts and modalities.
			continue
		}
		if strings.HasPrefix(name, removingCachePrefix) {
			detached = append(detached, filepath.Join(cacheBase, name))
			continue
		}
		if _, staged := keep[name]; staged {
			continue
		}
		if ns.kubeletHasStaged(name) {
			continue
		}
		if isCacheOfServedMount(ns.Driver.volumeSocketDir, name) {
			glog.Infof("keeping cache dir %s of a mount the mount service is serving", name)
			continue
		}
		aside := filepath.Join(cacheBase, fmt.Sprintf("%s%s-%d", removingCachePrefix, name, time.Now().UnixNano()))
		if err := os.Rename(filepath.Join(cacheBase, name), aside); err != nil {
			glog.Warningf("cannot move orphan cache dir %s aside: %v", name, err)
			continue
		}
		glog.Infof("removing orphan cache dir %s", name)
		detached = append(detached, aside)
	}
	return detached, true
}

// kubeletHasStaged reports whether kubelet still has a staging directory for
// the volume whose cache directory is cacheDirName. Both are named by the
// SHA-256 of the volume handle, and kubelet removes its directory only after
// NodeUnstageVolume succeeds.
func (ns *NodeServer) kubeletHasStaged(cacheDirName string) bool {
	if ns.Driver.StagingScanDir == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(ns.Driver.StagingScanDir, ns.Driver.name, cacheDirName))
	return err == nil
}

// isCacheOfServedMount reports whether a weed mount accepts connections on
// the local socket of the volume whose cache directory is cacheDirName.
func isCacheOfServedMount(socketDir, cacheDirName string) bool {
	if len(cacheDirName) != sha256.Size*2 {
		return false
	}
	if _, err := hex.DecodeString(cacheDirName); err != nil {
		return false
	}
	socket := mountmanager.LocalSocketPathForHash(socketDir, cacheDirName)
	conn, err := net.DialTimeout("unix", socket, time.Second)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

// sharedChunkCacheDirName is the node-wide chunk cache every mount on the node
// shares, directly under the cache base.
const sharedChunkCacheDirName = "chunks"

// SharedChunkCacheDir is the node-wide chunk cache directory under cacheBase.
func SharedChunkCacheDir(cacheBase string) string {
	if cacheBase == "" {
		cacheBase = os.TempDir()
	}
	return filepath.Join(cacheBase, sharedChunkCacheDirName)
}

func GetCacheDir(cacheBase, volumeID string) string {
	if cacheBase == "" {
		cacheBase = os.TempDir()
	}
	// volumeIDs are full paths in seaweedfs
	// Use hash value instead to get flat cache dir structure
	h := sha256.Sum256([]byte(volumeID))
	hashStr := hex.EncodeToString(h[:])
	return filepath.Join(cacheBase, hashStr)
}

func GetLocalSocket(volumeSocketDir, volumeID string) string {
	return mountmanager.LocalSocketPath(volumeSocketDir, volumeID)
}

func CleanupVolumeResources(driver *SeaweedFsDriver, volumeID string) {
	cacheDir := GetCacheDir(driver.CacheDir, volumeID)

	// Validate that cacheDir is within cacheBase to prevent path traversal
	cacheBase := driver.CacheDir
	if cacheBase == "" {
		cacheBase = os.TempDir()
	}
	cleanCacheBase := filepath.Clean(cacheBase)
	cleanCacheDir := filepath.Clean(cacheDir)
	rel, err := filepath.Rel(cleanCacheBase, cleanCacheDir)
	if err == nil && rel != "." && !strings.HasPrefix(rel, "..") {
		if err := os.RemoveAll(cleanCacheDir); err != nil {
			glog.Warningf("failed to remove cache dir %s for volume %s: %v", cleanCacheDir, volumeID, err)
		}
	} else {
		glog.Warningf("skipping cache dir removal for volume %s: invalid path %s (rel: %s, err: %v)", volumeID, cleanCacheDir, rel, err)
	}

	localSocket := GetLocalSocket(driver.volumeSocketDir, volumeID)
	if err := os.Remove(localSocket); err != nil && !os.IsNotExist(err) {
		glog.Warningf("failed to remove local socket %s for volume %s: %v", localSocket, volumeID, err)
	}
}

func NewIdentityServer(d *SeaweedFsDriver) *IdentityServer {
	return &IdentityServer{
		Driver: d,
	}
}

func NewControllerServer(d *SeaweedFsDriver) *ControllerServer {

	return &ControllerServer{
		Driver: d,
	}
}

func NewControllerServiceCapability(cap csi.ControllerServiceCapability_RPC_Type) *csi.ControllerServiceCapability {
	return &csi.ControllerServiceCapability{
		Type: &csi.ControllerServiceCapability_Rpc{
			Rpc: &csi.ControllerServiceCapability_RPC{
				Type: cap,
			},
		},
	}
}

func ParseEndpoint(ep string) (string, string, error) {
	if strings.HasPrefix(strings.ToLower(ep), "unix://") || strings.HasPrefix(strings.ToLower(ep), "tcp://") {
		s := strings.SplitN(ep, "://", 2)
		if s[1] != "" {
			return s[0], s[1], nil
		}
	}
	return "", "", fmt.Errorf("invalid endpoint: %v", ep)
}

func logGRPC(ctx context.Context, req interface{}, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (interface{}, error) {
	glog.V(3).Infof("GRPC %s request %+v", info.FullMethod, req)
	resp, err := handler(ctx, req)
	if err != nil {
		glog.Errorf("GRPC error: %v", err)
	}
	glog.V(3).Infof("GRPC %s response %+v", info.FullMethod, resp)
	return resp, err
}

type KeyMutex struct {
	mutexes sync.Map
}

func NewKeyMutex() *KeyMutex {
	return &KeyMutex{}
}

func (km *KeyMutex) GetMutex(key string) *sync.Mutex {
	m, _ := km.mutexes.LoadOrStore(key, &sync.Mutex{})

	return m.(*sync.Mutex)
}

func (km *KeyMutex) RemoveMutex(key string) {
	km.mutexes.Delete(key)
}

// ParseTopologyKeys splits a comma-separated list of node label keys.
func ParseTopologyKeys(keys string) []string {
	var parsed []string
	prefixes := make(map[string]struct{})
	for _, key := range strings.Split(keys, ",") {
		key = strings.TrimSpace(key)
		if key == "" {
			continue
		}
		parsed = append(parsed, key)
		prefix, _, found := strings.Cut(key, "/")
		if !found {
			prefix = ""
		}
		prefixes[prefix] = struct{}{}
	}

	// The CSI spec wants one identical prefix across all topology keys. Kubernetes
	// accepts more than one, so warn instead of refusing to start.
	if len(prefixes) > 1 {
		glog.Warningf("topology keys %v do not share a single key prefix, which the CSI spec asks for", parsed)
	}

	return parsed
}

func CheckDataLocality(dataLocality *datalocality.DataLocality, dataCenter *string) error {
	if *dataLocality != datalocality.None && *dataCenter == "" {
		return fmt.Errorf("dataLocality set, but not all locality-definitions were set")
	}
	return nil
}
