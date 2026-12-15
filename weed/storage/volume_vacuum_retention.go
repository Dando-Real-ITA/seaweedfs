package storage

import (
	"fmt"
	"io"
	"math"
	"os"
	"time"

	"github.com/seaweedfs/seaweedfs/weed/storage/backend"
	"github.com/seaweedfs/seaweedfs/weed/storage/needle"
	"github.com/seaweedfs/seaweedfs/weed/storage/needle_map"
	. "github.com/seaweedfs/seaweedfs/weed/storage/types"
	"github.com/seaweedfs/seaweedfs/weed/util"
)

type vacuumRetention struct {
	cutoff time.Time
	ready  bool
}

type vacuumTombstone struct {
	payload needle_map.NeedleValue
	offset  Offset
	size    Size
}

func loadRetentionSnapshot(nm *needle_map.MemDb, path string, length int64, deleted map[NeedleId]vacuumTombstone) (liveTally, error) {
	index, err := os.Open(path)
	if err != nil {
		return liveTally{}, err
	}
	defer index.Close()
	info, err := index.Stat()
	if err != nil {
		return liveTally{}, err
	}
	if info.Size() < length {
		return liveTally{}, fmt.Errorf("retained compaction index %s shrank from %d to %d bytes", path, length, info.Size())
	}
	// Anything past this snapshot is handled exclusively by makeupDiff.
	return replayIdxSnapshot(nm, io.NewSectionReader(index, 0, length), deleted)
}

func checkRetentionOffsets(data backend.BackendStorageFile) error {
	size, _, err := data.GetStat()
	if err != nil {
		return fmt.Errorf("stat data file for retained compaction: %w", err)
	}
	if uint64(size) >= MaxPossibleVolumeSize {
		return fmt.Errorf("retained compaction does not support wrapped offsets in %s", data.Name())
	}
	return nil
}

func (r *vacuumRetention) appendTombstones(opts *CompactOptions, deleted map[NeedleId]vacuumTombstone, src, dst backend.BackendStorageFile, cache *backend.WriteCacheDropper, throttle *util.WriteThrottler) (err error) {
	index, err := os.OpenFile(opts.destIdxPath, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := index.Close(); err == nil {
			err = closeErr
		}
	}()
	for _, tombstone := range deleted {
		if opts.ProgressCallback != nil && !opts.ProgressCallback(tombstone.offset.ToActualOffset()) {
			return fmt.Errorf("retained compaction interrupted")
		}
		written, err := tombstone.copy(src, dst, index, r.cutoff)
		if err != nil {
			return err
		}
		if written > 0 {
			cache.Wrote(written)
			throttle.MaybeSlowdown(written)
		}
	}
	return nil
}

func (t vacuumTombstone) copy(src, dst backend.BackendStorageFile, index io.Writer, cutoff time.Time) (int64, error) {
	payloadAt, deletedAt := t.payload.Offset.ToActualOffset(), t.offset.ToActualOffset()
	const version = needle.Version3
	if t.size != TombstoneFileSize || payloadAt == 0 || deletedAt <= payloadAt {
		return 0, fmt.Errorf("cannot locate original tombstone for needle %s", t.payload.Key)
	}
	deletion, err := t.readRecord(src, deletedAt, 0)
	if err != nil {
		return 0, err
	}
	var marker needle.Needle
	if err := marker.ReadBytes(deletion, deletedAt, 0, version); err != nil {
		return 0, fmt.Errorf("read tombstone for needle %s: %w", t.payload.Key, err)
	}
	if int64(marker.AppendAtNs) <= 0 {
		return 0, fmt.Errorf("tombstone for needle %s has no valid deletion timestamp", t.payload.Key)
	}
	if !cutoff.IsZero() && time.Unix(0, int64(marker.AppendAtNs)).Before(cutoff) {
		return 0, nil
	}
	if t.payload.Size < DataSizeSize || t.payload.Size > math.MaxInt32-NeedleHeaderSize-needle.NeedleChecksumSize-TimestampSize ||
		needle.GetActualSize(t.payload.Size, version) > deletedAt-payloadAt {
		return 0, fmt.Errorf("invalid retained payload size %d for needle %s", t.payload.Size, t.payload.Key)
	}
	payload, err := t.readRecord(src, payloadAt, t.payload.Size)
	if err != nil {
		return 0, err
	}
	var n needle.Needle
	if err := n.ReadBytes(payload, payloadAt, t.payload.Size, version); err != nil {
		return 0, fmt.Errorf("verify retained payload for needle %s: %w", t.payload.Key, err)
	}
	newPayloadAt, _, err := dst.GetStat()
	if err != nil {
		return 0, fmt.Errorf("stat compacted data file: %w", err)
	}
	newDeletionAt := newPayloadAt + int64(len(payload))
	written := int64(len(payload) + len(deletion))
	if uint64(newPayloadAt+written) >= MaxPossibleVolumeSize {
		return 0, fmt.Errorf("retaining needle %s would wrap compacted volume offsets", t.payload.Key)
	}
	if _, err := dst.WriteAt(payload, newPayloadAt); err != nil {
		return 0, fmt.Errorf("write retained needle %s: %w", t.payload.Key, err)
	}
	if _, err := dst.WriteAt(deletion, newDeletionAt); err != nil {
		return 0, fmt.Errorf("write retained tombstone for needle %s: %w", t.payload.Key, err)
	}
	// The two rows let the normal index loader reconstruct a deleted entry
	// that still points to its payload. The tombstone remains a real .dat row.
	rows := append(needle_map.ToBytes(t.payload.Key, ToOffset(newPayloadAt), t.payload.Size),
		needle_map.ToBytes(t.payload.Key, ToOffset(newDeletionAt), TombstoneFileSize)...)
	if _, err := index.Write(rows); err != nil {
		return 0, fmt.Errorf("index retained needle %s: %w", t.payload.Key, err)
	}
	return written, nil
}

func (t vacuumTombstone) readRecord(src backend.BackendStorageFile, offset int64, size Size) ([]byte, error) {
	n, _, _, err := needle.ReadNeedleHeader(src, needle.Version3, offset)
	if err != nil {
		return nil, fmt.Errorf("read header of retained needle %s at %d: %w", t.payload.Key, offset, err)
	}
	if n.Id != t.payload.Key || n.Size != size {
		return nil, fmt.Errorf("invalid header of retained needle %s at %d: found needle %s with size %d, want size %d",
			t.payload.Key, offset, n.Id, n.Size, size)
	}
	blob, err := needle.ReadNeedleBlob(src, offset, size, needle.Version3)
	if err != nil {
		return nil, fmt.Errorf("read retained needle %s at %d: %w", t.payload.Key, offset, err)
	}
	return blob, nil
}
