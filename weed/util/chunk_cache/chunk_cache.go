package chunk_cache

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"path/filepath"
	"sync"
	"time"

	"github.com/seaweedfs/seaweedfs/weed/glog"
	"github.com/seaweedfs/seaweedfs/weed/storage/needle"
	"github.com/seaweedfs/seaweedfs/weed/storage/types"
	"github.com/seaweedfs/seaweedfs/weed/util"
)

var ErrorOutOfBounds = errors.New("attempt to read out of bounds")

const cacheHeaderSize = 8 // 4 bytes volumeId + 4 bytes cookie

// parseCacheHeader extracts volume ID and cookie from the 8-byte cache header
func parseCacheHeader(header []byte) (needle.VolumeId, types.Cookie) {
	volumeId := needle.VolumeId(binary.BigEndian.Uint32(header[0:4]))
	cookie := types.BytesToCookie(header[4:8])
	return volumeId, cookie
}

type ChunkCache interface {
	ReadChunkAt(data []byte, fileId string, offset uint64) (n int, err error)
	SetChunk(fileId string, data []byte)
	IsInCache(fileId string, lockNeeded bool) (answer bool)
	// GetMaxFilePartSizeInCache is the largest chunk worth caching; readers
	// cache every chunk up to this size, wherever it sits in the file.
	GetMaxFilePartSizeInCache() (answer uint64)
}

// a global cache for recently accessed file chunks
type TieredChunkCache struct {
	memCache   *ChunkCacheInMemory
	diskCaches []*OnDiskCacheLayer
	sync.RWMutex
	onDiskCacheSizeLimit0  uint64
	onDiskCacheSizeLimit1  uint64
	onDiskCacheSizeLimit2  uint64
	maxFilePartSizeInCache uint64
	closed                 bool
	// diskSpace keeps the disk layers above the disk's minimum free space;
	// nil when there is none to keep.
	diskSpace *diskSpaceGuard
	// Closing stopGivingBack ends the loop that gives disk space back, which
	// closes givingBackDone as it returns. Both are nil when no loop runs.
	stopGivingBack chan struct{}
	givingBackDone chan struct{}
	stopOnce       sync.Once
}

var _ ChunkCache = &TieredChunkCache{}

// diskLayerNames prefix the files of the three disk layers, smallest chunks first.
var diskLayerNames = [3]string{"c0_2", "c1_3", "c2_2"}

// giveBackInterval is how often a cache with a minimum free space looks
// whether the disk holding it went under it. A test may shorten it.
var giveBackInterval = 5 * time.Second

// MemoryBytesForEntries is the memory budget of entries chunks of up to
// unitSize, the largest chunk the memory tier of a TieredChunkCache with that
// unitSize keeps. It is how an entry-count flag maps to the byte budget.
func MemoryBytesForEntries(entries, unitSize int64) int64 {
	if entries <= 0 || unitSize <= 0 {
		return 0
	}
	if entries > math.MaxInt64/unitSize {
		return math.MaxInt64
	}
	return entries * unitSize
}

// NewTieredChunkCache keeps up to memoryBytes of chunks in memory and up to
// diskSizeInUnit*unitSize bytes of files in dir. A non-nil minFreeSpace also
// keeps that much of the disk holding dir free: the disk cache shrinks to fit
// above it, possibly to nothing, takes new disk space only while the space
// above it covers the write, and gives back its oldest chunks while the disk
// is under it.
func NewTieredChunkCache(memoryBytes int64, dir string, diskSizeInUnit int64, unitSize int64, minFreeSpace *util.MinFreeSpace) *TieredChunkCache {

	unlock := lockDir(dir)
	defer unlock()
	boot := currentBootId()
	earlierBoot := hasEarlierBoot(dir, boot)
	c := &TieredChunkCache{
		memCache:  NewChunkCacheInMemory(memoryBytes),
		diskSpace: newDiskSpaceGuard(dir, minFreeSpace),
	}
	diskSizeInUnit = c.diskSpace.capacity(diskSizeInUnit*unitSize) / unitSize
	c.diskCaches = make([]*OnDiskCacheLayer, 3)
	c.onDiskCacheSizeLimit0 = uint64(unitSize)
	c.onDiskCacheSizeLimit1 = 4 * c.onDiskCacheSizeLimit0
	c.onDiskCacheSizeLimit2 = 2 * c.onDiskCacheSizeLimit1
	c.diskCaches[0] = NewOnDiskCacheLayer(dir, diskLayerNames[0], diskSizeInUnit*unitSize/8, 2, c.diskSpace)
	c.diskCaches[1] = NewOnDiskCacheLayer(dir, diskLayerNames[1], diskSizeInUnit*unitSize/4+diskSizeInUnit*unitSize/8, 3, c.diskSpace)
	c.diskCaches[2] = NewOnDiskCacheLayer(dir, diskLayerNames[2], diskSizeInUnit*unitSize/2, 2, c.diskSpace)
	c.maxFilePartSizeInCache = uint64(unitSize*diskSizeInUnit) / 4

	// The files are emptied after they opened, which locks them: those that
	// another process has open are not touched.
	if (!earlierBoot || c.emptyDiskFiles(dir)) && c.holdsDiskFiles() {
		noteBoot(dir, boot)
	}
	if c.diskSpace != nil && c.holdsDiskFiles() {
		c.stopGivingBack = make(chan struct{})
		c.givingBackDone = make(chan struct{})
		go c.giveBackSpaceEvery(giveBackInterval)
	}

	return c
}

func (c *TieredChunkCache) holdsDiskFiles() bool {
	for _, layer := range c.diskCaches {
		if len(layer.diskCaches) > 0 {
			return true
		}
	}
	return false
}

func (c *TieredChunkCache) giveBackSpaceEvery(interval time.Duration) {
	defer close(c.givingBackDone)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-c.stopGivingBack:
			return
		case <-ticker.C:
			c.giveBackSpace()
		}
	}
}

// giveBackSpace empties the disk files holding the oldest chunks while the
// disk is under its floor: something else on the disk needs the space, and
// the cache gives way. It empties a whole file at a time, up to 30000 MiB
// whatever the shortfall, and looks at the disk again after each, so it
// stops once the disk is back at its floor. It also stops once it has given
// back the shortfall it first found, even if the disk does not show it yet,
// so caches sharing a disk give back about what is missing, not each the
// whole of it.
func (c *TieredChunkCache) giveBackSpace() {
	missing, err := c.diskSpace.shortfall()
	if err != nil || missing == 0 {
		return
	}
	short := missing
	for given := uint64(0); short > 0 && given < missing; {
		select {
		case <-c.stopGivingBack:
			return
		default:
		}
		freed, ok := c.emptyOldestFile(short)
		if !ok {
			return
		}
		given += freed
		if short, err = c.diskSpace.shortfall(); err != nil {
			return
		}
	}
}

// emptyOldestFile empties the disk file holding the oldest chunks and reports
// how much disk space that gave back, or false when no file holds any or
// Shutdown has begun. The cache's lock is held for that one file, so readers
// wait one file at a time.
// A file that fails to reset stays in its place, closed. It gave its space
// back if its data was truncated before the failure, and nothing if the
// truncation itself failed: then it still holds the space, and is tried again
// once its layer's retry is due.
func (c *TieredChunkCache) emptyOldestFile(short uint64) (given uint64, ok bool) {
	c.Lock()
	defer c.Unlock()
	// Shutdown may have begun while this waited for the lock.
	select {
	case <-c.stopGivingBack:
		return 0, false
	default:
	}
	layer, i := c.oldestHeldFile()
	if layer == nil {
		return 0, false
	}
	v := layer.diskCaches[i]
	name, held := filepath.Base(v.fileName), uint64(v.reserved)
	if err := layer.reset(i); err != nil {
		// doReset zeroed v.reserved if it reclaimed the data before failing.
		return held - uint64(v.reserved), true
	}
	glog.Warningf("chunk cache %s: emptied %s, giving back %s, as the disk is %s under the %s kept free",
		c.diskSpace.dir, name, util.BytesToHumanReadable(held), util.BytesToHumanReadable(short), c.diskSpace.minFreeSpace.String())
	return held, true
}

// oldestHeldFile finds, among the disk files that hold disk space, the one
// whose newest chunk is the oldest. Its chunks are all older than those of
// any other file eligible for reclaim. Pinned files are left alone because
// unlinking them would not free their blocks until the pin was released.
func (c *TieredChunkCache) oldestHeldFile() (layer *OnDiskCacheLayer, index int) {
	now := time.Now()
	for _, l := range c.diskCaches {
		retryDue := !now.Before(l.resetRetryAt)
		for i, v := range l.diskCaches {
			if v.reserved <= 0 || v.hasPins() || (!v.isOpen() && !retryDue) {
				continue
			}
			if layer == nil || v.lastModTime.Before(layer.diskCaches[index].lastModTime) {
				layer, index = l, i
			}
		}
	}
	return layer, index
}

func (c *TieredChunkCache) GetMaxFilePartSizeInCache() (answer uint64) {
	if c == nil {
		return 0
	}
	return c.maxFilePartSizeInCache
}

func (c *TieredChunkCache) IsInCache(fileId string, lockNeeded bool) (answer bool) {
	if c == nil {
		return false
	}

	if lockNeeded {
		c.RLock()
		defer c.RUnlock()
	}
	if c.closed {
		return false
	}
	if c.memCache.IsInCache(fileId, false) {
		glog.V(4).Infof("fileId %s is in memcache", fileId)
		return true
	}

	fid, err := needle.ParseFileIdFromString(fileId)
	if err != nil {
		glog.V(4).Infof("failed to parse file id %s", fileId)
		return false
	}

	_, _, _, answer = c.findEntry(fid, -1, 0)
	return answer
}

func (c *TieredChunkCache) ReadChunkAt(data []byte, fileId string, offset uint64) (n int, err error) {
	if c == nil {
		return 0, nil
	}

	if offset <= c.onDiskCacheSizeLimit0 && uint64(len(data)) <= c.onDiskCacheSizeLimit0-offset {
		n, err = c.memCache.readChunkAt(data, fileId, offset)
		if err != nil {
			glog.Errorf("failed to read from memcache: %s", err)
		}
		if n == int(len(data)) {
			return n, nil
		}
	}

	fid, err := needle.ParseFileIdFromString(fileId)
	if err != nil {
		glog.Errorf("failed to parse file id %s", fileId)
		return 0, nil
	}

	// Try disk caches with volume ID and cookie validation
	return c.readDiskChunkAt(data, fid, offset)

}

func (c *TieredChunkCache) SetChunk(fileId string, data []byte) {
	if c == nil {
		return
	}

	glog.V(4).Infof("SetChunk %s size %d\n", fileId, len(data))
	if err := c.SetChunkFromReader(fileId, bytes.NewReader(data), int64(len(data))); err != nil {
		glog.V(1).Infof("cache write %s size %d: %v", fileId, len(data), err)
	}
}

// SetChunkFromReader retains a complete decoded chunk without requiring large
// chunks to be buffered in memory.
func (c *TieredChunkCache) SetChunkFromReader(fileId string, r io.Reader, size int64) error {
	if c == nil {
		return nil
	}
	fid, err := needle.ParseFileIdFromString(fileId)
	if err != nil {
		return err
	}

	var memoryData []byte
	cacheInMemory := c.memCache.enabled() && size >= 0 && uint64(size) <= c.onDiskCacheSizeLimit0
	if cacheInMemory {
		memoryData, err = io.ReadAll(io.LimitReader(r, size+1))
		if err != nil {
			return err
		}
		if int64(len(memoryData)) != size {
			if int64(len(memoryData)) < size {
				return fmt.Errorf("cache entry ended at %d bytes, expected %d: %w", len(memoryData), size, io.ErrUnexpectedEOF)
			}
			return fmt.Errorf("cache entry exceeds expected size %d", size)
		}
		r = bytes.NewReader(memoryData)
	}

	v, start, padded, space, err := c.reserve(fid, size)
	if err != nil || v == nil {
		if cacheInMemory {
			c.memCache.SetChunk(fileId, memoryData)
		}
		return err
	}
	defer v.release()
	header := make([]byte, cacheHeaderSize)
	binary.BigEndian.PutUint32(header[:4], uint32(fid.VolumeId))
	types.CookieToBytes(header[4:], fid.Cookie)
	err = v.writeEntryAt(start, io.MultiReader(bytes.NewReader(header), r), size+cacheHeaderSize, padded)
	err = c.publish(v, fid.Key, start, size+cacheHeaderSize, padded, space, err)
	if cacheInMemory {
		c.memCache.SetChunk(fileId, memoryData)
	}
	return err
}

// CanRetain reports whether SetChunkFromReader could store a chunk of this size.
func (c *TieredChunkCache) CanRetain(size int64) bool {
	if c == nil {
		return false
	}
	c.RLock()
	defer c.RUnlock()
	_, _, err := c.retainLayer(size)
	return err == nil
}

// CanRetainMany reports whether one cache segment holds count chunks of this
// size, so retaining one does not recycle most of its layer.
func (c *TieredChunkCache) CanRetainMany(size, count int64) bool {
	if c == nil {
		return false
	}
	c.RLock()
	defer c.RUnlock()
	layer, paddedSize, err := c.retainLayer(size)
	return err == nil && count <= (layer.diskCaches[0].sizeLimit-firstNeedleOffset)/paddedSize
}

// CopyChunkRange copies a cache hit to dst without holding the cache lock; the
// disk segment stays readable even if recycled meanwhile.
func (c *TieredChunkCache) CopyChunkRange(dst io.Writer, fileId string, chunkSize, offset, size int64) (bool, error) {
	if c == nil {
		return false, nil
	}
	if offset < 0 || size < 0 || offset > chunkSize || size > chunkSize-offset {
		return false, fmt.Errorf("invalid cached chunk range")
	}
	if chunkSize >= 0 && uint64(chunkSize) <= c.onDiskCacheSizeLimit0 {
		c.RLock()
		if c.closed {
			c.RUnlock()
			return false, nil
		}
		data := c.memCache.GetChunk(fileId)
		c.RUnlock()
		if data != nil && int64(len(data)) == chunkSize {
			n, err := io.CopyN(dst, bytes.NewReader(data[offset:offset+size]), size)
			if err != nil {
				return false, err
			}
			return n == size, nil
		}
	}
	fid, err := needle.ParseFileIdFromString(fileId)
	if err != nil {
		return false, nil
	}
	v, start, _, ok := c.acquireEntry(fid, chunkSize, 0)
	if !ok {
		return false, nil
	}
	defer v.release()
	n, err := io.CopyN(dst, io.NewSectionReader(v.DataBackend, start+cacheHeaderSize+offset, size), size)
	if err != nil {
		return false, err
	}
	return n == size, nil
}

// HasChunk reports whether a complete chunk of chunkSize is retained.
func (c *TieredChunkCache) HasChunk(fileId string, chunkSize int64) bool {
	if c == nil {
		return false
	}
	fid, err := needle.ParseFileIdFromString(fileId)
	if err != nil {
		return false
	}
	c.RLock()
	defer c.RUnlock()
	if c.closed {
		return false
	}
	if chunkSize >= 0 && uint64(chunkSize) <= c.onDiskCacheSizeLimit0 {
		if data := c.memCache.GetChunk(fileId); data != nil && int64(len(data)) == chunkSize {
			return true
		}
	}
	_, _, _, ok := c.findEntry(fid, chunkSize, 0)
	return ok
}

func (c *TieredChunkCache) Shutdown() {
	if c == nil {
		return
	}
	if c.stopGivingBack != nil {
		c.stopOnce.Do(func() { close(c.stopGivingBack) })
		<-c.givingBackDone
	}
	c.Lock()
	defer c.Unlock()
	if c.closed {
		return
	}
	c.closed = true
	for _, diskCache := range c.diskCaches {
		diskCache.shutdown()
	}
}

func min(x, y int) int {
	if x < y {
		return x
	}
	return y
}
