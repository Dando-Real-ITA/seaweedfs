# Filer HTTP download chunk cache

HTTP file downloads can reuse the same `TieredChunkCache` disk implementation used by `weed mount`. The filer owns a separate instance; it must not open a running mount's cache
files.

## Options

| `weed filer` option | Default | Meaning |
| --- | --- | --- |
| `-cacheDir` | empty | Parent directory for reusable download chunks. Empty disables retention. |
| `-cacheCapacityMB` | `16384` | Retained disk-cache capacity in MiB when `cacheDir` is set. Zero disables retention. |
| `-cacheInMemoryEntries` | `256` | Maximum small chunks kept in the memory tier. Zero disables memory caching. |
| `-cacheMinFreeSpace` | `1` | Percentage or explicit size of disk space the cache keeps free. |
| `-cacheFillWorkers` | `32` | Concurrent detached whole-chunk cache fills. |
| `-cacheFillQueueSize` | `1024` | Maximum queued cache fills; excess fills are skipped. |

For `weed server`, prefix these options with `filer.` (for example `-filer.cacheDir`). These options apply only to the filer's HTTP chunk-backed downloads.

The memory tier holds chunks up to 1 MiB, with the configured entry limit; larger chunks remain streamed to disk.
The in-memory tier is independent of the segmented-FIFO disk eviction policy.

The filer creates a stable identity-specific subdirectory under `cacheDir` and locks it against another process using the same filer identity. Separate filers can use the same
parent directory. Retained entries survive a normal filer restart; they are discarded when the filer runs a different SeaweedFS version.

## Read and fill behavior

1. Resolve file chunks and manifests as before.
2. Try the retained chunk cache. A full cached chunk can serve a partial view without a volume lookup.
3. On a miss, stream exactly the requested chunk range directly from a volume server to the client. Foreground delivery does not wait for cache activity.
4. On a partial miss, enqueue a best-effort background fetch of the whole chunk while the range is streamed. For a full-chunk miss, enqueue it after successful delivery.
   Queue saturation and fill failures do not affect the client response. Each fill is limited to 10 minutes.
5. Only complete decoded chunks are published. Encrypted chunks bypass retention, and partial or failed background reads never become cache entries.

Background fills for the same file ID are coalesced, but foreground requests never coalesce and never wait for another request's fill. Different file IDs can fill concurrently up
to the configured worker count. Cache locks cover only cache metadata operations; cache copies use pinned segments without the global cache lock.

Chunk-backed filer HTTP GET responses include `X-Seaweedfs-Cache: X, Y`: the number of distinct requested chunks found in the download cache and not found, respectively. For
multipart ranges, a chunk is counted once at its first check. This is a preparation-time snapshot, not a guarantee of the source actually used: cache contents may change before
streaming.
Encrypted chunks count as misses. Inline and remote-only responses do not report chunk counts.

## Capacity and disk placement

The retained cache uses the mount cache's segmented FIFO layout. A chunk that is too large for a segment or does not fit a healthy segment rotation policy is served directly and
not retained. Choose a disk-backed local directory, preferably SSD.

Background fills can consume additional volume read bandwidth and compete with foreground reads at the storage layer. The fixed worker count and bounded queue are intended to keep
that work finite; increasing them trades backend load for cache warm-up speed.

An upstream read that fails after bytes were sent cannot be retried safely: the response fails rather than mixing bytes from different attempts. Cache copies can fall back to the
volume only before any bytes have been delivered.
