package storage

import (
	"sort"
	"sync"
	"time"
)

const (
	maxDeletionAgeBuckets    = 256
	minDeletionAgeBucketSize = int64(time.Minute)
)

// deletionAges tallies deleted payload bytes by deletion time, so the garbage
// check can leave out the bytes deletion retention still keeps. It holds at
// most maxDeletionAgeBuckets buckets: a full tally doubles the bucket width.
// Each bucket is dated by its newest deletion, so bytes are only ever counted
// as retained for longer than they are, never shorter.
type deletionAges struct {
	mu      sync.Mutex
	width   int64
	buckets []deletionAgeBucket
}

type deletionAgeBucket struct {
	newestNs int64
	bytes    uint64
	count    uint64
}

func (a *deletionAges) add(deletedAtNs int64, bytes uint64) {
	if deletedAtNs <= 0 || bytes == 0 {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.width == 0 {
		a.width = minDeletionAgeBucketSize
	}
	key := deletedAtNs / a.width
	i := sort.Search(len(a.buckets), func(i int) bool { return a.buckets[i].newestNs/a.width >= key })
	if i < len(a.buckets) && a.buckets[i].newestNs/a.width == key {
		a.buckets[i].bytes += bytes
		a.buckets[i].count++
		a.buckets[i].newestNs = max(a.buckets[i].newestNs, deletedAtNs)
		return
	}
	a.buckets = append(a.buckets, deletionAgeBucket{})
	copy(a.buckets[i+1:], a.buckets[i:])
	a.buckets[i] = deletionAgeBucket{newestNs: deletedAtNs, bytes: bytes, count: 1}
	for len(a.buckets) > maxDeletionAgeBuckets {
		a.widen()
	}
}

func (a *deletionAges) widen() {
	a.width *= 2
	merged := a.buckets[:1]
	for _, b := range a.buckets[1:] {
		last := &merged[len(merged)-1]
		if last.newestNs/a.width == b.newestNs/a.width {
			last.bytes += b.bytes
			last.count += b.count
			last.newestNs = b.newestNs
			continue
		}
		merged = append(merged, b)
	}
	a.buckets = merged
}

// retainedSince returns the bytes and needles deleted at or after cutoff, and
// forgets the older ones: they are reclaimable, like deletions whose time is unknown.
func (a *deletionAges) retainedSince(cutoff time.Time) (bytes, count uint64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	cutoffNs := cutoff.UnixNano()
	expired := sort.Search(len(a.buckets), func(i int) bool { return a.buckets[i].newestNs >= cutoffNs })
	a.buckets = append(a.buckets[:0], a.buckets[expired:]...)
	for _, b := range a.buckets {
		bytes += b.bytes
		count += b.count
	}
	return bytes, count
}

func (a *deletionAges) replace(other *deletionAges) {
	other.mu.Lock()
	width, buckets := other.width, append([]deletionAgeBucket(nil), other.buckets...)
	other.mu.Unlock()
	a.mu.Lock()
	a.width, a.buckets = width, buckets
	a.mu.Unlock()
}

func (a *deletionAges) reset() {
	a.mu.Lock()
	a.width, a.buckets = 0, nil
	a.mu.Unlock()
}
