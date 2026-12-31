package recovery

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/seaweedfs/seaweedfs/weed/filer"
	"github.com/seaweedfs/seaweedfs/weed/pb/filer_pb"
	"github.com/seaweedfs/seaweedfs/weed/shell"
	"github.com/seaweedfs/seaweedfs/weed/storage/needle"
)

const (
	// recoveryLargeChunkSize matches the volume server's default
	// -fileSizeLimitMB, the largest chunk a default cluster stores.
	recoveryLargeChunkSize      = 256 << 20
	recoveryLargeChunkRetention = 2 * time.Minute
)

// TestRecoveryLargeChunk restores files stored as one 256 MiB chunk after
// deletion, vacuum and restart, through both read paths: readDeleted over HTTP
// on a writable volume, and the retained .idx payload on a read-only volume,
// whose sorted .sdx index omits the deletion. A vacuum after the retention
// window then reclaims both payloads.
func TestRecoveryLargeChunk(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping disposable-cluster integration test in short mode")
	}
	weed := findWeedBinary()
	if weed == "" {
		t.Skip("weed binary not found; set WEED_BINARY to a built binary to run this integration test")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	cluster, err := startPitrIntegrationClusterWith(ctx, weed, t.TempDir(), pitrClusterOptions{
		retention: recoveryLargeChunkRetention.String(),
		indexes:   []string{"memory"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cluster.stop()

	env, shellCancel := newPitrShellEnv(t, ctx, cluster)
	defer shellCancel()

	runPitrShellCommand(t, env, "volume.vacuum.disable")
	runPitrShellCommand(t, env, "fs.mkdir", "/large")
	runPitrShellCommand(t, env, "fs.mkdir", "/recovered")

	layouts := []*recoveryMatrixLayout{
		{collection: "large"},
		{collection: "largereadonly", sorted: true},
	}
	source := func(layout *recoveryMatrixLayout) string { return "/large/" + layout.collection + ".bin" }
	var volumeIDs []string
	for _, layout := range layouts {
		layout.contents = make([]byte, recoveryLargeChunkSize)
		if _, err := rand.Read(layout.contents); err != nil {
			t.Fatal(err)
		}
		putPitrFile(t, cluster, source(layout)+"?collection="+layout.collection+"&maxMB="+strconv.Itoa(recoveryLargeChunkSize>>20), layout.contents)
		layout.entry = lookupPitrEntry(t, env, source(layout))
		assertRecoveryLargeChunkEntry(t, source(layout), layout.entry)
		fid, err := needle.ParseFileIdFromString(layout.entry.GetChunks()[0].GetFileIdString())
		if err != nil {
			t.Fatal(err)
		}
		layout.volumeID = uint32(fid.VolumeId)
		volumeIDs = append(volumeIDs, strconv.FormatUint(uint64(layout.volumeID), 10))
	}
	waitForRecoveryVolumeCopies(t, ctx, env, cluster, layouts)

	since := time.Now().UTC().Format(time.RFC3339Nano)
	for _, layout := range layouts {
		deletePitrFile(t, cluster, source(layout))
	}
	deletedAt := time.Now()
	until := deletedAt.UTC().Format(time.RFC3339Nano)
	for _, layout := range layouts {
		waitForRecoveryChunksDeleted(t, ctx, cluster, layout.entry)
	}

	beforeVacuum := recoveryMatrixRevisions(t, cluster, layouts)
	runPitrShellCommand(t, env, "volume.vacuum", "-garbageThreshold=0", "-volumeId", strings.Join(volumeIDs, ","))
	for key, after := range recoveryMatrixRevisions(t, cluster, layouts) {
		if after <= beforeVacuum[key] {
			t.Fatalf("%s compaction revision = %d, want greater than %d", key, after, beforeVacuum[key])
		}
	}
	if elapsed := time.Since(deletedAt); elapsed >= recoveryLargeChunkRetention {
		t.Fatalf("in-window vacuum finished %s after the deletes, past the %s retention", elapsed, recoveryLargeChunkRetention)
	}
	runPitrShellCommand(t, env, "volume.mark", "-collection", "largereadonly", "-readonly")
	if err := cluster.restartVolume(); err != nil {
		t.Fatal(err)
	}
	waitForRecoveryVolumeCopies(t, ctx, env, cluster, layouts)
	for _, layout := range layouts {
		sdx := filepath.Join(cluster.volumeDir(cluster.volumes[0]), fmt.Sprintf("%s_%d.sdx", layout.collection, layout.volumeID))
		if _, statErr := os.Stat(sdx); layout.sorted != (statErr == nil) {
			t.Fatalf("%s volume sorted index present = %v, want %v", layout.collection, statErr == nil, layout.sorted)
		}
	}
	// HTTP serves only the writable volume's payload, so the read-only one
	// can be restored only from .idx.
	assertRecoveryMatrixReadDeleted(t, cluster, layouts[0], http.StatusOK)
	assertRecoveryMatrixReadDeleted(t, cluster, layouts[1], http.StatusNotFound)

	// Explicit bounds need the deletes in persisted metadata logs.
	select {
	case <-ctx.Done():
		t.Fatal("timed out waiting for periodic metadata-log flush")
	case <-time.After(time.Until(deletedAt.Add(filer.LogFlushInterval + 5*time.Second))):
	}
	list := listRecoveryEvents(t, env, "/large", since, until)
	for _, layout := range layouts {
		layout.event = recoveryEventFor(t, list, source(layout), "delete")
		restoreRecoveryLargeChunk(t, env, cluster, layout, since, until)
		assertPitrStatus(t, cluster, source(layout), http.StatusNotFound)
	}
	if elapsed := time.Since(deletedAt); elapsed >= recoveryLargeChunkRetention {
		t.Fatalf("restores finished %s after the deletes, past the %s retention", elapsed, recoveryLargeChunkRetention)
	}

	select {
	case <-ctx.Done():
		t.Fatal("timed out waiting for the retention window to pass")
	case <-time.After(time.Until(deletedAt.Add(recoveryLargeChunkRetention + 2*time.Second))):
	}
	beforeExpiry := recoveryMatrixDatSizes(t, cluster, layouts)
	runPitrShellCommand(t, env, "volume.vacuum", "-garbageThreshold=0", "-volumeId", strings.Join(volumeIDs, ","))
	afterExpiry := recoveryMatrixDatSizes(t, cluster, layouts)
	for key, before := range beforeExpiry {
		if reclaimed := before - afterExpiry[key]; reclaimed < recoveryLargeChunkSize {
			t.Errorf("%s reclaimed %d bytes after expiry (%d -> %d), want at least the 256 MiB payload", key, reclaimed, before, afterExpiry[key])
		}
	}
	for _, layout := range layouts {
		destination := "/recovered/" + layout.collection + "-expired.bin"
		output, err := runPitrShellCommandResult(env, "fs.recovery.restore",
			"-path", "/large", "-since", since, "-until", until, "-event", layout.event, "-to", destination)
		if err == nil {
			t.Fatalf("restore of %s succeeded after expiry and vacuum:\n%s", source(layout), output)
		}
		assertPitrStatus(t, cluster, destination, http.StatusNotFound)
	}
}

func assertRecoveryLargeChunkEntry(t *testing.T, path string, entry *filer_pb.Entry) {
	t.Helper()
	chunks := entry.GetChunks()
	if len(chunks) != 1 || chunks[0].GetSize() != recoveryLargeChunkSize {
		var sizes []uint64
		for _, chunk := range chunks {
			sizes = append(sizes, chunk.GetSize())
		}
		t.Fatalf("%s has chunk sizes %v, want one chunk of %d bytes", path, sizes, recoveryLargeChunkSize)
	}
}

// restoreRecoveryLargeChunk restores the layout's deleted file and compares the
// restored bytes by digest, so a mismatch does not print 256 MiB.
func restoreRecoveryLargeChunk(t *testing.T, env *shell.CommandEnv, cluster *pitrIntegrationCluster, layout *recoveryMatrixLayout, since, until string) {
	t.Helper()
	destination := "/recovered/" + layout.collection + ".bin"
	output := runPitrShellCommand(t, env, "fs.recovery.restore",
		"-path", "/large", "-since", since, "-until", until, "-event", layout.event, "-to", destination)
	var result struct {
		Status          string `json:"status"`
		PayloadVerified bool   `json:"payload_verified"`
	}
	if err := json.Unmarshal(output, &result); err != nil {
		t.Fatalf("decode restore result: %v\n%s", err, output)
	}
	if result.Status != "restored" || !result.PayloadVerified {
		t.Fatalf("restore of %s: %s", layout.collection, output)
	}
	restored := lookupPitrEntry(t, env, destination)
	assertRecoveryLargeChunkEntry(t, destination, restored)
	if restored.GetChunks()[0].GetFileIdString() == layout.entry.GetChunks()[0].GetFileIdString() {
		t.Fatalf("restore of %s reused the deleted chunk ID %s", layout.collection, restored.GetChunks()[0].GetFileIdString())
	}
	status, body, err := pitrHttpRequest(cluster, http.MethodGet, destination, nil)
	if err != nil {
		t.Fatalf("GET %s: %v", destination, err)
	}
	if status != http.StatusOK || !bytes.Equal(body, layout.contents) {
		t.Fatalf("GET %s returned %d with %d bytes (sha256 %x), want %d bytes (sha256 %x)",
			destination, status, len(body), sha256.Sum256(body), len(layout.contents), sha256.Sum256(layout.contents))
	}
}
