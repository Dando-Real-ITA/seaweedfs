package recovery

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/seaweedfs/seaweedfs/weed/filer"
	"github.com/seaweedfs/seaweedfs/weed/pb/filer_pb"
	"github.com/seaweedfs/seaweedfs/weed/shell"
	"github.com/seaweedfs/seaweedfs/weed/storage/needle"
	"github.com/seaweedfs/seaweedfs/weed/util"
	"google.golang.org/protobuf/proto"
)

func TestDeletedFileRecoveryDisposableCluster(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping disposable-cluster integration test in short mode")
	}
	weed := findWeedBinary()
	if weed == "" {
		t.Skip("weed binary not found; set WEED_BINARY to a built binary to run this integration test")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	cluster, err := startPitrIntegrationCluster(ctx, weed, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer cluster.stop()

	env, shellCancel := newPitrShellEnv(t, ctx, cluster)
	defer shellCancel()

	runPitrShellCommand(t, env, "volume.vacuum.disable")
	for _, directory := range []string{"/data", "/recovery"} {
		runPitrShellCommand(t, env, "fs.mkdir", directory)
	}
	runPitrShellCommand(t, env, "s3.bucket.create", "-name", "recovery-versioned")
	runPitrShellCommand(t, env, "s3.bucket.create", "-name", "recovery-suspended")
	runPitrShellCommand(t, env, "s3.bucket.create", "-name", "recovery-eligible")
	bucketsRoot := pitrBucketsRoot(t, env)
	versionedPath := bucketsRoot + "/recovery-versioned/object.txt"
	suspendedPath := bucketsRoot + "/recovery-suspended/object.txt"
	eligiblePath := bucketsRoot + "/recovery-eligible/object.txt"

	putPitrFile(t, cluster, "/data/deleted.txt", []byte("deleted original"))
	putPitrFile(t, cluster, "/data/overwritten.txt", []byte("overwritten original"))
	putPitrFile(t, cluster, versionedPath, []byte("versioned original"))
	putPitrFile(t, cluster, suspendedPath, []byte("suspended original"))
	putPitrFile(t, cluster, eligiblePath, []byte("eligible original"))
	deletedEntry := lookupPitrEntry(t, env, "/data/deleted.txt")
	overwrittenEntry := lookupPitrEntry(t, env, "/data/overwritten.txt")
	beforeVacuum := recoveryCompactionRevisions(t, cluster, deletedEntry, overwrittenEntry)

	since := time.Now().UTC().Format(time.RFC3339Nano)
	time.Sleep(time.Millisecond)
	earlyUntil := time.Now().UTC().Format(time.RFC3339Nano)
	deletePitrFile(t, cluster, "/data/deleted.txt")
	putPitrFile(t, cluster, "/data/overwritten.txt", []byte("live replacement"))
	deletePitrFile(t, cluster, versionedPath)
	deletePitrFile(t, cluster, suspendedPath)
	deletePitrFile(t, cluster, eligiblePath)
	until := time.Now().UTC().Format(time.RFC3339Nano)

	select {
	case <-ctx.Done():
		t.Fatal("timed out waiting for periodic metadata-log flush")
	case <-time.After(filer.LogFlushInterval + 5*time.Second):
	}
	waitForRecoveryChunksDeleted(t, ctx, cluster, deletedEntry, overwrittenEntry)
	runPitrShellCommand(t, env, "volume.vacuum", "-garbageThreshold=0")
	afterVacuum := recoveryCompactionRevisions(t, cluster, deletedEntry, overwrittenEntry)
	for id, before := range beforeVacuum {
		if afterVacuum[id] <= before {
			t.Fatalf("volume %d compaction revision = %d, want greater than %d", id, afterVacuum[id], before)
		}
	}
	if err := cluster.restartVolume(); err != nil {
		t.Fatalf("restart volume server after vacuum: %v", err)
	}
	waitForRecoveryChunksDeleted(t, ctx, cluster, deletedEntry, overwrittenEntry)

	earlyList := listRecoveryEvents(t, env, "/data", since, earlyUntil)
	for _, event := range earlyList.Events {
		if event.Source == "/data/deleted.txt" || event.Source == "/data/overwritten.txt" {
			t.Fatalf("explicit upper bound included a later event: %+v", event)
		}
	}
	list := listRecoveryEvents(t, env, "/data", since, until)
	if list.Coverage.Scope != "connected-filer" || list.Coverage.Complete {
		t.Fatalf("unexpected recovery history coverage: %+v", list.Coverage)
	}
	defaultOutput := runPitrShellCommand(t, env, "fs.recovery.list", "-path", "/data", "-since", since)
	var defaultList recoveryIntegrationList
	if err := json.Unmarshal(defaultOutput, &defaultList); err != nil {
		t.Fatalf("decode default recovery list: %v\n%s", err, defaultOutput)
	}
	recoveryEventFor(t, defaultList, "/data/deleted.txt", "delete")
	for _, tc := range []struct {
		source, action, destination, contents string
		entry                                 *filer_pb.Entry
	}{
		{"/data/deleted.txt", "delete", "/recovery/deleted.txt", "deleted original", deletedEntry},
		{"/data/overwritten.txt", "update", "/recovery/overwritten.txt", "overwritten original", overwrittenEntry},
	} {
		eventID := recoveryEventFor(t, list, tc.source, tc.action)
		output := runPitrShellCommand(t, env, "fs.recovery.restore",
			"-path", "/data", "-since", since, "-until", until, "-event", eventID, "-to", tc.destination)
		var result struct {
			Source           string `json:"source"`
			Destination      string `json:"destination"`
			Status           string `json:"status"`
			PayloadVerified  bool   `json:"payload_verified"`
			CoverageComplete bool   `json:"coverage_complete"`
		}
		if err := json.Unmarshal(output, &result); err != nil {
			t.Fatalf("decode restore result: %v\n%s", err, output)
		}
		if result.Source != tc.source || result.Destination != tc.destination || result.Status != "restored" ||
			!result.PayloadVerified || result.CoverageComplete {
			t.Fatalf("unexpected restore result: %s", output)
		}
		assertPitrFile(t, cluster, tc.destination, tc.contents)
		restored := lookupPitrEntry(t, env, tc.destination)
		if !proto.Equal(tc.entry.Attributes, restored.Attributes) {
			t.Errorf("%s metadata differs: want %v, got %v", tc.destination, tc.entry.Attributes, restored.Attributes)
		}
	}
	assertPitrStatus(t, cluster, "/data/deleted.txt", http.StatusNotFound)
	assertPitrFile(t, cluster, "/data/overwritten.txt", "live replacement")
	runPitrShellCommand(t, env, "fs.recovery.restore",
		"-path", "/data", "-since", since, "-event", recoveryEventFor(t, defaultList, "/data/deleted.txt", "delete"),
		"-to", "/recovery/default-until.txt")
	assertPitrFile(t, cluster, "/recovery/default-until.txt", "deleted original")

	bucketList := listRecoveryEvents(t, env, bucketsRoot, since, until)
	versionedEvent := recoveryEventFor(t, bucketList, versionedPath, "delete")
	suspendedEvent := recoveryEventFor(t, bucketList, suspendedPath, "delete")
	eligibleEvent := recoveryEventFor(t, bucketList, eligiblePath, "delete")
	runPitrShellCommand(t, env, "s3.bucket.versioning", "-name", "recovery-versioned", "-enable")
	// Suspended is only reachable after versioning has been enabled at least once.
	runPitrShellCommand(t, env, "s3.bucket.versioning", "-name", "recovery-suspended", "-enable")
	runPitrShellCommand(t, env, "s3.bucket.versioning", "-name", "recovery-suspended", "-suspend")
	excluded := []struct {
		bucket, path, event, reason string
	}{
		{"recovery-versioned", versionedPath, versionedEvent, "versioning is enabled"},
		{"recovery-suspended", suspendedPath, suspendedEvent, "versioning is suspended"},
	}
	for _, bucket := range excluded {
		if output, err := runPitrShellCommandResult(env, "fs.recovery.list",
			"-path", bucket.path, "-since", since, "-until", until); err == nil || !strings.Contains(err.Error(), bucket.reason) {
			t.Fatalf("recovery list did not refuse bucket %s: %v\n%s", bucket.bucket, err, output)
		}
		for _, tc := range []struct {
			event, destination, role string
		}{
			{bucket.event, "/recovery/" + bucket.bucket + ".txt", "source"},
			{eligibleEvent, bucketsRoot + "/" + bucket.bucket + "/restored.txt", "destination"},
		} {
			if output, err := runPitrShellCommandResult(env, "fs.recovery.restore",
				"-path", bucketsRoot, "-since", since, "-until", until, "-event", tc.event, "-to", tc.destination); err == nil ||
				!strings.Contains(err.Error(), "recovery "+tc.role+" bucket") || !strings.Contains(err.Error(), bucket.reason) {
				t.Fatalf("recovery restore did not refuse %s %s: %v\n%s", bucket.bucket, tc.role, err, output)
			}
			assertPitrStatus(t, cluster, tc.destination, http.StatusNotFound)
		}
	}
	mixed := listRecoveryEvents(t, env, bucketsRoot, since, until)
	recoveryEventFor(t, mixed, eligiblePath, "delete")
	for _, bucket := range excluded {
		for _, event := range mixed.Events {
			if event.Source == bucket.path {
				t.Fatalf("mixed-scope recovery list included excluded object: %+v", event)
			}
		}
		if !pitrHasSkippedBucket(mixed.SkippedBuckets, bucket.bucket) {
			t.Fatalf("mixed-scope recovery list did not report excluded bucket %s: %+v", bucket.bucket, mixed.SkippedBuckets)
		}
	}
	runPitrShellCommand(t, env, "fs.recovery.restore",
		"-path", bucketsRoot, "-since", since, "-until", until, "-event", eligibleEvent, "-to", "/recovery/eligible.txt")
	assertPitrFile(t, cluster, "/recovery/eligible.txt", "eligible original")
	assertPitrStatus(t, cluster, eligiblePath, http.StatusNotFound)
}

func TestRecoveryHistoryFailsClosedAfterForcedLogPurge(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping disposable-cluster integration test in short mode")
	}
	weed := findWeedBinary()
	if weed == "" {
		t.Skip("weed binary not found; set WEED_BINARY to a built binary to run this integration test")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	cluster, err := startPitrIntegrationCluster(ctx, weed, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer cluster.stop()

	env, shellCancel := newPitrShellEnv(t, ctx, cluster)
	defer shellCancel()
	runPitrShellCommand(t, env, "volume.vacuum.disable")
	runPitrShellCommand(t, env, "fs.mkdir", "/data")
	runPitrShellCommand(t, env, "fs.mkdir", "/recovery")
	putPitrFile(t, cluster, "/data/purged-history.txt", []byte("live tree remains unchanged"))
	putPitrFile(t, cluster, "/data/live-control.txt", []byte("unmodified live file"))
	since := time.Now().UTC().Add(-time.Second).Format(time.RFC3339Nano)
	deletePitrFile(t, cluster, "/data/purged-history.txt")
	until := time.Now().UTC().Format(time.RFC3339Nano)

	select {
	case <-ctx.Done():
		t.Fatal("timed out waiting for periodic metadata-log flush")
	case <-time.After(filer.LogFlushInterval + 5*time.Second):
	}
	runPitrShellCommand(t, env, "fs.log.purge", "-daysAgo=0", "-force", "-v",
		"-filer="+cluster.address(cluster.filerPort))
	if output, err := runPitrShellCommandResult(env, "fs.recovery.list",
		"-path", "/data", "-since", since, "-until", until); err == nil ||
		!strings.Contains(strings.ToLower(err.Error()), "incomplete") {
		t.Fatalf("recovery history after forced purge returned output=%s error=%v, want fail-closed incomplete history", output, err)
	}
	assertPitrStatus(t, cluster, "/data/purged-history.txt", http.StatusNotFound)
	assertPitrStatus(t, cluster, "/recovery/purged-history.txt", http.StatusNotFound)
	assertPitrFile(t, cluster, "/data/live-control.txt", "unmodified live file")
}

type recoveryIntegrationList struct {
	Coverage struct {
		Scope    string `json:"scope"`
		Complete bool   `json:"complete"`
	} `json:"coverage"`
	SkippedBuckets []struct {
		Bucket string `json:"bucket"`
		Reason string `json:"reason"`
	} `json:"skipped_buckets"`
	Events []struct {
		ID     string `json:"id"`
		Source string `json:"source"`
		Action string `json:"action"`
	} `json:"events"`
}

func listRecoveryEvents(t *testing.T, env *shell.CommandEnv, path, since, until string) recoveryIntegrationList {
	t.Helper()
	output := runPitrShellCommand(t, env, "fs.recovery.list", "-path", path, "-since", since, "-until", until)
	var list recoveryIntegrationList
	if err := json.Unmarshal(output, &list); err != nil {
		t.Fatalf("decode recovery list: %v\n%s", err, output)
	}
	return list
}

func recoveryEventFor(t *testing.T, list recoveryIntegrationList, source, action string) string {
	t.Helper()
	var id string
	for _, event := range list.Events {
		if event.Source == source && event.Action == action {
			if id != "" || event.ID == "" {
				t.Fatalf("ambiguous or empty event ID for %s %s: %+v", action, source, list.Events)
			}
			id = event.ID
		}
	}
	if id == "" {
		t.Fatalf("missing %s event for %s: %+v", action, source, list.Events)
	}
	return id
}

func waitForRecoveryChunksDeleted(t *testing.T, ctx context.Context, cluster *pitrIntegrationCluster, entries ...*filer_pb.Entry) {
	t.Helper()
	deadline, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for _, entry := range entries {
		for _, chunk := range entry.GetChunks() {
			for _, volume := range cluster.volumes {
				waitForRecoveryChunkDeleted(t, deadline, "http://"+cluster.address(volume.port)+"/"+chunk.GetFileIdString())
			}
		}
	}
}

func waitForRecoveryChunkDeleted(t *testing.T, deadline context.Context, url string) {
	t.Helper()
	for {
		req, err := http.NewRequestWithContext(deadline, http.MethodGet, url, nil)
		if err != nil {
			t.Fatalf("create chunk read: %v", err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("read old chunk %s: %v", url, err)
		}
		resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound {
			return
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("read old chunk %s returned %d", url, resp.StatusCode)
		}
		select {
		case <-deadline.Done():
			t.Fatalf("old chunk %s was not deleted: %v", url, deadline.Err())
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func recoveryCompactionRevisions(t *testing.T, cluster *pitrIntegrationCluster, entries ...*filer_pb.Entry) map[uint32]uint16 {
	t.Helper()
	revisions := make(map[uint32]uint16)
	for _, entry := range entries {
		if len(entry.GetChunks()) == 0 {
			t.Fatalf("%s has no volume chunks", entry.GetName())
		}
		for _, chunk := range entry.GetChunks() {
			id, err := needle.ParseFileIdFromString(chunk.GetFileIdString())
			if err != nil {
				t.Fatalf("parse chunk ID: %v", err)
			}
			vid := uint32(id.GetVolumeId())
			if _, ok := revisions[vid]; ok {
				continue
			}
			volumeDir := cluster.volumeDir(cluster.volumes[0])
			matches, err := filepath.Glob(filepath.Join(volumeDir, fmt.Sprintf("*_%d.dat", vid)))
			unnamed := filepath.Join(volumeDir, fmt.Sprintf("%d.dat", vid))
			if _, statErr := os.Stat(unnamed); statErr == nil {
				matches = append(matches, unnamed)
			} else if !os.IsNotExist(statErr) {
				t.Fatalf("stat volume %d data file: %v", vid, statErr)
			}
			if err != nil || len(matches) != 1 {
				t.Fatalf("find volume %d data file: %v, %v", vid, matches, err)
			}
			file, err := os.Open(matches[0])
			if err != nil {
				t.Fatalf("open volume %d: %v", vid, err)
			}
			var header [8]byte
			_, readErr := io.ReadFull(file, header[:])
			closeErr := file.Close()
			if readErr != nil || closeErr != nil {
				t.Fatalf("read volume %d header: %v, close: %v", vid, readErr, closeErr)
			}
			revisions[vid] = util.BytesToUint16(header[4:6])
		}
	}
	return revisions
}
