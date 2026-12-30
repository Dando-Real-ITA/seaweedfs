package s3api

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/seaweedfs/seaweedfs/weed/filer"
	"github.com/seaweedfs/seaweedfs/weed/pb"
	"github.com/seaweedfs/seaweedfs/weed/pb/filer_pb"
	"github.com/seaweedfs/seaweedfs/weed/s3api/s3_constants"
	"github.com/seaweedfs/seaweedfs/weed/util"
	"github.com/seaweedfs/seaweedfs/weed/util/chunk_cache"
	util_http "github.com/seaweedfs/seaweedfs/weed/util/http"
	"github.com/seaweedfs/seaweedfs/weed/wdclient"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// TestCreateDestinationChunkPreservesEncryption tests that createDestinationChunk preserves CipherKey and IsCompressed
func TestCreateDestinationChunkPreservesEncryption(t *testing.T) {
	s3a := &S3ApiServer{}

	testCases := []struct {
		name             string
		sourceChunk      *filer_pb.FileChunk
		expectedOffset   int64
		expectedSize     uint64
		shouldPreserveCK bool
		shouldPreserveIC bool
	}{
		{
			name: "Encrypted and compressed chunk",
			sourceChunk: &filer_pb.FileChunk{
				Offset:       0,
				Size:         1024,
				CipherKey:    []byte("test-cipher-key-1234567890123456"),
				IsCompressed: true,
				ETag:         "test-etag",
			},
			expectedOffset:   0,
			expectedSize:     1024,
			shouldPreserveCK: true,
			shouldPreserveIC: true,
		},
		{
			name: "Only encrypted chunk",
			sourceChunk: &filer_pb.FileChunk{
				Offset:       1024,
				Size:         2048,
				CipherKey:    []byte("test-cipher-key-1234567890123456"),
				IsCompressed: false,
				ETag:         "test-etag-2",
			},
			expectedOffset:   1024,
			expectedSize:     2048,
			shouldPreserveCK: true,
			shouldPreserveIC: false,
		},
		{
			name: "Only compressed chunk",
			sourceChunk: &filer_pb.FileChunk{
				Offset:       2048,
				Size:         512,
				CipherKey:    nil,
				IsCompressed: true,
				ETag:         "test-etag-3",
			},
			expectedOffset:   2048,
			expectedSize:     512,
			shouldPreserveCK: false,
			shouldPreserveIC: true,
		},
		{
			name: "Unencrypted and uncompressed chunk",
			sourceChunk: &filer_pb.FileChunk{
				Offset:       4096,
				Size:         1024,
				CipherKey:    nil,
				IsCompressed: false,
				ETag:         "test-etag-4",
			},
			expectedOffset:   4096,
			expectedSize:     1024,
			shouldPreserveCK: false,
			shouldPreserveIC: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			dstChunk := s3a.createDestinationChunk(tc.sourceChunk, tc.expectedOffset, tc.expectedSize)

			// Verify offset and size
			if dstChunk.Offset != tc.expectedOffset {
				t.Errorf("Expected offset %d, got %d", tc.expectedOffset, dstChunk.Offset)
			}
			if dstChunk.Size != tc.expectedSize {
				t.Errorf("Expected size %d, got %d", tc.expectedSize, dstChunk.Size)
			}

			// Verify CipherKey preservation
			if tc.shouldPreserveCK {
				if !bytes.Equal(dstChunk.CipherKey, tc.sourceChunk.CipherKey) {
					t.Errorf("CipherKey not preserved: expected %v, got %v", tc.sourceChunk.CipherKey, dstChunk.CipherKey)
				}
			} else {
				if len(dstChunk.CipherKey) > 0 {
					t.Errorf("Expected no CipherKey, got %v", dstChunk.CipherKey)
				}
			}

			// Verify IsCompressed preservation
			if dstChunk.IsCompressed != tc.shouldPreserveIC {
				t.Errorf("IsCompressed not preserved: expected %v, got %v", tc.shouldPreserveIC, dstChunk.IsCompressed)
			}

			// Verify ETag preservation
			if dstChunk.ETag != tc.sourceChunk.ETag {
				t.Errorf("ETag not preserved: expected %s, got %s", tc.sourceChunk.ETag, dstChunk.ETag)
			}
		})
	}
}

// TestEncryptedVolumeCopyScenario documents the expected behavior for encrypted volumes (issue #7530)
func TestEncryptedVolumeCopyScenario(t *testing.T) {
	t.Run("Scenario: Copy file on encrypted volume with multiple chunks", func(t *testing.T) {
		// Scenario description for issue #7530:
		// 1. Volume is started with -filer.encryptVolumeData
		// 2. File is uploaded via S3 (automatically encrypted, multiple chunks)
		// 3. File is copied/renamed via S3 CopyObject
		// 4. Copied file should be readable
		//
		// The bug was that IsCompressed flag was not preserved during copy,
		// causing the upload logic to potentially double-compress the data,
		// making the copied file unreadable.

		sourceChunks := []*filer_pb.FileChunk{
			{
				FileId:       "1,abc123",
				Offset:       0,
				Size:         4194304,
				CipherKey:    util.GenCipherKey(), // Simulates encrypted volume
				IsCompressed: true,                // Simulates compression
				ETag:         "etag1",
			},
			{
				FileId:       "2,def456",
				Offset:       4194304,
				Size:         4194304,
				CipherKey:    util.GenCipherKey(),
				IsCompressed: true,
				ETag:         "etag2",
			},
		}

		s3a := &S3ApiServer{}

		// Verify that createDestinationChunk preserves all necessary metadata
		for i, srcChunk := range sourceChunks {
			dstChunk := s3a.createDestinationChunk(srcChunk, srcChunk.Offset, srcChunk.Size)

			// Critical checks for issue #7530
			if !dstChunk.IsCompressed {
				t.Errorf("Chunk %d: IsCompressed flag MUST be preserved to prevent double-compression", i)
			}
			if !bytes.Equal(dstChunk.CipherKey, srcChunk.CipherKey) {
				t.Errorf("Chunk %d: CipherKey MUST be preserved for encrypted volumes", i)
			}
			if dstChunk.Offset != srcChunk.Offset {
				t.Errorf("Chunk %d: Offset must be preserved", i)
			}
			if dstChunk.Size != srcChunk.Size {
				t.Errorf("Chunk %d: Size must be preserved", i)
			}
			if dstChunk.ETag != srcChunk.ETag {
				t.Errorf("Chunk %d: ETag must be preserved", i)
			}
		}

		t.Log("✓ All chunk metadata properly preserved for encrypted volume copy scenario")
	})
}

// A volume-encrypted source must take the re-encrypting UploadPartCopy path:
// the raw chunk copy slices ciphertext the destination's whole-chunk cipher key
// can no longer decrypt, and reports the part's ETag from chunks that carry
// none (issue #10968).
func TestSourceEntryIsEncryptedForVolumeCipher(t *testing.T) {
	testCases := []struct {
		name  string
		entry *filer_pb.Entry
		want  bool
	}{
		{
			name:  "nil entry",
			entry: nil,
		},
		{
			name: "plaintext chunks",
			entry: &filer_pb.Entry{Chunks: []*filer_pb.FileChunk{
				{FileId: "1,abc123", Size: 1024, ETag: "etag1"},
			}},
		},
		{
			name: "volume-encrypted chunk",
			entry: &filer_pb.Entry{Chunks: []*filer_pb.FileChunk{
				{FileId: "1,abc123", Size: 1024, CipherKey: util.GenCipherKey()},
			}},
			want: true,
		},
		{
			name: "volume-encrypted second chunk",
			entry: &filer_pb.Entry{Chunks: []*filer_pb.FileChunk{
				{FileId: "1,abc123", Size: 1024, ETag: "etag1"},
				{FileId: "2,def456", Offset: 1024, Size: 1024, CipherKey: util.GenCipherKey()},
			}},
			want: true,
		},
		{
			name: "SSE-S3 chunk",
			entry: &filer_pb.Entry{Chunks: []*filer_pb.FileChunk{
				{FileId: "1,abc123", Size: 1024, SseType: filer_pb.SSEType_SSE_S3},
			}},
			want: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := sourceEntryIsEncrypted(tc.entry); got != tc.want {
				t.Errorf("sourceEntryIsEncrypted = %v, want %v", got, tc.want)
			}
		})
	}
}

// A ranged part copy asks the chunk stream for its slice; reading the whole
// object and discarding the prefix would make an N-part copy read the source
// N/2 times over.
func TestGetEncryptedStreamFromVolumesRangesInlineContent(t *testing.T) {
	s3a := &S3ApiServer{}
	entry := &filer_pb.Entry{Content: []byte("0123456789")}

	testCases := []struct {
		name   string
		offset int64
		size   int64
		want   string
	}{
		{name: "whole content", size: 10, want: "0123456789"},
		{name: "leading slice", size: 4, want: "0123"},
		{name: "middle slice", offset: 3, size: 4, want: "3456"},
		{name: "trailing slice", offset: 6, size: 4, want: "6789"},
		{name: "size past the end", offset: 8, size: 10, want: "89"},
		{name: "offset past the end", offset: 10, size: 4},
		{name: "empty range", size: 0},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			reader, err := s3a.getEncryptedStreamFromVolumes(context.Background(), entry, tc.offset, tc.size)
			if err != nil {
				t.Fatalf("getEncryptedStreamFromVolumes: %v", err)
			}
			defer reader.Close()
			got, err := io.ReadAll(reader)
			if err != nil {
				t.Fatalf("read: %v", err)
			}
			if string(got) != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestEncryptedStreamPrefetchAndSharedDownloadCache(t *testing.T) {
	util_http.InitGlobalHttpClient()
	key := GenerateTestSSECKey(9)
	customerKey := &SSECustomerKey{Algorithm: s3_constants.SSEAlgorithmAES256, Key: key.Key, KeyMD5: key.KeyMD5}
	plain := []byte("first part of a secret and second part of a secret")
	encrypted, iv, err := CreateSSECEncryptedReader(bytes.NewReader(plain), customerKey)
	require.NoError(t, err)
	ciphertext, err := io.ReadAll(encrypted)
	require.NoError(t, err)
	split := len(ciphertext) / 2
	chunks := []*filer_pb.FileChunk{
		{Fid: &filer_pb.FileId{VolumeId: 8, FileKey: 1, Cookie: 1}, Size: uint64(split)},
		{Fid: &filer_pb.FileId{VolumeId: 9, FileKey: 1, Cookie: 1}, Offset: int64(split), Size: uint64(len(ciphertext) - split)},
	}
	entry := &filer_pb.Entry{Attributes: &filer_pb.FuseAttributes{FileSize: uint64(len(ciphertext))}, Chunks: chunks}

	for _, tc := range []struct {
		name     string
		cache    bool
		prefetch int
	}{
		{name: "without disk cache"},
		{name: "shared disk cache", cache: true, prefetch: 1},
		{name: "prefetch disabled", cache: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			objects := map[string][]byte{
				chunks[0].GetFileIdString(): ciphertext[:split],
				chunks[1].GetFileIdString(): ciphertext[split:],
			}
			secondRequested := make(chan struct{})
			var once sync.Once
			volume := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fid := strings.TrimPrefix(r.URL.Path, "/")
				data, ok := objects[fid]
				if !ok {
					http.NotFound(w, r)
					return
				}
				if fid == chunks[1].GetFileIdString() {
					once.Do(func() { close(secondRequested) })
				}
				http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(data))
			}))
			defer volume.Close()
			addr := startFakeFiler(t, &manifestVolumeFiler{volumeServer: strings.TrimPrefix(volume.URL, "http://")})
			client := wdclient.NewFilerClient([]pb.ServerAddress{addr}, grpc.WithTransportCredentials(insecure.NewCredentials()), "")
			defer client.Close()

			option := &S3ApiServerOption{}
			if tc.cache {
				tiered := chunk_cache.NewTieredChunkCache(16<<20, t.TempDir(), 128, 1024*1024, nil)
				defer tiered.Shutdown()
				option.DownloadCache = &filer.DownloadCache{Cache: tiered, PrefetchCount: tc.prefetch}
				defer option.DownloadCache.Close()
			}
			readerCache, err := newS3ReaderCache(option, client)
			require.NoError(t, err)
			s3a := &S3ApiServer{option: option, filerClient: client, readerCache: readerCache, downloadCache: option.DownloadCache}

			stream, err := s3a.getEncryptedStreamFromVolumes(t.Context(), entry, 0, int64(len(ciphertext)))
			require.NoError(t, err)
			first := make([]byte, 1)
			_, err = io.ReadFull(stream, first)
			require.NoError(t, err)
			if tc.cache && tc.prefetch == 0 {
				select {
				case <-secondRequested:
					t.Fatal("prefetch disabled but next chunk was requested")
				case <-time.After(100 * time.Millisecond):
				}
			} else {
				select {
				case <-secondRequested:
				case <-time.After(5 * time.Second):
					t.Fatal("next chunk was not prefetched while reading the first")
				}
			}
			rest, err := io.ReadAll(stream)
			require.NoError(t, err)
			require.NoError(t, stream.Close())
			got := append(first, rest...)
			require.Equal(t, ciphertext, got)
			decrypted, err := CreateSSECDecryptedReader(bytes.NewReader(got), customerKey, iv)
			require.NoError(t, err)
			gotPlain, err := io.ReadAll(decrypted)
			require.NoError(t, err)
			require.Equal(t, plain, gotPlain)

			if tc.cache {
				require.Eventually(t, func() bool {
					return option.DownloadCache.Cache.HasChunk(chunks[0].GetFileIdString(), int64(split)) &&
						option.DownloadCache.Cache.HasChunk(chunks[1].GetFileIdString(), int64(len(ciphertext)-split))
				}, 5*time.Second, 10*time.Millisecond)
				volume.Close()
				request := httptest.NewRequest(http.MethodGet, "/bucket/object", nil)
				request.Header.Set("Range", "bytes=3-8")
				response := httptest.NewRecorder()
				require.NoError(t, s3a.streamFromVolumeServers(response, request, entry, "", "bucket", "object", ""))
				require.Equal(t, http.StatusPartialContent, response.Code)
				require.Equal(t, ciphertext[3:9], response.Body.Bytes())

				stream, err = s3a.getEncryptedStreamFromVolumes(t.Context(), entry, 3, 6)
				require.NoError(t, err)
				got, err = io.ReadAll(stream)
				require.NoError(t, err)
				require.NoError(t, stream.Close())
				require.Equal(t, ciphertext[3:9], got)

				start := int64(split - 3)
				stream, err = s3a.getEncryptedStreamFromVolumes(t.Context(), entry, start, 6)
				require.NoError(t, err)
				got, err = io.ReadAll(stream)
				require.NoError(t, err)
				require.NoError(t, stream.Close())
				require.Equal(t, ciphertext[start:start+6], got)
			} else {
				start := int64(split - 3)
				stream, err = s3a.getEncryptedStreamFromVolumes(t.Context(), entry, start, 6)
				require.NoError(t, err)
				got, err = io.ReadAll(stream)
				require.NoError(t, err)
				require.NoError(t, stream.Close())
				require.Equal(t, ciphertext[start:start+6], got)
			}
		})
	}
}

func TestS3DownloadCacheColdGetReusedByEncryptedStream(t *testing.T) {
	util_http.InitGlobalHttpClient()
	payload := []byte("chunk stored in the shared cache")
	chunk := &filer_pb.FileChunk{Fid: &filer_pb.FileId{VolumeId: 8, FileKey: 1, Cookie: 1}, Size: uint64(len(payload))}
	entry := &filer_pb.Entry{Attributes: &filer_pb.FuseAttributes{FileSize: uint64(len(payload))}, Chunks: []*filer_pb.FileChunk{chunk}}
	volume := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(payload))
	}))
	defer volume.Close()
	addr := startFakeFiler(t, &manifestVolumeFiler{volumeServer: strings.TrimPrefix(volume.URL, "http://")})
	client := wdclient.NewFilerClient([]pb.ServerAddress{addr}, grpc.WithTransportCredentials(insecure.NewCredentials()), "")
	defer client.Close()
	tiered := chunk_cache.NewTieredChunkCache(16<<20, t.TempDir(), 128, 1024*1024, nil)
	defer tiered.Shutdown()
	cache := &filer.DownloadCache{Cache: tiered, PrefetchCount: 1}
	defer cache.Close()
	option := &S3ApiServerOption{DownloadCache: cache}
	readerCache, err := newS3ReaderCache(option, client)
	require.NoError(t, err)
	s3a := &S3ApiServer{option: option, filerClient: client, readerCache: readerCache, downloadCache: cache}
	response := httptest.NewRecorder()
	err = s3a.streamFromVolumeServers(response, httptest.NewRequest(http.MethodGet, "/bucket/object", nil), entry, "", "bucket", "object", "")
	require.NoError(t, err)
	require.Equal(t, payload, response.Body.Bytes())
	require.True(t, tiered.HasChunk(chunk.GetFileIdString(), int64(len(payload))))

	volume.Close()
	stream, err := s3a.getEncryptedStreamFromVolumes(t.Context(), entry, 2, 8)
	require.NoError(t, err)
	got, err := io.ReadAll(stream)
	require.NoError(t, err)
	require.NoError(t, stream.Close())
	require.Equal(t, payload[2:10], got)
}

func TestDetermineUnifiedCopyStrategySSES3(t *testing.T) {
	testCases := []struct {
		name     string
		state    *EncryptionState
		expected UnifiedCopyStrategy
	}{
		{
			name: "SSE-S3 to SSE-S3 direct copy",
			state: &EncryptionState{
				SrcSSES3: true,
				DstSSES3: true,
			},
			expected: CopyStrategyDirect,
		},
		{
			name: "SSE-S3 to plain decrypt copy",
			state: &EncryptionState{
				SrcSSES3: true,
				DstSSES3: false,
			},
			expected: CopyStrategyDecrypt,
		},
		{
			name: "Plain to SSE-S3 encrypt copy",
			state: &EncryptionState{
				SrcSSES3: false,
				DstSSES3: true,
			},
			expected: CopyStrategyEncrypt,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			strategy, err := DetermineUnifiedCopyStrategy(tc.state, nil, nil)
			if err != nil {
				t.Fatalf("DetermineUnifiedCopyStrategy failed: %v", err)
			}
			if strategy != tc.expected {
				t.Errorf("expected strategy %v, got %v", tc.expected, strategy)
			}
		})
	}
}

func TestDecryptChunkVolumeCipher(t *testing.T) {
	s3a := &S3ApiServer{}
	plainData := []byte("hello-seaweedfs-encrypted-volume-data-verification-test")

	t.Run("unencrypted chunk passes through", func(t *testing.T) {
		chunk := &filer_pb.FileChunk{
			CipherKey: nil,
		}
		got, err := s3a.decryptChunkVolumeCipher(plainData, chunk)
		if err != nil {
			t.Fatalf("decryptChunkVolumeCipher failed: %v", err)
		}
		if !bytes.Equal(got, plainData) {
			t.Fatalf("expected %q, got %q", plainData, got)
		}
	})

	t.Run("volume cipher encrypted chunk decrypts correctly", func(t *testing.T) {
		cipherKey := util.GenCipherKey()
		encrypted, err := util.Encrypt(plainData, cipherKey)
		if err != nil {
			t.Fatalf("Encrypt failed: %v", err)
		}

		chunk := &filer_pb.FileChunk{
			CipherKey: cipherKey,
		}
		got, err := s3a.decryptChunkVolumeCipher(encrypted, chunk)
		if err != nil {
			t.Fatalf("decryptChunkVolumeCipher failed: %v", err)
		}
		if !bytes.Equal(got, plainData) {
			t.Fatalf("expected %q, got %q", plainData, got)
		}
	})

	t.Run("volume cipher encrypted and compressed chunk decrypts correctly", func(t *testing.T) {
		cipherKey := util.GenCipherKey()
		compressed, err := util.GzipData(plainData)
		if err != nil {
			t.Fatalf("GzipData failed: %v", err)
		}
		encrypted, err := util.Encrypt(compressed, cipherKey)
		if err != nil {
			t.Fatalf("Encrypt failed: %v", err)
		}

		chunk := &filer_pb.FileChunk{
			CipherKey:    cipherKey,
			IsCompressed: true,
		}
		got, err := s3a.decryptChunkVolumeCipher(encrypted, chunk)
		if err != nil {
			t.Fatalf("decryptChunkVolumeCipher failed: %v", err)
		}
		if !bytes.Equal(got, plainData) {
			t.Fatalf("expected %q, got %q", plainData, got)
		}
	})
}
