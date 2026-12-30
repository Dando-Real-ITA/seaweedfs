package storage

import (
	"bytes"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/seaweedfs/seaweedfs/weed/storage/needle"
	"github.com/seaweedfs/seaweedfs/weed/storage/super_block"
	"github.com/seaweedfs/seaweedfs/weed/storage/types"
)

func TestIndexCompactionRetainsDeletedNeedles(t *testing.T) {
	for name, kind := range map[string]NeedleMapKind{
		"in-memory":   NeedleMapInMemory,
		"leveldb":     NeedleMapLevelDb,
		"leveldb-med": NeedleMapLevelDbMedium,
		"leveldb-lg":  NeedleMapLevelDbLarge,
	} {
		t.Run(name, func(t *testing.T) {
			testIndexCompactionRetainsDeletedNeedles(t, kind)
		})
	}
}

func TestCompactByVolumeDataRefusesRetention(t *testing.T) {
	dir := t.TempDir()
	v, err := NewVolume(dir, dir, "", 1, NeedleMapInMemory, &super_block.ReplicaPlacement{}, &needle.TTL{}, 0, needle.Version3, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()

	err = v.CompactByVolumeData(&CompactOptions{RetainDeletedSince: time.Now().Add(-time.Hour)})
	if err == nil || !strings.Contains(err.Error(), "does not support deletion retention") {
		t.Fatalf("CompactByVolumeData error = %v, want explicit retention refusal", err)
	}
}

func TestStoreDeletionRetentionSetsVacuumCutoff(t *testing.T) {
	now := time.Date(2026, 12, 15, 22, 0, 0, 0, time.UTC)
	store := &Store{}
	if got := store.deletionRetentionCutoff(now); !got.IsZero() {
		t.Fatalf("disabled retention cutoff = %s, want zero", got)
	}
	if err := store.SetDeletionRetention(72 * time.Hour); err != nil {
		t.Fatal(err)
	}
	if got, want := store.deletionRetentionCutoff(now), now.Add(-72*time.Hour); !got.Equal(want) {
		t.Fatalf("retention cutoff = %s, want %s", got, want)
	}
	if err := store.SetDeletionRetention(-time.Second); err == nil {
		t.Fatal("negative retention was accepted")
	}
	if got := store.DeletionRetention(); got != 72*time.Hour {
		t.Fatalf("deletion retention after rejected update = %s, want 72h", got)
	}
}

func TestStoreVacuumRetainsDeletedNeedlesForConfiguredWindow(t *testing.T) {
	dir := t.TempDir()
	v, err := NewVolume(dir, dir, "", 1, NeedleMapInMemory, &super_block.ReplicaPlacement{}, &needle.TTL{}, 0, needle.Version3, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { v.Close() })
	n := &needle.Needle{Id: 1, Cookie: 0x54f41, Data: []byte("recoverable payload")}
	n.Checksum = needle.NewCRC(n.Data)
	if _, _, _, err := v.writeNeedle2(n, true, false, false); err != nil {
		t.Fatal(err)
	}
	if _, err := v.deleteNeedle2(&needle.Needle{Id: n.Id, Cookie: n.Cookie}, false); err != nil {
		t.Fatal(err)
	}

	location := &DiskLocation{Directory: dir, IdxDirectory: dir}
	location.volumes = map[needle.VolumeId]*Volume{}
	location.volumes[1] = v
	store := &Store{Locations: []*DiskLocation{location}}
	if err := store.SetDeletionRetention(72 * time.Hour); err != nil {
		t.Fatal(err)
	}
	stubCompactionDiskFree(t, 1<<50)
	if err := store.CompactVolume(1, 0, 0, nil); err != nil {
		t.Fatalf("compact: %v", err)
	}
	if _, _, err := store.CommitCompactVolume(1); err != nil {
		t.Fatalf("commit compact: %v", err)
	}

	got := &needle.Needle{Id: n.Id}
	if _, err := v.readNeedle(got, &ReadOption{ReadDeleted: true}, nil); err != nil {
		t.Fatalf("read retained deleted needle: %v", err)
	}
	if got.Cookie != n.Cookie || !bytes.Equal(got.Data, n.Data) {
		t.Fatalf("retained needle = cookie %x, data %q; want cookie %x, data %q", got.Cookie, got.Data, n.Cookie, n.Data)
	}
}

func testIndexCompactionRetainsDeletedNeedles(t *testing.T, kind NeedleMapKind) {
	dir := t.TempDir()
	open := func(placement *super_block.ReplicaPlacement) *Volume {
		t.Helper()
		v, err := NewVolume(dir, dir, "", 1, kind, placement, &needle.TTL{}, 0, needle.Version3, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	v := open(&super_block.ReplicaPlacement{})
	defer func() { v.Close() }()

	write := func(id types.NeedleId, content string) *needle.Needle {
		t.Helper()
		n := &needle.Needle{Id: id, Cookie: 0x54f41, Data: []byte(content)}
		n.Checksum = needle.NewCRC(n.Data)
		if _, _, _, err := v.writeNeedle2(n, true, false, false); err != nil {
			t.Fatal(err)
		}
		return n
	}
	remove := func(n *needle.Needle) {
		t.Helper()
		if _, err := v.deleteNeedle2(&needle.Needle{Id: n.Id, Cookie: n.Cookie}, false); err != nil {
			t.Fatal(err)
		}
	}
	assertDeleted := func(n *needle.Needle, retained bool) {
		t.Helper()
		if _, err := v.readNeedle(&needle.Needle{Id: n.Id}, nil, nil); !errors.Is(err, ErrorDeleted) && !errors.Is(err, ErrorNotFound) {
			t.Fatalf("ordinary read of deleted %v: %v", n.Id, err)
		}
		got := &needle.Needle{Id: n.Id}
		_, err := v.readNeedle(got, &ReadOption{ReadDeleted: true}, nil)
		if !retained {
			if !errors.Is(err, ErrorNotFound) {
				t.Fatalf("expired needle %v was not reclaimed: %v", n.Id, err)
			}
		} else if err != nil || got.Cookie != n.Cookie || !bytes.Equal(got.Data, n.Data) {
			t.Fatalf("retained read of %v: data %q, cookie %x, err %v", n.Id, got.Data, got.Cookie, err)
		}
	}
	compact := func(cutoff time.Time) {
		t.Helper()
		if err := v.CompactByIndex(&CompactOptions{RetainDeletedSince: cutoff}); err != nil {
			t.Fatal(err)
		}
	}
	commit := func() {
		t.Helper()
		if err := v.CommitCompact(); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	expired := write(1, "recent payload, old tombstone")
	remove(expired)
	_, tombstoneOffset, _, err := v.nm.ReadIndexEntry(1)
	if err != nil {
		t.Fatal(err)
	}
	backdateAppendAtNs(t, v, tombstoneOffset.ToActualOffset(), 0, uint64(now.Add(-2*time.Hour).UnixNano()))
	recent := write(2, "old payload, recent tombstone")
	value, _ := v.nm.Get(recent.Id)
	backdateAppendAtNs(t, v, value.Offset.ToActualOffset(), recent.Size, uint64(now.Add(-3*time.Hour).UnixNano()))
	remove(recent)
	during := write(3, "the initial write")
	live := write(4, "unchanged")

	_, tombstoneOffset, _, err = v.nm.ReadIndexEntry(3)
	if err != nil {
		t.Fatal(err)
	}
	backdateAppendAtNs(t, v, tombstoneOffset.ToActualOffset(), 0, uint64(now.Add(-30*time.Minute).UnixNano()))
	compact(now.Add(-time.Hour))
	during = write(during.Id, "replacement written and deleted during the copy")
	remove(during)
	late := write(5, "new ID written and deleted during the copy")
	remove(late)
	lastIndexEntry := int64(v.IndexFileSize()/types.NeedleMapEntrySize) - 1
	_, tombstoneOffset, _, err = v.nm.ReadIndexEntry(lastIndexEntry)
	if err != nil {
		t.Fatal(err)
	}
	backdateAppendAtNs(t, v, tombstoneOffset.ToActualOffset(), 0, uint64(now.Add(-20*time.Minute).UnixNano()))
	commit()
	assertDeleted(expired, false)
	for _, n := range []*needle.Needle{recent, during, late} {
		assertDeleted(n, true)
	}

	levelDbPath := v.FileName(".ldb")
	v.Close()
	if kind != NeedleMapInMemory {
		if err := os.RemoveAll(levelDbPath); err != nil {
			t.Fatalf("remove leveldb to force index rebuild: %v", err)
		}
	}
	v = open(nil)
	for _, n := range []*needle.Needle{recent, during, late} {
		assertDeleted(n, true)
	}
	compact(now.Add(-time.Hour))
	commit()
	for _, n := range []*needle.Needle{recent, during, late} {
		assertDeleted(n, true)
	}

	// Advance past one deletion from each compaction path, but not the most recent deletion.
	compact(now.Add(-15 * time.Minute))
	commit()
	assertDeleted(recent, false)
	assertDeleted(late, false)
	assertDeleted(during, true)

	compact(time.Now().Add(time.Hour))
	commit()
	assertDeleted(during, false)
	got := &needle.Needle{Id: live.Id}
	if _, err := v.readNeedle(got, nil, nil); err != nil || !bytes.Equal(got.Data, live.Data) {
		t.Fatalf("live read: data %q, err %v", got.Data, err)
	}
	want := int64(v.BlockSize()) + needle.GetActualSize(live.Size, v.Version())
	if size, _, err := v.DataBackend.GetStat(); err != nil || size != want {
		t.Fatalf("data size after expiry = %d, want %d (only the live needle and superblock): %v", size, want, err)
	}
}

func TestIndexCompactionRetentionRestampsUnknownDeletionTime(t *testing.T) {
	dir := t.TempDir()
	v, err := NewVolume(dir, dir, "", 1, NeedleMapInMemory, &super_block.ReplicaPlacement{}, &needle.TTL{}, 0, needle.Version3, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()

	n := newRandomNeedle(1)
	if _, _, _, err := v.writeNeedle2(n, true, false, false); err != nil {
		t.Fatal(err)
	}
	if _, err := v.deleteNeedle2(&needle.Needle{Id: n.Id, Cookie: n.Cookie}, false); err != nil {
		t.Fatal(err)
	}
	_, offset, _, err := v.nm.ReadIndexEntry(1)
	if err != nil {
		t.Fatal(err)
	}
	backdateAppendAtNs(t, v, offset.ToActualOffset(), 0, 0)

	// An unknown deletion time must neither block compaction nor lose the data:
	// the file is kept and its window restarts from this compaction.
	beforeCompaction := time.Now()
	if err := v.CompactByIndex(&CompactOptions{retainDeletedSince: beforeCompaction.Add(-time.Hour)}); err != nil {
		t.Fatalf("compaction with an unknown deletion time: %v", err)
	}
	if err := v.CommitCompact(); err != nil {
		t.Fatalf("commit: %v", err)
	}
	got := &needle.Needle{Id: n.Id}
	if _, err := v.readNeedle(got, &ReadOption{ReadDeleted: true}, nil); err != nil || !bytes.Equal(got.Data, n.Data) {
		t.Fatalf("restamped deletion lost its data: %v", err)
	}
	if _, err := v.readNeedle(&needle.Needle{Id: n.Id}, nil, nil); !errors.Is(err, ErrorDeleted) && !errors.Is(err, ErrorNotFound) {
		t.Fatalf("restamped needle became readable: %v", err)
	}
	if level := v.reclaimableGarbageLevel(beforeCompaction.Add(-time.Hour)); level != 0 {
		t.Fatalf("restamped deletion counted as reclaimable: %f", level)
	}

	if err := v.CompactByIndex(&CompactOptions{retainDeletedSince: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if err := v.CommitCompact(); err != nil {
		t.Fatal(err)
	}
	if _, err := v.readNeedle(&needle.Needle{Id: n.Id}, &ReadOption{ReadDeleted: true}, nil); !errors.Is(err, ErrorNotFound) {
		t.Fatalf("restamped deletion never expired: %v", err)
	}
}

// Read-only-can-delete and low-disk volumes are the ones vacuum is most often
// asked to reclaim, so they must keep the window like writable ones.
func TestStoreVacuumRetainsDeletionsOnReadOnlyVolumes(t *testing.T) {
	for _, mode := range []string{"read-only-can-delete", "disk-space-low"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			store := newSingleDirStore(t, dir)
			const vid = needle.VolumeId(7)
			if err := store.AddVolume(vid, "", NeedleMapInMemory, "000", "", 0, needle.Version3, 0, types.HardDriveType, 0); err != nil {
				t.Fatal(err)
			}
			if err := store.SetDeletionRetention(72 * time.Hour); err != nil {
				t.Fatal(err)
			}
			stubCompactionDiskFree(t, 1<<50)
			var needles []*needle.Needle
			for i := uint64(1); i <= 4; i++ {
				n := newRandomNeedle(i)
				if _, err := store.WriteVolumeNeedle(vid, n, true, false); err != nil {
					t.Fatal(err)
				}
				needles = append(needles, n)
			}
			if mode == "disk-space-low" {
				store.Locations[0].isDiskSpaceLow.Store(true)
			} else if err := store.MarkVolumeReadonly(vid, true, false); err != nil {
				t.Fatal(err)
			}
			if !store.GetVolume(vid).IsReadOnly() {
				t.Fatal("precondition: the volume is read-only")
			}
			remove := func(n *needle.Needle) {
				t.Helper()
				if _, err := store.DeleteVolumeNeedle(vid, &needle.Needle{Id: n.Id, Cookie: n.Cookie}, false); err != nil {
					t.Fatal(err)
				}
			}
			// One deletion before each copy and one while it runs; after the
			// first commit a marked volume reloads into a sorted index.
			remove(needles[0])
			for _, during := range needles[1:3] {
				if err := store.CompactVolume(vid, 0, 0, nil); err != nil {
					t.Fatalf("compact: %v", err)
				}
				remove(during)
				if _, _, err := store.CommitCompactVolume(vid); err != nil {
					t.Fatalf("commit: %v", err)
				}
			}
			if _, count := store.GetVolume(vid).deletionAges.retainedSince(time.Now().Add(-time.Hour)); count != 3 {
				t.Fatalf("retained deletions tallied = %d, want 3", count)
			}
			// A copy made while a deletion lands leaves a duplicate payload,
			// which the next vacuum reclaims; then nothing reclaimable remains.
			compactAndCommit := func() {
				t.Helper()
				if err := store.CompactVolume(vid, 0, 0, nil); err != nil {
					t.Fatalf("compact: %v", err)
				}
				if _, _, err := store.CommitCompactVolume(vid); err != nil {
					t.Fatalf("commit: %v", err)
				}
			}
			compactAndCommit()
			if ratio, _, _, err := store.CheckCompactVolume(vid); err != nil || ratio != 0 {
				t.Fatalf("garbage inside the window = %f, %v; want 0", ratio, err)
			}
			settled, _, _ := store.GetVolume(vid).FileStat()
			compactAndCommit()
			if size, _, _ := store.GetVolume(vid).FileStat(); size != settled {
				t.Fatalf("a vacuum with nothing reclaimable changed the volume from %d to %d bytes", settled, size)
			}
			store.Close()

			// The mark is not persisted, so the reopened volume is writable
			// and indexes the kept deletions from its .idx.
			store = newSingleDirStore(t, dir)
			defer store.Close()
			v := store.GetVolume(vid)
			for _, n := range needles[:3] {
				got := &needle.Needle{Id: n.Id}
				if _, err := v.readNeedle(got, &ReadOption{ReadDeleted: true}, nil); err != nil || !bytes.Equal(got.Data, n.Data) {
					t.Fatalf("deleted needle %v was not retained: %v", n.Id, err)
				}
			}
			got := &needle.Needle{Id: needles[3].Id}
			if _, err := v.readNeedle(got, nil, nil); err != nil || !bytes.Equal(got.Data, needles[3].Data) {
				t.Fatalf("live needle: %v", err)
			}
		})
	}
}

func TestReclaimableGarbageLevelExcludesRetainedDeletions(t *testing.T) {
	dir := t.TempDir()
	v, err := NewVolume(dir, dir, "", 1, NeedleMapInMemory, &super_block.ReplicaPlacement{}, &needle.TTL{}, 0, needle.Version3, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	var deleted *needle.Needle
	for id := uint64(1); id <= 2; id++ {
		n := newRandomNeedle(id)
		if _, _, _, err := v.writeNeedle2(n, true, false, false); err != nil {
			t.Fatal(err)
		}
		if deleted == nil {
			deleted = n
		}
	}
	if _, err := v.deleteNeedle2(&needle.Needle{Id: deleted.Id, Cookie: deleted.Cookie}, false); err != nil {
		t.Fatal(err)
	}
	if v.garbageLevel() == 0 {
		t.Fatal("deletion produced no garbage")
	}
	if level := v.reclaimableGarbageLevel(time.Now().Add(-time.Hour)); level != 0 {
		t.Fatalf("garbage inside the window = %f, want 0", level)
	}
	if level := v.reclaimableGarbageLevel(time.Now().Add(time.Hour)); level != v.garbageLevel() {
		t.Fatalf("garbage past the window = %f, want %f", level, v.garbageLevel())
	}
	if level := v.reclaimableGarbageLevel(time.Time{}); level != v.garbageLevel() {
		t.Fatalf("garbage without retention = %f, want %f", level, v.garbageLevel())
	}
}

func TestDeletionAgesBucketsAndPrunes(t *testing.T) {
	var ages deletionAges
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 4*maxDeletionAgeBuckets; i++ {
		ages.add(base.Add(time.Duration(i)*time.Minute).UnixNano(), 1)
	}
	ages.add(0, 100)
	ages.add(base.UnixNano(), 0)
	if got, count := ages.retainedSince(base.Add(-time.Minute)); got != 4*maxDeletionAgeBuckets || count != 4*maxDeletionAgeBuckets {
		t.Fatalf("total retained = %d bytes in %d needles, want %d of each", got, count, 4*maxDeletionAgeBuckets)
	}
	if n := len(ages.buckets); n > maxDeletionAgeBuckets {
		t.Fatalf("%d buckets exceed the cap %d", n, maxDeletionAgeBuckets)
	}
	// Buckets are dated by their newest deletion, so a cutoff may only
	// over-count what is still retained, never under-count it.
	half := base.Add(2 * maxDeletionAgeBuckets * time.Minute)
	if got, _ := ages.retainedSince(half); got < 2*maxDeletionAgeBuckets {
		t.Fatalf("retained since half = %d, want at least %d", got, 2*maxDeletionAgeBuckets)
	}
	if got, _ := ages.retainedSince(base.Add(time.Duration(4*maxDeletionAgeBuckets) * time.Minute)); got != 0 {
		t.Fatalf("retained past the newest deletion = %d, want 0", got)
	}
}
