package recovery

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/seaweedfs/seaweedfs/weed/filer"
	"github.com/seaweedfs/seaweedfs/weed/operation"
	"github.com/seaweedfs/seaweedfs/weed/pb"
	"github.com/seaweedfs/seaweedfs/weed/pb/filer_pb"
	"github.com/seaweedfs/seaweedfs/weed/shell"
	"github.com/seaweedfs/seaweedfs/weed/storage/needle"
	"github.com/seaweedfs/seaweedfs/weed/util"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

type recoveryVolumeManifestLayout struct {
	collection  string
	source      string
	destination string
	first       []byte
	second      []byte
	content     []byte
	manifest    []byte
	firstID     string
	secondID    string
	manifestID  string
	volumeIDs   []uint32
	event       string
}

func TestRecoveryVolumeChunkedManifestDisposableCluster(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping disposable-cluster integration test in short mode")
	}
	weed := findWeedBinary()
	if weed == "" {
		t.Skip("weed binary not found; set WEED_BINARY to a built binary to run this integration test")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	retention := 2 * time.Minute
	cluster, err := startPitrIntegrationClusterWith(ctx, weed, t.TempDir(), pitrClusterOptions{
		retention: retention.String(),
		indexes:   []string{"memory"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cluster.stop()

	env, shellCancel := newPitrShellEnv(t, ctx, cluster)
	defer shellCancel()
	runPitrShellCommand(t, env, "volume.vacuum.disable")
	runPitrShellCommand(t, env, "fs.mkdir", "/data")
	runPitrShellCommand(t, env, "fs.mkdir", "/recovery")
	runPitrShellCommand(t, env, "fs.mkdir", "/recovery/regular")
	runPitrShellCommand(t, env, "fs.mkdir", "/recovery/sorted")

	layouts := []*recoveryVolumeManifestLayout{
		{collection: "regular", source: "/data/regular/manifest.txt", destination: "/recovery/regular/manifest.txt"},
		{collection: "sorted", source: "/data/sorted/manifest.txt", destination: "/recovery/sorted/manifest.txt"},
	}
	var assignedVolumeIDs []uint32
	for _, layout := range layouts {
		runPitrShellCommand(t, env, "fs.mkdir", "/data/"+layout.collection)
		layout.first = []byte("first volume-manifest child\n")
		layout.second = []byte("second child with distinct bytes\n")
		layout.content = append(bytes.Clone(layout.first), layout.second...)
		var firstVolumeID, secondVolumeID, manifestVolumeID uint32
		layout.firstID, firstVolumeID = uploadRecoveryManifestNeedle(t, ctx, cluster, layout.collection, "first-child", layout.first, false)
		layout.secondID, secondVolumeID = uploadRecoveryManifestNeedle(t, ctx, cluster, layout.collection, "second-child", layout.second, false)
		manifestData, err := (&operation.ChunkManifest{
			Name: filepath.Base(layout.source),
			Mime: "text/plain",
			Size: int64(len(layout.content)),
			Chunks: operation.ChunkList{
				{Fid: layout.firstID, Offset: 0, Size: int64(len(layout.first))},
				{Fid: layout.secondID, Offset: int64(len(layout.first)), Size: int64(len(layout.second))},
			},
		}).Marshal()
		if err != nil {
			t.Fatal(err)
		}
		layout.manifest = manifestData
		layout.manifestID, manifestVolumeID = uploadRecoveryManifestNeedle(t, ctx, cluster, layout.collection, filepath.Base(layout.source), manifestData, true)
		layout.volumeIDs = []uint32{firstVolumeID, secondVolumeID, manifestVolumeID}
		assignedVolumeIDs = append(assignedVolumeIDs, layout.volumeIDs...)
		createRecoveryManifestEntry(t, env, layout.source, layout.manifestID, uint64(len(layout.content)))
		assertPitrFile(t, cluster, layout.source, string(layout.content))
		entry := lookupPitrEntry(t, env, layout.source)
		if len(entry.GetChunks()) != 1 || entry.GetChunks()[0].GetFileIdString() != layout.manifestID {
			t.Fatalf("%s does not reference its volume-level manifest: %+v", layout.source, entry.GetChunks())
		}
	}
	volumeIDs := uniqueRecoveryVolumeIDs(assignedVolumeIDs...)

	time.Sleep(20 * time.Millisecond)
	targetTime := time.Now().UTC()
	time.Sleep(20 * time.Millisecond)
	since := time.Now().UTC().Format(time.RFC3339Nano)
	for _, layout := range layouts {
		deletePitrFile(t, cluster, layout.source)
	}
	deletedAt := time.Now()
	until := deletedAt.UTC().Format(time.RFC3339Nano)
	for _, layout := range layouts {
		for _, fileID := range []string{layout.manifestID, layout.firstID, layout.secondID} {
			waitForRecoveryChunkDeleted(t, ctx, "http://"+cluster.address(cluster.volumes[0].port)+"/"+fileID)
		}
	}
	runPitrShellCommand(t, env, "volume.mark", "-collection", "sorted", "-readonly")

	select {
	case <-ctx.Done():
		t.Fatal("timed out waiting for periodic metadata-log flush")
	case <-time.After(time.Until(deletedAt.Add(filer.LogFlushInterval + 5*time.Second))):
	}
	retainedNeedles := &filer_pb.Entry{Name: "volume-manifest-needles"}
	for _, layout := range layouts {
		retainedNeedles.Chunks = append(retainedNeedles.Chunks,
			&filer_pb.FileChunk{FileId: layout.manifestID},
			&filer_pb.FileChunk{FileId: layout.firstID},
			&filer_pb.FileChunk{FileId: layout.secondID})
	}
	if err := cluster.restartVolume(); err != nil {
		t.Fatalf("restart volume server before vacuum: %v", err)
	}
	for _, layout := range layouts {
		for _, volumeID := range layout.volumeIDs {
			extension := ".idx"
			if layout.collection == "sorted" {
				extension = ".sdx"
			}
			indexPath := filepath.Join(cluster.volumeDir(cluster.volumes[0]), fmt.Sprintf("%s_%d%s", layout.collection, volumeID, extension))
			if _, err := os.Stat(indexPath); err != nil {
				t.Fatalf("%s volume %d did not load its %s index: %v", layout.collection, volumeID, extension, err)
			}
		}
	}
	beforeVacuum := recoveryCompactionRevisions(t, cluster, retainedNeedles)
	runPitrShellCommand(t, env, "volume.vacuum", "-garbageThreshold=0", "-volumeId", volumeIDs)
	for volumeID, revision := range recoveryCompactionRevisions(t, cluster, retainedNeedles) {
		if revision <= beforeVacuum[volumeID] {
			t.Fatalf("volume %d compaction revision = %d, want greater than %d", volumeID, revision, beforeVacuum[volumeID])
		}
	}
	if elapsed := time.Since(deletedAt); elapsed >= retention {
		t.Fatalf("in-window vacuum finished %s after delete, past %s retention", elapsed, retention)
	}
	if err := cluster.restartVolume(); err != nil {
		t.Fatalf("restart volume server after vacuum: %v", err)
	}
	for _, layout := range layouts {
		// Sorted indexes omit tombstones from .sdx; recovery below must exercise the .idx fallback.
		if layout.collection != "sorted" {
			assertRecoveryVolumeManifestRetained(t, cluster, layout.manifestID, layout.manifest,
				layout.firstID, layout.first, layout.secondID, layout.second)
		}
	}

	list := listRecoveryEvents(t, env, "/data", since, until)
	for _, layout := range layouts {
		layout.event = recoveryEventFor(t, list, layout.source, "delete")
		output := runPitrShellCommand(t, env, "fs.recovery.restore",
			"-path", "/data", "-since", since, "-until", until, "-event", layout.event, "-to", layout.destination)
		var result struct {
			Status          string `json:"status"`
			PayloadVerified bool   `json:"payload_verified"`
		}
		if err := json.Unmarshal(output, &result); err != nil {
			t.Fatalf("decode manifest recovery result for %s: %v\n%s", layout.source, err, output)
		}
		if result.Status != "restored" || !result.PayloadVerified {
			t.Fatalf("unexpected volume-manifest recovery result for %s: %s", layout.source, output)
		}
		assertPitrFile(t, cluster, layout.destination, string(layout.content))
		restored := lookupPitrEntry(t, env, layout.destination)
		if len(restored.GetChunks()) != 1 || restored.GetChunks()[0].GetFileIdString() == layout.manifestID {
			t.Fatalf("%s does not reference a fresh volume manifest: %+v", layout.destination, restored.GetChunks())
		}
	}

	pitrPlanOutput := runPitrShellCommand(t, env, "fs.pitr.plan",
		"-path", "/data", "-at", targetTime.Format(time.RFC3339Nano))
	var pitrPlan struct {
		CanApply bool `json:"can_apply"`
		Paths    []struct {
			Path string `json:"path"`
		} `json:"paths"`
	}
	if err := json.Unmarshal(pitrPlanOutput, &pitrPlan); err != nil {
		t.Fatalf("decode volume-manifest PITR plan: %v\n%s", err, pitrPlanOutput)
	}
	for _, layout := range layouts {
		hasSource := false
		for _, item := range pitrPlan.Paths {
			hasSource = hasSource || item.Path == layout.source
		}
		if !pitrPlan.CanApply || !hasSource {
			t.Fatalf("PITR plan did not include %s: %s", layout.source, pitrPlanOutput)
		}
	}
	planFile := filepath.Join(cluster.root, "volume-manifest-pitr-plan.json")
	if err := os.WriteFile(planFile, pitrPlanOutput, 0600); err != nil {
		t.Fatalf("save volume-manifest PITR plan: %v", err)
	}
	runPitrShellCommand(t, env, "fs.pitr.apply", "-plan", planFile, "-to", "/recovery/pitr")
	for _, layout := range layouts {
		assertPitrFile(t, cluster, "/recovery/pitr"+strings.TrimPrefix(layout.source, "/data"), string(layout.content))
	}

	select {
	case <-ctx.Done():
		t.Fatal("timed out waiting for the retention window to pass")
	case <-time.After(time.Until(deletedAt.Add(retention + 2*time.Second))):
	}
	beforeExpiry := recoveryVolumeDataSizes(t, cluster, volumeIDs)
	runPitrShellCommand(t, env, "volume.vacuum", "-garbageThreshold=0", "-volumeId", volumeIDs)
	afterExpiry := recoveryVolumeDataSizes(t, cluster, volumeIDs)
	var reclaimed int64
	for volumeID, before := range beforeExpiry {
		reclaimed += before - afterExpiry[volumeID]
	}
	var expectedReclaimed int64
	for _, layout := range layouts {
		expectedReclaimed += int64(len(layout.content))
		for _, fileID := range []string{layout.manifestID, layout.firstID, layout.secondID} {
			assertRecoveryVolumeNeedleStatus(t, cluster, fileID, true, http.StatusNotFound)
		}
		expiredDestination := "/recovery/" + layout.collection + "-expired.txt"
		if output, err := runPitrShellCommandResult(env, "fs.recovery.restore",
			"-path", "/data", "-since", since, "-until", until, "-event", layout.event, "-to", expiredDestination); err == nil {
			t.Fatalf("restore of %s succeeded after manifest expiry:\n%s", layout.source, output)
		}
		assertPitrStatus(t, cluster, expiredDestination, http.StatusNotFound)
	}
	if reclaimed < expectedReclaimed {
		t.Fatalf("vacuum reclaimed %d bytes from deleted manifest data, want at least %d", reclaimed, expectedReclaimed)
	}
}

func uploadRecoveryManifestNeedle(t *testing.T, ctx context.Context, cluster *pitrIntegrationCluster, collection, name string, data []byte, volumeManifest bool) (string, uint32) {
	t.Helper()
	assign, err := operation.Assign(ctx, func(context.Context) pb.ServerAddress {
		return pb.ServerAddress(cluster.address(cluster.masterPort))
	}, grpc.WithTransportCredentials(insecure.NewCredentials()), &operation.VolumeAssignRequest{Count: 1, Collection: collection})
	if err != nil {
		t.Fatalf("assign volume for %s: %v", name, err)
	}
	uploadURL := "http://" + assign.Url + "/" + assign.Fid
	if volumeManifest {
		uploadURL += "?cm=true"
	}
	uploader, err := operation.NewUploader()
	if err != nil {
		t.Fatalf("create uploader for %s: %v", name, err)
	}
	if _, err := uploader.UploadData(ctx, data, &operation.UploadOption{
		UploadUrl: uploadURL,
		Filename:  name,
		MimeType:  "application/octet-stream",
		Jwt:       assign.Auth,
	}); err != nil {
		t.Fatalf("upload %s: %v", name, err)
	}
	fid, err := needle.ParseFileIdFromString(assign.Fid)
	if err != nil {
		t.Fatalf("parse assigned file ID %q: %v", assign.Fid, err)
	}
	return assign.Fid, uint32(fid.VolumeId)
}

func createRecoveryManifestEntry(t *testing.T, env *shell.CommandEnv, fullPath, manifestID string, fileSize uint64) {
	t.Helper()
	directory, name := util.FullPath(fullPath).DirAndName()
	entry := &filer_pb.Entry{
		Name: name,
		Attributes: &filer_pb.FuseAttributes{
			Mtime:    time.Now().Unix(),
			Crtime:   time.Now().Unix(),
			FileMode: 0644,
			FileSize: fileSize,
			Mime:     "text/plain",
		},
		Chunks: []*filer_pb.FileChunk{{FileId: manifestID, Size: fileSize}},
	}
	filer_pb.BeforeEntrySerialization(entry.Chunks)
	if err := env.WithFilerClient(false, func(client filer_pb.SeaweedFilerClient) error {
		return filer_pb.CreateEntry(context.Background(), client, &filer_pb.CreateEntryRequest{
			Directory: directory,
			Entry:     entry,
			OExcl:     true,
			Fsync:     true,
		})
	}); err != nil {
		t.Fatalf("create volume-manifest entry %s: %v", fullPath, err)
	}
}

func uniqueRecoveryVolumeIDs(volumeIDs ...uint32) string {
	seen := make(map[uint32]struct{}, len(volumeIDs))
	var ids []string
	for _, id := range volumeIDs {
		if _, ok := seen[id]; !ok {
			seen[id] = struct{}{}
			ids = append(ids, strconv.FormatUint(uint64(id), 10))
		}
	}
	return strings.Join(ids, ",")
}

func recoveryVolumeURL(cluster *pitrIntegrationCluster, fileID string, rawManifest bool) string {
	query := "?readDeleted=true"
	if rawManifest {
		query += "&cm=false"
	}
	return "http://" + cluster.address(cluster.volumes[0].port) + "/" + fileID + query
}

func assertRecoveryVolumeManifestRetained(t *testing.T, cluster *pitrIntegrationCluster, manifestID string, manifestData []byte, firstID string, first []byte, secondID string, second []byte) {
	t.Helper()
	assertRecoveryVolumeNeedle(t, cluster, manifestID, true, manifestData)
	assertRecoveryVolumeNeedle(t, cluster, firstID, false, first)
	assertRecoveryVolumeNeedle(t, cluster, secondID, false, second)
}

func assertRecoveryVolumeNeedle(t *testing.T, cluster *pitrIntegrationCluster, fileID string, rawManifest bool, expected []byte) {
	t.Helper()
	resp, err := http.Get(recoveryVolumeURL(cluster, fileID, rawManifest))
	if err != nil {
		t.Fatalf("read retained volume needle %s: %v", fileID, err)
	}
	body, readErr := io.ReadAll(resp.Body)
	resp.Body.Close()
	if readErr != nil {
		t.Fatalf("read retained volume needle %s body: %v", fileID, readErr)
	}
	if resp.StatusCode != http.StatusOK || !bytes.Equal(body, expected) {
		t.Fatalf("retained volume needle %s returned status %d and %d bytes, want status %d and %d exact bytes",
			fileID, resp.StatusCode, len(body), http.StatusOK, len(expected))
	}
}

func assertRecoveryVolumeNeedleStatus(t *testing.T, cluster *pitrIntegrationCluster, fileID string, rawManifest bool, expected int) {
	t.Helper()
	resp, err := http.Get(recoveryVolumeURL(cluster, fileID, rawManifest))
	if err != nil {
		t.Fatalf("read volume needle %s: %v", fileID, err)
	}
	resp.Body.Close()
	if resp.StatusCode != expected {
		t.Errorf("volume needle %s returned %d, want %d", fileID, resp.StatusCode, expected)
	}
}

func recoveryVolumeDataSizes(t *testing.T, cluster *pitrIntegrationCluster, volumeIDs string) map[uint32]int64 {
	t.Helper()
	sizes := make(map[uint32]int64)
	for _, rawID := range strings.Split(volumeIDs, ",") {
		value, err := strconv.ParseUint(rawID, 10, 32)
		if err != nil {
			t.Fatalf("parse volume ID %q: %v", rawID, err)
		}
		id := uint32(value)
		dataPath := filepath.Join(cluster.volumeDir(cluster.volumes[0]), fmt.Sprintf("%d.dat", id))
		if matches, globErr := filepath.Glob(filepath.Join(cluster.volumeDir(cluster.volumes[0]), fmt.Sprintf("*_%d.dat", id))); globErr != nil {
			t.Fatalf("find volume %d data file: %v", id, globErr)
		} else if len(matches) == 1 {
			dataPath = matches[0]
		}
		info, err := os.Stat(dataPath)
		if err != nil {
			t.Fatalf("stat volume %d data file %s: %v", id, dataPath, err)
		}
		sizes[id] = info.Size()
	}
	return sizes
}
