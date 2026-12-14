package driver

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestBuildMountArgsCacheMinFreePercentAdaptsAcrossMounts(t *testing.T) {
	const mib = int64(1024 * 1024)
	availMB := int64(375000)
	cachedMB := int64(174020)

	drv := &SeaweedFsDriver{
		CacheDir:            "/var/cache/seaweedfs",
		CacheCapacityMB:     204800,
		CacheMinFreePercent: 20,
		MountExtraArgs:      []string{"-wholeCacheCapacityMB=512000", "-readerCacheSizeMB=512", "-readerCacheMode=sequential"},
		readCacheFsUsage: func(string) (*volumeUsage, error) {
			return &volumeUsage{
				capacityBytes:  1873606 * mib,
				availableBytes: availMB * mib,
			}, nil
		},
		measureCacheDirBytes: func(string) (int64, error) {
			return cachedMB * mib, nil
		},
	}

	m1 := &mountServiceMounter{
		driver:     drv,
		volumeID:   "/buckets/pvc-model-cache",
		volContext: map[string]string{},
	}
	args1, err := m1.buildMountArgs("/staging", "/var/cache/seaweedfs/vol1", "/sock", []string{"filer:8888"})
	if err != nil {
		t.Fatalf("first buildMountArgs: %v", err)
	}
	// reserve = 1873606 * 20 / 100 = 374721; safe = 375000 + 174020 - 374721 = 174299
	if !slices.Contains(args1, "-wholeCacheCapacityMB=174299") {
		t.Fatalf("first mount should cap wholeCacheCapacityMB to 174299, got %v", args1)
	}
	if !slices.Contains(args1, "-cacheCapacityMB=174299") {
		t.Fatalf("first mount should cap cacheCapacityMB to wholeCacheCapacityMB=174299, got %v", args1)
	}
	if !slices.Contains(args1, "-readerCacheMode=sequential") {
		t.Fatalf("first mount should preserve -readerCacheMode=sequential, got %v", args1)
	}
	if !slices.Contains(args1, "-cacheMinFreePercent=20") {
		t.Fatalf("first mount should pass -cacheMinFreePercent=20 to weed mount, got %v", args1)
	}

	// Non-cache disk usage clears on the node without restarting the CSI node plugin.
	availMB = 530000
	cachedMB = 174390
	drv.invalidateCacheDirBytesForTest()

	args2, err := m1.buildMountArgs("/staging", "/var/cache/seaweedfs/vol1", "/sock", []string{"filer:8888"})
	if err != nil {
		t.Fatalf("second buildMountArgs: %v", err)
	}
	// safe = 530000 + 174390 - 374721 = 329669; scope stays at configured 204800 <= 329669
	if !slices.Contains(args2, "-wholeCacheCapacityMB=329669") {
		t.Fatalf("second mount should dynamically expand wholeCacheCapacityMB to 329669, got %v", args2)
	}
	if !slices.Contains(args2, "-cacheCapacityMB=204800") {
		t.Fatalf("second mount should allow full 204800 cacheCapacityMB once safe=329669, got %v", args2)
	}
}

func TestBuildMountArgsCacheMinFreePercentRespectsReserveBelow50GiB(t *testing.T) {
	const mib = int64(1024 * 1024)

	t.Run("headroom below 50 GiB is not inflated past reserve", func(t *testing.T) {
		drv := &SeaweedFsDriver{
			CacheDir:            "/var/cache/seaweedfs",
			CacheCapacityMB:     204800,
			CacheMinFreePercent: 20,
			MountExtraArgs:      []string{"-wholeCacheCapacityMB=512000", "-readerCacheSizeMB=512"},
			readCacheFsUsage: func(string) (*volumeUsage, error) {
				// total=200000 MiB -> 20% reserve=40000 MiB; avail=43192 + cache=5000 - 40000 = 8192 MiB
				return &volumeUsage{
					capacityBytes:  200000 * mib,
					availableBytes: 43192 * mib,
				}, nil
			},
			measureCacheDirBytes: func(string) (int64, error) {
				return 5000 * mib, nil
			},
		}
		m := &mountServiceMounter{driver: drv, volumeID: "/buckets/pvc-tight"}
		args, err := m.buildMountArgs("/staging", "/cache", "/sock", []string{"filer:8888"})
		if err != nil {
			t.Fatalf("buildMountArgs: %v", err)
		}
		if !slices.Contains(args, "-wholeCacheCapacityMB=8192") {
			t.Fatalf("expected -wholeCacheCapacityMB=8192 (must not inflate to 51200), got %v", args)
		}
		if !slices.Contains(args, "-cacheCapacityMB=8192") {
			t.Fatalf("expected -cacheCapacityMB=8192, got %v", args)
		}
	})

	t.Run("disk already below reserve clamps to active eviction floor", func(t *testing.T) {
		drv := &SeaweedFsDriver{
			CacheDir:            "/var/cache/seaweedfs",
			CacheCapacityMB:     204800,
			CacheMinFreePercent: 20,
			MountExtraArgs:      []string{"-wholeCacheCapacityMB=512000"},
			readCacheFsUsage: func(string) (*volumeUsage, error) {
				// total=500000 -> reserve=100000; avail=40000 + cache=30000 = 70000 < 100000
				return &volumeUsage{
					capacityBytes:  500000 * mib,
					availableBytes: 40000 * mib,
				}, nil
			},
			measureCacheDirBytes: func(string) (int64, error) {
				return 30000 * mib, nil
			},
		}
		m := &mountServiceMounter{driver: drv, volumeID: "/buckets/pvc-overfull"}
		args, err := m.buildMountArgs("/staging", "/cache", "/sock", []string{"filer:8888"})
		if err != nil {
			t.Fatalf("buildMountArgs: %v", err)
		}
		if !slices.Contains(args, "-wholeCacheCapacityMB=1024") {
			t.Fatalf("expected active eviction floor -wholeCacheCapacityMB=1024, got %v", args)
		}
		if !slices.Contains(args, "-cacheCapacityMB=1024") {
			t.Fatalf("expected -cacheCapacityMB=1024, got %v", args)
		}
	})
}

func TestBuildMountArgsCacheMinFreePercentSingleWholeCacheFlagWithStorageClass(t *testing.T) {
	const mib = int64(1024 * 1024)
	drv := &SeaweedFsDriver{
		CacheDir:            "/var/cache/seaweedfs",
		CacheCapacityMB:     204800,
		CacheMinFreePercent: 20,
		MountExtraArgs:      []string{"-wholeCacheCapacityMB=512000", "-readerCacheSizeMB=512"},
		readCacheFsUsage: func(string) (*volumeUsage, error) {
			return &volumeUsage{
				capacityBytes:  1000000 * mib,
				availableBytes: 500000 * mib,
			}, nil
		},
		measureCacheDirBytes: func(string) (int64, error) {
			return 50000 * mib, nil
		},
	}
	m := &mountServiceMounter{
		driver:   drv,
		volumeID: "/buckets/pvc-cache-class",
		volContext: map[string]string{
			"wholeCacheCapacityMB": "51200",
			"replication":          "010",
		},
	}
	args, err := m.buildMountArgs("/staging", "/cache", "/sock", []string{"filer:8888"})
	if err != nil {
		t.Fatalf("buildMountArgs: %v", err)
	}
	var wholeFlags []string
	for _, a := range args {
		if strings.HasPrefix(a, "-wholeCacheCapacityMB=") {
			wholeFlags = append(wholeFlags, a)
		}
	}
	// safe = 500000 + 50000 - 200000 = 350000
	want := []string{"-wholeCacheCapacityMB=350000"}
	if !slices.Equal(wholeFlags, want) {
		t.Fatalf("wholeCacheCapacityMB flags = %v, want single %v in %v", wholeFlags, want, args)
	}
}

func TestCacheDirectoryMeasurementCountsRegularFiles(t *testing.T) {
	dir := t.TempDir()
	shard := filepath.Join(dir, "chunks", "0a")
	if err := os.MkdirAll(shard, 0755); err != nil {
		t.Fatal(err)
	}
	payload := make([]byte, 3*1024*1024)
	if err := os.WriteFile(filepath.Join(shard, "876_1_2.dat"), payload, 0644); err != nil {
		t.Fatal(err)
	}

	got, err := walkDirectoryRegularBytes(dir)
	if err != nil {
		t.Fatalf("walkDirectoryRegularBytes: %v", err)
	}
	if got != int64(len(payload)) {
		t.Fatalf("walkDirectoryRegularBytes = %d, want %d", got, len(payload))
	}
}
