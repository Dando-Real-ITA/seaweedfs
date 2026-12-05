package filer

import (
	"context"
	"io"
	"sync"
	"time"

	"github.com/seaweedfs/seaweedfs/weed/glog"
	"github.com/seaweedfs/seaweedfs/weed/util/chunk_cache"
	"github.com/seaweedfs/seaweedfs/weed/wdclient"
)

const (
	defaultDownloadCacheFillConcurrency = 32
	defaultDownloadCacheFillQueueSize   = 1024
	defaultDownloadCacheFillWait        = 10 * time.Second
	downloadCacheFillTimeout            = 10 * time.Minute
)

// DownloadCache keeps retained chunks and fetches whole chunks into them with
// bounded background workers, coalesced by file id. Filer streams, mount and
// WebDAV readers share this path: they queue prefetches, and a reader that
// needs a chunk whose fill is pending starts it at once and waits up to
// FillWait for it before reading the volume itself.
// Encrypted chunks are retained decrypted, as mount caches always did.
type DownloadCache struct {
	Cache     *chunk_cache.TieredChunkCache
	Manifests *ChunkManifestCache

	FillConcurrency int
	FillQueueSize   int
	// FillWait bounds a reader's wait for a pending fill; <= 0 uses 10s.
	FillWait time.Duration
	// PrefetchCount is the number of chunk views after the one being
	// streamed that the filer queues for fills; 0 disables prefetch.
	PrefetchCount int

	fillInitOnce sync.Once
	fillClose    sync.Once
	mu           sync.Mutex
	fills        map[string]*cacheFill
	fillQueue    chan *cacheFill
	fillCtx      context.Context
	fillCancel   context.CancelFunc
	fillWG       sync.WaitGroup
	closed       bool
}

// ChunkSource locates and authorizes whole-chunk reads for fills.
type ChunkSource struct {
	LookupFn    wdclient.LookupFileIdFunctionType
	Invalidator CacheInvalidator
	// JwtFunc signs volume reads; nil uses ChunkReadJwt.
	JwtFunc VolumeServerJwtFunction
}

// jwtFor signs each request of a chunk read anew, so a retry after a backoff
// does not carry a token that expired meanwhile.
func (s ChunkSource) jwtFor(urls []string, fileId string) func() string {
	if s.JwtFunc != nil {
		return func() string { return s.JwtFunc(fileId) }
	}
	return func() string { return ChunkReadJwt(urls, fileId) }
}

// DownloadCacheSnapshot counts distinct chunks at their first preparation-time check.
// It must only be used by one request at a time.
type DownloadCacheSnapshot struct {
	Hits, Misses int
	seen         map[string]struct{}
}

func (s *DownloadCacheSnapshot) record(fileID string, hit bool) {
	if s.seen == nil {
		s.seen = make(map[string]struct{})
	}
	if _, ok := s.seen[fileID]; ok {
		return
	}
	s.seen[fileID] = struct{}{}
	if hit {
		s.Hits++
	} else {
		s.Misses++
	}
}

// cacheFill is one pending or running whole-chunk fill.
type cacheFill struct {
	chunkView ChunkView
	urls      []string
	source    ChunkSource
	// started is guarded by DownloadCache.mu: a worker skips a queued fill a
	// reader already started itself.
	started bool
	done    chan struct{}
}

func newCacheFill(cv *ChunkView, urls []string, source ChunkSource) *cacheFill {
	copyView := *cv
	copyView.CipherKey = append([]byte(nil), cv.CipherKey...)
	return &cacheFill{
		chunkView: copyView,
		urls:      append([]string(nil), urls...),
		source:    source,
		done:      make(chan struct{}),
	}
}

func (c *DownloadCache) fillWait() time.Duration {
	if c.FillWait <= 0 {
		return defaultDownloadCacheFillWait
	}
	return c.FillWait
}

// canFill reports whether a whole-chunk fill of cv can be retained without
// recycling most of its cache layer.
func (c *DownloadCache) canFill(cv *ChunkView) bool {
	return cv != nil && c.cacheable(cv) && c.Cache.CanRetainMany(int64(cv.ChunkSize), minRetainedChunksPerSegment)
}

func (c *DownloadCache) initFillers() bool {
	if c == nil || c.Cache == nil {
		return false
	}
	c.fillInitOnce.Do(func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.closed {
			return
		}
		concurrency := c.FillConcurrency
		if concurrency <= 0 {
			concurrency = defaultDownloadCacheFillConcurrency
		}
		queueSize := c.FillQueueSize
		if queueSize <= 0 {
			queueSize = defaultDownloadCacheFillQueueSize
		}
		c.fills = make(map[string]*cacheFill)
		c.fillQueue = make(chan *cacheFill, queueSize)
		c.fillCtx, c.fillCancel = context.WithCancel(context.Background())
		c.fillWG.Add(concurrency)
		for i := 0; i < concurrency; i++ {
			go c.fillWorker()
		}
	})
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.closed && c.fillQueue != nil
}

// TryFillAsync queues one complete chunk fill without waiting for workers or I/O.
// A false result means caching was skipped and never affects the client request.
func (c *DownloadCache) TryFillAsync(cv *ChunkView, urls []string, source ChunkSource) bool {
	if !c.canFill(cv) || !c.initFillers() {
		return false
	}
	fill := newCacheFill(cv, urls, source)

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return false
	}
	if _, found := c.fills[cv.FileId]; found {
		return false
	}
	select {
	case c.fillQueue <- fill:
		c.fills[cv.FileId] = fill
		return true
	default:
		return false
	}
}

// prefetch queues fills for up to count chunk views starting at x.
func (c *DownloadCache) prefetch(x *Interval[*ChunkView], count int, fileId2Url map[string][]string, source ChunkSource) {
	forEachPrefetchView(x, count, func(cv *ChunkView) bool {
		if !c.Cache.HasChunk(cv.FileId, int64(cv.ChunkSize)) {
			c.TryFillAsync(cv, fileId2Url[cv.FileId], source)
		}
		return true
	})
}

// awaitFill starts the fill of cv now if it is only queued, or a new one when
// startIfAbsent is set, then waits for it up to maxWait (0 waits until ctx
// ends). True means the fill finished, successfully or not: the caller reads
// the cache again and falls back to the volume on a miss.
func (c *DownloadCache) awaitFill(ctx context.Context, cv *ChunkView, urls []string, source ChunkSource, startIfAbsent bool, maxWait time.Duration) bool {
	if !c.canFill(cv) || !c.initFillers() {
		return false
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return false
	}
	fill := c.fills[cv.FileId]
	if fill == nil {
		if !startIfAbsent {
			c.mu.Unlock()
			return false
		}
		fill = newCacheFill(cv, urls, source)
		c.fills[cv.FileId] = fill
	}
	run := !fill.started
	if run {
		fill.started = true
		c.fillWG.Add(1)
	}
	c.mu.Unlock()
	if run {
		go func() {
			defer c.fillWG.Done()
			c.runFill(fill)
		}()
	}

	var timeout <-chan time.Time
	if maxWait > 0 {
		timer := time.NewTimer(maxWait)
		defer timer.Stop()
		timeout = timer.C
	}
	select {
	case <-fill.done:
		return true
	case <-timeout:
	case <-ctx.Done():
	}
	return false
}

func (c *DownloadCache) fillWorker() {
	defer c.fillWG.Done()
	for {
		select {
		case <-c.fillCtx.Done():
			return
		case fill := <-c.fillQueue:
			c.mu.Lock()
			claimed := fill.started
			fill.started = true
			c.mu.Unlock()
			if !claimed {
				c.runFill(fill)
			}
		}
	}
}

func (c *DownloadCache) runFill(fill *cacheFill) {
	cv := &fill.chunkView
	defer func() {
		c.mu.Lock()
		if c.fills[cv.FileId] == fill {
			delete(c.fills, cv.FileId)
		}
		c.mu.Unlock()
		close(fill.done)
	}()
	// another request may have filled it while this fill was queued
	if c.Cache.HasChunk(cv.FileId, int64(cv.ChunkSize)) {
		return
	}
	ctx, cancel := context.WithTimeout(c.fillCtx, downloadCacheFillTimeout)
	defer cancel()
	c.fillChunk(ctx, fill)
}

func (c *DownloadCache) fillChunk(ctx context.Context, fill *cacheFill) {
	cv := &fill.chunkView
	urls := fill.urls
	if len(urls) == 0 {
		if fill.source.LookupFn == nil {
			return
		}
		var err error
		urls, err = lookupChunkUrls(ctx, fill.source.LookupFn, cv.FileId)
		if err != nil {
			glog.V(1).InfofCtx(ctx, "look up chunk %s for download cache: %v", cv.FileId, err)
			return
		}
	}

	pr, pw := io.Pipe()
	cacheDone := make(chan error, 1)
	go func() {
		err := c.Cache.SetChunkFromReader(cv.FileId, pr, int64(cv.ChunkSize))
		_ = pr.CloseWithError(err)
		cacheDone <- err
	}()

	n, fetchErr := fetchChunkDataWithRetry(ctx, pw, urls, fill.source.jwtFor(urls, cv.FileId),
		cv.CipherKey, cv.IsGzipped, true, 0, int(cv.ChunkSize),
		refreshUrls(ctx, fill.source.Invalidator, fill.source.LookupFn, cv.FileId))
	_ = pw.CloseWithError(fetchErr)
	cacheErr := <-cacheDone
	if fetchErr != nil {
		if ctx.Err() != context.Canceled {
			glog.V(1).InfofCtx(ctx, "fetch chunk %s for download cache: %v", cv.FileId, fetchErr)
		}
		return
	}
	if n != int64(cv.ChunkSize) {
		glog.V(1).InfofCtx(ctx, "fetch chunk %s for download cache: got %d of %d bytes", cv.FileId, n, cv.ChunkSize)
		return
	}
	if cacheErr != nil {
		glog.V(1).InfofCtx(ctx, "retain chunk %s in download cache: %v", cv.FileId, cacheErr)
	}
}

// Close stops background fills. It must be called before the backing cache is closed.
func (c *DownloadCache) Close() {
	if c == nil {
		return
	}
	c.fillClose.Do(func() {
		c.mu.Lock()
		c.closed = true
		cancel := c.fillCancel
		c.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		c.fillWG.Wait()
		c.mu.Lock()
		for _, fill := range c.fills {
			// queued fills no worker will run any more
			if !fill.started {
				close(fill.done)
			}
		}
		clear(c.fills)
		c.mu.Unlock()
	})
}
