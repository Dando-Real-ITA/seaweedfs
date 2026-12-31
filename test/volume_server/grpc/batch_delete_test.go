package volume_server_grpc_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/seaweedfs/seaweedfs/test/volume_server/framework"
	"github.com/seaweedfs/seaweedfs/test/volume_server/matrix"
	"github.com/seaweedfs/seaweedfs/weed/operation"
	"github.com/seaweedfs/seaweedfs/weed/pb/volume_server_pb"
)

func TestBatchDeleteInvalidFidAndMaintenanceMode(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	cluster := framework.StartVolumeCluster(t, matrix.P1())
	conn, client := framework.DialVolumeServer(t, cluster.VolumeGRPCAddress())
	defer conn.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	resp, err := client.BatchDelete(ctx, &volume_server_pb.BatchDeleteRequest{FileIds: []string{"bad-fid"}})
	if err != nil {
		t.Fatalf("BatchDelete invalid fid should return response, got error: %v", err)
	}
	if len(resp.GetResults()) != 1 {
		t.Fatalf("expected one batch delete result, got %d", len(resp.GetResults()))
	}
	if got := resp.GetResults()[0].GetStatus(); got != 400 {
		t.Fatalf("invalid fid expected status 400, got %d", got)
	}

	stateResp, err := client.GetState(ctx, &volume_server_pb.GetStateRequest{})
	if err != nil {
		t.Fatalf("GetState failed: %v", err)
	}
	_, err = client.SetState(ctx, &volume_server_pb.SetStateRequest{
		State: &volume_server_pb.VolumeServerState{Maintenance: true, Version: stateResp.GetState().GetVersion()},
	})
	if err != nil {
		t.Fatalf("SetState maintenance=true failed: %v", err)
	}

	_, err = client.BatchDelete(ctx, &volume_server_pb.BatchDeleteRequest{FileIds: []string{"1,1234567890ab"}})
	if err == nil {
		t.Fatalf("BatchDelete should fail when maintenance mode is enabled")
	}
	if !strings.Contains(err.Error(), "maintenance mode") {
		t.Fatalf("expected maintenance mode error, got: %v", err)
	}
}

func TestBatchDeleteCookieMismatchAndSkipCheck(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	cluster := framework.StartVolumeCluster(t, matrix.P1())
	conn, client := framework.DialVolumeServer(t, cluster.VolumeGRPCAddress())
	defer conn.Close()

	const volumeID = uint32(31)
	const needleID = uint64(900001)
	const correctCookie = uint32(0x1122AABB)
	const wrongCookie = uint32(0x1122AABC)
	framework.AllocateVolume(t, client, volumeID, "")

	httpClient := framework.NewHTTPClient()
	fid := framework.NewFileID(volumeID, needleID, correctCookie)
	uploadResp := framework.UploadBytes(t, httpClient, cluster.VolumeAdminURL(), fid, []byte("batch-delete-cookie-check"))
	_ = framework.ReadAllAndClose(t, uploadResp)
	if uploadResp.StatusCode != http.StatusCreated {
		t.Fatalf("upload expected 201, got %d", uploadResp.StatusCode)
	}

	wrongCookieFid := framework.NewFileID(volumeID, needleID, wrongCookie)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	mismatchResp, err := client.BatchDelete(ctx, &volume_server_pb.BatchDeleteRequest{
		FileIds:         []string{wrongCookieFid},
		SkipCookieCheck: false,
	})
	if err != nil {
		t.Fatalf("BatchDelete with cookie check failed: %v", err)
	}
	if len(mismatchResp.GetResults()) != 1 {
		t.Fatalf("BatchDelete cookie mismatch expected 1 result, got %d", len(mismatchResp.GetResults()))
	}
	if mismatchResp.GetResults()[0].GetStatus() != http.StatusBadRequest {
		t.Fatalf("BatchDelete cookie mismatch expected status 400, got %d", mismatchResp.GetResults()[0].GetStatus())
	}

	skipCheckResp, err := client.BatchDelete(ctx, &volume_server_pb.BatchDeleteRequest{
		FileIds:         []string{wrongCookieFid},
		SkipCookieCheck: true,
	})
	if err != nil {
		t.Fatalf("BatchDelete skip cookie check failed: %v", err)
	}
	if len(skipCheckResp.GetResults()) != 1 {
		t.Fatalf("BatchDelete skip check expected 1 result, got %d", len(skipCheckResp.GetResults()))
	}
	if skipCheckResp.GetResults()[0].GetStatus() != http.StatusAccepted {
		t.Fatalf("BatchDelete skip check expected status 202, got %d", skipCheckResp.GetResults()[0].GetStatus())
	}

	readAfterDelete := framework.ReadBytes(t, httpClient, cluster.VolumeAdminURL(), fid)
	_ = framework.ReadAllAndClose(t, readAfterDelete)
	if readAfterDelete.StatusCode != http.StatusNotFound {
		t.Fatalf("read after skip-check batch delete expected 404, got %d", readAfterDelete.StatusCode)
	}
}

func TestBatchDeleteMixedStatusesAndMismatchContinuesProcessing(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	cluster := framework.StartVolumeCluster(t, matrix.P1())
	conn, client := framework.DialVolumeServer(t, cluster.VolumeGRPCAddress())
	defer conn.Close()

	const volumeID = uint32(32)
	framework.AllocateVolume(t, client, volumeID, "")

	const needleA = uint64(910001)
	const needleB = uint64(910002)
	const needleC = uint64(910003)
	const cookieA = uint32(0x11111111)
	const cookieB = uint32(0x22222222)
	const cookieC = uint32(0x33333333)

	httpClient := framework.NewHTTPClient()
	fidA := framework.NewFileID(volumeID, needleA, cookieA)
	fidB := framework.NewFileID(volumeID, needleB, cookieB)
	fidC := framework.NewFileID(volumeID, needleC, cookieC)

	for _, tc := range []struct {
		fid  string
		body string
	}{
		{fid: fidA, body: "batch-delete-mixed-a"},
		{fid: fidB, body: "batch-delete-mixed-b"},
		{fid: fidC, body: "batch-delete-mixed-c"},
	} {
		uploadResp := framework.UploadBytes(t, httpClient, cluster.VolumeAdminURL(), tc.fid, []byte(tc.body))
		_ = framework.ReadAllAndClose(t, uploadResp)
		if uploadResp.StatusCode != http.StatusCreated {
			t.Fatalf("upload %s expected 201, got %d", tc.fid, uploadResp.StatusCode)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	missingFid := framework.NewFileID(volumeID, 919999, 0x44444444)
	mixedResp, err := client.BatchDelete(ctx, &volume_server_pb.BatchDeleteRequest{
		FileIds: []string{"bad-fid", fidA, missingFid},
	})
	if err != nil {
		t.Fatalf("BatchDelete mixed status request failed: %v", err)
	}
	if len(mixedResp.GetResults()) != 3 {
		t.Fatalf("BatchDelete mixed status expected 3 results, got %d", len(mixedResp.GetResults()))
	}
	if mixedResp.GetResults()[0].GetStatus() != http.StatusBadRequest {
		t.Fatalf("BatchDelete mixed result[0] expected 400, got %d", mixedResp.GetResults()[0].GetStatus())
	}
	if mixedResp.GetResults()[1].GetStatus() != http.StatusAccepted {
		t.Fatalf("BatchDelete mixed result[1] expected 202, got %d", mixedResp.GetResults()[1].GetStatus())
	}
	if mixedResp.GetResults()[2].GetStatus() != http.StatusNotFound {
		t.Fatalf("BatchDelete mixed result[2] expected 404, got %d", mixedResp.GetResults()[2].GetStatus())
	}

	readDeletedA := framework.ReadBytes(t, httpClient, cluster.VolumeAdminURL(), fidA)
	_ = framework.ReadAllAndClose(t, readDeletedA)
	if readDeletedA.StatusCode != http.StatusNotFound {
		t.Fatalf("fidA should be deleted after batch delete, got status %d", readDeletedA.StatusCode)
	}

	wrongCookieB := framework.NewFileID(volumeID, needleB, cookieB+1)
	mismatchContinueResp, err := client.BatchDelete(ctx, &volume_server_pb.BatchDeleteRequest{
		FileIds: []string{wrongCookieB, fidC},
	})
	if err != nil {
		t.Fatalf("BatchDelete mismatch-continue request failed: %v", err)
	}
	if len(mismatchContinueResp.GetResults()) != 2 {
		t.Fatalf("BatchDelete mismatch-continue expected 2 results, got %d", len(mismatchContinueResp.GetResults()))
	}
	if mismatchContinueResp.GetResults()[0].GetStatus() != http.StatusBadRequest {
		t.Fatalf("BatchDelete mismatch-continue result[0] expected 400, got %d", mismatchContinueResp.GetResults()[0].GetStatus())
	}
	if mismatchContinueResp.GetResults()[1].GetStatus() != http.StatusAccepted {
		t.Fatalf("BatchDelete mismatch-continue result[1] expected 202, got %d", mismatchContinueResp.GetResults()[1].GetStatus())
	}

	readB := framework.ReadBytes(t, httpClient, cluster.VolumeAdminURL(), fidB)
	_ = framework.ReadAllAndClose(t, readB)
	if readB.StatusCode != http.StatusOK {
		t.Fatalf("fidB should remain after cookie mismatch, got %d", readB.StatusCode)
	}

	readC := framework.ReadBytes(t, httpClient, cluster.VolumeAdminURL(), fidC)
	_ = framework.ReadAllAndClose(t, readC)
	if readC.StatusCode != http.StatusNotFound {
		t.Fatalf("fidC should be deleted when processing continues past a mismatch, got %d", readC.StatusCode)
	}
}

func TestBatchDeleteDeletesChunkManifestChildren(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	cluster := framework.StartVolumeCluster(t, matrix.P1())
	conn, client := framework.DialVolumeServer(t, cluster.VolumeGRPCAddress())
	defer conn.Close()

	const volumeID = uint32(33)
	framework.AllocateVolume(t, client, volumeID, "")

	httpClient := framework.NewHTTPClient()
	childFID := framework.NewFileID(volumeID, 920000, 0x5555AAA9)
	childPayload := []byte("chunk manifest child data")
	childUploadResp := framework.UploadBytes(t, httpClient, cluster.VolumeAdminURL(), childFID, childPayload)
	_ = framework.ReadAllAndClose(t, childUploadResp)
	if childUploadResp.StatusCode != http.StatusCreated {
		t.Fatalf("child upload expected 201, got %d", childUploadResp.StatusCode)
	}

	fid := framework.NewFileID(volumeID, 920001, 0x5555AAAA)
	manifestBytes, err := json.Marshal(&operation.ChunkManifest{
		Size: int64(len(childPayload)),
		Chunks: operation.ChunkList{
			{Fid: childFID, Offset: 0, Size: int64(len(childPayload))},
		},
	})
	if err != nil {
		t.Fatalf("marshal chunk manifest: %v", err)
	}
	req, err := http.NewRequest(http.MethodPost, cluster.VolumeAdminURL()+"/"+fid+"?cm=true", bytes.NewReader(manifestBytes))
	if err != nil {
		t.Fatalf("create chunk manifest upload request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	uploadResp := framework.DoRequest(t, httpClient, req)
	_ = framework.ReadAllAndClose(t, uploadResp)
	if uploadResp.StatusCode != http.StatusCreated {
		t.Fatalf("chunk manifest upload expected 201, got %d", uploadResp.StatusCode)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	resp, err := client.BatchDelete(ctx, &volume_server_pb.BatchDeleteRequest{
		FileIds:         []string{fid},
		SkipCookieCheck: true,
	})
	if err != nil {
		t.Fatalf("BatchDelete chunk manifest should return response, got grpc error: %v", err)
	}
	if len(resp.GetResults()) != 1 {
		t.Fatalf("BatchDelete chunk manifest expected one result, got %d", len(resp.GetResults()))
	}
	if result := resp.GetResults()[0]; result.GetStatus() != http.StatusAccepted || result.GetError() != "" {
		t.Fatalf("BatchDelete chunk manifest expected successful deletion, got status %d error %q", result.GetStatus(), result.GetError())
	}

	readResp := framework.ReadBytes(t, httpClient, cluster.VolumeAdminURL(), fid)
	_ = framework.ReadAllAndClose(t, readResp)
	if readResp.StatusCode != http.StatusNotFound {
		t.Fatalf("chunk manifest should be deleted by BatchDelete, got %d", readResp.StatusCode)
	}
	childReadResp := framework.ReadBytes(t, httpClient, cluster.VolumeAdminURL(), childFID)
	_ = framework.ReadAllAndClose(t, childReadResp)
	if childReadResp.StatusCode != http.StatusNotFound {
		t.Fatalf("chunk manifest child should be deleted by BatchDelete, got %d", childReadResp.StatusCode)
	}

	cycleFID := framework.NewFileID(volumeID, 920002, 0x5555AAAB)
	cycleBytes, err := json.Marshal(&operation.ChunkManifest{
		Size: 1,
		Chunks: operation.ChunkList{
			{Fid: cycleFID, Offset: 0, Size: 1},
		},
	})
	if err != nil {
		t.Fatalf("marshal cyclic chunk manifest: %v", err)
	}
	cycleReq, err := http.NewRequest(http.MethodPost, cluster.VolumeAdminURL()+"/"+cycleFID+"?cm=true", bytes.NewReader(cycleBytes))
	if err != nil {
		t.Fatalf("create cyclic chunk manifest upload request: %v", err)
	}
	cycleReq.Header.Set("Content-Type", "application/json")
	cycleUploadResp := framework.DoRequest(t, httpClient, cycleReq)
	_ = framework.ReadAllAndClose(t, cycleUploadResp)
	if cycleUploadResp.StatusCode != http.StatusCreated {
		t.Fatalf("cyclic chunk manifest upload expected 201, got %d", cycleUploadResp.StatusCode)
	}

	cycleResp, err := client.BatchDelete(ctx, &volume_server_pb.BatchDeleteRequest{
		FileIds:         []string{cycleFID},
		SkipCookieCheck: true,
	})
	if err != nil {
		t.Fatalf("BatchDelete cyclic manifest should return a result, got grpc error: %v", err)
	}
	if len(cycleResp.GetResults()) != 1 || cycleResp.GetResults()[0].GetStatus() != http.StatusInternalServerError ||
		!strings.Contains(cycleResp.GetResults()[0].GetError(), "cycle detected") {
		t.Fatalf("BatchDelete cyclic manifest should fail safely, got %+v", cycleResp.GetResults())
	}
	cycleReadReq, err := http.NewRequest(http.MethodGet, cluster.VolumeAdminURL()+"/"+cycleFID+"?cm=false", nil)
	if err != nil {
		t.Fatalf("create cyclic manifest read request: %v", err)
	}
	cycleReadResp := framework.DoRequest(t, httpClient, cycleReadReq)
	_ = framework.ReadAllAndClose(t, cycleReadResp)
	if cycleReadResp.StatusCode != http.StatusOK {
		t.Fatalf("cyclic manifest should remain live after refused delete, got %d", cycleReadResp.StatusCode)
	}

	// A cycle through two manifests is only seen if each hop forwards the
	// whole delete stack, not just the manifest it is deleting.
	loopA := framework.NewFileID(volumeID, 920003, 0x5555AAAC)
	loopB := framework.NewFileID(volumeID, 920004, 0x5555AAAD)
	uploadBatchDeleteManifest(t, httpClient, cluster.VolumeAdminURL(), loopA, loopB)
	uploadBatchDeleteManifest(t, httpClient, cluster.VolumeAdminURL(), loopB, loopA)
	loopResp, err := client.BatchDelete(ctx, &volume_server_pb.BatchDeleteRequest{
		FileIds:         []string{loopA},
		SkipCookieCheck: true,
	})
	if err != nil {
		t.Fatalf("BatchDelete two-manifest cycle should return a result, got grpc error: %v", err)
	}
	if len(loopResp.GetResults()) != 1 || loopResp.GetResults()[0].GetStatus() != http.StatusInternalServerError ||
		!strings.Contains(loopResp.GetResults()[0].GetError(), "cycle detected") {
		t.Fatalf("BatchDelete two-manifest cycle should fail safely, got %+v", loopResp.GetResults())
	}
	for _, loopFID := range []string{loopA, loopB} {
		if status := readManifestStatus(t, httpClient, cluster.VolumeAdminURL(), loopFID); status != http.StatusOK {
			t.Fatalf("manifest %s in a refused cycle should remain live, got %d", loopFID, status)
		}
	}
}

// A cookie-checked batch delete reads the EC needle anyway, so a chunk
// manifest on an EC volume must take its children with it, as it does on a
// normal volume and through the HTTP delete.
func TestBatchDeleteDeletesEcChunkManifestChildren(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	cluster := framework.StartVolumeCluster(t, matrix.P1())
	conn, client := framework.DialVolumeServer(t, cluster.VolumeGRPCAddress())
	defer conn.Close()

	const childVolumeID = uint32(34)
	const manifestVolumeID = uint32(35)
	framework.AllocateVolume(t, client, childVolumeID, "")
	framework.AllocateVolume(t, client, manifestVolumeID, "")

	httpClient := framework.NewHTTPClient()
	childFID := framework.NewFileID(childVolumeID, 921000, 0x6666AAA1)
	childPayload := []byte("ec chunk manifest child data")
	childUploadResp := framework.UploadBytes(t, httpClient, cluster.VolumeAdminURL(), childFID, childPayload)
	_ = framework.ReadAllAndClose(t, childUploadResp)
	if childUploadResp.StatusCode != http.StatusCreated {
		t.Fatalf("child upload expected 201, got %d", childUploadResp.StatusCode)
	}
	manifestFID := framework.NewFileID(manifestVolumeID, 921001, 0x6666AAA2)
	uploadBatchDeleteManifestOf(t, httpClient, cluster.VolumeAdminURL(), manifestFID, &operation.ChunkManifest{
		Size:   int64(len(childPayload)),
		Chunks: operation.ChunkList{{Fid: childFID, Offset: 0, Size: int64(len(childPayload))}},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := client.VolumeEcShardsGenerate(ctx, &volume_server_pb.VolumeEcShardsGenerateRequest{VolumeId: manifestVolumeID}); err != nil {
		t.Fatalf("VolumeEcShardsGenerate: %v", err)
	}
	if _, err := client.VolumeEcShardsMount(ctx, &volume_server_pb.VolumeEcShardsMountRequest{
		VolumeId: manifestVolumeID,
		ShardIds: []uint32{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13},
	}); err != nil {
		t.Fatalf("VolumeEcShardsMount: %v", err)
	}
	if _, err := client.VolumeDelete(ctx, &volume_server_pb.VolumeDeleteRequest{VolumeId: manifestVolumeID}); err != nil {
		t.Fatalf("VolumeDelete (leave only EC shards): %v", err)
	}
	if status := readManifestStatus(t, httpClient, cluster.VolumeAdminURL(), manifestFID); status != http.StatusOK {
		t.Fatalf("manifest should be readable from EC shards, got %d", status)
	}

	// The EC tombstone is routed through the master, which learns the new
	// shards from the next heartbeat; until then the delete can fail and is
	// safe to repeat.
	var result *volume_server_pb.DeleteResult
	for deadline := time.Now().Add(15 * time.Second); ; {
		resp, err := client.BatchDelete(ctx, &volume_server_pb.BatchDeleteRequest{FileIds: []string{manifestFID}})
		if err != nil {
			t.Fatalf("BatchDelete EC chunk manifest: %v", err)
		}
		if len(resp.GetResults()) != 1 {
			t.Fatalf("BatchDelete EC chunk manifest expected one result, got %+v", resp.GetResults())
		}
		result = resp.GetResults()[0]
		if result.GetStatus() != http.StatusInternalServerError || time.Now().After(deadline) {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if result.GetStatus() != http.StatusAccepted || result.GetError() != "" {
		t.Fatalf("BatchDelete EC chunk manifest expected 202, got status %d error %q", result.GetStatus(), result.GetError())
	}
	if result.GetSize() != uint32(len(childPayload)) {
		t.Fatalf("BatchDelete EC chunk manifest size = %d, want the manifest's logical size %d", result.GetSize(), len(childPayload))
	}
	childReadResp := framework.ReadBytes(t, httpClient, cluster.VolumeAdminURL(), childFID)
	_ = framework.ReadAllAndClose(t, childReadResp)
	if childReadResp.StatusCode != http.StatusNotFound {
		t.Fatalf("EC chunk manifest child should be deleted by BatchDelete, got %d", childReadResp.StatusCode)
	}
	if status := readManifestStatus(t, httpClient, cluster.VolumeAdminURL(), manifestFID); status == http.StatusOK {
		t.Fatalf("EC chunk manifest should be deleted by BatchDelete, got %d", status)
	}
}

func uploadBatchDeleteManifest(t *testing.T, httpClient *http.Client, volumeURL, fid, childFID string) {
	t.Helper()
	uploadBatchDeleteManifestOf(t, httpClient, volumeURL, fid, &operation.ChunkManifest{
		Size:   1,
		Chunks: operation.ChunkList{{Fid: childFID, Offset: 0, Size: 1}},
	})
}

func uploadBatchDeleteManifestOf(t *testing.T, httpClient *http.Client, volumeURL, fid string, manifest *operation.ChunkManifest) {
	t.Helper()
	manifestBytes, err := json.Marshal(manifest)
	if err != nil {
		t.Fatalf("marshal chunk manifest %s: %v", fid, err)
	}
	req, err := http.NewRequest(http.MethodPost, volumeURL+"/"+fid+"?cm=true", bytes.NewReader(manifestBytes))
	if err != nil {
		t.Fatalf("create chunk manifest upload request %s: %v", fid, err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp := framework.DoRequest(t, httpClient, req)
	_ = framework.ReadAllAndClose(t, resp)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("chunk manifest %s upload expected 201, got %d", fid, resp.StatusCode)
	}
}

// readManifestStatus reads the manifest needle itself rather than the file it
// describes.
func readManifestStatus(t *testing.T, httpClient *http.Client, volumeURL, fid string) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, volumeURL+"/"+fid+"?cm=false", nil)
	if err != nil {
		t.Fatalf("create manifest read request %s: %v", fid, err)
	}
	resp := framework.DoRequest(t, httpClient, req)
	_ = framework.ReadAllAndClose(t, resp)
	return resp.StatusCode
}
