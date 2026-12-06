package weed_server

import (
	"bytes"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/seaweedfs/seaweedfs/weed/filer"
	"github.com/seaweedfs/seaweedfs/weed/pb"
	"github.com/seaweedfs/seaweedfs/weed/pb/filer_pb"
	"github.com/seaweedfs/seaweedfs/weed/util"
	"github.com/seaweedfs/seaweedfs/weed/util/version"
)

func TestFilerDownloadCacheFoldersOwnershipAndReopen(t *testing.T) {
	option := &FilerOption{
		Host: pb.ServerAddress("localhost:8888"),
		DownloadCacheOption: DownloadCacheOption{
			DownloadCacheDir: t.TempDir(), DownloadCacheCapacityMB: 32,
		},
	}
	c, closeCache, err := newFilerDownloadCache(option)
	if err != nil {
		t.Fatal(err)
	}
	defer closeCache()
	if c.Cache == nil {
		t.Fatal("download cache not initialized")
	}
	if _, _, err := newFilerDownloadCache(option); err == nil {
		t.Fatal("second cache owner accepted")
	}
	const fid = "1,0000000100000001"
	if err := c.Cache.SetChunkFromReader(fid, bytes.NewBufferString("cached"), 6); err != nil {
		t.Fatal(err)
	}
	closeCache()
	c, closeAgain, err := newFilerDownloadCache(option)
	if err != nil {
		t.Fatal(err)
	}
	defer closeAgain()
	var got bytes.Buffer
	if hit, err := c.Cache.CopyChunkRange(&got, fid, 6, 0, 6); !hit || err != nil || got.String() != "cached" {
		t.Fatalf("reopen hit=%v bytes=%q err=%v", hit, got.String(), err)
	}
	closeAgain()

	// Another build's segments may use a different on-disk format.
	stamps, err := filepath.Glob(filepath.Join(option.DownloadCacheDir, "*", "version"))
	if err != nil || len(stamps) != 1 {
		t.Fatalf("version stamps %v: %v", stamps, err)
	}
	if err := os.WriteFile(stamps[0], []byte("other build"), 0600); err != nil {
		t.Fatal(err)
	}
	c, closeUpgraded, err := newFilerDownloadCache(option)
	if err != nil {
		t.Fatal(err)
	}
	defer closeUpgraded()
	if c.Cache.HasChunk(fid, 6) {
		t.Fatal("chunk from another build survived")
	}
	if b, err := os.ReadFile(stamps[0]); err != nil || string(b) != version.Version() {
		t.Fatalf("version stamp %q: %v", b, err)
	}
}

func TestFilerDownloadCacheDisabledAndInvalidFolders(t *testing.T) {
	c, closeCache, err := newFilerDownloadCache(&FilerOption{})
	if err != nil || c.Cache != nil {
		t.Fatalf("default cache=%v err=%v", c, err)
	}
	closeCache()
	dir := t.TempDir()
	c, closeCache, err = newFilerDownloadCache(&FilerOption{DownloadCacheOption: DownloadCacheOption{DownloadCacheDir: dir}})
	if err != nil || c.Cache != nil {
		t.Fatalf("disabled cache capacity=%v err=%v", c, err)
	}
	closeCache()
	file, err := os.CreateTemp(t.TempDir(), "not-directory")
	if err != nil {
		t.Fatal(err)
	}
	_ = file.Close()
	for _, option := range []DownloadCacheOption{{DownloadCacheDir: file.Name()}, {DownloadCacheCapacityMB: -1}, {DownloadCacheMemoryEntries: -1}, {DownloadCacheFillConcurrency: -1}, {DownloadCacheFillQueueSize: -1}} {
		if _, closeCache, err := newFilerDownloadCache(&FilerOption{DownloadCacheOption: option}); err == nil {
			closeCache()
			t.Fatalf("invalid option accepted: %+v", option)
		}
	}
}

func TestFilerDownloadCacheMemoryEntryLimit(t *testing.T) {
	option := &FilerOption{DownloadCacheOption: DownloadCacheOption{
		DownloadCacheDir:           t.TempDir(),
		DownloadCacheCapacityMB:    32,
		DownloadCacheMemoryEntries: 7,
	}}
	cache, closeCache, err := newFilerDownloadCache(option)
	if err != nil {
		t.Fatal(err)
	}
	defer closeCache()
	if cache.Cache == nil {
		t.Fatal("configured download cache was not initialized")
	}
	const fid = "1,0000000100000001"
	if err := cache.Cache.SetChunkFromReader(fid, strings.NewReader("memory"), 6); err != nil {
		t.Fatal(err)
	}
	if !cache.Cache.HasChunk(fid, 6) {
		t.Fatal("configured download cache did not retain the chunk")
	}
}

func TestDownloadCacheServiceIdentities(t *testing.T) {
	option := DownloadCacheOption{DownloadCacheDir: t.TempDir(), DownloadCacheCapacityMB: 32}
	filerCache, closeFiler, err := NewDownloadCache(option, "filer-downloadlocalhost:8888")
	if err != nil {
		t.Fatal(err)
	}
	defer closeFiler()
	s3Cache, closeS3, err := NewDownloadCache(option, "s3-downloadlocalhost:8333")
	if err != nil {
		t.Fatal(err)
	}
	defer closeS3()
	const fid = "1,0000000100000001"
	if err := s3Cache.Cache.SetChunkFromReader(fid, strings.NewReader("s3"), 2); err != nil {
		t.Fatal(err)
	}
	if filerCache.Cache.HasChunk(fid, 2) {
		t.Fatal("independent service caches unexpectedly share entries")
	}
	if _, _, err := NewDownloadCache(option, "s3-downloadlocalhost:8333"); err == nil {
		t.Fatal("second S3 cache owner accepted")
	}
	closeS3()
	reopened, closeReopened, err := NewDownloadCache(option, "s3-downloadlocalhost:8333")
	if err != nil {
		t.Fatal(err)
	}
	defer closeReopened()
	if !reopened.Cache.HasChunk(fid, 2) {
		t.Fatal("S3 cache did not retain the chunk across restart")
	}
}

func TestFilerDownloadCacheSnapshotHeader(t *testing.T) {
	cache, closeCache, err := newFilerDownloadCache(&FilerOption{DownloadCacheOption: DownloadCacheOption{
		DownloadCacheDir: t.TempDir(), DownloadCacheCapacityMB: 32,
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer closeCache()
	ids := []string{"1,0000000100000001", "1,0000000200000001"}
	for i, data := range []string{"abcdefghij", "klmnopqrst"} {
		if err := cache.Cache.SetChunkFromReader(ids[i], strings.NewReader(data), int64(len(data))); err != nil {
			t.Fatal(err)
		}
	}
	store := newRenameTestStore()
	fs := &FilerServer{filer: newRenameTestFiler(t, store), option: &FilerOption{}, downloadCache: cache}
	store.entries["/data/file"] = &filer.Entry{
		FullPath: "/data/file",
		Attr:     filer.Attr{FileSize: 20, Mtime: time.Unix(1, 0)},
		Chunks: []*filer_pb.FileChunk{
			{FileId: ids[0], Size: 10},
			{FileId: ids[1], Offset: 10, Size: 10},
		},
	}
	for _, tt := range []struct {
		name, rangeHeader, wantHeader, wantBody string
		status                                  int
	}{
		{"full", "", "2, 0", "abcdefghijklmnopqrst", http.StatusOK},
		{"single range", "bytes=8-12", "2, 0", "ijklm", http.StatusPartialContent},
		{"repeated chunk", "bytes=0-1,4-5,10-11", "2, 0", "abefkl", http.StatusPartialContent},
	} {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/data/file", nil)
			if tt.rangeHeader != "" {
				req.Header.Set("Range", tt.rangeHeader)
			}
			rec := httptest.NewRecorder()
			fs.GetOrHeadHandler(rec, req)
			resp := rec.Result()
			defer resp.Body.Close()
			if resp.StatusCode != tt.status || resp.Header.Get("X-Seaweedfs-Cache") != tt.wantHeader {
				t.Fatalf("status=%d header=%q", resp.StatusCode, resp.Header.Get("X-Seaweedfs-Cache"))
			}
			if !strings.Contains(strings.Join(resp.Header.Values("Access-Control-Expose-Headers"), ","), "X-Seaweedfs-Cache") {
				t.Fatalf("snapshot header is not exposed to browsers: %v", resp.Header)
			}
			var body []byte
			mediaType, params, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
			if err != nil {
				t.Fatal(err)
			}
			if mediaType == "multipart/byteranges" {
				mr := multipart.NewReader(resp.Body, params["boundary"])
				for {
					part, err := mr.NextPart()
					if err == io.EOF {
						break
					}
					if err != nil {
						t.Fatal(err)
					}
					data, err := io.ReadAll(part)
					if err != nil {
						t.Fatal(err)
					}
					body = append(body, data...)
				}
			} else {
				body, err = io.ReadAll(resp.Body)
				if err != nil {
					t.Fatal(err)
				}
			}
			if string(body) != tt.wantBody {
				t.Fatalf("body=%q, want %q", body, tt.wantBody)
			}
		})
	}

	store.entries["/data/inline"] = &filer.Entry{FullPath: util.FullPath("/data/inline"), Attr: filer.Attr{FileSize: 6}, Content: []byte("inline")}
	rec := httptest.NewRecorder()
	fs.GetOrHeadHandler(rec, httptest.NewRequest(http.MethodGet, "/data/inline", nil))
	if got := rec.Result().Header.Get("X-Seaweedfs-Cache"); got != "" || rec.Body.String() != "inline" {
		t.Fatalf("inline header=%q body=%q", got, rec.Body.String())
	}
}
