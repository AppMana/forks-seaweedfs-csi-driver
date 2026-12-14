package driver

import (
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/seaweedfs/seaweedfs-csi-driver/pkg/datalocality"
	"github.com/seaweedfs/seaweedfs-csi-driver/pkg/mountmanager"
	"github.com/seaweedfs/seaweedfs/weed/glog"
)

type Unmounter interface {
	Unmount() error
}

type Mounter interface {
	Mount(target string) (Unmounter, error)
}

type mountServiceMounter struct {
	driver     *SeaweedFsDriver
	volumeID   string
	readOnly   bool
	volContext map[string]string
	client     *mountmanager.Client
}

type mountServiceUnmounter struct {
	client   *mountmanager.Client
	volumeID string
}

func newMounter(volumeID string, readOnly bool, driver *SeaweedFsDriver, volContext map[string]string) (Mounter, error) {
	client, err := mountmanager.NewClient(driver.mountEndpoint)
	if err != nil {
		return nil, err
	}

	contextCopy := make(map[string]string, len(volContext))
	for k, v := range volContext {
		contextCopy[k] = v
	}

	return &mountServiceMounter{
		driver:     driver,
		volumeID:   volumeID,
		readOnly:   readOnly,
		volContext: contextCopy,
		client:     client,
	}, nil
}

func (m *mountServiceMounter) Mount(target string) (Unmounter, error) {
	if target == "" {
		return nil, fmt.Errorf("target path is required")
	}

	filers := make([]string, len(m.driver.filers))
	for i, address := range m.driver.filers {
		filers[i] = string(address)
	}

	cacheDir := GetCacheDir(m.driver.CacheDir, m.volumeID)
	localSocket := GetLocalSocket(m.driver.volumeSocketDir, m.volumeID)

	args, err := m.buildMountArgs(target, cacheDir, localSocket, filers)
	if err != nil {
		return nil, err
	}

	req := &mountmanager.MountRequest{
		VolumeID:    m.volumeID,
		TargetPath:  target,
		CacheDir:    cacheDir,
		MountArgs:   args,
		LocalSocket: localSocket,
		// The mount service drops flags its weed does not define unless
		// they are required; this build's list reaches older services too.
		RequiredFlags: mountmanager.RequiredMountFlags,
	}

	_, err = m.client.Mount(req)
	if err != nil {
		return nil, err
	}

	return &mountServiceUnmounter{
		client:   m.client,
		volumeID: m.volumeID,
	}, nil
}

func (u *mountServiceUnmounter) Unmount() error {
	_, err := u.client.Unmount(&mountmanager.UnmountRequest{VolumeID: u.volumeID})
	return err
}

func (m *mountServiceMounter) buildMountArgs(targetPath, cacheDir, localSocket string, filers []string) ([]string, error) {
	if err := ValidateMountArgs(m.driver.MountExtraArgs); err != nil {
		return nil, err
	}

	volumeContext := m.volContext
	if volumeContext == nil {
		volumeContext = map[string]string{}
	}

	var filerPath string
	if path.IsAbs(m.volumeID) {
		// path already resolved in controller and passed as volumeID
		filerPath = m.volumeID
	} else {
		// non-absolute-path volume ID, volume is either legacy or this is a static provision
		contextPath := volumeContext["path"]
		if contextPath == "" {
			// Backward-compatibility for legacy volume ID
			filerPath = path.Join("/buckets", m.volumeID)
		} else {
			// This is a static provision
			// Always use the context path parameter as filerPath
			filerPath = contextPath
		}
	}

	collection := volumeContext["collection"]
	if collection == "" {
		// Use path basename when collection is not set
		collection = path.Base(filerPath)
	}

	args := []string{
		"-logtostderr=true",
		"mount",
		"-dirAutoCreate=true",
	}
	args = append(args, platformMountArgs(m.driver.volumeSocketDir, m.volumeID)...)
	args = append(args,
		fmt.Sprintf("-dir=%s", targetPath),
		fmt.Sprintf("-localSocket=%s", localSocket),
		fmt.Sprintf("-cacheDir=%s", cacheDir),
		fmt.Sprintf("-sharedChunkCacheDir=%s", SharedChunkCacheDir(m.driver.CacheDir)),
	)

	if m.readOnly {
		args = append(args, "-readOnly")
	}

	argsMap := map[string]string{
		"collection":         collection,
		"collectionQuotaMB":  initialCollectionQuotaMB(volumeContext[volumeCapacityKey]),
		"df.logical":         "true",
		"filer":              strings.Join(filers, ","),
		"filer.path":         filerPath,
		"cacheCapacityMB":      strconv.Itoa(m.driver.CacheCapacityMB),
		"wholeCacheCapacityMB": "",
		"cacheMinFreePercent":  cacheMinFreePercentArg(m.driver.CacheMinFreePercent),
		"readerCacheSizeMB":    "",
		"cacheMetaTtlSec":      strconv.Itoa(m.driver.CacheMetaTtlSec),
		"concurrentReaders":  strconv.Itoa(m.driver.ConcurrentReaders),
		"concurrentWriters":  strconv.Itoa(m.driver.ConcurrentWriters),
		"writeBufferSizeMB":  writeBufferSizeArg(m.driver.WriteBufferSizeMB),
		"readerCacheMode":    "",
		"winfspOptions":      "",
		"map.uid":            m.driver.UidMap,
		"map.gid":            m.driver.GidMap,
		"disk":               "",
		"dataCenter":         "",
		"replication":        "",
		"ttl":                "",
		"chunkSizeLimitMB":   "",
		"volumeServerAccess": "",
		"readRetryTime":      "",
		// Per-volume mount tunables (overridable via volumeContext /
		// StorageClass parameters) for workload profiles that need
		// writeback semantics — e.g. regenerable dev workspaces.
		"writebackCache":       "",
		"metadataFlushSeconds": "",
		"dlm":                  "",
	}

	dataLocality := m.driver.DataLocality
	if contextLocality, ok := volumeContext["dataLocality"]; ok && contextLocality != "" {
		if dl, ok := datalocality.FromString(contextLocality); ok {
			dataLocality = dl
		} else {
			return nil, fmt.Errorf("invalid volumeContext dataLocality: %s", contextLocality)
		}
	}

	dataCenter := m.driver.DataCenter
	if contextDataCenter, ok := volumeContext["dataCenter"]; ok && contextDataCenter != "" {
		dataCenter = contextDataCenter
	}
	if err := CheckDataLocality(&dataLocality, &dataCenter); err != nil {
		return nil, err
	}

	switch dataLocality {
	case datalocality.Write_preferLocalDc:
		argsMap["dataCenter"] = dataCenter
	}

	parameterArgMap := map[string]string{
		"uidMap":   "map.uid",
		"gidMap":   "map.gid",
		"diskType": "disk",
	}

	ignoredArgs := map[string]struct{}{
		"collectionQuotaMB": {},
		"dataLocality":      {},
		"path":              {},
		"parentDir":         {},
		"volumeName":        {},
		volumeCapacityKey:   {},
	}

	for key, value := range volumeContext {
		if _, ignored := ignoredArgs[key]; ignored {
			continue
		}
		if key == "sharedChunkCacheDir" {
			// Node-local: always <cacheDir>/chunks on this node. Volumes
			// provisioned from a class that named a path still carry it.
			glog.V(1).Infof("volume %s: ignoring volume context sharedChunkCacheDir %q, the node uses %s", m.volumeID, value, SharedChunkCacheDir(m.driver.CacheDir))
			continue
		}
		if mapped, ok := parameterArgMap[key]; ok {
			key = mapped
		}
		if _, ok := argsMap[key]; !ok {
			glog.Warningf("VolumeContext '%s' ignored", key)
			continue
		}
		if value != "" {
			argsMap[key] = value
		}
	}

	extraArgs := slices.Clone(m.driver.MountExtraArgs)
	if m.driver.CacheMinFreePercent > 0 {
		requestedScopeMB, _ := strconv.Atoi(argsMap["cacheCapacityMB"])
		requestedWholeMB, _ := strconv.Atoi(argsMap["wholeCacheCapacityMB"])
		for _, extra := range extraArgs {
			if raw, ok := strings.CutPrefix(extra, "-wholeCacheCapacityMB="); ok {
				if parsed, err := strconv.Atoi(raw); err == nil {
					requestedWholeMB = parsed
				}
			}
		}
		effectiveScopeMB, effectiveWholeMB, applied := m.driver.guardedCacheCapacitiesMB(m.volumeID, requestedScopeMB, requestedWholeMB)
		if applied {
			if effectiveScopeMB > 0 {
				argsMap["cacheCapacityMB"] = strconv.Itoa(effectiveScopeMB)
			}
			argsMap["wholeCacheCapacityMB"] = ""
			wholeArg := fmt.Sprintf("-wholeCacheCapacityMB=%d", effectiveWholeMB)
			replaced := false
			filtered := extraArgs[:0]
			for _, extra := range extraArgs {
				if strings.HasPrefix(extra, "-wholeCacheCapacityMB=") {
					if !replaced {
						filtered = append(filtered, wholeArg)
						replaced = true
					}
					continue
				}
				filtered = append(filtered, extra)
			}
			if !replaced {
				filtered = append(filtered, wholeArg)
			}
			extraArgs = filtered
		}
	}

	for key, value := range argsMap {
		if value == "" {
			continue
		}
		args = append(args, fmt.Sprintf("-%s=%s", key, value))
	}

	return append(args, extraArgs...), nil
}

// writeBufferSizeArg leaves the mount's own default (no cap) when the node
// sets none.
func writeBufferSizeArg(mb int) string {
	if mb <= 0 {
		return ""
	}
	return strconv.Itoa(mb)
}

func cacheMinFreePercentArg(percent int) string {
	if percent <= 0 {
		return ""
	}
	return strconv.Itoa(percent)
}

func initialCollectionQuotaMB(capacityBytes string) string {
	capacity, err := strconv.ParseInt(capacityBytes, 10, 64)
	if err != nil || capacity <= 1 {
		return ""
	}

	const bytesPerMiB = int64(1024 * 1024)
	capacityMB := capacity / bytesPerMiB
	if capacity%bytesPerMiB != 0 {
		capacityMB++
	}
	return strconv.FormatInt(capacityMB, 10)
}

func ValidateMountArgs(args []string) error {
	for _, arg := range args {
		name, _, _ := strings.Cut(strings.TrimPrefix(arg, "-"), "=")
		if !strings.HasPrefix(arg, "-") || name == "" || strings.HasPrefix(name, "-") || strings.ContainsAny(name, " \t\r\n") {
			return fmt.Errorf("invalid mount argument %q: use -name=value or boolean -name", arg)
		}
		switch name {
		case "dir", "dirAutoCreate", "localSocket", "cacheDir", "readOnly", "filer", "filer.path", "collection", "collectionQuotaMB", "winfspMountRoots":
			return fmt.Errorf("mount argument %q is managed by the CSI driver", name)
		}
	}
	return nil
}
