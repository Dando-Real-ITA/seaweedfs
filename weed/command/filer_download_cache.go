package command

import (
	weed_server "github.com/seaweedfs/seaweedfs/weed/server"
	flag "github.com/seaweedfs/seaweedfs/weed/util/fla9"
)

const (
	defaultDownloadCacheCapacityMB       = 16384
	defaultCacheFillConcurrency          = 32
	defaultCacheFillQueueSize            = 1024
	defaultChunkCacheMemoryEntries int64 = 256
)

type filerDownloadCacheOptions struct {
	cacheDir           *string
	cacheCapacityMB    *int64
	cacheMemoryEntries *int64
	cacheMinFreeSpace  *string
	cacheFillWorkers   *int
	cacheFillQueueSize *int
}

func (o *filerDownloadCacheOptions) registerFlags(fs *flag.FlagSet, prefix string) {
	o.cacheDir = fs.String(prefix+"cacheDir", "", "local HTTP download chunk cache directory (empty disables retention; do not share with a mount cache)")
	o.cacheCapacityMB = fs.Int64(prefix+"cacheCapacityMB", defaultDownloadCacheCapacityMB, "HTTP download disk chunk cache capacity in MB, when "+prefix+"cacheDir is set (0 disables retention)")
	o.cacheMemoryEntries = fs.Int64(prefix+"cacheInMemoryEntries", defaultChunkCacheMemoryEntries, "maximum small chunks kept in memory by the HTTP download chunk cache (0 disables memory caching)")
	o.cacheMinFreeSpace = fs.String(prefix+"cacheMinFreeSpace", "1", "free space the HTTP download chunk cache leaves on the disk holding "+prefix+"cacheDir, as a percentage like 1 or a size like 10GiB: the cache shrinks to fit above it and takes no new disk space while the disk is under it")
	o.cacheFillWorkers = fs.Int(prefix+"cacheFillWorkers", defaultCacheFillConcurrency, "background whole-chunk cache fill workers")
	o.cacheFillQueueSize = fs.Int(prefix+"cacheFillQueueSize", defaultCacheFillQueueSize, "maximum queued background whole-chunk cache fills; excess fills are skipped")
}

// serverOption tolerates commands that embed a filer without registering these flags.
func (o *filerDownloadCacheOptions) serverOption() weed_server.DownloadCacheOption {
	opt := weed_server.DownloadCacheOption{
		DownloadCacheFillConcurrency: defaultCacheFillConcurrency,
		DownloadCacheFillQueueSize:   defaultCacheFillQueueSize,
		DownloadCacheMemoryEntries:   defaultChunkCacheMemoryEntries,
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
	return opt
}
