package driver

import (
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/seaweedfs/seaweedfs/weed/glog"
)

const (
	minGuardedCacheMB = 1024
	cacheUsageTTL     = 2 * time.Minute
)

func (d *SeaweedFsDriver) startInitialCacheSizeRefresh() {
	if d == nil || d.CacheMinFreePercent <= 0 || d.CacheDir == "" {
		return
	}
	d.cacheSizeMu.Lock()
	if d.cacheSizeRefreshing || !d.cacheSizeMeasuredAt.IsZero() {
		d.cacheSizeMu.Unlock()
		return
	}
	d.cacheSizeRefreshing = true
	d.cacheSizeMu.Unlock()
	go d.refreshCacheDirBytesAsync()
}

func (d *SeaweedFsDriver) triggerCacheSizeRefresh() {
	if d == nil || d.CacheMinFreePercent <= 0 || d.CacheDir == "" {
		return
	}
	d.cacheSizeMu.Lock()
	if d.cacheSizeRefreshing {
		d.cacheSizeMu.Unlock()
		return
	}
	d.cacheSizeRefreshing = true
	d.cacheSizeMu.Unlock()
	go d.refreshCacheDirBytesAsync()
}

func (d *SeaweedFsDriver) refreshCacheDirBytesAsync() {
	measured, err := d.measureCacheBytesOnce()
	d.cacheSizeMu.Lock()
	defer d.cacheSizeMu.Unlock()
	d.cacheSizeRefreshing = false
	if err != nil {
		glog.V(1).Infof("cache guard: measure %s failed: %v", d.CacheDir, err)
		return
	}
	d.cacheSizeBytes = measured
	d.cacheSizeMeasuredAt = time.Now()
}

func (d *SeaweedFsDriver) cachedDirectoryBytes() (int64, error) {
	d.cacheSizeMu.Lock()
	if !d.cacheSizeMeasuredAt.IsZero() {
		bytes := d.cacheSizeBytes
		if time.Since(d.cacheSizeMeasuredAt) >= cacheUsageTTL && !d.cacheSizeRefreshing {
			d.cacheSizeRefreshing = true
			go d.refreshCacheDirBytesAsync()
		}
		d.cacheSizeMu.Unlock()
		return bytes, nil
	}
	d.cacheSizeMu.Unlock()

	measured, err := d.measureCacheBytesOnce()
	if err != nil {
		return 0, err
	}
	d.cacheSizeMu.Lock()
	if d.cacheSizeMeasuredAt.IsZero() {
		d.cacheSizeBytes = measured
		d.cacheSizeMeasuredAt = time.Now()
	} else {
		measured = d.cacheSizeBytes
	}
	d.cacheSizeMu.Unlock()
	return measured, nil
}

func (d *SeaweedFsDriver) invalidateCacheDirBytesForTest() {
	d.cacheSizeMu.Lock()
	d.cacheSizeMeasuredAt = time.Time{}
	d.cacheSizeMu.Unlock()
}

func (d *SeaweedFsDriver) measureCacheBytesOnce() (int64, error) {
	fn := d.measureCacheDirBytes
	if fn == nil {
		fn = walkDirectoryRegularBytes
	}
	return fn(d.CacheDir)
}

func (d *SeaweedFsDriver) cacheFsUsage() (*volumeUsage, error) {
	fn := d.readCacheFsUsage
	if fn == nil {
		_ = os.MkdirAll(d.CacheDir, 0755)
		fn = readVolumeUsage
	}
	return fn(d.CacheDir)
}

func (d *SeaweedFsDriver) guardedCacheCapacitiesMB(volumeID string, requestedScopeMB, requestedWholeMB int) (effectiveScopeMB, effectiveWholeMB int, applied bool) {
	if d == nil || d.CacheMinFreePercent <= 0 || d.CacheDir == "" {
		return requestedScopeMB, requestedWholeMB, false
	}
	usage, err := d.cacheFsUsage()
	if err != nil {
		glog.Warningf("volume %s: cache guard statfs %s unavailable, keeping configured capacities: %v", volumeID, d.CacheDir, err)
		return requestedScopeMB, requestedWholeMB, false
	}
	cachedBytes, err := d.cachedDirectoryBytes()
	if err != nil {
		glog.Warningf("volume %s: cache guard usage walk %s failed, treating existing cache as 0: %v", volumeID, d.CacheDir, err)
		cachedBytes = 0
	}

	const mib = int64(1024 * 1024)
	totalMB := usage.capacityBytes / mib
	availMB := usage.availableBytes / mib
	cacheMB := cachedBytes / mib
	reserveMB := totalMB * int64(d.CacheMinFreePercent) / 100
	safeMB := availMB + cacheMB - reserveMB
	if safeMB < minGuardedCacheMB {
		safeMB = minGuardedCacheMB
	}

	effectiveWholeMB = int(safeMB)
	if requestedWholeMB > 0 && requestedWholeMB < effectiveWholeMB {
		effectiveWholeMB = requestedWholeMB
	}
	effectiveScopeMB = requestedScopeMB
	if effectiveScopeMB > effectiveWholeMB {
		effectiveScopeMB = effectiveWholeMB
	}

	glog.Infof(
		"volume %s: cache guard %s total=%dMiB avail=%dMiB cached=%dMiB minFree=%d%% -> safe=%dMiB wholeCacheCapacityMB=%d cacheCapacityMB=%d",
		volumeID, d.CacheDir, totalMB, availMB, cacheMB, d.CacheMinFreePercent, safeMB, effectiveWholeMB, effectiveScopeMB,
	)
	return effectiveScopeMB, effectiveWholeMB, true
}

func walkDirectoryRegularBytes(root string) (int64, error) {
	var total int64
	err := filepath.WalkDir(root, func(_ string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if os.IsNotExist(walkErr) {
				return nil
			}
			return walkErr
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		total += info.Size()
		return nil
	})
	if os.IsNotExist(err) {
		return 0, nil
	}
	return total, err
}
