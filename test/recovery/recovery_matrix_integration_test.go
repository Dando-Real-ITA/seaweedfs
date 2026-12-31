package recovery

import (
	"bytes"
	"context"
	"crypto/rand"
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
	"github.com/seaweedfs/seaweedfs/weed/pb/filer_pb"
	"github.com/seaweedfs/seaweedfs/weed/shell"
	"github.com/seaweedfs/seaweedfs/weed/storage/needle"
	"github.com/seaweedfs/seaweedfs/weed/util"
)

// recoveryMatrixRetention leaves room for the one-minute metadata-log flush:
// history is listed only inside the retention window.
const recoveryMatrixRetention = 2 * time.Minute

// recoveryMatrixLayout is one volume layout the gate restores from: a writable
// volume, a read-only one (marked after the delete) and a read-only-can-delete
// one (marked before it). Both read-only layouts load a sorted .sdx index,
// which omits deleted entries, so restore must find the payload in .idx.
type recoveryMatrixLayout struct {
	collection string
	sorted     bool
	contents   []byte
	entry      *filer_pb.Entry
	volumeID   uint32
	event      string
}

func (l *recoveryMatrixLayout) source() string { return "/matrix/" + l.collection + ".bin" }

// TestRecoveryIndexAndReplicaMatrix restores deleted files from every replica
// of regular and sorted-index volumes after vacuum and restart, then checks
// that a vacuum after the retention window reclaims the payloads. The two
// replicas use the in-memory and LevelDB needle maps.
func TestRecoveryIndexAndReplicaMatrix(t *testing.T) {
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
		retention: recoveryMatrixRetention.String(),
		indexes:   []string{"memory", "leveldb"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cluster.stop()

	env, shellCancel := newPitrShellEnv(t, ctx, cluster)
	defer shellCancel()

	runPitrShellCommand(t, env, "volume.vacuum.disable")
	runPitrShellCommand(t, env, "fs.mkdir", "/matrix")
	runPitrShellCommand(t, env, "fs.mkdir", "/recovered")
	runPitrShellCommand(t, env, "fs.mkdir", "/replicated")
	runPitrShellCommand(t, env, "fs.configure", "-locationPrefix=/replicated/", "-replication=001", "-apply")

	layouts := []*recoveryMatrixLayout{
		{collection: "regular"},
		{collection: "readonly", sorted: true},
		{collection: "candelete", sorted: true},
	}
	var volumeIDs []string
	for _, layout := range layouts {
		layout.contents = make([]byte, 256<<10)
		if _, err := rand.Read(layout.contents); err != nil {
			t.Fatal(err)
		}
		putPitrFile(t, cluster, layout.source()+"?collection="+layout.collection+"&replication=001", layout.contents)
		layout.entry = lookupPitrEntry(t, env, layout.source())
		if len(layout.entry.GetChunks()) != 1 {
			t.Fatalf("%s has %d chunks, want 1", layout.source(), len(layout.entry.GetChunks()))
		}
		fid, err := needle.ParseFileIdFromString(layout.entry.GetChunks()[0].GetFileIdString())
		if err != nil {
			t.Fatal(err)
		}
		layout.volumeID = uint32(fid.VolumeId)
		volumeIDs = append(volumeIDs, strconv.FormatUint(uint64(layout.volumeID), 10))
	}
	waitForRecoveryVolumeCopies(t, ctx, env, cluster, layouts)

	runPitrShellCommand(t, env, "volume.mark", "-collection", "candelete", "-readonlyCanDelete")
	if err := cluster.restartVolume(); err != nil {
		t.Fatal(err)
	}
	waitForRecoveryVolumeCopies(t, ctx, env, cluster, layouts)

	since := time.Now().UTC().Format(time.RFC3339Nano)
	for _, layout := range layouts {
		deletePitrFile(t, cluster, layout.source())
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
	if elapsed := time.Since(deletedAt); elapsed >= recoveryMatrixRetention {
		t.Fatalf("in-window vacuum finished %s after the deletes, past the %s retention", elapsed, recoveryMatrixRetention)
	}
	runPitrShellCommand(t, env, "volume.mark", "-collection", "readonly", "-readonly")
	if err := cluster.restartVolume(); err != nil {
		t.Fatal(err)
	}
	waitForRecoveryVolumeCopies(t, ctx, env, cluster, layouts)
	for _, layout := range layouts {
		for _, volume := range cluster.volumes {
			sdx := filepath.Join(cluster.volumeDir(volume), fmt.Sprintf("%s_%d.sdx", layout.collection, layout.volumeID))
			_, statErr := os.Stat(sdx)
			if layout.sorted && statErr != nil {
				t.Fatalf("%s volume on %s did not load a sorted index: %v", layout.collection, volume.name, statErr)
			}
			if !layout.sorted && statErr == nil {
				t.Fatalf("%s volume on %s unexpectedly has a sorted index", layout.collection, volume.name)
			}
		}
	}

	// Explicit bounds need the deletes in persisted metadata logs.
	select {
	case <-ctx.Done():
		t.Fatal("timed out waiting for periodic metadata-log flush")
	case <-time.After(time.Until(deletedAt.Add(filer.LogFlushInterval + 5*time.Second))):
	}
	list := listRecoveryEvents(t, env, "/matrix", since, until)
	for _, layout := range layouts {
		layout.event = recoveryEventFor(t, list, layout.source(), "delete")
		restoreRecoveryMatrixLayout(t, env, cluster, layout, since, until, "all")
		restoreRecoveryMatrixReplicated(t, env, cluster, layout, since, until)
	}
	// Restore through each replica alone: the other server is down.
	for i, keep := range cluster.volumes {
		for j, other := range cluster.volumes {
			if j != i {
				cluster.stopVolume(other)
			}
		}
		for _, layout := range layouts {
			restoreRecoveryMatrixLayout(t, env, cluster, layout, since, until, keep.name)
		}
		for j, other := range cluster.volumes {
			if j != i {
				if err := cluster.startVolume(other); err != nil {
					t.Fatal(err)
				}
			}
		}
		waitForRecoveryVolumeCopies(t, ctx, env, cluster, layouts)
	}
	for _, layout := range layouts {
		assertPitrStatus(t, cluster, layout.source(), http.StatusNotFound)
	}

	select {
	case <-ctx.Done():
		t.Fatal("timed out waiting for the retention window to pass")
	case <-time.After(time.Until(deletedAt.Add(recoveryMatrixRetention + 2*time.Second))):
	}
	assertRecoveryMatrixReadDeleted(t, cluster, layouts[0], http.StatusOK)
	beforeExpiry := recoveryMatrixDatSizes(t, cluster, layouts)
	runPitrShellCommand(t, env, "volume.vacuum", "-garbageThreshold=0", "-volumeId", strings.Join(volumeIDs, ","))
	afterExpiry := recoveryMatrixDatSizes(t, cluster, layouts)
	assertRecoveryMatrixReadDeleted(t, cluster, layouts[0], http.StatusNotFound)
	for key, before := range beforeExpiry {
		if reclaimed := before - afterExpiry[key]; reclaimed < 256<<10 {
			t.Errorf("%s reclaimed %d bytes after expiry (%d -> %d), want at least the 256 KiB payload", key, reclaimed, before, afterExpiry[key])
		}
	}
	for _, layout := range layouts {
		destination := "/recovered/" + layout.collection + "-expired.bin"
		output, err := runPitrShellCommandResult(env, "fs.recovery.restore",
			"-path", "/matrix", "-since", since, "-until", until, "-event", layout.event, "-to", destination)
		if err == nil {
			t.Fatalf("restore of %s succeeded after expiry and vacuum:\n%s", layout.source(), output)
		}
		assertPitrStatus(t, cluster, destination, http.StatusNotFound)
	}
}

// assertRecoveryMatrixReadDeleted reads the retained payload of a writable
// volume's deleted chunk directly from each replica's needle map.
func assertRecoveryMatrixReadDeleted(t *testing.T, cluster *pitrIntegrationCluster, layout *recoveryMatrixLayout, expected int) {
	t.Helper()
	for _, volume := range cluster.volumes {
		path := "http://" + cluster.address(volume.port) + "/" + layout.entry.GetChunks()[0].GetFileIdString() + "?readDeleted=true"
		resp, err := http.Get(path)
		if err != nil {
			t.Fatalf("read deleted chunk on %s: %v", volume.name, err)
		}
		resp.Body.Close()
		if resp.StatusCode != expected {
			t.Errorf("read deleted chunk on %s (%s index) returned %d, want %d", volume.name, volume.index, resp.StatusCode, expected)
		}
	}
}

func restoreRecoveryMatrixLayout(t *testing.T, env *shell.CommandEnv, cluster *pitrIntegrationCluster, layout *recoveryMatrixLayout, since, until, via string) {
	t.Helper()
	destination := "/recovered/" + layout.collection + "-" + via + ".bin"
	output := runPitrShellCommand(t, env, "fs.recovery.restore",
		"-path", "/matrix", "-since", since, "-until", until, "-event", layout.event, "-to", destination)
	var result struct {
		Status          string `json:"status"`
		PayloadVerified bool   `json:"payload_verified"`
	}
	if err := json.Unmarshal(output, &result); err != nil {
		t.Fatalf("decode restore result: %v\n%s", err, output)
	}
	if result.Status != "restored" || !result.PayloadVerified {
		t.Fatalf("restore of %s via %s: %s", layout.source(), via, output)
	}
	assertPitrFile(t, cluster, destination, string(layout.contents))
}

// restoreRecoveryMatrixReplicated restores onto a replicated destination and
// reads the restored chunk from each volume server, so a restore that wrote
// only the assigned holder fails.
func restoreRecoveryMatrixReplicated(t *testing.T, env *shell.CommandEnv, cluster *pitrIntegrationCluster, layout *recoveryMatrixLayout, since, until string) {
	t.Helper()
	destination := "/replicated/" + layout.collection + ".bin"
	runPitrShellCommand(t, env, "fs.recovery.restore",
		"-path", "/matrix", "-since", since, "-until", until, "-event", layout.event, "-to", destination)
	assertPitrFile(t, cluster, destination, string(layout.contents))
	for _, chunk := range lookupPitrEntry(t, env, destination).GetChunks() {
		want := layout.contents[chunk.GetOffset() : chunk.GetOffset()+int64(chunk.GetSize())]
		for _, volume := range cluster.volumes {
			resp, err := http.Get("http://" + cluster.address(volume.port) + "/" + chunk.GetFileIdString())
			if err != nil {
				t.Fatalf("read restored chunk %s on %s: %v", chunk.GetFileIdString(), volume.name, err)
			}
			got, readErr := io.ReadAll(resp.Body)
			resp.Body.Close()
			if readErr != nil || resp.StatusCode != http.StatusOK || !bytes.Equal(got, want) {
				t.Errorf("restored chunk %s on %s: status %d, %d bytes, err %v; want the %d restored bytes",
					chunk.GetFileIdString(), volume.name, resp.StatusCode, len(got), readErr, len(want))
			}
		}
	}
}

// waitForRecoveryVolumeCopies waits until both the shell's master client and
// the filer list every volume server for each layout's volume, so a restore
// through one replica finds it and the filer's chunk deletion is not left to
// its multi-minute retry.
func waitForRecoveryVolumeCopies(t *testing.T, ctx context.Context, env *shell.CommandEnv, cluster *pitrIntegrationCluster, layouts []*recoveryMatrixLayout) {
	t.Helper()
	deadline, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for _, layout := range layouts {
		vid := strconv.FormatUint(uint64(layout.volumeID), 10)
		for {
			shellLocations, _ := env.MasterClient.LookupVolumeServerUrl(vid)
			var filerLocations []string
			_ = env.WithFilerClient(false, func(client filer_pb.SeaweedFilerClient) error {
				resp, err := client.LookupVolume(deadline, &filer_pb.LookupVolumeRequest{VolumeIds: []string{vid}})
				if err != nil {
					return err
				}
				for _, location := range resp.GetLocationsMap()[vid].GetLocations() {
					filerLocations = append(filerLocations, location.GetUrl())
				}
				return nil
			})
			if recoveryListsAllVolumeServers(cluster, shellLocations) && recoveryListsAllVolumeServers(cluster, filerLocations) {
				break
			}
			select {
			case <-deadline.Done():
				t.Fatalf("volume %d has shell locations %v and filer locations %v, want all %d volume servers",
					layout.volumeID, shellLocations, filerLocations, len(cluster.volumes))
			case <-time.After(200 * time.Millisecond):
			}
		}
	}
}

func recoveryListsAllVolumeServers(cluster *pitrIntegrationCluster, locations []string) bool {
	for _, volume := range cluster.volumes {
		found := false
		for _, location := range locations {
			found = found || location == cluster.address(volume.port)
		}
		if !found {
			return false
		}
	}
	return true
}

func recoveryMatrixDatHeaderAndSize(t *testing.T, cluster *pitrIntegrationCluster, volume *pitrVolumeServer, layout *recoveryMatrixLayout) ([]byte, int64) {
	t.Helper()
	path := filepath.Join(cluster.volumeDir(volume), fmt.Sprintf("%s_%d.dat", layout.collection, layout.volumeID))
	file, err := os.Open(path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer file.Close()
	header := make([]byte, 8)
	if _, err := io.ReadFull(file, header); err != nil {
		t.Fatalf("read %s superblock: %v", path, err)
	}
	info, err := file.Stat()
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	return header, info.Size()
}

func recoveryMatrixRevisions(t *testing.T, cluster *pitrIntegrationCluster, layouts []*recoveryMatrixLayout) map[string]uint16 {
	t.Helper()
	revisions := make(map[string]uint16)
	for _, layout := range layouts {
		for _, volume := range cluster.volumes {
			header, _ := recoveryMatrixDatHeaderAndSize(t, cluster, volume, layout)
			revisions[layout.collection+" on "+volume.name] = util.BytesToUint16(header[4:6])
		}
	}
	return revisions
}

func recoveryMatrixDatSizes(t *testing.T, cluster *pitrIntegrationCluster, layouts []*recoveryMatrixLayout) map[string]int64 {
	t.Helper()
	sizes := make(map[string]int64)
	for _, layout := range layouts {
		for _, volume := range cluster.volumes {
			_, size := recoveryMatrixDatHeaderAndSize(t, cluster, volume, layout)
			sizes[layout.collection+" on "+volume.name] = size
		}
	}
	return sizes
}
