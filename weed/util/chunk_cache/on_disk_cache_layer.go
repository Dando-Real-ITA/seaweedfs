package chunk_cache

import (
	"fmt"
	"path"
	"slices"
	"time"

	"github.com/seaweedfs/seaweedfs/weed/glog"
)

type OnDiskCacheLayer struct {
	diskCaches    []*ChunkCacheVolume
	expectedCount int

	// After a failed reset the layer rotates no file until resetRetryAt.
	// Guarded by the TieredChunkCache write lock, like diskCaches.
	resetRetryAt  time.Time
	resetWarnedAt time.Time
}

// resetRetryInterval is how long a layer waits after a file failed to reset
// before it resets a file again. A test may change it.
var resetRetryInterval = 10 * time.Second

func NewOnDiskCacheLayer(dir, namePrefix string, diskSize int64, segmentCount int, diskSpace *diskSpaceGuard) *OnDiskCacheLayer {

	c := &OnDiskCacheLayer{}
	if diskSize <= 0 {
		// no room for this layer: it keeps no files and caches nothing
		diskSpace.removeFilesFrom(namePrefix, 0)
		return c
	}

	volumeCount, volumeSize := int(diskSize/(30000*1024*1024)), int64(30000*1024*1024)
	if volumeCount < segmentCount {
		volumeCount, volumeSize = segmentCount, diskSize/int64(segmentCount)
	}
	diskSpace.removeFilesFrom(namePrefix, volumeCount)

	c.expectedCount = volumeCount
	for i := 0; i < volumeCount; i++ {
		fileName := path.Join(dir, fmt.Sprintf("%s_%d", namePrefix, i))
		diskCache, err := LoadOrCreateChunkCacheVolume(fileName, volumeSize)
		if err != nil {
			glog.Errorf("failed to add cache %s : %v", fileName, err)
		} else {
			c.diskCaches = append(c.diskCaches, diskCache)
		}
	}

	// keep newest cache to the front
	slices.SortFunc(c.diskCaches, func(a, b *ChunkCacheVolume) int {
		return b.lastModTime.Compare(a.lastModTime)
	})
	return c
}

// rotate readies the front file for new chunks: a front file a failed reset
// left closed opens again in place; otherwise the last file, emptied, moves
// to the front.
func (c *OnDiskCacheLayer) rotate() error {
	if time.Now().Before(c.resetRetryAt) {
		return fmt.Errorf("cache segment reset deferred until %v", c.resetRetryAt)
	}
	if !c.diskCaches[0].isOpen() {
		return c.reset(0)
	}
	last := len(c.diskCaches) - 1
	if err := c.reset(last); err != nil {
		return err
	}
	t := c.diskCaches[last]
	copy(c.diskCaches[1:], c.diskCaches[:last])
	c.diskCaches[0] = t
	return nil
}

// reset empties the layer's i-th file where it stands. A file that cannot be
// opened again, as on a full disk where its leveldb map cannot be created,
// stays in its place closed: reads skip it, the layer keeps its other files,
// and rotation, or giving back while it still holds disk space, opens it
// again once resetRetryAt has passed.
func (c *OnDiskCacheLayer) reset(i int) error {
	t, err := c.diskCaches[i].Reset()
	if err != nil {
		now := time.Now()
		c.resetRetryAt = now.Add(resetRetryInterval)
		if now.Sub(c.resetWarnedAt) >= time.Minute {
			c.resetWarnedAt = now
			glog.Errorf("cache file %s failed to reset, left closed, retried in %v: %v", c.diskCaches[i].fileName, resetRetryInterval, err)
		}
		return fmt.Errorf("reset cache file %s: %w", c.diskCaches[i].fileName, err)
	}
	c.diskCaches[i] = t
	return nil
}

// shutdown closes the layer's files and drops them, so a chunk set after it
// cannot open them again.
func (c *OnDiskCacheLayer) shutdown() {

	for _, diskCache := range c.diskCaches {
		diskCache.Shutdown()
	}
	c.diskCaches = nil

}
