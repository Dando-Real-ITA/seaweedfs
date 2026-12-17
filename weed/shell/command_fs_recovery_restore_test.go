package shell

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"testing"

	"github.com/seaweedfs/seaweedfs/weed/pb/filer_pb"
	"github.com/seaweedfs/seaweedfs/weed/storage/needle"
	"github.com/seaweedfs/seaweedfs/weed/storage/needle_map"
	"github.com/seaweedfs/seaweedfs/weed/storage/types"
	"google.golang.org/protobuf/proto"
)

type recoveryRestoreTestPayload struct {
	data     []byte
	gzipped  bool
	mimeType string
}

type recoveryRestoreTestUpload struct {
	data     []byte
	gzipped  bool
	mimeType string
}

type recoveryRestoreTestFixture struct {
	payloads       map[string]recoveryRestoreTestPayload
	uploads        map[string]recoveryRestoreTestUpload
	nextID         uint64
	createRequest  *filer_pb.CreateEntryRequest
	createErr      error
	commitOnError  bool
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
		readChunk: func(_ context.Context, chunk *filer_pb.FileChunk) ([]byte, bool, string, error) {
			payload, ok := fixture.payloads[chunk.GetFileIdString()]
			if !ok {
				return nil, false, "", errors.New("payload missing")
			}
			return append([]byte(nil), payload.data...), payload.gzipped, payload.mimeType, nil
		},
		uploadChunk: func(_ context.Context, _ restoreTarget, data []byte, gzipped bool, mimeType string, avoid map[string]struct{}) (string, string, error) {
			for {
				fileID := needle.NewFileId(9, fixture.nextID, 0xabcdef01).String()
				fixture.nextID++
				if _, exists := avoid[fileID]; exists {
					continue
				}
				fixture.uploads[fileID] = recoveryRestoreTestUpload{
					data:     append([]byte(nil), data...),
					gzipped:  gzipped,
					mimeType: mimeType,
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
