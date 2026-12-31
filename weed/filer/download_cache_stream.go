package filer

import (
	"context"
	"fmt"
	"io"
	"math"
	"time"

	"github.com/seaweedfs/seaweedfs/weed/glog"
	"github.com/seaweedfs/seaweedfs/weed/pb/filer_pb"
	"github.com/seaweedfs/seaweedfs/weed/stats"
	"github.com/seaweedfs/seaweedfs/weed/util"
	"github.com/seaweedfs/seaweedfs/weed/wdclient"
)

// prepareCachedStreamContent resolves manifests through the download cache and
// serves retained ranges directly. Views after the one being streamed are
// queued for fills; a miss waits for a pending fill of its chunk up to the
// cache's fill wait, then streams from the volume without staging.
func prepareCachedStreamContent(ctx context.Context, masterClient wdclient.HasLookupFileIdFunction, jwtFunc VolumeServerJwtFunction, chunks []*filer_pb.FileChunk, offset int64, size int64, downloadMaxBytesPs int64, cache *DownloadCache, snapshot *DownloadCacheSnapshot) (DoStreamContent, error) {
	glog.V(4).InfofCtx(ctx, "prepare to stream content for chunks: %d", len(chunks))
	resolved, _, err := resolveChunkManifestCached(ctx, masterClient.GetLookupFileIdFunction(), chunks, offset, offset+size, cache.Manifests)
	if err != nil {
		return nil, err
	}
	chunkViews := ViewFromVisibleIntervals(readResolvedChunks(resolved, 0, math.MaxInt64), offset, size)
	fileId2Url := make(map[string][]string)
	for x := chunkViews.Front(); x != nil; x = x.Next {
		cv := x.Value
		hit := cache.cacheable(cv) && cache.Cache.HasChunk(cv.FileId, int64(cv.ChunkSize))
		if snapshot != nil {
			snapshot.record(cv.FileId, hit)
		}
		if hit {
			continue
		}
		if len(fileId2Url[cv.FileId]) != 0 {
			continue
		}
		urls, err := lookupChunkUrls(ctx, masterClient.GetLookupFileIdFunction(), cv.FileId)
		if err != nil {
			return nil, err
		}
		fileId2Url[cv.FileId] = urls
	}

	invalidator, _ := masterClient.(CacheInvalidator)
	source := ChunkSource{LookupFn: masterClient.GetLookupFileIdFunction(), Invalidator: invalidator, JwtFunc: jwtFunc}
	return func(writer io.Writer) error {
		return streamChunksCached(ctx, writer, chunkViews, fileId2Url, source, offset, size, downloadMaxBytesPs, cache)
	}, nil
}

// resolveChunkManifestCached is ResolveChunkManifest for reads (cut to each
// manifest's span) backed by a manifest cache, which may be nil.
func resolveChunkManifestCached(ctx context.Context, lookupFileIdFn wdclient.LookupFileIdFunctionType, chunks []*filer_pb.FileChunk, startOffset, stopOffset int64, cache *ChunkManifestCache) (dataChunks, manifestChunks []*filer_pb.FileChunk, manifestResolveErr error) {
	resolver := newChunkManifestResolver(ctx, lookupFileIdFn, nil, nil)
	resolver.manifestCache = cache
	resolver.cutToSpan = true
	defer resolver.close()
	return resolver.resolve(chunks, startOffset, stopOffset)
}

func lookupChunkUrls(ctx context.Context, lookupFn wdclient.LookupFileIdFunctionType, fileId string) ([]string, error) {
	var urlStrings []string
	var err error
	for _, backoff := range getLookupFileIdBackoffSchedule {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		urlStrings, err = lookupFn(ctx, fileId)
		if err == nil && len(urlStrings) > 0 {
			break
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		glog.V(4).InfofCtx(ctx, "waiting for chunk: %s", fileId)
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				<-timer.C
			}
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
	if err != nil {
		glog.V(1).InfofCtx(ctx, "operation LookupFileId %s failed, err: %v", fileId, err)
		return nil, err
	} else if len(urlStrings) == 0 {
		errUrlNotFound := fmt.Errorf("operation LookupFileId %s failed, err: urls not found", fileId)
		glog.ErrorCtx(ctx, errUrlNotFound)
		return nil, errUrlNotFound
	}
	return urlStrings, nil
}

// minRetainedChunksPerSegment keeps caches that are small for the chunk size
// from evicting the previous chunk on every fill.
const minRetainedChunksPerSegment = 4

func (c *DownloadCache) cacheable(cv *ChunkView) bool {
	return c != nil && c.Cache != nil
}

type cacheCopyWriter struct {
	io.Writer
	written int64
	err     error
}

func (w *cacheCopyWriter) Write(p []byte) (int, error) {
	n, err := w.Writer.Write(p)
	w.written += int64(n)
	if err != nil {
		w.err = err
	} else if n != len(p) {
		w.err = io.ErrShortWrite
	}
	return n, w.err
}

// copyCached serves cv from the cache. An error means bytes already reached
// writer, so the response cannot fall back to the volume.
func (c *DownloadCache) copyCached(ctx context.Context, writer io.Writer, cv *ChunkView) (bool, error) {
	if !c.cacheable(cv) {
		return false, nil
	}
	cw := &cacheCopyWriter{Writer: writer}
	hit, err := c.Cache.CopyChunkRange(cw, cv.FileId, int64(cv.ChunkSize), cv.OffsetInChunk, int64(cv.ViewSize))
	if err != nil {
		if cw.written != 0 || cw.err != nil {
			return false, fmt.Errorf("write cached chunk: %w", err)
		}
		glog.WarningfCtx(ctx, "read cached chunk %s failed, passing through: %v", cv.FileId, err)
		return false, nil
	}
	return hit, nil
}

func streamChunksCached(ctx context.Context, writer io.Writer, chunkViews *IntervalList[*ChunkView], fileId2Url map[string][]string, source ChunkSource, offset int64, size int64, downloadMaxBytesPs int64, cache *DownloadCache) error {
	throttler := util.NewWriteThrottler(downloadMaxBytesPs)
	remaining := size
	fetch := func(cv *ChunkView) func(ctx context.Context, w io.Writer) (int64, error) {
		urls := fileId2Url[cv.FileId]
		return func(ctx context.Context, w io.Writer) (int64, error) {
			return fetchChunkDataWithRetry(ctx, w, urls, source.jwtFor(urls, cv.FileId),
				cv.CipherKey, cv.IsGzipped, cv.IsFullChunk(), cv.OffsetInChunk, int(cv.ViewSize),
				refreshUrls(ctx, source.Invalidator, source.LookupFn, cv.FileId))
		}
	}
	// Chunks the cache cannot hold are read early like without a cache; the
	// others are prefetched by fills.
	prefetcher := newChunkPrefetcher(ctx, StreamPrefetchAhead, fetch, func(cv *ChunkView) bool {
		return !cache.canFill(cv) && len(fileId2Url[cv.FileId]) != 0 &&
			!(cache.cacheable(cv) && cache.Cache.HasChunk(cv.FileId, int64(cv.ChunkSize)))
	})
	defer prefetcher.close()

	for x := chunkViews.Front(); x != nil; x = x.Next {
		cv := x.Value
		if offset < cv.ViewOffset {
			gap := cv.ViewOffset - offset
			if err := writeZero(writer, gap); err != nil {
				return fmt.Errorf("write zero [%d,%d)", offset, cv.ViewOffset)
			}
			remaining -= gap
			offset = cv.ViewOffset
		}
		if cache.PrefetchCount > 0 {
			cache.prefetch(x.Next, cache.PrefetchCount, fileId2Url, source)
		}

		prefetcher.advance(x)
		start := time.Now()
		var hit bool
		var err error
		if !prefetcher.started(cv) {
			hit, err = cache.copyCached(ctx, writer, cv)
		}
		if err == nil && !hit && !prefetcher.started(cv) {
			// look again even without a pending fill: one may have just ended
			cache.awaitFill(ctx, cv, fileId2Url[cv.FileId], source, false, cache.fillWait())
			hit, err = cache.copyCached(ctx, writer, cv)
		}
		if err != nil {
			return err
		}
		var n int64
		if hit {
			n = int64(cv.ViewSize)
		} else {
			urls := fileId2Url[cv.FileId]
			if len(urls) == 0 {
				urls, err = lookupChunkUrls(ctx, source.LookupFn, cv.FileId)
				if err != nil {
					return err
				}
				fileId2Url[cv.FileId] = urls
			}
			if !cv.IsFullChunk() {
				cache.TryFillAsync(cv, urls, source)
			}
			n, err = prefetcher.write(ctx, writer, cv, fetch)
			if cv.IsFullChunk() && err == nil && n == int64(cv.ViewSize) {
				cache.TryFillAsync(cv, urls, source)
			}
		}
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			stats.FilerHandlerCounter.WithLabelValues("chunkDownloadError").Inc()
			return fmt.Errorf("read chunk: %w", err)
		}
		if n != int64(cv.ViewSize) {
			return fmt.Errorf("read chunk: received %d of %d bytes: %w", n, cv.ViewSize, io.ErrUnexpectedEOF)
		}

		offset += n
		remaining -= n
		stats.FilerRequestHistogram.WithLabelValues("chunkDownload").Observe(time.Since(start).Seconds())
		stats.FilerHandlerCounter.WithLabelValues("chunkDownload").Inc()
		throttler.MaybeSlowdown(n)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if remaining > 0 {
		return writeZero(writer, remaining)
	}
	return nil
}
