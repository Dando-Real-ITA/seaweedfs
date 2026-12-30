# Filer HTTP download chunk cache

HTTP file downloads can reuse the same `TieredChunkCache` disk implementation used by `weed mount`. The filer owns a separate instance; it must not open a running mount's cache
files.

`filer.DownloadCache` is the shared chunk fetcher of the filer, S3, `weed mount` and WebDAV. Fill workers download whole chunks into a `TieredChunkCache`, coalesced by file ID.
Embedded S3 and WebDAV share the filer's instance; standalone S3, mount and WebDAV use their own. See [S3](#s3) and [Mount and WebDAV](#mount-and-webdav).

## Options

| `weed filer` option | Default | Meaning |
| --- | --- | --- |
| `-cacheDir` | empty | Parent directory for reusable download chunks. Empty disables retention. |
| `-cacheCapacityMB` | `16384` | Retained disk-cache capacity in MiB when `cacheDir` is set. Zero disables retention. |
| `-cacheInMemoryEntries` | `256` | Memory tier budget as a count of 1 MiB chunks (256 = 256 MiB); smaller chunks share it by size. Zero disables memory caching. |
| `-cacheMinFreeSpace` | `1` | Percentage or explicit size of disk space the cache keeps free. |
| `-cacheFillWorkers` | `32` | Concurrent detached whole-chunk cache fills. |
| `-cacheFillQueueSize` | `1024` | Maximum queued cache fills; excess fills are skipped. |
| `-cachePrefetch` | `4` | Chunks after the one being streamed queued for fills. Zero disables prefetch. |
| `-cacheFillWait` | `10s` | How long a download waits for a pending fill of its chunk before reading the volume server. |

For `weed server` and `weed mini`, prefix these options with `filer.` (for example `-filer.cacheDir`). Embedded S3 and WebDAV use the same cache and fill settings.

The memory tier holds chunks up to 1 MiB, with the configured entry limit; larger chunks remain streamed to disk.
The in-memory tier is independent of the segmented-FIFO disk eviction policy.

The filer creates a stable identity-specific subdirectory under `cacheDir` and locks it against another process using the same filer identity. Separate filers can use the same
parent directory. Retained entries survive a normal filer restart; they are discarded when the filer runs a different SeaweedFS version.

## Read and fill behavior

1. Resolve file chunks and manifests as before.
2. Before serving each chunk view, queue fills for the next `cachePrefetch` views not yet retained (the same window of 4 as mount read-ahead).
3. Try the retained chunk cache. A full cached chunk can serve a partial view without a volume lookup.
4. On a miss with a pending fill of that chunk, start the fill at once if it is still queued, and wait for it up to `cacheFillWait`, then read the cache again.
5. Otherwise stream exactly the requested chunk range directly from a volume server to the client.
6. On a partial miss, enqueue a best-effort background fetch of the whole chunk while the range is streamed. For a full-chunk miss, enqueue it after successful delivery.
   Queue saturation and fill failures do not affect the client response. Each fill is limited to 10 minutes, independent of the clients waiting for it.
7. Only complete decoded chunks are published. Encrypted chunks are retained decrypted, as mount caches always did; partial or failed background reads never become cache
   entries.

Fills for the same file ID are coalesced, and a request joins the pending fill of its chunk for at most `cacheFillWait`; a request without a pending fill never waits. Remote
clients are expected to be slower than filer-to-volume reads, so prefetched chunks are usually retained before the stream reaches them. Different file IDs can fill concurrently up
to the configured worker count. Cache locks cover only cache metadata operations; cache copies use pinned segments without the global cache lock.

Chunk-backed filer HTTP GET responses include `X-Seaweedfs-Cache: X, Y`: the number of distinct requested chunks found in the download cache and not found, respectively. For
multipart ranges, a chunk is counted once at its first check. This is a preparation-time snapshot, not a guarantee of the source actually used: cache contents may change before
streaming.
Inline and remote-only responses do not report chunk counts.

## Capacity and disk placement

The retained cache uses the mount cache's segmented FIFO layout. A chunk that is too large for a segment or does not fit a healthy segment rotation policy is served directly and
not retained. Choose a disk-backed local directory, preferably SSD.

Cache data files grow as chunks are stored, not when the cache opens. Below `-cacheMinFreeSpace`, the cache reclaims the oldest unpinned disk segments. A segment that is
serving a cached download or receiving a fill is skipped during reclamation so the active I/O can finish.

Background fills can consume additional volume read bandwidth and compete with foreground reads at the storage layer. The fixed worker count and bounded queue are intended to keep
that work finite; increasing them trades backend load for cache warm-up speed.

## Volume reads: hedging and resume

Direct streams and fills read volumes through one retry loop, which sends every byte to its destination once and in order, whichever request delivered it:

- **Resume.** A request that fails after part of the chunk was written is continued, not failed. A plain chunk asks the next location (or, after the usual backoff, the same
  one) for the missing range only; a ciphered or gzipped chunk, which can only be read whole, is read again and the part already written is skipped. A buffered destination
  (manifest reads) has published nothing yet, so it starts over instead.
- **Hedging.** A location silent for 200 ms before its response headers, or 100 ms after them, is asked of the next location as well, or of the same one over another connection
  once all were asked. The first request to deliver the missing bytes continues the stream and the quiet one is dropped. Hedges share the volume-read budget of the buffered chunk
  reads (at most 2 per read, about one per ten reads beyond a burst of ten). Time spent blocked writing to a slow client is not counted as silence.
- **Authorization** is signed per request, so a retry after a backoff does not carry an expired read token.
- A chunk is reported missing only when every location answered 404; a 404 next to another failure surfaces that failure.

The volume server checks a needle's CRC only when it is read whole, so a resumed chunk is not checked end to end; this matches what any ranged read already accepts. A cached copy
that fails after bytes were sent still fails the response: it falls back to the volume only before any bytes have been delivered.

## Mount and WebDAV

`weed mount` and standalone WebDAV (when their `-cacheCapacityMB` is positive) read through the same fetcher with their own chunk caches:

- A chunk the cache can retain is read with `ReadAt` from the cache. On a miss, a full-chunk view starts or joins the chunk's fill and reads it back once retained, so
  concurrent readers and read-ahead download it once. A view clipped to part of its chunk, and random-pattern reads, fetch just their range, as before.
- A reader waits for a chunk's fill up to the fill wait, then fetches its range itself; ciphered and compressed chunks, which cannot be range-fetched, are fetched whole
  through the in-memory `ReaderCache` path.
- Read-ahead queues fills for the next chunks instead of holding them in memory. Chunks too large for the cache keep the in-memory `ReaderCache` path, which is also the
  fallback when a fill fails.
- Every chunk that fits the cache is cached, wherever it sits in the file. The in-memory path formerly cached only chunks ending within a quarter of the cache capacity
  from the start of the file; it now caches any chunk up to that size, so size the cache for the working set you want retained.

| `weed mount` option | Default | Meaning |
| --- | --- | --- |
| `-cacheFillWorkers` | `32` | Background workers filling whole chunks into the read cache. |
| `-cacheFillQueueSize` | `1024` | Maximum queued fills; excess prefetches are skipped. |
| `-cacheFillWait` | `10s` | How long a read waits for a pending fill before reading the volume server. |

Standalone WebDAV uses the default fill settings. Embedded WebDAV shares the filer's cache and its prefetch and fill settings with filer HTTP and embedded S3.
The legacy embedded `-webdav.cacheDir`, `-webdav.cacheCapacityMB` and `-webdav.cacheInMemoryEntries` flags remain as deprecated fallbacks for the corresponding filer cache
options. Each explicitly set filer option takes precedence over its WebDAV fallback, including when set to an empty value or zero. These flags configure the shared cache for
all embedded services, not a separate WebDAV cache.
When the filer cache is disabled, embedded WebDAV falls back to in-memory read-ahead without opening a separate retained cache. Standalone `weed webdav` keeps its own
`-cacheDir`, `-cacheCapacityMB` and `-cacheInMemoryEntries` flags.

## S3

Embedded S3 shares its filer's cache, fill workers and prefetch settings. Configure `-cacheDir` on `weed filer`, or `-filer.cacheDir` on `weed server` and `weed mini`.
The filer owns and closes the shared cache after S3 shuts down.

Standalone `weed s3` can create its own cache with `-download.cacheDir`. The options in the table above use the `download.` prefix, for example
`-download.cacheCapacityMB`, `-download.cachePrefetch` and `-download.cacheFillWait`. For `weed server` with S3 but without an embedded filer, use `-s3.download.` instead.
Standalone S3 owns a locked cache directory scoped to its advertised host, S3 port, and configured filer and master addresses. It must not open another service's cache files.

Ordinary S3 GETs and server-side encrypted streams use the shared cache and read-ahead. Volume-level encryption is decoded before caching; S3 SSE ciphertext remains encrypted
in the cache and is decrypted by the S3 layer when serving the object. If the disk cache is disabled, S3 retains its existing `ReaderCache` read-ahead, including for encrypted
streams. `-cacheCapacityMB` on standalone S3 (or `-s3.cacheCapacityMB` when embedded) remains the legacy in-memory chunk cache; when the download cache is enabled, its memory
and disk tiers take precedence. `-readerCacheSizeMB` still bounds in-memory fallback buffers.
