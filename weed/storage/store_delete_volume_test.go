package storage

import (
	"errors"
	"testing"
	"time"

	"github.com/seaweedfs/seaweedfs/weed/storage/needle"
	"github.com/seaweedfs/seaweedfs/weed/storage/types"
)

func TestDeleteVolumeErrorsAreInspectable(t *testing.T) {
	store := newTestStore(t, 1)
	mountCollectionVolume(t, store.Locations[0], 5, "")
	n := &needle.Needle{Id: types.Uint64ToNeedleId(1), Data: []byte("keep")}
	if _, err := store.WriteVolumeNeedle(5, n, false, false); err != nil {
		t.Fatal(err)
	}

	err := store.DeleteVolume(5, true, false, false)
	if !errors.Is(err, ErrVolumeNotEmpty) {
		t.Fatalf("only-empty delete of a non-empty volume = %v, want ErrVolumeNotEmpty", err)
	}
	if _, found := store.Locations[0].FindVolume(5); !found {
		t.Fatal("refused delete removed the volume")
	}

	err = store.DeleteVolume(99, false, false, false)
	if !errors.Is(err, ErrVolumeNotFound) {
		t.Fatalf("delete of an absent volume = %v, want ErrVolumeNotFound", err)
	}

	if err := store.DeleteVolume(5, false, false, false); err != nil {
		t.Fatalf("forced delete: %v", err)
	}
}

func TestDeleteVolumeOnlyGarbage(t *testing.T) {
	store := newTestStore(t, 1)
	mountCollectionVolume(t, store.Locations[0], 5, "")
	n := &needle.Needle{Id: types.Uint64ToNeedleId(1), Data: []byte("keep")}
	if _, err := store.WriteVolumeNeedle(5, n, false, false); err != nil {
		t.Fatal(err)
	}

	// A live needle refuses, and the volume stays mounted.
	err := store.DeleteVolume(5, false, true, false)
	if !errors.Is(err, ErrVolumeNotEmpty) {
		t.Fatalf("only-garbage delete of a live volume = %v, want ErrVolumeNotEmpty", err)
	}
	if _, found := store.Locations[0].FindVolume(5); !found {
		t.Fatal("refused delete removed the volume")
	}

	if _, err := store.DeleteVolumeNeedle(5, n, false); err != nil {
		t.Fatal(err)
	}
	// The shell sends both flags so a pre-upgrade server still refuses; either
	// check passing must suffice here.
	if err := store.DeleteVolume(5, true, true, false); err != nil {
		t.Fatalf("delete of a fully deleted volume: %v", err)
	}
	if _, found := store.Locations[0].FindVolume(5); found {
		t.Fatal("fully deleted volume survived")
	}
}

func TestDeleteVolumeOnlyGarbageRespectsDeletionRetention(t *testing.T) {
	for _, tc := range []struct {
		name          string
		deletionAge   time.Duration
		retention     time.Duration
		damagePayload bool
		wantRetain    bool
	}{
		{name: "retained after restart", deletionAge: time.Minute, retention: time.Hour, wantRetain: true},
		{name: "expired", deletionAge: 2 * time.Hour, retention: time.Hour},
		// Compaction drops a payload it cannot read back and never reads an
		// expired one, so neither may block the delete.
		{name: "retained damaged payload", deletionAge: time.Minute, retention: time.Hour, damagePayload: true, wantRetain: true},
		{name: "expired damaged payload", deletionAge: 2 * time.Hour, retention: time.Hour, damagePayload: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newTestStore(t, 1)
			mountCollectionVolume(t, store.Locations[0], 5, "")
			if err := store.SetDeletionRetention(tc.retention); err != nil {
				t.Fatal(err)
			}
			n := &needle.Needle{Id: types.Uint64ToNeedleId(1), Data: []byte("recoverable")}
			if _, err := store.WriteVolumeNeedle(5, n, false, false); err != nil {
				t.Fatal(err)
			}
			if _, err := store.DeleteVolumeNeedle(5, n, false); err != nil {
				t.Fatal(err)
			}
			v := store.Locations[0].volumes[5]
			_, tombstoneOffset, _, err := v.nm.ReadIndexEntry(int64(v.nm.IndexFileSize()/types.NeedleMapEntrySize) - 1)
			if err != nil {
				t.Fatal(err)
			}
			backdateAppendAtNs(t, v, tombstoneOffset.ToActualOffset(), 0, uint64(time.Now().Add(-tc.deletionAge).UnixNano()))
			if tc.damagePayload {
				_, payloadOffset, _, err := v.nm.ReadIndexEntry(int64(v.nm.IndexFileSize()/types.NeedleMapEntrySize) - 2)
				if err != nil {
					t.Fatal(err)
				}
				// Overwrite the needle id in the payload header.
				if _, err := v.DataBackend.WriteAt([]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}, payloadOffset.ToActualOffset()+types.CookieSize); err != nil {
					t.Fatal(err)
				}
			}
			// Simulate a volume loaded after restart, where this in-memory tally
			// has not yet been rebuilt by a vacuum.
			v.deletionAges.reset()

			err = store.DeleteVolume(5, true, true, false)
			if tc.wantRetain {
				if !errors.Is(err, ErrVolumeHasRetainedDeletions) {
					t.Fatalf("delete with retained data = %v, want ErrVolumeHasRetainedDeletions", err)
				}
				if _, found := store.Locations[0].FindVolume(5); !found {
					t.Fatal("retained volume was deleted")
				}
				return
			}
			if err != nil {
				t.Fatalf("delete after retention expiry: %v", err)
			}
		})
	}
}
