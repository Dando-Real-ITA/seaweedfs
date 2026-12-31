package filer

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/seaweedfs/seaweedfs/weed/pb/filer_pb"
	"github.com/seaweedfs/seaweedfs/weed/util"
	"github.com/seaweedfs/seaweedfs/weed/util/chunk_cache"
	util_http "github.com/seaweedfs/seaweedfs/weed/util/http"
)

// countingVolume serves chunks and counts whole requests per file id; a
// handler blocks requests for fids in hold until the hold channel closes.
type countingVolume struct {
	*httptest.Server
	mu       sync.Mutex
	requests map[string]int
}

func newCountingVolume(t *testing.T, data map[string][]byte, hold map[string]chan struct{}) *countingVolume {
	v := &countingVolume{requests: make(map[string]int)}
	v.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fid := strings.TrimPrefix(r.URL.Path, "/")
		v.mu.Lock()
		v.requests[fid]++
		v.mu.Unlock()
		if ch, ok := hold[fid]; ok {
			<-ch
		}
		payload, ok := data[fid]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprint(len(payload)))
		_, _ = w.Write(payload)
	}))
	t.Cleanup(v.Close)
	return v
}

func (v *countingVolume) count(fid string) int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.requests[fid]
}

func (v *countingVolume) lookup(fids ...string) *testMasterClient {
	urls := make(map[string][]string)
	for _, fid := range fids {
		urls[fid] = []string{v.URL + "/" + fid}
	}
	return &testMasterClient{urls: urls}
}

// A reader needing a chunk whose fill is only queued behind a busy worker
// starts that fill itself instead of waiting for the worker.
func TestDownloadCacheReaderClaimsQueuedFill(t *testing.T) {
	util_http.InitGlobalHttpClient()
	const busy, queued = "1,0000000100000001", "1,0000000200000001"
	release := make(chan struct{})
	vol := newCountingVolume(t, map[string][]byte{busy: []byte("busy-chunk"), queued: []byte("0123456789")},
		map[string]chan struct{}{busy: release})
	defer close(release)
	cache := chunk_cache.NewTieredChunkCache(16<<20, t.TempDir(), 32, 1024*1024, nil)
	defer cache.Shutdown()
	dc := &DownloadCache{Cache: cache, FillConcurrency: 1, FillQueueSize: 4}
	defer dc.Close()
	master := vol.lookup(busy, queued)
	src := ChunkSource{LookupFn: master.GetLookupFileIdFunction(), JwtFunc: noopJwt}

	if !dc.TryFillAsync(&ChunkView{FileId: busy, ChunkSize: 10}, nil, src) {
		t.Fatal("busy fill not queued")
	}
	for deadline := time.Now().Add(3 * time.Second); vol.count(busy) == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("busy fill did not start")
		}
	}
	cv := &ChunkView{FileId: queued, ChunkSize: 10}
	if !dc.TryFillAsync(cv, nil, src) {
		t.Fatal("second fill not queued")
	}
	if !dc.awaitFill(t.Context(), cv, nil, src, false, 3*time.Second) {
		t.Fatal("queued fill was not claimed")
	}
	if !cache.HasChunk(queued, 10) || vol.count(queued) != 1 {
		t.Fatalf("cached=%v requests=%d", cache.HasChunk(queued, 10), vol.count(queued))
	}
}

// Streaming a file queues the following chunks, and each one is downloaded
// once: the stream waits for the pending prefetch instead of fetching again.
func TestDownloadCacheStreamPrefetchesFollowingChunks(t *testing.T) {
	util_http.InitGlobalHttpClient()
	fids := []string{"1,0000000100000001", "1,0000000200000001", "1,0000000300000001"}
	data := make(map[string][]byte)
	var chunks []*filer_pb.FileChunk
	var want []byte
	for i, fid := range fids {
		payload := []byte(fmt.Sprintf("chunk-%04d", i))
		data[fid] = payload
		want = append(want, payload...)
		chunks = append(chunks, &filer_pb.FileChunk{FileId: fid, Offset: int64(i * 10), Size: 10, ModifiedTsNs: int64(i + 1)})
	}
	vol := newCountingVolume(t, data, nil)
	master := vol.lookup(fids...)
	cache := chunk_cache.NewTieredChunkCache(16<<20, t.TempDir(), 32, 1024*1024, nil)
	defer cache.Shutdown()
	dc := &DownloadCache{Cache: cache, PrefetchCount: 2}
	defer dc.Close()

	read := func() string {
		t.Helper()
		stream, err := PrepareStreamContentWithCache(t.Context(), master, noopJwt, chunks, 0, int64(len(want)), 0, dc)
		if err != nil {
			t.Fatal(err)
		}
		var got bytes.Buffer
		if err := stream(&got); err != nil {
			t.Fatal(err)
		}
		return got.String()
	}
	if got := read(); got != string(want) {
		t.Fatalf("first read=%q", got)
	}
	for deadline := time.Now().Add(3 * time.Second); !cache.HasChunk(fids[0], 10); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("first chunk not retained")
		}
	}
	for _, fid := range fids[1:] {
		if !cache.HasChunk(fid, 10) || vol.count(fid) != 1 {
			t.Fatalf("prefetched %s: cached=%v requests=%d", fid, cache.HasChunk(fid, 10), vol.count(fid))
		}
	}
	if got := read(); got != string(want) {
		t.Fatalf("cached read=%q", got)
	}
	for _, fid := range fids {
		if n := vol.count(fid); n > 2 || (fid != fids[0] && n != 1) {
			t.Fatalf("%s requested %d times", fid, n)
		}
	}
}

// Encrypted chunks are retained decrypted, so a later read is served from
// the cache without the volume.
func TestDownloadCacheRetainsEncryptedChunkDecrypted(t *testing.T) {
	util_http.InitGlobalHttpClient()
	const fid = "1,0000000100000001"
	plain := []byte("secret-0123456789")
	key := util.GenCipherKey()
	sealed, err := util.Encrypt(plain, key)
	if err != nil {
		t.Fatal(err)
	}
	vol := newCountingVolume(t, map[string][]byte{fid: sealed}, nil)
	master := vol.lookup(fid)
	cache := chunk_cache.NewTieredChunkCache(16<<20, t.TempDir(), 32, 1024*1024, nil)
	defer cache.Shutdown()
	dc := &DownloadCache{Cache: cache}
	defer dc.Close()
	chunks := []*filer_pb.FileChunk{{FileId: fid, Size: uint64(len(plain)), CipherKey: key}}

	read := func(offset, size int64) string {
		t.Helper()
		stream, err := PrepareStreamContentWithCache(t.Context(), master, noopJwt, chunks, offset, size, 0, dc)
		if err != nil {
			t.Fatal(err)
		}
		var got bytes.Buffer
		if err := stream(&got); err != nil {
			t.Fatal(err)
		}
		return got.String()
	}
	if got := read(0, int64(len(plain))); got != string(plain) {
		t.Fatalf("first read=%q", got)
	}
	for deadline := time.Now().Add(3 * time.Second); !cache.HasChunk(fid, int64(len(plain))); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("encrypted chunk not retained")
		}
	}
	before := vol.count(fid)
	if got := read(7, 4); got != "0123" || vol.count(fid) != before {
		t.Fatalf("cached range=%q requests=%d before=%d", got, vol.count(fid), before)
	}
}

// ChunkReadAt with a download cache, as mount and WebDAV use it, fetches each
// chunk once however many concurrent sequential readers and prefetches want
// it, and keeps retained chunks out of the in-memory downloaders.
func TestChunkReadAtWithDownloadCacheFetchesEachChunkOnce(t *testing.T) {
	util_http.InitGlobalHttpClient()
	const chunkSize, chunkCount, readers = 1024, 6, 4
	data := make(map[string][]byte)
	var fids []string
	var want []byte
	for i := 0; i < chunkCount; i++ {
		fid := fmt.Sprintf("1,%08x00000001", i+1)
		payload := bytes.Repeat([]byte{byte('a' + i)}, chunkSize)
		data[fid] = payload
		fids = append(fids, fid)
		want = append(want, payload...)
	}
	vol := newCountingVolume(t, data, nil)
	master := vol.lookup(fids...)
	cache := chunk_cache.NewTieredChunkCache(16<<20, t.TempDir(), 32, 1024*1024, nil)
	defer cache.Shutdown()
	dc := &DownloadCache{Cache: cache}
	defer dc.Close()
	rc := NewReaderCache(32, cache, master.GetLookupFileIdFunction(), master)
	rc.SetDownloadCache(dc)
	defer rc.destroy()

	newViews := func() *IntervalList[*ChunkView] {
		views := NewIntervalList[*ChunkView]()
		for i, fid := range fids {
			views.AppendInterval(&Interval[*ChunkView]{
				StartOffset: int64(i * chunkSize),
				StopOffset:  int64((i + 1) * chunkSize),
				Value:       &ChunkView{FileId: fid, ViewSize: chunkSize, ViewOffset: int64(i * chunkSize), ChunkSize: chunkSize},
			})
		}
		return views
	}

	var wg sync.WaitGroup
	var failed atomic.Bool
	for r := 0; r < readers; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			reader := NewChunkReaderAtFromClient(context.Background(), rc, newViews(), int64(len(want)), DefaultPrefetchCount)
			defer reader.ReleaseStream()
			got := make([]byte, len(want))
			for off := 0; off < len(want); off += 256 {
				if n, err := reader.ReadAt(got[off:off+256], int64(off)); n != 256 || (err != nil && off+256 < len(want)) {
					t.Errorf("ReadAt(%d)=%d, %v", off, n, err)
					failed.Store(true)
					return
				}
			}
			if !bytes.Equal(got, want) {
				t.Error("read data differs")
				failed.Store(true)
			}
		}()
	}
	wg.Wait()
	if failed.Load() {
		t.FailNow()
	}
	for _, fid := range fids {
		if n := vol.count(fid); n != 1 {
			t.Errorf("%s requested %d times, want 1", fid, n)
		}
	}
	rc.Lock()
	downloaders := len(rc.downloaders)
	rc.Unlock()
	if downloaders != 0 {
		t.Fatalf("%d in-memory downloaders for retained chunks", downloaders)
	}
}

// A ChunkReadAt reader of a ciphered chunk, which cannot be range-fetched,
// waits for a stuck fill only up to FillWait and then fetches the chunk itself.
func TestChunkReadAtCipheredChunkFillWaitIsBounded(t *testing.T) {
	util_http.InitGlobalHttpClient()
	const fid = "1,0000000100000001"
	plain := []byte("secret-0123456789")
	key := util.GenCipherKey()
	sealed, err := util.Encrypt(plain, key)
	if err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int32
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			<-release
		}
		_, _ = w.Write(sealed)
	}))
	defer srv.Close()
	defer close(release) // before srv.Close, which waits for the held handler
	master := &testMasterClient{urls: map[string][]string{fid: {srv.URL + "/" + fid}}}
	cache := chunk_cache.NewTieredChunkCache(16<<20, t.TempDir(), 32, 1024*1024, nil)
	defer cache.Shutdown()
	dc := &DownloadCache{Cache: cache, FillWait: 50 * time.Millisecond}
	defer dc.Close()
	rc := NewReaderCache(32, cache, master.GetLookupFileIdFunction(), master)
	rc.SetDownloadCache(dc)
	defer rc.destroy()

	views := NewIntervalList[*ChunkView]()
	views.AppendInterval(&Interval[*ChunkView]{
		StopOffset: int64(len(plain)),
		Value:      &ChunkView{FileId: fid, ViewSize: uint64(len(plain)), ChunkSize: uint64(len(plain)), CipherKey: key},
	})
	reader := NewChunkReaderAtFromClient(context.Background(), rc, views, int64(len(plain)), 0)
	defer reader.ReleaseStream()

	done := make(chan error, 1)
	got := make([]byte, len(plain))
	go func() {
		_, err := reader.ReadAt(got, 0)
		done <- err
	}()
	select {
	case err := <-done:
		if (err != nil && err != io.EOF) || !bytes.Equal(got, plain) {
			t.Fatalf("read=%q err=%v", got, err)
		}
	case <-time.After(time.Second):
		t.Fatal("ciphered read waited past FillWait for a stuck fill")
	}
}
