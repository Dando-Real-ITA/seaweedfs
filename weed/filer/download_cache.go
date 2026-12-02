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
	downloadCacheFillTimeout            = 10 * time.Minute
)

// DownloadCache keeps retained chunks and coordinates best-effort background fills.
// Foreground readers never wait for a fill: cache population is an accelerator only.
// Encrypted chunks are not retained so decrypted plaintext is never stored at rest.
type DownloadCache struct {
	Cache     *chunk_cache.TieredChunkCache
	Manifests *ChunkManifestCache

	FillConcurrency int
	FillQueueSize   int

	fillInitOnce sync.Once
	fillClose    sync.Once
	mu           sync.Mutex
	fills        map[string]struct{}
	fillQueue    chan cacheFillTask
	fillCtx      context.Context
	fillCancel   context.CancelFunc
	fillWG       sync.WaitGroup
	closed       bool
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

type cacheFillTask struct {
	chunkView    ChunkView
	urls         []string
	jwtFunc      VolumeServerJwtFunction
	masterClient wdclient.HasLookupFileIdFunction
	invalidator  CacheInvalidator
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
		c.fillQueue = make(chan cacheFillTask, queueSize)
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
func (c *DownloadCache) TryFillAsync(cv *ChunkView, urls []string, jwtFunc VolumeServerJwtFunction, masterClient wdclient.HasLookupFileIdFunction, invalidator CacheInvalidator) bool {
	if cv == nil || !c.cacheable(cv) || !c.Cache.CanRetainMany(int64(cv.ChunkSize), minRetainedChunksPerSegment) {
		return false
	}
	if !c.initFillers() {
		return false
	}
	copyView := *cv
	copyView.CipherKey = append([]byte(nil), cv.CipherKey...)
	task := cacheFillTask{
		chunkView:    copyView,
		urls:         append([]string(nil), urls...),
		jwtFunc:      jwtFunc,
		masterClient: masterClient,
		invalidator:  invalidator,
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return false
	}
	if c.fills == nil {
		c.fills = make(map[string]struct{})
	}
	if _, found := c.fills[cv.FileId]; found {
		return false
	}
	c.fills[cv.FileId] = struct{}{}

	select {
	case c.fillQueue <- task:
		return true
	default:
		delete(c.fills, cv.FileId)
		return false
	}
}

func (c *DownloadCache) fillWorker() {
	defer c.fillWG.Done()
	for {
		select {
		case <-c.fillCtx.Done():
			return
		case task := <-c.fillQueue:
			ctx, cancel := context.WithTimeout(c.fillCtx, downloadCacheFillTimeout)
			c.fillChunk(ctx, task)
			cancel()
		}
	}
}

func (c *DownloadCache) fillChunk(ctx context.Context, task cacheFillTask) {
	cv := &task.chunkView
	defer func() {
		c.mu.Lock()
		delete(c.fills, cv.FileId)
		c.mu.Unlock()
	}()

	urls := task.urls
	if len(urls) == 0 {
		var err error
		urls, err = lookupChunkUrls(ctx, task.masterClient, cv.FileId)
		if err != nil {
			glog.V(1).InfofCtx(c.fillCtx, "look up chunk %s for download cache: %v", cv.FileId, err)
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

	var jwt string
	if task.jwtFunc != nil {
		jwt = task.jwtFunc(cv.FileId)
	}
	n, fetchErr := retriedStreamFetchChunkData(ctx, pw, urls, jwt,
		cv.CipherKey, cv.IsGzipped, true, 0, int(cv.ChunkSize),
		refreshUrls(ctx, task.invalidator, task.masterClient.GetLookupFileIdFunction(), cv.FileId))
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
		clear(c.fills)
		c.mu.Unlock()
	})
}
