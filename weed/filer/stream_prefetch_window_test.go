package filer

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/seaweedfs/seaweedfs/weed/pb/filer_pb"
	"github.com/seaweedfs/seaweedfs/weed/util/chunk_cache"
	util_http "github.com/seaweedfs/seaweedfs/weed/util/http"
)

// prefetchVolume serves chunks after a delay and records how many requests
// were in flight at once and how many each chunk got.
type prefetchVolume struct {
	*httptest.Server
	inFlight, maxInFlight atomic.Int32
	mu                    sync.Mutex
	requests              map[string]int
}

func newPrefetchVolume(t *testing.T, data map[string][]byte, delay time.Duration) *prefetchVolume {
	v := &prefetchVolume{requests: make(map[string]int)}
	v.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := v.inFlight.Add(1)
		defer v.inFlight.Add(-1)
		for {
			old := v.maxInFlight.Load()
			if n <= old || v.maxInFlight.CompareAndSwap(old, n) {
				break
			}
		}
		fid := strings.TrimPrefix(r.URL.Path, "/")
		v.mu.Lock()
		v.requests[fid]++
		v.mu.Unlock()
		time.Sleep(delay)
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(data[fid]))
	}))
	t.Cleanup(v.Close)
	return v
}

func prefetchTestChunks(v *prefetchVolume, data map[string][]byte, count, size int) ([]*filer_pb.FileChunk, []byte, *testMasterClient) {
	chunks := make([]*filer_pb.FileChunk, count)
	urls := make(map[string][]string, count)
	var whole []byte
	for i := range chunks {
		fid := fmt.Sprintf("1,%x", i+1)
		payload := make([]byte, size)
		rand.Read(payload)
		data[fid] = payload
		whole = append(whole, payload...)
		chunks[i] = &filer_pb.FileChunk{FileId: fid, Offset: int64(i * size), Size: uint64(size), ModifiedTsNs: int64(i + 1)}
		urls[fid] = []string{v.URL + "/" + fid}
	}
	return chunks, whole, &testMasterClient{urls: urls}
}

func TestStreamPrefetchWindow(t *testing.T) {
	util_http.InitGlobalHttpClient()
	for _, tc := range []struct {
		name       string
		ahead      int
		bytesAhead int64
		want       int32
	}{
		{name: "overlaps", ahead: StreamPrefetchAhead, bytesAhead: streamPrefetchMaxBytesAhead, want: StreamPrefetchAhead},
		{name: "sequential", ahead: 1, bytesAhead: streamPrefetchMaxBytesAhead, want: 1},
		// each view is larger than the bytes a read may wait behind
		{name: "bytes ahead", ahead: StreamPrefetchAhead, bytesAhead: 4 << 10, want: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := streamPrefetchMaxBytesAhead
			streamPrefetchMaxBytesAhead = tc.bytesAhead
			t.Cleanup(func() { streamPrefetchMaxBytesAhead = old })
			data := make(map[string][]byte)
			v := newPrefetchVolume(t, data, 40*time.Millisecond)
			chunks, whole, master := prefetchTestChunks(v, data, 8, 8<<10)
			stream, err := PrepareStreamContentWithPrefetch(t.Context(), master, noopJwt, chunks, 0, int64(len(whole)), 0, tc.ahead)
			if err != nil {
				t.Fatal(err)
			}
			var got bytes.Buffer
			if err := stream(&got); err != nil || !bytes.Equal(got.Bytes(), whole) {
				t.Fatalf("bytes=%d err=%v", got.Len(), err)
			}
			if max := v.maxInFlight.Load(); max != tc.want {
				t.Fatalf("at most %d chunk reads were in flight, want %d", max, tc.want)
			}
		})
	}
}

// The download cache's fallback without a cache is what filer and S3 GETs use.
func TestStreamWithoutCachePrefetches(t *testing.T) {
	util_http.InitGlobalHttpClient()
	data := make(map[string][]byte)
	v := newPrefetchVolume(t, data, 40*time.Millisecond)
	chunks, whole, master := prefetchTestChunks(v, data, 8, 8<<10)
	stream, err := PrepareStreamContentWithCache(t.Context(), master, noopJwt, chunks, 0, int64(len(whole)), 0)
	if err != nil {
		t.Fatal(err)
	}
	var got bytes.Buffer
	if err := stream(&got); err != nil || !bytes.Equal(got.Bytes(), whole) {
		t.Fatalf("bytes=%d err=%v", got.Len(), err)
	}
	if max := v.maxInFlight.Load(); max < 2 {
		t.Fatalf("at most %d chunk reads were in flight", max)
	}
}

func TestStreamPrefetchesChunksTheCacheCannotHold(t *testing.T) {
	util_http.InitGlobalHttpClient()
	data := make(map[string][]byte)
	v := newPrefetchVolume(t, data, 40*time.Millisecond)
	// Largest tier has two 8 MiB segments: fewer than four 3 MiB chunks fit.
	chunks, whole, master := prefetchTestChunks(v, data, 6, 3<<20)
	cache := chunk_cache.NewTieredChunkCache(16<<20, t.TempDir(), 32, 1024*1024, nil)
	defer cache.Shutdown()
	stream, err := PrepareStreamContentWithCache(t.Context(), master, noopJwt, chunks, 0, int64(len(whole)), 0, &DownloadCache{Cache: cache})
	if err != nil {
		t.Fatal(err)
	}
	var got bytes.Buffer
	if err := stream(&got); err != nil || !bytes.Equal(got.Bytes(), whole) {
		t.Fatalf("bytes=%d err=%v", got.Len(), err)
	}
	if max := v.maxInFlight.Load(); max < 2 || max > StreamPrefetchAhead {
		t.Fatalf("at most %d chunk reads were in flight", max)
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	for fid, n := range v.requests {
		if n != 1 {
			t.Fatalf("%s was read %d times", fid, n)
		}
	}
}

// A read waiting on its pipe for the stream to catch up is not a location
// gone quiet, so it is not hedged. A view waits 120ms to 360ms behind the
// ones before it, well past the delays, which leave room for -race scheduling.
func TestStreamPrefetchWaitingIsNotHedged(t *testing.T) {
	util_http.InitGlobalHttpClient()
	shortenStreamHedgeDelays(t, 60*time.Millisecond, 30*time.Millisecond)
	// a full budget, so that a hedge the stream should not send is sent
	for range 100 {
		util_http.EarnChunkReadHedge()
	}
	data := make(map[string][]byte)
	v := newPrefetchVolume(t, data, 0)
	chunks, whole, master := prefetchTestChunks(v, data, 6, 512<<10)
	stream, err := PrepareStreamContentWithPrefetch(t.Context(), master, noopJwt, chunks, 0, int64(len(whole)), 0, StreamPrefetchAhead)
	if err != nil {
		t.Fatal(err)
	}
	w := &slowWriter{delay: 60 * time.Millisecond}
	if err := stream(w); err != nil || !bytes.Equal(w.out.Bytes(), whole) {
		t.Fatalf("bytes=%d err=%v", w.out.Len(), err)
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	for fid, n := range v.requests {
		if n != 1 {
			t.Fatalf("%s was read %d times", fid, n)
		}
	}
}

var errClientGone = errors.New("client gone")

type failingWriter struct{ left int }

func (w *failingWriter) Write(p []byte) (int, error) {
	if len(p) > w.left {
		n := w.left
		w.left = 0
		return n, errClientGone
	}
	w.left -= len(p)
	return len(p), nil
}

// A client that goes away stops the reads started early, and the stream
// returns its error rather than a volume server's.
func TestStreamPrefetchStopsWhenWriterFails(t *testing.T) {
	util_http.InitGlobalHttpClient()
	data := make(map[string][]byte)
	v := newPrefetchVolume(t, data, 0)
	chunks, whole, master := prefetchTestChunks(v, data, 8, 64<<10)
	stream, err := PrepareStreamContentWithPrefetch(t.Context(), master, noopJwt, chunks, 0, int64(len(whole)), 0, StreamPrefetchAhead)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- stream(&failingWriter{left: 100 << 10}) }()
	select {
	case err := <-done:
		if !errors.Is(err, errClientGone) {
			t.Fatalf("err=%v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("stream did not return after its writer failed")
	}
	var total int
	v.mu.Lock()
	for _, n := range v.requests {
		total += n
	}
	v.mu.Unlock()
	if total > StreamPrefetchAhead+1 {
		t.Fatalf("%d chunks were requested after the writer failed on the second", total)
	}
}
