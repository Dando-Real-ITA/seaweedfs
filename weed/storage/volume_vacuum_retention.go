package storage

import (
	"fmt"
	"io"
	"math"
	"os"
	"time"

	"github.com/seaweedfs/seaweedfs/weed/glog"
	"github.com/seaweedfs/seaweedfs/weed/stats"
	"github.com/seaweedfs/seaweedfs/weed/storage/backend"
	"github.com/seaweedfs/seaweedfs/weed/storage/needle"
	"github.com/seaweedfs/seaweedfs/weed/storage/needle_map"
	. "github.com/seaweedfs/seaweedfs/weed/storage/types"
	"github.com/seaweedfs/seaweedfs/weed/util"
)

type vacuumRetention struct {
	cutoff time.Time
	ready  bool
	// ages and outcomes describe the compacted copy; CommitCompact publishes them.
	ages     deletionAges
	outcomes [retentionOutcomes]int
}

type retentionOutcome int

const (
	retentionKept retentionOutcome = iota
	retentionRestamped
	retentionExpired
	retentionDropped
	retentionOutcomes
)

func (o retentionOutcome) String() string {
	return [...]string{"kept", "restamped", "expired", "dropped"}[o]
}

func (r *vacuumRetention) record(outcome retentionOutcome, deletedAtNs int64, size Size) {
	r.outcomes[outcome]++
	if outcome == retentionKept || outcome == retentionRestamped {
		r.ages.add(deletedAtNs, uint64(size))
	}
}

func (r *vacuumRetention) report(vid needle.VolumeId, collection string) {
	for outcome, count := range r.outcomes {
		if count > 0 {
			stats.VolumeServerVacuumingRetentionCounter.WithLabelValues(collection, retentionOutcome(outcome).String()).Add(float64(count))
		}
	}
	if r.outcomes[retentionRestamped]+r.outcomes[retentionDropped] > 0 {
		glog.Warningf("vacuum volume %d: deletion retention kept %d deleted needles under their unknown deletion time "+
			"stamped with the vacuum time, and dropped %d unreadable ones", vid, r.outcomes[retentionRestamped], r.outcomes[retentionDropped])
	}
}

// deletionRetentionUnsupported says why a compaction of v cannot keep deleted
// needles, or returns "" when it can. Only the on-disk format can rule it out:
// read-only volumes compact through the .idx like writable ones. Such a volume
// compacts without retention, since refusing would leave its space unreclaimed.
func (v *Volume) deletionRetentionUnsupported() string {
	switch {
	case v.MemoryMapMaxSizeMb != 0:
		return "memory-mapped volume"
	case v.Version() != needle.Version3:
		// Older needle versions record no time, so a deletion has none to keep.
		return fmt.Sprintf("needle version %d", v.Version())
	}
	if datSize, _, _ := v.FileStat(); datSize >= MaxPossibleVolumeSize {
		// Past the offset limit the .idx can no longer address the payloads.
		return "data file reaches the offset limit"
	}
	return ""
}

// DeletionRetentionUnsupported reports why a volume cannot retain deleted
// needles during index compaction, or returns an empty string when supported.
func (v *Volume) DeletionRetentionUnsupported() string {
	return v.deletionRetentionUnsupported()
}

// retainedDeletions returns the deleted bytes, and their needle count, that a
// compaction keeping the deletions made since cutoff leaves in place.
func (v *Volume) retainedDeletions(cutoff time.Time) (bytes, count uint64) {
	if cutoff.IsZero() || v.deletionRetentionUnsupported() != "" {
		return 0, 0
	}
	return v.deletionAges.retainedSince(cutoff)
}

// hasRetainedDeletions checks the in-memory tally first, then replays .idx so
// a volume loaded after restart cannot lose this deletion safeguard. It reads
// only tombstones: a deletion inside the window, or of unknown time, counts
// whether or not its payload still reads back, so a damaged payload delays the
// delete until the window passes instead of failing it for good.
func (v *Volume) hasRetainedDeletions(cutoff time.Time) (bool, error) {
	if cutoff.IsZero() || v.MemoryMapMaxSizeMb != 0 || v.Version() != needle.Version3 {
		return false, nil
	}
	if _, count := v.deletionAges.retainedSince(cutoff); count > 0 {
		return true, nil
	}
	datSize, _, err := v.DataBackend.GetStat()
	if err != nil {
		return false, fmt.Errorf("stat data file: %w", err)
	}
	if uint64(datSize) >= MaxPossibleVolumeSize {
		return false, nil
	}
	index, err := os.Open(v.FileName(".idx"))
	if err != nil {
		return false, fmt.Errorf("open recovery index: %w", err)
	}
	defer index.Close()
	info, err := index.Stat()
	if err != nil {
		return false, fmt.Errorf("stat recovery index: %w", err)
	}
	if info.Size()%NeedleMapEntrySize != 0 {
		return false, fmt.Errorf("recovery index has a partial trailing row")
	}
	deleted := make(map[NeedleId]vacuumTombstone)
	nm := needle_map.NewMemDb()
	defer nm.Close()
	if _, err := replayIdxSnapshot(nm, index, deleted); err != nil {
		return false, fmt.Errorf("scan recovery index: %w", err)
	}
	now := time.Now()
	for _, tombstone := range deleted {
		if !tombstone.payloadAddressable() {
			continue
		}
		_, deletedAtNs, err := tombstone.readDeletion(v.DataBackend, tombstone.payload.Offset.ToActualOffset(), now)
		if err != nil {
			// Compaction restamps an unknown deletion time and retains a readable
			// payload for one more window, so do not let an empty-volume sweep
			// destroy it before that compaction can apply the same policy.
			return true, nil
		}
		if !time.Unix(0, deletedAtNs).Before(cutoff) {
			return true, nil
		}
	}
	return false, nil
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

func (r *vacuumRetention) appendTombstones(opts *CompactOptions, deleted map[NeedleId]vacuumTombstone, src, dst backend.BackendStorageFile, cache *backend.WriteCacheDropper, throttle *util.WriteThrottler, now time.Time) (err error) {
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
		written, outcome, deletedAtNs, err := tombstone.copy(src, dst, index, r.cutoff, now)
		if err != nil {
			return err
		}
		r.record(outcome, deletedAtNs, tombstone.payload.Size)
		if written > 0 {
			cache.Wrote(written)
			throttle.MaybeSlowdown(written)
		}
	}
	return nil
}

// copy keeps a deleted needle in dst, followed by its tombstone, unless the
// deletion is older than cutoff. A needle never fails the compaction: one whose
// deletion time is unknown is kept under a new tombstone stamped with now, so it
// expires one retention window later, and an unreadable one is dropped. Only a
// failure to write dst is returned as an error.
func (t vacuumTombstone) copy(src, dst backend.BackendStorageFile, index io.Writer, cutoff, now time.Time) (written int64, outcome retentionOutcome, deletedAtNs int64, err error) {
	const version = needle.Version3
	payloadAt := t.payload.Offset.ToActualOffset()
	if !t.payloadAddressable() {
		glog.Warningf("vacuum: dropping deleted needle %s with invalid payload offset %d size %d", t.payload.Key, payloadAt, t.payload.Size)
		return 0, retentionDropped, 0, nil
	}
	deletion, deletedAtNs, unknown := t.readDeletion(src, payloadAt, now)
	if unknown != nil {
		glog.V(1).Infof("vacuum: keeping deleted needle %s under the vacuum time: %v", t.payload.Key, unknown)
		deletion, deletedAtNs, outcome = nil, now.UnixNano(), retentionRestamped
	} else if !cutoff.IsZero() && time.Unix(0, deletedAtNs).Before(cutoff) {
		return 0, retentionExpired, deletedAtNs, nil
	}
	payload, err := t.readRecord(src, payloadAt, t.payload.Size)
	var n needle.Needle
	if err == nil {
		err = n.ReadBytes(payload, payloadAt, t.payload.Size, version)
	}
	if err != nil {
		glog.Warningf("vacuum: dropping unreadable deleted needle %s: %v", t.payload.Key, err)
		return 0, retentionDropped, deletedAtNs, nil
	}
	// The checksum does not cover the header: the record keeps the id the index has.
	NeedleIdToBytes(payload[CookieSize:CookieSize+NeedleIdSize], t.payload.Key)
	newPayloadAt, _, err := dst.GetStat()
	if err != nil {
		return 0, outcome, deletedAtNs, fmt.Errorf("stat compacted data file: %w", err)
	}
	newDeletionAt := newPayloadAt + int64(len(payload))
	written = int64(len(payload)) + needle.GetActualSize(0, version)
	if uint64(newPayloadAt+written) >= MaxPossibleVolumeSize {
		glog.Warningf("vacuum: dropping deleted needle %s: keeping it would wrap compacted volume offsets", t.payload.Key)
		return 0, retentionDropped, deletedAtNs, nil
	}
	if _, err := dst.WriteAt(payload, newPayloadAt); err != nil {
		return 0, outcome, deletedAtNs, fmt.Errorf("write retained needle %s: %w", t.payload.Key, err)
	}
	if deletion == nil {
		marker := &needle.Needle{Id: t.payload.Key, Cookie: n.Cookie, AppendAtNs: uint64(deletedAtNs)}
		at, _, _, err := marker.Append(dst, version)
		if err != nil {
			return 0, outcome, deletedAtNs, fmt.Errorf("write new tombstone for retained needle %s: %w", t.payload.Key, err)
		}
		newDeletionAt = int64(at)
	} else if _, err := dst.WriteAt(deletion, newDeletionAt); err != nil {
		return 0, outcome, deletedAtNs, fmt.Errorf("write retained tombstone for needle %s: %w", t.payload.Key, err)
	}
	// The two rows let the normal index loader reconstruct a deleted entry
	// that still points to its payload. The tombstone remains a real .dat row.
	rows := append(needle_map.ToBytes(t.payload.Key, ToOffset(newPayloadAt), t.payload.Size),
		needle_map.ToBytes(t.payload.Key, ToOffset(newDeletionAt), TombstoneFileSize)...)
	if _, err := index.Write(rows); err != nil {
		return 0, outcome, deletedAtNs, fmt.Errorf("index retained needle %s: %w", t.payload.Key, err)
	}
	return written, outcome, deletedAtNs, nil
}

// payloadAddressable reports whether the index row of the deleted payload can
// name a record at all. Compaction drops a payload whose row cannot.
func (t vacuumTombstone) payloadAddressable() bool {
	return t.payload.Offset.ToActualOffset() != 0 && t.payload.Size >= DataSizeSize &&
		t.payload.Size <= math.MaxInt32-NeedleHeaderSize-needle.NeedleChecksumSize-TimestampSize
}

// readDeletion reads the original tombstone and its deletion time. It fails
// when the time is unknown: no tombstone record, as offset-0 rows of older
// releases, an unreadable one, or a time that is unset or in the future.
func (t vacuumTombstone) readDeletion(src backend.BackendStorageFile, payloadAt int64, now time.Time) ([]byte, int64, error) {
	deletedAt := t.offset.ToActualOffset()
	if t.size != TombstoneFileSize || deletedAt <= payloadAt ||
		needle.GetActualSize(t.payload.Size, needle.Version3) > deletedAt-payloadAt {
		return nil, 0, fmt.Errorf("no tombstone record at offset %d after the payload at %d", deletedAt, payloadAt)
	}
	deletion, err := t.readRecord(src, deletedAt, 0)
	if err != nil {
		return nil, 0, err
	}
	var marker needle.Needle
	if err := marker.ReadBytes(deletion, deletedAt, 0, needle.Version3); err != nil {
		return nil, 0, fmt.Errorf("read tombstone: %w", err)
	}
	deletedAtNs := int64(marker.AppendAtNs)
	if deletedAtNs <= 0 || deletedAtNs > now.UnixNano() {
		return nil, 0, fmt.Errorf("tombstone deletion time %d is not before %d", deletedAtNs, now.UnixNano())
	}
	return deletion, deletedAtNs, nil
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
