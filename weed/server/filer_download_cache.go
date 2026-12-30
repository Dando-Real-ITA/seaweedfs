package weed_server

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/gofrs/flock"
	"github.com/seaweedfs/seaweedfs/weed/filer"
	"github.com/seaweedfs/seaweedfs/weed/util"
	"github.com/seaweedfs/seaweedfs/weed/util/chunk_cache"
	"github.com/seaweedfs/seaweedfs/weed/util/version"
)

// DownloadCacheOption configures HTTP chunk retention and background fills.
type DownloadCacheOption struct {
	DownloadCacheDir           string
	DownloadCacheCapacityMB    int64
	DownloadCacheMemoryEntries int64
	// DownloadCacheMinFreeSpace is a percentage like "1" or a size like "10GiB"; empty sets no floor.
	DownloadCacheMinFreeSpace    string
	DownloadCacheFillConcurrency int
	DownloadCacheFillQueueSize   int
	// DownloadCachePrefetch is the number of chunk views queued for fills
	// ahead of the one being streamed; 0 disables prefetch.
	DownloadCachePrefetch int
	// DownloadCacheFillWait bounds a download's wait for a pending fill.
	DownloadCacheFillWait time.Duration
}

// The filer owns its cache instance.
func newFilerDownloadCache(option *FilerOption) (*filer.DownloadCache, func(), error) {
	return NewDownloadCache(option.DownloadCacheOption, "filer-download"+string(option.Host))
}

// NewDownloadCache creates a cache owned by the caller, scoped to identity.
// Never open another process's live cache files: segment rotation and indexes
// require a single process owner.
func NewDownloadCache(option DownloadCacheOption, identity string) (*filer.DownloadCache, func(), error) {
	if option.DownloadCacheCapacityMB < 0 || option.DownloadCacheCapacityMB > (1<<43) {
		return nil, nil, fmt.Errorf("invalid download cache capacity %d MB", option.DownloadCacheCapacityMB)
	}
	if option.DownloadCacheMemoryEntries < 0 {
		return nil, nil, fmt.Errorf("invalid download cache in-memory entry count %d", option.DownloadCacheMemoryEntries)
	}
	if option.DownloadCacheFillConcurrency < 0 || option.DownloadCacheFillQueueSize < 0 {
		return nil, nil, fmt.Errorf("invalid download cache fill concurrency or queue size")
	}
	if option.DownloadCachePrefetch < 0 || option.DownloadCacheFillWait < 0 {
		return nil, nil, fmt.Errorf("invalid download cache prefetch count or fill wait")
	}
	var minFreeSpace *util.MinFreeSpace
	if option.DownloadCacheMinFreeSpace != "" {
		parsed, err := util.ParseMinFreeSpace(option.DownloadCacheMinFreeSpace)
		if err != nil {
			return nil, nil, fmt.Errorf("download cache min free space %q: want a percentage like 1 or a size like 10GiB", option.DownloadCacheMinFreeSpace)
		}
		minFreeSpace = parsed
	}
	cache := &filer.DownloadCache{
		FillConcurrency: option.DownloadCacheFillConcurrency,
		FillQueueSize:   option.DownloadCacheFillQueueSize,
		FillWait:        option.DownloadCacheFillWait,
		PrefetchCount:   option.DownloadCachePrefetch,
	}
	var lock *flock.Flock
	cleanup := func() {
		cache.Close()
		if cache.Cache != nil {
			cache.Cache.Shutdown()
		}
		if lock != nil {
			_ = lock.Unlock()
		}
	}
	var once sync.Once
	closeCache := func() { once.Do(cleanup) }
	if option.DownloadCacheDir != "" {
		// Scope by filer identity, not pid or version, so retained chunks survive restarts.
		dir := filepath.Join(option.DownloadCacheDir, util.Md5String([]byte(identity))[0:8])
		if err := os.MkdirAll(dir, 0700); err != nil {
			return nil, nil, fmt.Errorf("create download cache directory: %w", err)
		}
		lock = flock.New(filepath.Join(dir, "cache.lock"))
		locked, err := lock.TryLock()
		if err != nil || !locked {
			return nil, nil, fmt.Errorf("download cache directory %s is unavailable or in use: %v", dir, err)
		}
		if err := resetCacheOnVersionChange(dir); err != nil {
			closeCache()
			return nil, nil, fmt.Errorf("reset download cache in %s: %w", dir, err)
		}
		if option.DownloadCacheCapacityMB > 0 {
			cache.Cache = chunk_cache.NewTieredChunkCache(chunk_cache.MemoryBytesForEntries(option.DownloadCacheMemoryEntries, 1024*1024), dir, option.DownloadCacheCapacityMB, 1024*1024, minFreeSpace)
			if !cache.Cache.DiskCacheAvailable() {
				closeCache()
				return nil, nil, fmt.Errorf("cannot initialize download chunk cache in %s", dir)
			}
			cache.Manifests = filer.NewChunkManifestCache(filer.MaxMountChunkManifestCacheEntries, filer.MaxMountChunkManifestCacheBytes)
		}
	}
	return cache, closeCache, nil
}

// resetCacheOnVersionChange drops segments written by another build, whose on-disk format may differ.
func resetCacheOnVersionChange(dir string) error {
	stamp := filepath.Join(dir, "version")
	if b, err := os.ReadFile(stamp); err == nil && string(b) == version.Version() {
		return nil
	}
	for _, pattern := range []string{"c0_2_*", "c1_3_*", "c2_2_*"} {
		matches, err := filepath.Glob(filepath.Join(dir, pattern))
		if err != nil {
			return err
		}
		for _, m := range matches {
			if err := os.RemoveAll(m); err != nil {
				return err
			}
		}
	}
	return os.WriteFile(stamp, []byte(version.Version()), 0600)
}
