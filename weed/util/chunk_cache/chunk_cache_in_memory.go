package chunk_cache

import (
	"time"

	"github.com/karlseguin/ccache/v2"
)

var (
	_ ChunkCache = &ChunkCacheInMemory{}
)

// a global cache for recently accessed file chunks
type ChunkCacheInMemory struct {
	cache   *ccache.Cache
	enabled bool
}

func (c *ChunkCacheInMemory) ReadChunkAt(data []byte, fileId string, offset uint64) (n int, err error) {
	if c == nil || !c.enabled {
		return 0, nil
	}
	return c.readChunkAt(data, fileId, offset)
}

func (c *ChunkCacheInMemory) IsInCache(fileId string, lockNeeded bool) (answer bool) {
	if c == nil || !c.enabled {
		return false
	}
	item := c.cache.Get(fileId)
	if item == nil {
		return false
	}
	return true
}

func (c *ChunkCacheInMemory) GetMaxFilePartSizeInCache() (answer uint64) {
	return 8 * 1024 * 1024
}

func NewChunkCacheInMemory(maxEntries int64) *ChunkCacheInMemory {
	if maxEntries <= 0 {
		return &ChunkCacheInMemory{}
	}
	pruneCount := maxEntries >> 3
	if pruneCount <= 0 {
		pruneCount = 1
	} else if pruneCount > int64(^uint32(0)) {
		pruneCount = int64(^uint32(0))
	}
	return &ChunkCacheInMemory{
		cache:   ccache.New(ccache.Configure().MaxSize(maxEntries).ItemsToPrune(uint32(pruneCount))),
		enabled: true,
	}
}

func (c *ChunkCacheInMemory) GetChunk(fileId string) []byte {
	if c == nil || !c.enabled {
		return nil
	}
	item := c.cache.Get(fileId)
	if item == nil {
		return nil
	}
	data := item.Value().([]byte)
	item.Extend(time.Hour)
	return data
}

func (c *ChunkCacheInMemory) readChunkAt(buffer []byte, fileId string, offset uint64) (int, error) {
	if c == nil || !c.enabled {
		return 0, nil
	}
	item := c.cache.Get(fileId)
	if item == nil {
		return 0, nil
	}
	data := item.Value().([]byte)
	item.Extend(time.Hour)
	if offset > uint64(len(data)) {
		return 0, ErrorOutOfBounds
	}
	start := int(offset)
	wanted := min(len(buffer), len(data)-start)
	n := copy(buffer, data[start:start+wanted])
	return n, nil
}

func (c *ChunkCacheInMemory) SetChunk(fileId string, data []byte) {
	if c == nil || !c.enabled {
		return
	}
	localCopy := make([]byte, len(data))
	copy(localCopy, data)
	c.cache.Set(fileId, localCopy, time.Hour)
}
