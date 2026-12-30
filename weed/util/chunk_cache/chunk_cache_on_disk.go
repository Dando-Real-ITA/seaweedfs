package chunk_cache

import (
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/syndtr/goleveldb/leveldb/opt"
	leveldb_storage "github.com/syndtr/goleveldb/leveldb/storage"

	"github.com/seaweedfs/seaweedfs/weed/glog"
	"github.com/seaweedfs/seaweedfs/weed/storage"
	"github.com/seaweedfs/seaweedfs/weed/storage/backend"
	"github.com/seaweedfs/seaweedfs/weed/storage/needle"
	"github.com/seaweedfs/seaweedfs/weed/storage/types"
	"github.com/seaweedfs/seaweedfs/weed/util"
)

// This implements an on disk cache
// The entries are an FIFO with a size limit

type ChunkCacheVolume struct {
	DataBackend backend.BackendStorageFile
	nm          storage.NeedleMapper
	fileName    string
	smallBuffer []byte
	sizeLimit   int64
	// lastModTime is when the file last took a chunk, or was created.
	lastModTime time.Time
	fileSize    int64
	// refs counts the owning layer plus unlocked readers and writers.
	refs    atomic.Int32
	retired bool
	closed  chan struct{}
	// reserved is how far into the .dat file the disk already holds blocks
	// for it, written or preallocated by an earlier version; a write past it
	// takes new disk space.
	reserved int64
}

// LoadOrCreateChunkCacheVolume opens the cache file fileName, which takes up
// to sizeLimit bytes of chunks. A new file reserves no disk space: it takes
// what it writes, so the space a cache is allowed but does not use stays
// free for everything else on the disk.
func LoadOrCreateChunkCacheVolume(fileName string, sizeLimit int64) (*ChunkCacheVolume, error) {

	v := &ChunkCacheVolume{
		smallBuffer: make([]byte, types.NeedlePaddingSize),
		fileName:    fileName,
		sizeLimit:   sizeLimit,
		closed:      make(chan struct{}),
	}
	v.refs.Store(1)

	var err error
	var indexFile *os.File

	defer func() {
		if err != nil {
			if v.DataBackend != nil {
				v.DataBackend.Close()
			}
			if indexFile != nil {
				indexFile.Close()
			}
		}
	}()

	if exists, canRead, canWrite, modTime, fileSize := util.CheckFile(v.fileName + ".dat"); exists {
		if !canRead {
			return nil, fmt.Errorf("cannot read cache file %s.dat", v.fileName)
		}
		if !canWrite {
			return nil, fmt.Errorf("cannot write cache file %s.dat", v.fileName)
		}
		v.lastModTime = modTime
		// Entry offsets must stay aligned even if a crash left a partial tail.
		v.fileSize = (fileSize + types.NeedlePaddingSize - 1) / types.NeedlePaddingSize * types.NeedlePaddingSize
	} else {
		v.lastModTime = time.Now()
	}
	// Not CreateVolumeFile: a volume's extent size hint would make each cache
	// file hold far more disk than the chunks it writes.
	var dataFile *os.File
	if dataFile, err = os.OpenFile(v.fileName+".dat", os.O_RDWR|os.O_CREATE, 0644); err != nil {
		return nil, fmt.Errorf("cannot create cache file %s.dat: %v", v.fileName, err)
	}
	v.DataBackend = backend.NewDiskFile(dataFile)
	v.measureReserved()

	if indexFile, err = os.OpenFile(v.fileName+".idx", os.O_RDWR|os.O_CREATE, 0644); err != nil {
		return nil, fmt.Errorf("cannot write cache index %s.idx: %v", v.fileName, err)
	}

	glog.V(1).Infoln("loading leveldb", v.fileName+".ldb")
	opts := &opt.Options{
		BlockCacheCapacity:            2 * 1024 * 1024, // default value is 8MiB
		WriteBuffer:                   1 * 1024 * 1024, // default value is 4MiB
		CompactionTableSizeMultiplier: 10,              // default value is 1
	}
	if v.nm, err = storage.NewLevelDbNeedleMap(v.fileName+".ldb", indexFile, opts, 0, needle.GetCurrentVersion()); err != nil {
		return nil, fmt.Errorf("loading leveldb %s error: %v", v.fileName+".ldb", err)
	}

	return v, nil

}

// Shutdown requires the cache write lock. The data file stays open until
// in-flight unlocked copies release it.
func (v *ChunkCacheVolume) Shutdown() {
	if v.retired {
		return
	}
	v.retired = true
	if v.nm != nil {
		v.nm.Close()
		v.nm = nil
	}
	v.release()
}

// isOpen reports whether the file can be read and written. A Reset that
// failed leaves it closed.
func (v *ChunkCacheVolume) isOpen() bool {
	return v.nm != nil && v.DataBackend != nil
}

// hasPins requires the cache lock, which guards retirement and new pins.
func (v *ChunkCacheVolume) hasPins() bool {
	if v.retired {
		return v.refs.Load() > 0
	}
	return v.refs.Load() > 1
}

func (v *ChunkCacheVolume) doReset() error {
	v.Shutdown()
	// Another cache may have opened the file since v closed it. The lock on
	// the map keeps it out until the file is empty.
	ldb := v.fileName + ".ldb"
	lock, err := leveldb_storage.OpenFile(ldb, true)
	if err == nil {
		defer lock.Close()
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("lock %s: %w", ldb, err)
	}
	fn := v.fileName + ".dat"
	select {
	case <-v.closed:
		err = os.Truncate(fn, 0)
	default:
		// In-flight copies keep using this inode. If the platform cannot
		// unlink it, let the layer retry instead of blocking the cache.
		err = os.Remove(fn)
	}
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("reclaim %s: %w", fn, err)
	}
	// From here on the file holds no chunks and no disk space, even if it
	// cannot be opened again.
	v.fileSize, v.reserved = 0, 0
	// Chunks left in the index would be looked up in what is written next.
	fn = v.fileName + ".idx"
	if err := os.Truncate(fn, 0); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("truncate %s: %w", fn, err)
	}
	entries, err := os.ReadDir(ldb)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("read %s: %w", ldb, err)
	}
	for _, entry := range entries {
		// Without its LOCK file another cache could lock a new one.
		if entry.Name() == "LOCK" {
			continue
		}
		if err := os.RemoveAll(filepath.Join(ldb, entry.Name())); err != nil {
			return fmt.Errorf("empty %s: %w", ldb, err)
		}
	}
	glog.V(4).Infof("cache emptied %s", ldb)
	return nil
}

// Reset drops the file's chunks and gives its disk space back. It closes v
// first; on an error v stays closed (see isOpen), and a later Reset of it
// may succeed.
func (v *ChunkCacheVolume) Reset() (*ChunkCacheVolume, error) {
	if err := v.doReset(); err != nil {
		return nil, err
	}
	return LoadOrCreateChunkCacheVolume(v.fileName, v.sizeLimit)
}

// minFadviseSize is the minimum read size (in bytes) before we call fadvise
// DONTNEED. For small reads the syscall overhead outweighs the benefit, and
// the kernel's page cache may serve the data again sooner than we think.
const minFadviseSize = 1 << 20 // 1 MiB

// dropReadCache advises the kernel to drop page cache for the byte range
// just read. This is best-effort; failures are logged at V(4).
// Only applied for reads >= minFadviseSize to avoid syscall overhead on
// small needle reads where the kernel page cache is more beneficial.
func (v *ChunkCacheVolume) dropReadCache(offset int64, length int64) {
	if length < minFadviseSize {
		return
	}
	type fdProvider interface {
		Fd() uintptr
	}
	if fp, ok := v.DataBackend.(fdProvider); ok {
		fd := int(fp.Fd())
		if fd < 0 {
			return
		}
		if err := util.DropOSPageCache(fd, offset, length); err != nil {
			glog.V(4).Infof("fadvise DONTNEED %s offset %d len %d: %v", v.fileName, offset, length, err)
		}
	}
}

func (v *ChunkCacheVolume) GetNeedle(key types.NeedleId) ([]byte, error) {

	if !v.isOpen() {
		return nil, storage.ErrorNotFound
	}
	nv, ok := v.nm.Get(key)
	if !ok {
		return nil, storage.ErrorNotFound
	}
	data := make([]byte, nv.Size)
	readOffset := nv.Offset.ToActualOffset()
	if readSize, readErr := v.DataBackend.ReadAt(data, readOffset); readErr != nil {
		if readSize != int(nv.Size) {
			return nil, fmt.Errorf("read %s.dat [%d,%d): %v",
				v.fileName, readOffset, readOffset+int64(nv.Size), readErr)
		}
	} else {
		if readSize != int(nv.Size) {
			return nil, fmt.Errorf("read %d, expected %d", readSize, nv.Size)
		}
	}

	v.dropReadCache(readOffset, int64(nv.Size))
	return data, nil
}

// measureReserved reads how far into the .dat file the disk holds blocks.
func (v *ChunkCacheVolume) measureReserved() {
	v.reserved = 0
	if diskFile, ok := v.DataBackend.(*backend.DiskFile); ok {
		v.reserved = allocatedSize(diskFile.File)
	}
	v.reserved = max(v.reserved, v.fileSize)
}

// firstNeedleOffset keeps chunks off offset 0, which a needle map rebuilt
// from the .idx, as after an unclean exit, reads as a deleted entry.
const firstNeedleOffset = types.NeedlePaddingSize

// nextNeedleOffset is a padding boundary; loading already aligns a torn tail.
func (v *ChunkCacheVolume) nextNeedleOffset() int64 {
	return max(v.fileSize, firstNeedleOffset)
}
