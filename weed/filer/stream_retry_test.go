package filer

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	util_http "github.com/seaweedfs/seaweedfs/weed/util/http"
)

func TestChunkFetchRetriesSingleVolume(t *testing.T) {
	util_http.InitGlobalHttpClient()
	for _, failure := range []string{"short", "truncated", "server error"} {
		t.Run(failure, func(t *testing.T) {
			var attempts atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if attempts.Add(1) == 1 {
					switch failure {
					case "server error":
						http.Error(w, "temporary failure", http.StatusServiceUnavailable)
					case "truncated":
						w.Header().Set("Content-Length", "10")
						_, _ = io.WriteString(w, "012")
					default:
						_, _ = io.WriteString(w, "012")
					}
					return
				}
				serveRange(w, r, "0123456789")
			}))
			defer srv.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
			defer cancel()
			var output bytes.Buffer
			n, err := retriedStreamFetchChunkData(ctx, &output, []string{srv.URL}, func() string { return "" }, nil, false, true, 0, 10, nil)
			if err != nil || n != 10 || attempts.Load() != 2 {
				t.Fatalf("written=%d attempts=%d err=%v", n, attempts.Load(), err)
			}
			if output.String() != "0123456789" {
				t.Fatalf("duplicate or failed-attempt bytes: %q", output.String())
			}
		})
	}
}

func TestChunkFetchCancellationDuringBackoff(t *testing.T) {
	util_http.InitGlobalHttpClient()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		http.Error(w, "temporary", http.StatusServiceUnavailable)
		cancel()
	}))
	defer srv.Close()
	_, err := retriedStreamFetchChunkData(ctx, io.Discard, []string{srv.URL}, func() string { return "" }, nil, false, true, 0, 10, nil)
	if !errors.Is(err, context.Canceled) || attempts.Load() != 1 {
		t.Fatalf("attempts=%d err=%v", attempts.Load(), err)
	}
}

func TestChunkFetchDestinationFailureDoesNotRetry(t *testing.T) {
	util_http.InitGlobalHttpClient()
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		_, _ = io.WriteString(w, "0123456789")
	}))
	defer srv.Close()
	_, err := retriedStreamFetchChunkData(t.Context(), &failOnWrite{}, []string{srv.URL}, func() string { return "" }, nil, false, true, 0, 10, nil)
	if !isChunkWriteError(err) || attempts.Load() != 1 {
		t.Fatalf("attempts=%d err=%v", attempts.Load(), err)
	}
}

func TestChunkFetchRetriesReplicaBeforeBackoff(t *testing.T) {
	util_http.InitGlobalHttpClient()
	var first, second atomic.Int32
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		first.Add(1)
		_, _ = io.WriteString(w, "012")
	}))
	defer bad.Close()
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		second.Add(1)
		serveRange(w, r, "0123456789")
	}))
	defer good.Close()
	var output bytes.Buffer
	n, err := retriedStreamFetchChunkData(t.Context(), &output, []string{bad.URL, good.URL}, func() string { return "" }, nil, false, true, 0, 10, nil)
	if err != nil || n != 10 || output.String() != "0123456789" || first.Load() != 1 || second.Load() != 1 {
		t.Fatalf("written=%d body=%q requests=%d/%d err=%v", n, output.String(), first.Load(), second.Load(), err)
	}
}

func serveRange(w http.ResponseWriter, r *http.Request, data string) {
	http.ServeContent(w, r, "", time.Time{}, strings.NewReader(data))
}

func shortenStreamHedgeDelays(t *testing.T, answer, stall time.Duration) {
	oldAnswer, oldStall := streamHedgeAnswerDelay, streamHedgeStallDelay
	streamHedgeAnswerDelay, streamHedgeStallDelay = answer, stall
	t.Cleanup(func() { streamHedgeAnswerDelay, streamHedgeStallDelay = oldAnswer, oldStall })
}

func TestChunkFetchResumesLiveStreamFromWrittenOffset(t *testing.T) {
	util_http.InitGlobalHttpClient()
	for _, tc := range []struct {
		name        string
		isFullChunk bool
		wantRange   string
	}{
		// a range is checked before it is sent, so the rest of it is enough
		{"range", false, "bytes=3-9"},
		// a whole chunk may break off over a bad checksum: read it again whole
		{"whole chunk", true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var attempts atomic.Int32
			var resumeRange atomic.Value
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if attempts.Add(1) == 1 {
					w.Header().Set("Content-Length", "10")
					_, _ = io.WriteString(w, "012")
					return
				}
				resumeRange.Store(r.Header.Get("Range"))
				serveRange(w, r, "0123456789")
			}))
			defer srv.Close()
			var out bytes.Buffer
			writer := struct{ io.Writer }{&out}
			n, err := retriedStreamFetchChunkData(t.Context(), writer, []string{srv.URL}, func() string { return "" }, nil, false, tc.isFullChunk, 0, 10, nil)
			if err != nil || n != 10 || out.String() != "0123456789" || attempts.Load() != 2 || resumeRange.Load() != tc.wantRange {
				t.Fatalf("written=%d body=%q attempts=%d range=%v err=%v", n, out.String(), attempts.Load(), resumeRange.Load(), err)
			}
		})
	}
}

// A whole-chunk read that broke off may have passed on a damaged copy's data:
// the next copy must not be spliced onto it.
func TestChunkFetchDoesNotMixDamagedCopy(t *testing.T) {
	util_http.InitGlobalHttpClient()
	damaged := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "10")
		_, _ = io.WriteString(w, "01X")
	}))
	defer damaged.Close()
	defer util_http.ClearDamaged(damaged.URL, time.Now().Add(time.Hour))
	var goodRange atomic.Value
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		goodRange.Store(r.Header.Get("Range"))
		serveRange(w, r, "0123456789")
	}))
	defer good.Close()
	var out bytes.Buffer
	writer := struct{ io.Writer }{&out}
	n, err := retriedStreamFetchChunkData(t.Context(), writer, []string{damaged.URL, good.URL}, func() string { return "" }, nil, false, true, 0, 10, nil)
	if err == nil || !strings.Contains(err.Error(), "other data") || n != 3 || out.String() != "01X" || goodRange.Load() != "" {
		t.Fatalf("written=%d body=%q range=%v err=%v", n, out.String(), goodRange.Load(), err)
	}
	if order := util_http.ReachableFirst([]string{damaged.URL, good.URL}); order[0] != good.URL {
		t.Fatalf("the copy the bad data came from must be asked last, got %v", order)
	}
}

// When the copy that differs was the last one to ask, the stalled one the data
// came from is not waited for without end.
func TestChunkFetchDisputedLastLocationIsNotWaitedForever(t *testing.T) {
	util_http.InitGlobalHttpClient()
	shortenStreamHedgeDelays(t, time.Second, 20*time.Millisecond)
	stalled := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "10")
		_, _ = io.WriteString(w, "01X")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer stalled.Close()
	defer util_http.ClearDamaged(stalled.URL, time.Now().Add(time.Hour))
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveRange(w, r, "0123456789")
	}))
	defer good.Close()
	for range 100 {
		util_http.EarnChunkReadHedge()
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var out bytes.Buffer
	writer := struct{ io.Writer }{&out}
	n, err := retriedStreamFetchChunkData(ctx, writer, []string{stalled.URL, good.URL}, func() string { return "" }, nil, false, true, 0, 10, nil)
	if err == nil || !strings.Contains(err.Error(), "other data") || ctx.Err() != nil || n != 3 || out.String() != "01X" {
		t.Fatalf("written=%d body=%q err=%v ctx=%v", n, out.String(), err, ctx.Err())
	}
}

func TestChunkFetchResumesGzippedChunkBySkipping(t *testing.T) {
	util_http.InitGlobalHttpClient()
	data := make([]byte, 4<<20)
	rand.New(rand.NewSource(1)).Read(data)
	var compressed bytes.Buffer
	gz := gzip.NewWriter(&compressed)
	_, _ = gz.Write(data)
	_ = gz.Close()
	var attempts atomic.Int32
	var ranges []string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		ranges = append(ranges, r.Header.Get("Range"))
		mu.Unlock()
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Content-Length", strconv.Itoa(compressed.Len()))
		if attempts.Add(1) == 1 {
			_, _ = w.Write(compressed.Bytes()[:compressed.Len()/2])
			return
		}
		_, _ = w.Write(compressed.Bytes())
	}))
	defer srv.Close()
	var out bytes.Buffer
	writer := struct{ io.Writer }{&out}
	n, err := retriedStreamFetchChunkData(t.Context(), writer, []string{srv.URL}, func() string { return "" }, nil, true, true, 0, len(data), nil)
	if err != nil || n != int64(len(data)) || !bytes.Equal(out.Bytes(), data) || attempts.Load() != 2 {
		t.Fatalf("written=%d equal=%v attempts=%d err=%v", n, bytes.Equal(out.Bytes(), data), attempts.Load(), err)
	}
	if ranges[1] != "" {
		t.Fatalf("a gzipped chunk must be read again whole, got range %q", ranges[1])
	}
}

func TestChunkFetchHedgesStalledBody(t *testing.T) {
	util_http.InitGlobalHttpClient()
	shortenStreamHedgeDelays(t, time.Second, 20*time.Millisecond)
	for _, tc := range []struct {
		name        string
		isFullChunk bool
		wantRange   string
	}{
		{"range", false, "bytes=5-9"},
		{"whole chunk", true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stalled := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Length", "10")
				_, _ = io.WriteString(w, "01234")
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			}))
			defer stalled.Close()
			var hedgeRange atomic.Value
			healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hedgeRange.Store(r.Header.Get("Range"))
				serveRange(w, r, "0123456789")
			}))
			defer healthy.Close()
			var out bytes.Buffer
			writer := struct{ io.Writer }{&out}
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			n, err := retriedStreamFetchChunkData(ctx, writer, []string{stalled.URL, healthy.URL}, func() string { return "" }, nil, false, tc.isFullChunk, 0, 10, nil)
			if err != nil || n != 10 || out.String() != "0123456789" || hedgeRange.Load() != tc.wantRange {
				t.Fatalf("written=%d body=%q range=%v err=%v", n, out.String(), hedgeRange.Load(), err)
			}
		})
	}
}

func TestChunkFetchHedgesSilentLocation(t *testing.T) {
	util_http.InitGlobalHttpClient()
	shortenStreamHedgeDelays(t, 20*time.Millisecond, 20*time.Millisecond)
	silent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer silent.Close()
	healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveRange(w, r, "0123456789")
	}))
	defer healthy.Close()
	var out bytes.Buffer
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	n, err := retriedStreamFetchChunkData(ctx, &out, []string{silent.URL, healthy.URL}, func() string { return "" }, nil, false, true, 0, 10, nil)
	if err != nil || n != 10 || out.String() != "0123456789" {
		t.Fatalf("written=%d body=%q err=%v", n, out.String(), err)
	}
}

// emptyChunkReadHedgeBudget leaves no budget for a hedge, and refills it after the test.
func emptyChunkReadHedgeBudget(t *testing.T) {
	t.Cleanup(func() {
		for range 100 {
			util_http.EarnChunkReadHedge()
		}
	})
	for util_http.SpendChunkReadHedge() {
	}
	for {
		util_http.EarnChunkReadHedge()
		if util_http.SpendChunkReadHedge() {
			return
		}
	}
}

func TestChunkFetchHedgesOnceTheBudgetIsBack(t *testing.T) {
	util_http.InitGlobalHttpClient()
	shortenStreamHedgeDelays(t, 20*time.Millisecond, 20*time.Millisecond)
	emptyChunkReadHedgeBudget(t)
	silent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer silent.Close()
	healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveRange(w, r, "0123456789")
	}))
	defer healthy.Close()
	time.AfterFunc(200*time.Millisecond, func() {
		for range 10 {
			util_http.EarnChunkReadHedge()
		}
	})
	var out bytes.Buffer
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	n, err := retriedStreamFetchChunkData(ctx, &out, []string{silent.URL, healthy.URL}, func() string { return "" }, nil, false, true, 0, 10, nil)
	if err != nil || n != 10 || out.String() != "0123456789" {
		t.Fatalf("written=%d body=%q err=%v", n, out.String(), err)
	}
}

func TestChunkFetchLeavesAnUnansweringServerWithoutBudget(t *testing.T) {
	util_http.InitGlobalHttpClient()
	shortenStreamHedgeDelays(t, 20*time.Millisecond, 20*time.Millisecond)
	emptyChunkReadHedgeBudget(t)
	silent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer silent.Close()
	healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveRange(w, r, "0123456789")
	}))
	defer healthy.Close()
	// other reads find out meanwhile that the server does not answer
	time.AfterFunc(100*time.Millisecond, func() { util_http.RecordNoAnswer(silent.URL) })
	var out bytes.Buffer
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	n, err := retriedStreamFetchChunkData(ctx, &out, []string{silent.URL, healthy.URL}, func() string { return "" }, nil, false, true, 0, 10, nil)
	if err != nil || n != 10 || out.String() != "0123456789" {
		t.Fatalf("written=%d body=%q err=%v", n, out.String(), err)
	}
}

type slowWriter struct {
	out   bytes.Buffer
	delay time.Duration
}

func (w *slowWriter) Write(p []byte) (int, error) {
	time.Sleep(w.delay)
	return w.out.Write(p)
}

func TestChunkFetchSlowWriterIsNotHedged(t *testing.T) {
	util_http.InitGlobalHttpClient()
	shortenStreamHedgeDelays(t, 20*time.Millisecond, 5*time.Millisecond)
	data := strings.Repeat("x", 1<<20)
	var first, second atomic.Int32
	serve := func(count *atomic.Int32) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			count.Add(1)
			serveRange(w, r, data)
		}))
	}
	a, b := serve(&first), serve(&second)
	defer a.Close()
	defer b.Close()
	writer := &slowWriter{delay: 30 * time.Millisecond}
	n, err := retriedStreamFetchChunkData(t.Context(), writer, []string{a.URL, b.URL}, func() string { return "" }, nil, false, true, 0, len(data), nil)
	if err != nil || n != int64(len(data)) || writer.out.String() != data || first.Load()+second.Load() != 1 {
		t.Fatalf("written=%d requests=%d/%d err=%v", n, first.Load(), second.Load(), err)
	}
}

func TestChunkFetchNotFoundOnlyWhenEveryLocationSaysSo(t *testing.T) {
	util_http.InitGlobalHttpClient()
	missing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer missing.Close()
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer down.Close()
	for _, tc := range []struct {
		urls     []string
		notFound bool
	}{
		{[]string{missing.URL, missing.URL}, true},
		{[]string{missing.URL, down.URL}, false},
		{[]string{down.URL, missing.URL}, false},
	} {
		f := &chunkFetch{writer: io.Discard, jwt: func() string { return "" }, isFullChunk: true, size: 10, rangeable: true}
		p := f.pass(t.Context(), tc.urls)
		if p.err == nil || errors.Is(p.err, util_http.ErrNotFound) != tc.notFound {
			t.Fatalf("urls=%v err=%v, want not found %v", tc.urls, p.err, tc.notFound)
		}
	}
}
