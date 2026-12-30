package filer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/seaweedfs/seaweedfs/weed/pb/filer_pb"
	"github.com/seaweedfs/seaweedfs/weed/util/chunk_cache"
	util_http "github.com/seaweedfs/seaweedfs/weed/util/http"
)

func TestDownloadCacheReuseRangesAndConcurrentFetch(t *testing.T) {
	util_http.InitGlobalHttpClient()
	const fid = "1,0000000100000001"
	payload := []byte("0123456789")
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Length", fmt.Sprint(len(payload)))
		_, _ = w.Write(payload)
	}))
	defer srv.Close()
	master := &testMasterClient{urls: map[string][]string{fid: {srv.URL + "/" + fid}}}
	chunks := []*filer_pb.FileChunk{{FileId: fid, Size: uint64(len(payload))}}
	cache := chunk_cache.NewTieredChunkCache(16<<20, t.TempDir(), 128, 1024*1024, nil)
	defer cache.Shutdown()
	options := &DownloadCache{Cache: cache, FillConcurrency: 1, FillQueueSize: 8}
	defer options.Close()

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			stream, err := PrepareStreamContentWithCache(t.Context(), master, noopJwt, chunks, 0, int64(len(payload)), 0, options)
			if err != nil {
				t.Error(err)
				return
			}
			var got bytes.Buffer
			if err := stream(&got); err != nil || !bytes.Equal(got.Bytes(), payload) {
				t.Errorf("download bytes=%d err=%v", got.Len(), err)
			}
		}()
	}
	wg.Wait()

	deadline := time.Now().Add(2 * time.Second)
	for !cache.HasChunk(fid, int64(len(payload))) && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if !cache.HasChunk(fid, int64(len(payload))) {
		t.Fatal("background fill did not retain chunk")
	}
	before := requests.Load()
	stream, err := PrepareStreamContentWithCache(t.Context(), master, noopJwt, chunks, 3, 4, 0, options)
	if err != nil {
		t.Fatal(err)
	}
	var got bytes.Buffer
	if err := stream(&got); err != nil {
		t.Fatal(err)
	}
	if got.String() != "3456" || requests.Load() != before {
		t.Fatalf("cached range=%q requests=%d before=%d", got.String(), requests.Load(), before)
	}
}

func TestDownloadCacheRangeFillsWholeChunkAndSkipsLookupOnHit(t *testing.T) {
	util_http.InitGlobalHttpClient()
	const fid = "1,0000000100000001"
	payload := []byte("0123456789")
	var requests, rangeRequests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("Range") != "" {
			rangeRequests.Add(1)
		}
		http.ServeContent(w, r, fid, time.Time{}, bytes.NewReader(payload))
	}))
	defer srv.Close()
	cache := chunk_cache.NewTieredChunkCache(16<<20, t.TempDir(), 32, 1024*1024, nil)
	defer cache.Shutdown()
	options := &DownloadCache{Cache: cache}
	defer options.Close()
	chunks := []*filer_pb.FileChunk{{FileId: fid, Size: 10}}
	read := func(master *testMasterClient, offset, size int64) string {
		t.Helper()
		stream, err := PrepareStreamContentWithCache(t.Context(), master, noopJwt, chunks, offset, size, 0, options)
		if err != nil {
			t.Fatal(err)
		}
		var got bytes.Buffer
		if err := stream(&got); err != nil {
			t.Fatal(err)
		}
		return got.String()
	}
	if got := read(&testMasterClient{urls: map[string][]string{fid: {srv.URL + "/" + fid}}}, 3, 4); got != "3456" {
		t.Fatalf("range=%q", got)
	}
	deadline := time.Now().Add(2 * time.Second)
	for !cache.HasChunk(fid, 10) && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if !cache.HasChunk(fid, 10) {
		t.Fatal("range did not asynchronously fill whole chunk")
	}
	if rangeRequests.Load() != 1 {
		t.Fatalf("expected one foreground range request, got %d", rangeRequests.Load())
	}
	// Volume locations are unknown: a retained chunk must not need them.
	if got := read(&testMasterClient{}, 7, 3); got != "789" || requests.Load() != 2 {
		t.Fatalf("cached range=%q requests=%d", got, requests.Load())
	}
}

func TestDownloadCacheMixedHitsAndMissInOneRange(t *testing.T) {
	util_http.InitGlobalHttpClient()
	fids := []string{"1,0000000100000001", "1,0000000200000001", "1,0000000300000001"}
	payloads := [][]byte{[]byte("abcdefghij"), []byte("klmnopqrst"), []byte("uvwxyz0123")}
	var mu sync.Mutex
	requests := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/")
		mu.Lock()
		requests[path]++
		mu.Unlock()
		for i, fid := range fids {
			if fid == path {
				w.Header().Set("Content-Length", fmt.Sprint(len(payloads[i])))
				_, _ = w.Write(payloads[i])
				return
			}
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	cache := chunk_cache.NewTieredChunkCache(16<<20, t.TempDir(), 64, 1024*1024, nil)
	defer cache.Shutdown()
	for _, i := range []int{0, 2} {
		if err := cache.SetChunkFromReader(fids[i], bytes.NewReader(payloads[i]), 10); err != nil {
			t.Fatal(err)
		}
	}
	master := &testMasterClient{urls: map[string][]string{}}
	chunks := make([]*filer_pb.FileChunk, len(fids))
	for i, fid := range fids {
		master.urls[fid] = []string{srv.URL + "/" + fid}
		chunks[i] = &filer_pb.FileChunk{FileId: fid, Offset: int64(i * 10), Size: 10, ModifiedTsNs: int64(i)}
	}
	options := &DownloadCache{Cache: cache}
	defer options.Close()
	var snapshot DownloadCacheSnapshot
	stream, err := PrepareStreamContentWithCacheSnapshot(t.Context(), master, noopJwt, chunks, 3, 21, 0, options, &snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Hits != 2 || snapshot.Misses != 1 {
		t.Fatalf("snapshot hits=%d misses=%d, want 2, 1", snapshot.Hits, snapshot.Misses)
	}
	_, err = PrepareStreamContentWithCacheSnapshot(t.Context(), master, noopJwt, chunks, 5, 5, 0, options, &snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Hits != 2 || snapshot.Misses != 1 {
		t.Fatalf("repeated chunk counted again: hits=%d misses=%d", snapshot.Hits, snapshot.Misses)
	}
	var got bytes.Buffer
	if err := stream(&got); err != nil || got.String() != "defghijklmnopqrstuvwx" {
		t.Fatalf("mixed range=%q err=%v", got.String(), err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for !cache.HasChunk(fids[1], 10) && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	mu.Lock()
	requestCounts := len(requests)
	middleRequests := requests[fids[1]]
	mu.Unlock()
	if requestCounts != 1 || middleRequests != 2 {
		t.Fatalf("volume requests=%v, want foreground range and one fill for %s", requests, fids[1])
	}
	if !cache.HasChunk(fids[1], 10) {
		t.Fatal("fetched middle chunk was not retained")
	}
}

func TestDownloadCacheSnapshotRemembersFirstCheck(t *testing.T) {
	const fid = "1,0000000100000001"
	cache := chunk_cache.NewTieredChunkCache(16<<20, t.TempDir(), 32, 1024*1024, nil)
	defer cache.Shutdown()
	options := &DownloadCache{Cache: cache}
	defer options.Close()
	master := &testMasterClient{urls: map[string][]string{fid: {"http://volume/" + fid}}}
	chunks := []*filer_pb.FileChunk{{FileId: fid, Size: 10}}
	var snapshot DownloadCacheSnapshot
	prepare := func() {
		t.Helper()
		if _, err := PrepareStreamContentWithCacheSnapshot(t.Context(), master, noopJwt, chunks, 0, 10, 0, options, &snapshot); err != nil {
			t.Fatal(err)
		}
	}
	prepare()
	if err := cache.SetChunkFromReader(fid, strings.NewReader("0123456789"), 10); err != nil {
		t.Fatal(err)
	}
	prepare()
	if snapshot.Hits != 0 || snapshot.Misses != 1 {
		t.Fatalf("snapshot after cache fill: hits=%d misses=%d, want 0, 1", snapshot.Hits, snapshot.Misses)
	}

	// encrypted chunks are retained decrypted, so they count like any other
	var encrypted DownloadCacheSnapshot
	chunks[0].CipherKey = []byte("key")
	if _, err := PrepareStreamContentWithCacheSnapshot(t.Context(), master, noopJwt, chunks, 0, 10, 0, options, &encrypted); err != nil {
		t.Fatal(err)
	}
	if encrypted.Hits != 1 || encrypted.Misses != 0 {
		t.Fatalf("encrypted snapshot hits=%d misses=%d, want 1, 0", encrypted.Hits, encrypted.Misses)
	}
}

func TestDownloadCacheEvictedAfterPrepareLooksUpLazily(t *testing.T) {
	util_http.InitGlobalHttpClient()
	const fid = "1,0000000100000001"
	payload := []byte("0123456789")
	srv := createTestServer(map[string][]byte{fid: payload})
	defer srv.Close()
	cache := chunk_cache.NewTieredChunkCache(16<<20, t.TempDir(), 32, 1024*1024, nil)
	defer cache.Shutdown()
	if err := cache.SetChunkFromReader(fid, bytes.NewReader(payload), 10); err != nil {
		t.Fatal(err)
	}
	master := &testMasterClient{urls: map[string][]string{fid: {srv.URL + "/" + fid}}}
	options := &DownloadCache{Cache: cache}
	stream, err := PrepareStreamContentWithCache(t.Context(), master, noopJwt, []*filer_pb.FileChunk{{FileId: fid, Size: 10}}, 0, 10, 0, options)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate eviction between prepare and fetch.
	options.Cache = chunk_cache.NewTieredChunkCache(16<<20, t.TempDir(), 32, 1024*1024, nil)
	defer options.Cache.Shutdown()
	defer options.Close()
	var got bytes.Buffer
	if err := stream(&got); err != nil || got.String() != string(payload) {
		t.Fatalf("lazy lookup bytes=%q err=%v", got.String(), err)
	}
}

func TestDownloadCacheReusesManifests(t *testing.T) {
	util_http.InitGlobalHttpClient()
	const dataFid, manifestFid = "1,0100000001", "1,0200000001"
	payload := []byte("0123456789")
	var manifestBytes []byte
	manifest, err := mergeIntoManifest(func(r io.Reader, _ string, _ int64, _ int64, _ uint64) (*filer_pb.FileChunk, error) {
		var readErr error
		manifestBytes, readErr = io.ReadAll(r)
		return &filer_pb.FileChunk{FileId: manifestFid}, readErr
	}, []*filer_pb.FileChunk{{FileId: dataFid, Size: 10}})
	if err != nil {
		t.Fatal(err)
	}
	var manifestReads atomic.Int32
	data := map[string][]byte{dataFid: payload, manifestFid: manifestBytes}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/")
		if path == manifestFid {
			manifestReads.Add(1)
		}
		w.Header().Set("Content-Length", fmt.Sprint(len(data[path])))
		_, _ = w.Write(data[path])
	}))
	defer srv.Close()
	master := &testMasterClient{urls: map[string][]string{dataFid: {srv.URL + "/" + dataFid}, manifestFid: {srv.URL + "/" + manifestFid}}}
	cache := chunk_cache.NewTieredChunkCache(16<<20, t.TempDir(), 32, 1024*1024, nil)
	defer cache.Shutdown()
	options := &DownloadCache{Cache: cache, Manifests: NewChunkManifestCache(MaxMountChunkManifestCacheEntries, MaxMountChunkManifestCacheBytes)}
	defer options.Close()
	for i := 0; i < 2; i++ {
		stream, err := PrepareStreamContentWithCache(t.Context(), master, noopJwt, []*filer_pb.FileChunk{manifest}, 0, 10, 0, options)
		if err != nil {
			t.Fatal(err)
		}
		var got bytes.Buffer
		if err := stream(&got); err != nil || got.String() != string(payload) {
			t.Fatalf("manifest download bytes=%q err=%v", got.String(), err)
		}
	}
	if manifestReads.Load() != 1 {
		t.Fatalf("manifest fetched %d times", manifestReads.Load())
	}
}

func TestDownloadCacheFillWaitIsBounded(t *testing.T) {
	util_http.InitGlobalHttpClient()
	const fid = "1,0000000100000001"
	payload := []byte("0123456789")
	var requests atomic.Int32
	fillStarted := make(chan struct{})
	releaseFill := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch requests.Add(1) {
		case 1, 3:
			_, _ = w.Write(payload)
		case 2:
			close(fillStarted)
			<-releaseFill
			_, _ = w.Write(payload)
		}
	}))
	defer srv.Close()

	cache := chunk_cache.NewTieredChunkCache(16<<20, t.TempDir(), 32, 1024*1024, nil)
	defer cache.Shutdown()
	options := &DownloadCache{Cache: cache, FillConcurrency: 1, FillQueueSize: 1, FillWait: 50 * time.Millisecond}
	defer options.Close()
	defer close(releaseFill)
	master := &testMasterClient{urls: map[string][]string{fid: {srv.URL + "/" + fid}}}
	chunks := []*filer_pb.FileChunk{{FileId: fid, Size: uint64(len(payload))}}
	read := func() string {
		t.Helper()
		stream, err := PrepareStreamContentWithCache(t.Context(), master, noopJwt, chunks, 0, int64(len(payload)), 0, options)
		if err != nil {
			t.Fatal(err)
		}
		var got bytes.Buffer
		if err := stream(&got); err != nil {
			t.Fatal(err)
		}
		return got.String()
	}

	if got := read(); got != string(payload) {
		t.Fatalf("first read=%q", got)
	}
	<-fillStarted

	type readResult struct {
		data string
		err  error
	}
	done := make(chan readResult, 1)
	go func() {
		stream, err := PrepareStreamContentWithCache(t.Context(), master, noopJwt, chunks, 0, int64(len(payload)), 0, options)
		if err != nil {
			done <- readResult{err: err}
			return
		}
		var got bytes.Buffer
		err = stream(&got)
		done <- readResult{data: got.String(), err: err}
	}()
	select {
	case result := <-done:
		if result.err != nil || result.data != string(payload) {
			t.Fatalf("concurrent miss=%q err=%v", result.data, result.err)
		}
	case <-time.After(time.Second):
		t.Fatal("foreground miss waited past FillWait for a stuck fill")
	}
}

func TestDownloadCacheRejectsFillAfterClose(t *testing.T) {
	cache := chunk_cache.NewTieredChunkCache(16<<20, t.TempDir(), 32, 1024*1024, nil)
	defer cache.Shutdown()
	options := &DownloadCache{Cache: cache}
	options.Close()
	cv := &ChunkView{FileId: "1,0000000100000001", ChunkSize: 10}
	if options.TryFillAsync(cv, []string{"http://unused"}, ChunkSource{LookupFn: (&testMasterClient{}).GetLookupFileIdFunction(), JwtFunc: noopJwt}) {
		t.Fatal("closed cache accepted fill")
	}
	if options.fillQueue != nil {
		t.Fatal("fillers started after close")
	}
}

func TestDownloadCacheFillDeadline(t *testing.T) {
	util_http.InitGlobalHttpClient()
	started := make(chan struct{})
	var startOnce sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// a stalled body is asked again, so the handler can run more than once
		startOnce.Do(func() { close(started) })
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()
	cache := chunk_cache.NewTieredChunkCache(16<<20, t.TempDir(), 32, 1024*1024, nil)
	defer cache.Shutdown()
	options := &DownloadCache{Cache: cache}
	defer options.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	task := newCacheFill(&ChunkView{FileId: "1,0000000100000001", ChunkSize: 10}, []string{srv.URL}, ChunkSource{JwtFunc: noopJwt})
	done := make(chan struct{})
	go func() { options.fillChunk(ctx, task); close(done) }()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("fill did not start")
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("fill did not stop at deadline")
	}
	if cache.HasChunk(task.chunkView.FileId, 10) {
		t.Fatal("timed-out fill was published")
	}
}

func TestDownloadCacheSkipsRetentionWhenCacheTooSmall(t *testing.T) {
	util_http.InitGlobalHttpClient()
	const fid = "1,0000000100000001"
	// Largest tier has two 8 MiB segments: fewer than four 3 MiB chunks fit.
	payload := bytes.Repeat([]byte("x"), 3<<20)
	srv := createTestServer(map[string][]byte{fid: payload})
	defer srv.Close()
	cache := chunk_cache.NewTieredChunkCache(16<<20, t.TempDir(), 32, 1024*1024, nil)
	defer cache.Shutdown()
	master := &testMasterClient{urls: map[string][]string{fid: {srv.URL + "/" + fid}}}
	stream, err := PrepareStreamContentWithCache(t.Context(), master, noopJwt, []*filer_pb.FileChunk{{FileId: fid, Size: uint64(len(payload))}}, 5, 100, 0, &DownloadCache{Cache: cache})
	if err != nil {
		t.Fatal(err)
	}
	var got bytes.Buffer
	if err := stream(&got); err != nil || !bytes.Equal(got.Bytes(), payload[5:105]) {
		t.Fatalf("bytes=%d err=%v", got.Len(), err)
	}
	if cache.HasChunk(fid, int64(len(payload))) {
		t.Fatal("chunk retained in a cache too small for it")
	}
}

func TestDownloadCachePartialFillStartsDuringForegroundRead(t *testing.T) {
	util_http.InitGlobalHttpClient()
	const fid = "1,0000000100000001"
	fillStarted := make(chan struct{})
	foregroundStarted := make(chan struct{})
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") == "" {
			close(fillStarted)
			<-release
			_, _ = io.WriteString(w, "0123456789")
			return
		}
		close(foregroundStarted)
		<-release
		http.ServeContent(w, r, fid, time.Time{}, strings.NewReader("0123456789"))
	}))
	defer srv.Close()
	cache := chunk_cache.NewTieredChunkCache(16<<20, t.TempDir(), 32, 1024*1024, nil)
	defer cache.Shutdown()
	options := &DownloadCache{Cache: cache, FillConcurrency: 1}
	defer options.Close()
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	master := &testMasterClient{urls: map[string][]string{fid: {srv.URL}}}
	stream, err := PrepareStreamContentWithCache(t.Context(), master, noopJwt, []*filer_pb.FileChunk{{FileId: fid, Size: 10}}, 2, 4, 0, options)
	if err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() { result <- stream(io.Discard) }()
	for _, started := range []<-chan struct{}{foregroundStarted, fillStarted} {
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatal("foreground and fill did not both start")
		}
	}
	unblock()
	if err := <-result; err != nil {
		t.Fatal(err)
	}
}

func TestDownloadCacheFailedFillDoesNotPublish(t *testing.T) {
	util_http.InitGlobalHttpClient()
	const fid = "1,0000000100000001"
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// a truncated answer, then the resumed range is gone
		if attempts.Add(1) > 1 {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Length", "10")
		_, _ = io.WriteString(w, "BAD")
	}))
	defer srv.Close()
	cache := chunk_cache.NewTieredChunkCache(16<<20, t.TempDir(), 32, 1024*1024, nil)
	defer cache.Shutdown()
	options := &DownloadCache{Cache: cache}
	defer options.Close()
	cv := &ChunkView{FileId: fid, ChunkSize: 10}
	if !options.TryFillAsync(cv, []string{srv.URL}, ChunkSource{LookupFn: (&testMasterClient{}).GetLookupFileIdFunction(), JwtFunc: noopJwt}) {
		t.Fatal("fill not queued")
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		options.mu.Lock()
		_, busy := options.fills[fid]
		options.mu.Unlock()
		if !busy {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("fill did not complete")
		}
		time.Sleep(time.Millisecond)
	}
	if attempts.Load() != 2 || cache.HasChunk(fid, 10) {
		t.Fatalf("attempts=%d cached=%v", attempts.Load(), cache.HasChunk(fid, 10))
	}
}

func TestDownloadCacheFillQueueAndShutdown(t *testing.T) {
	util_http.InitGlobalHttpClient()
	started := make(chan struct{})
	var startOnce sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// a stalled body is asked again, so the handler can run more than once
		startOnce.Do(func() { close(started) })
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()
	cache := chunk_cache.NewTieredChunkCache(16<<20, t.TempDir(), 32, 1024*1024, nil)
	defer cache.Shutdown()
	options := &DownloadCache{Cache: cache, FillConcurrency: 1, FillQueueSize: 1}
	defer options.Close()
	master := &testMasterClient{}
	fill := func(fid string) bool {
		return options.TryFillAsync(&ChunkView{FileId: fid, ChunkSize: 10}, []string{srv.URL}, ChunkSource{LookupFn: master.GetLookupFileIdFunction(), JwtFunc: noopJwt})
	}
	if !fill("1,0000000100000001") {
		t.Fatal("first fill rejected")
	}
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("fill did not start")
	}
	if fill("1,0000000100000001") || !fill("1,0000000200000001") || fill("1,0000000300000001") {
		t.Fatal("coalescing or queue capacity failed")
	}
	done := make(chan struct{})
	go func() { options.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("close did not cancel active fill")
	}
	if cache.HasChunk("1,0000000100000001", 10) {
		t.Fatal("cancelled fill was published")
	}
}

func TestDownloadCacheLookupFailureDuringPrepare(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	cache := &DownloadCache{}
	_, err := PrepareStreamContentWithCache(ctx, &testMasterClient{}, noopJwt, []*filer_pb.FileChunk{{FileId: "1,0000000100000001", Size: 10}}, 0, 10, 0, cache)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("prepare error=%v", err)
	}
}

func TestDownloadCacheDamagedEntryFallback(t *testing.T) {
	util_http.InitGlobalHttpClient()
	const fid = "1,0000000100000001"
	payload := []byte("cache-test-12345")
	for _, bytesLeft := range []int{0, 3} {
		t.Run(fmt.Sprint(bytesLeft), func(t *testing.T) {
			dir := t.TempDir()
			cache := chunk_cache.NewTieredChunkCache(0, dir, 32, 1024*1024, nil)
			defer cache.Shutdown()
			if err := cache.SetChunkFromReader(fid, bytes.NewReader(payload), int64(len(payload))); err != nil {
				t.Fatal(err)
			}
			files, err := filepath.Glob(filepath.Join(dir, "c0_2_*.dat"))
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, name := range files {
				f, err := os.Open(name)
				if err != nil {
					t.Fatal(err)
				}
				prefix := make([]byte, 128)
				n, readErr := f.Read(prefix)
				_ = f.Close()
				if readErr != nil && readErr != io.EOF {
					t.Fatal(readErr)
				}
				pos := bytes.Index(prefix[:n], payload)
				if pos >= 0 {
					if err := os.Truncate(name, int64(pos+bytesLeft)); err != nil {
						t.Fatal(err)
					}
					found = true
					break
				}
			}
			if !found {
				t.Fatal("cached payload not found")
			}
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				_, _ = w.Write(payload)
			}))
			defer srv.Close()
			options := &DownloadCache{Cache: cache}
			defer options.Close()
			master := &testMasterClient{urls: map[string][]string{fid: {srv.URL}}}
			stream, err := PrepareStreamContentWithCache(t.Context(), master, noopJwt, []*filer_pb.FileChunk{{FileId: fid, Size: uint64(len(payload))}}, 0, int64(len(payload)), 0, options)
			if err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			err = stream(&out)
			if bytesLeft == 0 {
				if err != nil || !bytes.Equal(out.Bytes(), payload) || requests.Load() == 0 {
					t.Fatalf("fallback bytes=%q requests=%d err=%v", out.Bytes(), requests.Load(), err)
				}
			} else if err == nil || out.String() != string(payload[:bytesLeft]) || requests.Load() != 0 {
				t.Fatalf("partial cache copy bytes=%q requests=%d err=%v", out.Bytes(), requests.Load(), err)
			}
		})
	}
}
