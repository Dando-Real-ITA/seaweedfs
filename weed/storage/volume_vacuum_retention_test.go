package storage

import (
	"bytes"
	"errors"
	"os"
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
		if err := v.CompactByIndex(&CompactOptions{retainDeletedSince: cutoff}); err != nil {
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

func TestIndexCompactionRetentionRefusesUnknownDeletionTime(t *testing.T) {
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

	opts := &CompactOptions{retainDeletedSince: time.Now().Add(-time.Hour)}
	if err := v.CompactByIndex(opts); err != nil {
		t.Fatal(err)
	}
	backdateAppendAtNs(t, v, offset.ToActualOffset(), 0, 0)
	if err := v.CompactByIndex(opts); err == nil {
		t.Fatal("compaction succeeded without a valid deletion time")
	}
	if err := v.CommitCompact(); err == nil {
		t.Fatal("commit succeeded after a failed retained compaction")
	}
	got := &needle.Needle{Id: n.Id}
	if _, err := v.readNeedle(got, &ReadOption{ReadDeleted: true}, nil); err != nil || !bytes.Equal(got.Data, n.Data) {
		t.Fatalf("failed compaction lost deleted data: %v", err)
	}
}
