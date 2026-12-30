package command

import (
	"time"

	weed_server "github.com/seaweedfs/seaweedfs/weed/server"
	flag "github.com/seaweedfs/seaweedfs/weed/util/fla9"
)

const (
	defaultDownloadCacheCapacityMB       = 16384
	defaultCacheFillConcurrency          = 32
	defaultCacheFillQueueSize            = 1024
	defaultChunkCacheMemoryEntries int64 = 256
	defaultCacheFillWait                 = 10 * time.Second
	defaultCachePrefetch                 = 4
)

type filerDownloadCacheOptions struct {
	cacheDir           *string
	cacheCapacityMB    *int64
	cacheMemoryEntries *int64
	webdavCacheDir     *string
	webdavCacheSizeMB  *int64
	webdavCacheEntries *int64
	cacheMinFreeSpace  *string
	cacheFillWorkers   *int
	cacheFillQueueSize *int
	cachePrefetch      *int
	cacheFillWait      *time.Duration
}

func (o *filerDownloadCacheOptions) registerWebDavCompatibilityFlags(fs *flag.FlagSet, filerPrefix string) {
	o.webdavCacheDir = fs.String("webdav.cacheDir", "", "deprecated: fallback for "+filerPrefix+"cacheDir")
	o.webdavCacheSizeMB = fs.Int64("webdav.cacheCapacityMB", 0, "deprecated: fallback for "+filerPrefix+"cacheCapacityMB")
	o.webdavCacheEntries = fs.Int64("webdav.cacheInMemoryEntries", defaultChunkCacheMemoryEntries, "deprecated: fallback for "+filerPrefix+"cacheInMemoryEntries")
}

func (o *filerDownloadCacheOptions) applyWebDavCompatibilityFlags(fs *flag.FlagSet, filerPrefix string, savedOptions map[string]string) {
	set := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	for name := range savedOptions {
		set[name] = true
	}
	if set["webdav.cacheDir"] && !set[filerPrefix+"cacheDir"] {
		*o.cacheDir = *o.webdavCacheDir
	}
	if set["webdav.cacheCapacityMB"] && !set[filerPrefix+"cacheCapacityMB"] {
		*o.cacheCapacityMB = *o.webdavCacheSizeMB
	}
	if set["webdav.cacheInMemoryEntries"] && !set[filerPrefix+"cacheInMemoryEntries"] {
		*o.cacheMemoryEntries = *o.webdavCacheEntries
	}
}

func (o *filerDownloadCacheOptions) registerFlags(fs *flag.FlagSet, prefix string) {
	o.cacheDir = fs.String(prefix+"cacheDir", "", "local download chunk cache directory (empty disables retention; do not share with a mount cache)")
	o.cacheCapacityMB = fs.Int64(prefix+"cacheCapacityMB", defaultDownloadCacheCapacityMB, "download disk chunk cache capacity in MB, when "+prefix+"cacheDir is set (0 disables retention)")
	o.cacheMemoryEntries = fs.Int64(prefix+"cacheInMemoryEntries", defaultChunkCacheMemoryEntries, "download chunk cache memory for small file chunks, as a count of 1 MiB chunks (0 disables memory caching)")
	o.cacheMinFreeSpace = fs.String(prefix+"cacheMinFreeSpace", "1", "free space the download chunk cache leaves on the disk holding "+prefix+"cacheDir, as a percentage like 1 or a size like 10GiB: the cache shrinks to fit above it and takes no new disk space while the disk is under it")
	o.cacheFillWorkers = fs.Int(prefix+"cacheFillWorkers", defaultCacheFillConcurrency, "background whole-chunk cache fill workers")
	o.cacheFillQueueSize = fs.Int(prefix+"cacheFillQueueSize", defaultCacheFillQueueSize, "maximum queued background whole-chunk cache fills; excess fills are skipped")
	o.cachePrefetch = fs.Int(prefix+"cachePrefetch", defaultCachePrefetch, "chunks after the one being streamed queued for background cache fills (0 disables prefetch)")
	o.cacheFillWait = fs.Duration(prefix+"cacheFillWait", defaultCacheFillWait, "how long a download waits for a pending fill of its chunk before reading the volume server")
}

// serverOption tolerates commands that embed a filer without registering these flags.
func (o *filerDownloadCacheOptions) serverOption() weed_server.DownloadCacheOption {
	opt := weed_server.DownloadCacheOption{
		DownloadCacheFillConcurrency: defaultCacheFillConcurrency,
		DownloadCacheFillQueueSize:   defaultCacheFillQueueSize,
		DownloadCacheMemoryEntries:   defaultChunkCacheMemoryEntries,
		DownloadCachePrefetch:        defaultCachePrefetch,
		DownloadCacheFillWait:        defaultCacheFillWait,
	}
	if o.cacheDir != nil {
		opt.DownloadCacheDir = *o.cacheDir
	}
	if o.cacheCapacityMB != nil {
		opt.DownloadCacheCapacityMB = *o.cacheCapacityMB
	}
	if o.cacheMemoryEntries != nil {
		opt.DownloadCacheMemoryEntries = *o.cacheMemoryEntries
	}
	if o.cacheMinFreeSpace != nil {
		opt.DownloadCacheMinFreeSpace = *o.cacheMinFreeSpace
	}
	if o.cacheFillWorkers != nil {
		opt.DownloadCacheFillConcurrency = *o.cacheFillWorkers
	}
	if o.cacheFillQueueSize != nil {
		opt.DownloadCacheFillQueueSize = *o.cacheFillQueueSize
	}
	if o.cachePrefetch != nil {
		opt.DownloadCachePrefetch = *o.cachePrefetch
	}
	if o.cacheFillWait != nil {
		opt.DownloadCacheFillWait = *o.cacheFillWait
	}
	return opt
}
