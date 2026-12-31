package shell

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/seaweedfs/seaweedfs/weed/operation"
	"github.com/seaweedfs/seaweedfs/weed/pb/filer_pb"
	"github.com/seaweedfs/seaweedfs/weed/storage/needle"
	"github.com/seaweedfs/seaweedfs/weed/storage/needle_map"
	"github.com/seaweedfs/seaweedfs/weed/storage/types"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

type recoveryRestoreTestPayload struct {
	data           []byte
	gzipped        bool
	mimeType       string
	volumeManifest bool
}

type recoveryRestoreTestUpload struct {
	data           []byte
	gzipped        bool
	mimeType       string
	volumeManifest bool
}

type recoveryRestoreTestFixture struct {
	payloads       map[string]recoveryRestoreTestPayload
	uploads        map[string]recoveryRestoreTestUpload
	nextID         uint64
	createRequest  *filer_pb.CreateEntryRequest
	createErr      error
	commitOnError  bool
	uploadCalls    int
	uploadErrAt    int
	uploadErr      error
	currentEntry   *filer_pb.Entry
	lookupErr      error
	cleanupUploads []orphanedNeedle
}

func newRecoveryRestoreTestFixture() *recoveryRestoreTestFixture {
	return &recoveryRestoreTestFixture{
		payloads: make(map[string]recoveryRestoreTestPayload),
		uploads:  make(map[string]recoveryRestoreTestUpload),
		nextID:   1,
	}
}

func (fixture *recoveryRestoreTestFixture) ops() recoveryRestoreOps {
	return recoveryRestoreOps{
		readChunk: func(_ context.Context, chunk *filer_pb.FileChunk) (recoveryChunkPayload, error) {
			payload, ok := fixture.payloads[chunk.GetFileIdString()]
			if !ok {
				return recoveryChunkPayload{}, errors.New("payload missing")
			}
			return recoveryChunkPayload{
				data:           append([]byte(nil), payload.data...),
				gzipped:        payload.gzipped,
				mimeType:       payload.mimeType,
				volumeManifest: payload.volumeManifest,
			}, nil
		},
		uploadChunk: func(_ context.Context, _ restoreTarget, data []byte, gzipped bool, mimeType string, volumeManifest bool, avoid map[string]struct{}) (string, string, error) {
			fixture.uploadCalls++
			if fixture.uploadCalls == fixture.uploadErrAt {
				return "", "", fixture.uploadErr
			}
			for {
				fileID := needle.NewFileId(9, fixture.nextID, 0xabcdef01).String()
				fixture.nextID++
				if _, exists := avoid[fileID]; exists {
					continue
				}
				fixture.uploads[fileID] = recoveryRestoreTestUpload{
					data:           append([]byte(nil), data...),
					gzipped:        gzipped,
					mimeType:       mimeType,
					volumeManifest: volumeManifest,
				}
				return fileID, "auth-" + fileID, nil
			}
		},
		createEntry: func(_ context.Context, request *filer_pb.CreateEntryRequest) error {
			fixture.createRequest = proto.Clone(request).(*filer_pb.CreateEntryRequest)
			if fixture.createErr == nil || fixture.commitOnError {
				fixture.currentEntry = proto.Clone(request.Entry).(*filer_pb.Entry)
			}
			return fixture.createErr
		},
		lookupEntry: func(_ context.Context, _, _ string) (*filer_pb.Entry, error) {
			if fixture.lookupErr != nil {
				return nil, fixture.lookupErr
			}
			if fixture.currentEntry == nil {
				return nil, filer_pb.ErrNotFound
			}
			return proto.Clone(fixture.currentEntry).(*filer_pb.Entry), nil
		},
		cleanup: func(_ string, uploads []orphanedNeedle) {
			fixture.cleanupUploads = append(fixture.cleanupUploads, uploads...)
		},
	}
}

func TestRestoreRecoveryEntryRebuildsVolumeLevelChunkManifest(t *testing.T) {
	fixture := newRecoveryRestoreTestFixture()
	manifestID := needle.NewFileId(7, 10, 0x10101010).String()
	firstID := needle.NewFileId(7, 11, 0x11111111).String()
	secondID := needle.NewFileId(7, 12, 0x12121212).String()
	firstData, secondData := []byte("first-"), []byte("second")
	manifestData, err := json.Marshal(&operation.ChunkManifest{
		Name: "old-name",
		Mime: "text/plain",
		Size: int64(len(firstData) + len(secondData)),
		Chunks: operation.ChunkList{
			{Fid: firstID, Offset: 0, Size: int64(len(firstData))},
			{Fid: secondID, Offset: int64(len(firstData)), Size: int64(len(secondData))},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	fixture.payloads[manifestID] = recoveryRestoreTestPayload{
		data: manifestData, mimeType: "application/json", volumeManifest: true,
	}
	fixture.payloads[firstID] = recoveryRestoreTestPayload{data: firstData}
	fixture.payloads[secondID] = recoveryRestoreTestPayload{data: secondData}
	entry := recoveryTestEntry([]*filer_pb.FileChunk{
		recoveryTestChunk(manifestID, uint64(len(firstData)+len(secondData)), 0, "", false),
	}, uint64(len(firstData)+len(secondData)))

	restored, err := restoreRecoveryEntry(context.Background(), &filer_pb.SubscribeMetadataResponse{
		EventNotification: &filer_pb.EventNotification{OldEntry: entry},
	}, "/data/old-name", "/recovery/file", fixture.ops())
	if err != nil {
		t.Fatal(err)
	}
	newManifestID := restored.Chunks[0].GetFileIdString()
	if newManifestID == manifestID || restored.Chunks[0].IsCompressed {
		t.Fatalf("restored volume manifest chunk = %+v", restored.Chunks[0])
	}
	manifestUpload, ok := fixture.uploads[newManifestID]
	if !ok || !manifestUpload.volumeManifest || manifestUpload.gzipped {
		t.Fatalf("volume manifest upload = %+v, found=%v", manifestUpload, ok)
	}
	rewritten := &operation.ChunkManifest{}
	if err := json.Unmarshal(manifestUpload.data, rewritten); err != nil {
		t.Fatal(err)
	}
	if rewritten.Size != int64(len(firstData)+len(secondData)) ||
		rewritten.Mime != "text/plain" || rewritten.Name != "file" || len(rewritten.Chunks) != 2 {
		t.Fatalf("rewritten volume manifest = %+v", rewritten)
	}
	for i, oldID := range []string{firstID, secondID} {
		newID := rewritten.Chunks[i].Fid
		if newID == oldID {
			t.Fatalf("volume manifest child %d still references old ID %s", i, oldID)
		}
		upload, ok := fixture.uploads[newID]
		if !ok || upload.volumeManifest || !bytes.Equal(upload.data, [][]byte{firstData, secondData}[i]) {
			t.Fatalf("volume child upload %d = %+v, found=%v", i, upload, ok)
		}
	}
	if len(fixture.createRequest.ChunkAuth) != 3 {
		t.Fatalf("chunk auth contains %d uploads, want two children and manifest", len(fixture.createRequest.ChunkAuth))
	}
}

func TestRestoreRecoveryVolumeManifestConflictCleanupDeletesOnlyRootManifest(t *testing.T) {
	fixture := newRecoveryRestoreTestFixture()
	manifestID := needle.NewFileId(7, 30, 0x30303030).String()
	childID := needle.NewFileId(7, 31, 0x31313131).String()
	content := []byte("volume child")
	manifestData, err := json.Marshal(&operation.ChunkManifest{
		Size: int64(len(content)),
		Chunks: operation.ChunkList{
			{Fid: childID, Offset: 0, Size: int64(len(content))},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	fixture.payloads[manifestID] = recoveryRestoreTestPayload{data: manifestData, volumeManifest: true}
	fixture.payloads[childID] = recoveryRestoreTestPayload{data: content}
	fixture.createErr = errors.New("destination already exists")
	fixture.currentEntry = recoveryTestEntry(nil, 0)
	fixture.currentEntry.Name = "file"
	entry := recoveryTestEntry([]*filer_pb.FileChunk{
		recoveryTestChunk(manifestID, uint64(len(content)), 0, "", false),
	}, uint64(len(content)))

	if _, err := restoreRecoveryEntry(context.Background(), &filer_pb.SubscribeMetadataResponse{
		EventNotification: &filer_pb.EventNotification{OldEntry: entry},
	}, "/data/old-name", "/recovery/file", fixture.ops()); err == nil {
		t.Fatal("expected destination conflict")
	}
	if len(fixture.cleanupUploads) != 1 {
		t.Fatalf("cleanup contains %d uploads, want only the root volume manifest", len(fixture.cleanupUploads))
	}
	manifestUploadID := ""
	for id, upload := range fixture.uploads {
		if upload.volumeManifest {
			manifestUploadID = id
		}
	}
	if manifestUploadID == "" || fixture.cleanupUploads[0].fileId != manifestUploadID {
		t.Fatalf("cleanup = %+v, want only volume manifest %s", fixture.cleanupUploads, manifestUploadID)
	}
}

func TestRecoveryRewriteVolumeManifestRejectsInvalidStructure(t *testing.T) {
	tests := []struct {
		name         string
		data         string
		expectedSize uint64
	}{
		{name: "nil child", data: `{"size":0,"chunks":[null]}`},
		{name: "gap", data: `{"size":2,"chunks":[{"fid":"7,00000001","offset":1,"size":1}]}`, expectedSize: 2},
		{name: "size mismatch", data: `{"size":1,"chunks":[]}`, expectedSize: 1},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			state := &recoveryCopyState{}
			if _, _, err := state.rewriteVolumeManifest([]byte(test.data), test.expectedSize, 0); err == nil {
				t.Fatal("expected invalid volume manifest to be rejected")
			}
		})
	}
}

func TestRestoreRecoveryEntryCleansVolumeManifestChildrenWhenChildIsMissing(t *testing.T) {
	for _, test := range []struct {
		name        string
		missing     bool
		corruptData []byte
	}{
		{name: "missing child", missing: true},
		{name: "corrupt child", corruptData: []byte("bad")},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newRecoveryRestoreTestFixture()
			manifestID := needle.NewFileId(7, 20, 0x20202020).String()
			childID := needle.NewFileId(7, 21, 0x21212121).String()
			failingID := needle.NewFileId(7, 22, 0x22222222).String()
			childData := []byte("first")
			failingData := []byte("second")
			manifestData, err := json.Marshal(&operation.ChunkManifest{
				Size: int64(len(childData) + len(failingData)),
				Chunks: operation.ChunkList{
					{Fid: childID, Offset: 0, Size: int64(len(childData))},
					{Fid: failingID, Offset: int64(len(childData)), Size: int64(len(failingData))},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			fixture.payloads[manifestID] = recoveryRestoreTestPayload{data: manifestData, volumeManifest: true}
			fixture.payloads[childID] = recoveryRestoreTestPayload{data: childData}
			if !test.missing {
				fixture.payloads[failingID] = recoveryRestoreTestPayload{data: test.corruptData}
			}
			entry := recoveryTestEntry([]*filer_pb.FileChunk{
				recoveryTestChunk(manifestID, uint64(len(childData)+len(failingData)), 0, "", false),
			}, uint64(len(childData)+len(failingData)))

			if _, err := restoreRecoveryEntry(context.Background(), &filer_pb.SubscribeMetadataResponse{
				EventNotification: &filer_pb.EventNotification{OldEntry: entry},
			}, "/data/old-name", "/recovery/file", fixture.ops()); err == nil {
				t.Fatal("expected an incomplete historical volume manifest error")
			}
			if fixture.createRequest != nil {
				t.Fatal("CreateEntry ran after an incomplete volume manifest copy")
			}
			if len(fixture.uploads) != 1 || len(fixture.cleanupUploads) != 1 {
				t.Fatalf("uploads=%d cleanup=%d, want the successfully uploaded child cleaned up", len(fixture.uploads), len(fixture.cleanupUploads))
			}
		})
	}
}

func TestRestoreRecoveryEntryCleansUploadsWhenVolumeManifestWriteFails(t *testing.T) {
	for _, test := range []struct {
		name        string
		failAt      int
		wantUploads int
	}{
		{name: "second child", failAt: 2, wantUploads: 1},
		{name: "manifest root", failAt: 3, wantUploads: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newRecoveryRestoreTestFixture()
			fixture.uploadErrAt = test.failAt
			fixture.uploadErr = errors.New("injected volume write failure")
			manifestID := needle.NewFileId(7, 30, 0x30303030).String()
			firstID := needle.NewFileId(7, 31, 0x31313131).String()
			secondID := needle.NewFileId(7, 32, 0x32323232).String()
			firstData, secondData := []byte("first"), []byte("second")
			manifestData, err := json.Marshal(&operation.ChunkManifest{
				Size: int64(len(firstData) + len(secondData)),
				Chunks: operation.ChunkList{
					{Fid: firstID, Offset: 0, Size: int64(len(firstData))},
					{Fid: secondID, Offset: int64(len(firstData)), Size: int64(len(secondData))},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			fixture.payloads[manifestID] = recoveryRestoreTestPayload{data: manifestData, volumeManifest: true}
			fixture.payloads[firstID] = recoveryRestoreTestPayload{data: firstData}
			fixture.payloads[secondID] = recoveryRestoreTestPayload{data: secondData}
			entry := recoveryTestEntry([]*filer_pb.FileChunk{
				recoveryTestChunk(manifestID, uint64(len(firstData)+len(secondData)), 0, "", false),
			}, uint64(len(firstData)+len(secondData)))

			_, err = restoreRecoveryEntry(context.Background(), &filer_pb.SubscribeMetadataResponse{
				EventNotification: &filer_pb.EventNotification{OldEntry: entry},
			}, "/data/old-name", "/recovery/file", fixture.ops())
			if err == nil || !strings.Contains(err.Error(), "injected volume write failure") {
				t.Fatalf("restore error = %v, want injected write failure", err)
			}
			if fixture.createRequest != nil || fixture.currentEntry != nil {
				t.Fatal("CreateEntry published an incomplete volume manifest")
			}
			if len(fixture.uploads) != test.wantUploads || len(fixture.cleanupUploads) != test.wantUploads {
				t.Fatalf("uploads=%d cleanup=%d, want %d successful uploads cleaned up",
					len(fixture.uploads), len(fixture.cleanupUploads), test.wantUploads)
			}
			cleaned := make(map[string]struct{}, len(fixture.cleanupUploads))
			for _, upload := range fixture.cleanupUploads {
				cleaned[upload.fileId] = struct{}{}
			}
			for fileID := range fixture.uploads {
				if _, ok := cleaned[fileID]; !ok {
					t.Errorf("successful upload %s was not scheduled for cleanup", fileID)
				}
			}
		})
	}
}

func TestReadRecoveryChunkFromHTTPFetchesRawVolumeManifest(t *testing.T) {
	manifest := []byte(`{"name":"file","mime":"text/plain","size":0,"chunks":[]}`)
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.URL.Query().Get("readDeleted") != "true" {
			t.Errorf("readDeleted = %q, want true", r.URL.Query().Get("readDeleted"))
		}
		if requests == 1 {
			if r.URL.Query().Get("cm") != "" {
				t.Errorf("initial cm = %q, want unset", r.URL.Query().Get("cm"))
			}
			w.Header().Set("X-File-Store", "chunked")
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.URL.Query().Get("cm") != "false" {
			t.Errorf("raw manifest cm = %q, want false", r.URL.Query().Get("cm"))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(manifest)
	}))
	defer server.Close()

	payload, err := readRecoveryChunkFromHTTP(context.Background(), strings.TrimPrefix(server.URL, "http://"),
		needle.NewFileId(7, 1, 0xabcdef01).String())
	if err != nil {
		t.Fatal(err)
	}
	if !payload.volumeManifest || payload.mimeType != "application/json" || !bytes.Equal(payload.data, manifest) {
		t.Fatalf("payload = %+v, want raw volume manifest", payload)
	}
	if requests != 2 {
		t.Fatalf("HTTP requests = %d, want initial probe and raw manifest read", requests)
	}
}

func TestVerifyRestoredVolumeManifestFlagUsesRangeRead(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") != "bytes=0-0" {
			t.Errorf("Range = %q, want bytes=0-0", r.Header.Get("Range"))
		}
		w.Header().Set("X-File-Store", "chunked")
		w.WriteHeader(http.StatusPartialContent)
	}))
	defer server.Close()

	if err := verifyRestoredVolumeManifestFlag(context.Background(), server.URL, needle.NewFileId(7, 1, 0xabcdef01).String()); err != nil {
		t.Fatal(err)
	}
}

func recoveryTestChunk(fileID string, size uint64, offset int64, etag string, manifest bool) *filer_pb.FileChunk {
	fid, err := filer_pb.ToFileIdObject(fileID)
	if err != nil {
		panic(err)
	}
	return &filer_pb.FileChunk{
		Fid:             fid,
		Offset:          offset,
		Size:            size,
		ETag:            etag,
		IsChunkManifest: manifest,
		ModifiedTsNs:    1_700_000_000_000_000_000,
	}
}

func recoveryTestEntry(chunks []*filer_pb.FileChunk, size uint64) *filer_pb.Entry {
	return &filer_pb.Entry{
		Name:   "old-name",
		Chunks: chunks,
		Attributes: &filer_pb.FuseAttributes{
			FileSize: size,
			Mtime:    1_700_000_000,
			Crtime:   1_600_000_000,
			Mime:     "text/plain",
			FileMode: 0644,
		},
	}
}

func TestRestoreRecoveryEntryCopiesToFreshChunkAndCreatesExclusively(t *testing.T) {
	fixture := newRecoveryRestoreTestFixture()
	oldID := needle.NewFileId(7, 42, 0x10203040).String()
	content := []byte("hello")
	fixture.payloads[oldID] = recoveryRestoreTestPayload{data: content, mimeType: "text/plain"}
	entry := recoveryTestEntry([]*filer_pb.FileChunk{recoveryTestChunk(oldID, uint64(len(content)), 12, etagOf(content), false)}, uint64(len(content)))

	restored, err := restoreRecoveryEntry(context.Background(), &filer_pb.SubscribeMetadataResponse{
		EventNotification: &filer_pb.EventNotification{OldEntry: entry},
	}, "/data/old-name", "/recovery/new-name", fixture.ops())
	if err != nil {
		t.Fatal(err)
	}
	request := fixture.createRequest
	if request == nil {
		t.Fatal("CreateEntry was not called")
	}
	if !request.OExcl || !request.Fsync || !request.RequireNoTtl {
		t.Fatalf("create safeguards = OExcl:%v Fsync:%v RequireNoTtl:%v", request.OExcl, request.Fsync, request.RequireNoTtl)
	}
	if request.Directory != "/recovery" || restored.Name != "new-name" {
		t.Fatalf("created %s/%s, want /recovery/new-name", request.Directory, restored.Name)
	}
	if restored.CommitTsNs != 0 || restored.Attributes.Mtime != entry.Attributes.Mtime ||
		restored.Attributes.Crtime != entry.Attributes.Crtime || restored.Attributes.Mime != entry.Attributes.Mime {
		t.Fatalf("restored metadata was not preserved: %+v", restored)
	}
	newID := restored.Chunks[0].GetFileIdString()
	if newID == oldID {
		t.Fatal("restored entry still references the tombstoned file ID")
	}
	upload, ok := fixture.uploads[newID]
	if !ok || !bytes.Equal(upload.data, content) || upload.gzipped || upload.mimeType != "text/plain" {
		t.Fatalf("uploaded chunk = %+v, found=%v", upload, ok)
	}
	if request.ChunkAuth[newID] != "auth-"+newID {
		t.Fatalf("chunk authorization = %q, want assignment token", request.ChunkAuth[newID])
	}
	if restored.Chunks[0].Offset != 12 || restored.Chunks[0].Size != uint64(len(content)) {
		t.Fatalf("chunk metadata changed: %+v", restored.Chunks[0])
	}
}

func TestRestoreRecoveryEntryRebuildsNestedChunkManifests(t *testing.T) {
	fixture := newRecoveryRestoreTestFixture()
	manifestID := needle.NewFileId(7, 1, 0x11111111).String()
	childID := needle.NewFileId(7, 2, 0x22222222).String()
	content := []byte("manifest payload")
	manifestBytes, err := proto.Marshal(&filer_pb.FileChunkManifest{
		Chunks: []*filer_pb.FileChunk{recoveryTestChunk(childID, uint64(len(content)), 0, etagOf(content), false)},
	})
	if err != nil {
		t.Fatal(err)
	}
	fixture.payloads[manifestID] = recoveryRestoreTestPayload{data: manifestBytes}
	fixture.payloads[childID] = recoveryRestoreTestPayload{data: content}
	entry := recoveryTestEntry([]*filer_pb.FileChunk{recoveryTestChunk(manifestID, uint64(len(content)), 0, "", true)}, uint64(len(content)))

	restored, err := restoreRecoveryEntry(context.Background(), &filer_pb.SubscribeMetadataResponse{
		EventNotification: &filer_pb.EventNotification{OldEntry: entry},
	}, "/data/old-name", "/recovery/file", fixture.ops())
	if err != nil {
		t.Fatal(err)
	}
	newManifestID := restored.Chunks[0].GetFileIdString()
	if newManifestID == manifestID || !restored.Chunks[0].IsChunkManifest || restored.Chunks[0].IsCompressed {
		t.Fatalf("restored manifest chunk = %+v", restored.Chunks[0])
	}
	manifestUpload, ok := fixture.uploads[newManifestID]
	if !ok || manifestUpload.gzipped {
		t.Fatalf("rewritten manifest upload = %+v, found=%v", manifestUpload, ok)
	}
	rewritten := &filer_pb.FileChunkManifest{}
	if err := proto.Unmarshal(manifestUpload.data, rewritten); err != nil {
		t.Fatal(err)
	}
	if len(rewritten.Chunks) != 1 || rewritten.Chunks[0].GetFileIdString() == childID {
		t.Fatalf("rewritten manifest chunks = %+v", rewritten.Chunks)
	}
	if _, ok := fixture.uploads[rewritten.Chunks[0].GetFileIdString()]; !ok {
		t.Fatal("rewritten manifest references an unuploaded child")
	}
	if len(fixture.createRequest.ChunkAuth) != 2 {
		t.Fatalf("chunk auth contains %d uploads, want child and manifest", len(fixture.createRequest.ChunkAuth))
	}
}

func TestRestoreRecoveryEntryCleansUploadsWhenPreparationFails(t *testing.T) {
	fixture := newRecoveryRestoreTestFixture()
	firstID := needle.NewFileId(7, 1, 0x11111111).String()
	missingID := needle.NewFileId(7, 2, 0x22222222).String()
	content := []byte("first")
	fixture.payloads[firstID] = recoveryRestoreTestPayload{data: content}
	entry := recoveryTestEntry([]*filer_pb.FileChunk{
		recoveryTestChunk(firstID, uint64(len(content)), 0, etagOf(content), false),
		recoveryTestChunk(missingID, 4, 5, "", false),
	}, 9)

	_, err := restoreRecoveryEntry(context.Background(), &filer_pb.SubscribeMetadataResponse{
		EventNotification: &filer_pb.EventNotification{OldEntry: entry},
	}, "/data/old-name", "/recovery/file", fixture.ops())
	if err == nil {
		t.Fatal("expected a missing historical payload error")
	}
	if len(fixture.createRequest.GetEntry().GetChunks()) != 0 {
		t.Fatal("CreateEntry ran after an incomplete file copy")
	}
	if len(fixture.uploads) != 1 || len(fixture.cleanupUploads) != 1 {
		t.Fatalf("uploads=%d cleanup=%d, want one uploaded chunk cleaned up", len(fixture.uploads), len(fixture.cleanupUploads))
	}
}

func TestRestoreRecoveryEntryReconcilesAmbiguousMetadataCommit(t *testing.T) {
	fixture := newRecoveryRestoreTestFixture()
	oldID := needle.NewFileId(7, 42, 0x10203040).String()
	content := []byte("hello")
	fixture.payloads[oldID] = recoveryRestoreTestPayload{data: content}
	fixture.createErr = errors.New("connection lost after filer commit")
	fixture.commitOnError = true
	entry := recoveryTestEntry([]*filer_pb.FileChunk{recoveryTestChunk(oldID, uint64(len(content)), 0, etagOf(content), false)}, uint64(len(content)))

	restored, err := restoreRecoveryEntry(context.Background(), &filer_pb.SubscribeMetadataResponse{
		EventNotification: &filer_pb.EventNotification{OldEntry: entry},
	}, "/data/old-name", "/recovery/file", fixture.ops())
	if err != nil {
		t.Fatal(err)
	}
	if restored == nil || len(fixture.cleanupUploads) != 0 {
		t.Fatalf("restored=%v cleanup=%d; commit should be reconciled without deleting its chunks", restored != nil, len(fixture.cleanupUploads))
	}
}

func TestRestoreRecoveryEntryCleansUploadsAfterDestinationConflict(t *testing.T) {
	fixture := newRecoveryRestoreTestFixture()
	oldID := needle.NewFileId(7, 42, 0x10203040).String()
	content := []byte("hello")
	fixture.payloads[oldID] = recoveryRestoreTestPayload{data: content}
	fixture.createErr = errors.New("destination already exists")
	fixture.currentEntry = recoveryTestEntry(nil, 0)
	fixture.currentEntry.Name = "new-name"
	entry := recoveryTestEntry([]*filer_pb.FileChunk{
		recoveryTestChunk(oldID, uint64(len(content)), 0, etagOf(content), false),
	}, uint64(len(content)))

	if _, err := restoreRecoveryEntry(context.Background(), &filer_pb.SubscribeMetadataResponse{
		EventNotification: &filer_pb.EventNotification{OldEntry: entry},
	}, "/data/old-name", "/recovery/new-name", fixture.ops()); err == nil {
		t.Fatal("expected destination conflict")
	}
	if len(fixture.cleanupUploads) != 1 {
		t.Fatalf("cleanup removed %d uploads, want the unreferenced upload", len(fixture.cleanupUploads))
	}
}

// A create that may still commit after the lookup finds the destination empty
// must keep its uploads; only a rejected create can release them.
func TestRestoreRecoveryEntryKeepsUploadsWhenCommitOutcomeIsUnknown(t *testing.T) {
	for _, test := range []struct {
		name      string
		createErr error
		cleaned   bool
	}{
		{"transport", fmt.Errorf("CreateEntry: %w", status.Error(codes.Unavailable, "transport is closing")), false},
		{"timeout", fmt.Errorf("CreateEntry: %w", status.Error(codes.DeadlineExceeded, "context deadline exceeded")), false},
		{"canceled", fmt.Errorf("CreateEntry: %w", context.Canceled), false},
		{"server internal", fmt.Errorf("CreateEntry: %w", status.Error(codes.Internal, "stream reset")), false},
		{"invalid argument", fmt.Errorf("CreateEntry: %w", status.Error(codes.InvalidArgument, "chunk auth")), true},
		{"filer verdict", fmt.Errorf("CreateEntry /recovery/file: %w", filer_pb.ErrReadOnly), true},
		{"response error", fmt.Errorf("CreateEntry: %w", errors.New("filer refused")), true},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newRecoveryRestoreTestFixture()
			oldID := needle.NewFileId(7, 42, 0x10203040).String()
			content := []byte("hello")
			fixture.payloads[oldID] = recoveryRestoreTestPayload{data: content}
			fixture.createErr = test.createErr
			entry := recoveryTestEntry([]*filer_pb.FileChunk{recoveryTestChunk(oldID, uint64(len(content)), 0, etagOf(content), false)}, uint64(len(content)))

			_, err := restoreRecoveryEntry(context.Background(), &filer_pb.SubscribeMetadataResponse{
				EventNotification: &filer_pb.EventNotification{OldEntry: entry},
			}, "/data/old-name", "/recovery/file", fixture.ops())
			if !errors.Is(err, test.createErr) {
				t.Fatalf("error = %v, want it to wrap %v", err, test.createErr)
			}
			if cleaned := len(fixture.cleanupUploads) == 1; cleaned != test.cleaned {
				t.Fatalf("cleanup removed %d uploads, want cleaned=%v", len(fixture.cleanupUploads), test.cleaned)
			}
		})
	}
}

func TestRecoveryPlainChunkDecompressesMetadataCompressedPayload(t *testing.T) {
	content := []byte("compressed historical payload")
	var buffer bytes.Buffer
	writer := gzip.NewWriter(&buffer)
	if _, err := writer.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	plain, err := recoveryPlainChunk(buffer.Bytes(), true)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(plain, content) {
		t.Fatalf("decompressed payload = %q, want %q", plain, content)
	}
}

func TestRecoveryIndexFindsRetainedPayloadBeforeTombstone(t *testing.T) {
	key := types.NeedleId(7)
	payloadOffset := types.ToOffset(128)
	tombstoneOffset := types.ToOffset(256)
	indexBytes := append(
		needle_map.ToBytes(key, payloadOffset, types.Size(12)),
		needle_map.ToBytes(key, tombstoneOffset, types.TombstoneFileSize)...,
	)

	needles, err := readRestoreIndex(bytes.NewReader(indexBytes), int64(len(indexBytes)), "retained test index")
	if err != nil {
		t.Fatal(err)
	}
	location, found := needles[key]
	if !found || location.offset != payloadOffset || location.size != 12 {
		t.Fatalf("retained payload location = %+v, found=%v", location, found)
	}
}
