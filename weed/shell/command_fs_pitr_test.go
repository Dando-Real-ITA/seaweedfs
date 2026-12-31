package shell

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/seaweedfs/seaweedfs/weed/filer/treewalk"
	"github.com/seaweedfs/seaweedfs/weed/pb/filer_pb"
	"github.com/seaweedfs/seaweedfs/weed/storage/needle"
)

func TestBuildPitrPlanReconstructsDeleteAndRecreate(t *testing.T) {
	oldEntry := pitrTestFile("file", "before", 10)
	deleted := pitrTestEvent(20, "/data", "/data", oldEntry, nil)
	created := pitrTestEvent(30, "/data", "/data", nil, pitrTestFile("file", "after", 11))

	plan, err := buildPitrPlan("/data", time.Unix(0, 5), time.Unix(0, 40),
		pitrTestHistory(), []treewalk.RecoveryHistoryEvent{created, deleted}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Paths) != 1 {
		t.Fatalf("planned paths = %d, want one", len(plan.Paths))
	}
	item := plan.Paths[0]
	if item.Path != "/data/file" || item.Action != "stage" || item.Change != "content_revert" ||
		item.TargetVersion.Side != "old_entry" || item.CurrentVersion.Side != "new_entry" {
		t.Fatalf("PITR item = %+v", item)
	}
	wantID, err := recoveryEventID(deleted.Event)
	if err != nil {
		t.Fatal(err)
	}
	if item.TargetVersion.EventID != wantID {
		t.Fatalf("target version event = %s, want first delete event %s", item.TargetVersion.EventID, wantID)
	}
	encoded, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	rawFileID := needle.NewFileId(7, 10, 110).String()
	if strings.Contains(string(encoded), "before") || strings.Contains(string(encoded), "after") ||
		strings.Contains(string(encoded), rawFileID) {
		t.Fatalf("plan serialized file content or raw file IDs: %s", encoded)
	}
}

func TestBuildPitrPlanModelsOverwriteRenameAsTwoPaths(t *testing.T) {
	// The filer logs the overwritten target's delete before the rename but
	// stamps it after the rename's commit.
	destinationOld := pitrTestEvent(25, "/data", "/data", pitrTestFile("target", "target-before", 1), nil)
	destinationOld.DeliveryTsNs = 15
	destinationOld.Event.TsNs = 15
	sourceOld := pitrTestFile("source", "source-before", 2)
	rename := pitrTestEvent(20, "/data", "/data", sourceOld, pitrTestFile("target", "source-before", 3))

	plan, err := buildPitrPlan("/data", time.Unix(0, 5), time.Unix(0, 30),
		pitrTestHistory(), []treewalk.RecoveryHistoryEvent{rename, destinationOld}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Paths) != 2 {
		t.Fatalf("planned paths = %d, want source and overwritten destination", len(plan.Paths))
	}
	source, destination := plan.Paths[0], plan.Paths[1]
	if source.Path != "/data/source" || source.Change != "deleted_after_target" || source.Action != "stage" {
		t.Fatalf("source PITR item = %+v", source)
	}
	if destination.Path != "/data/target" || destination.Change != "content_revert" ||
		destination.TargetVersion.Side != "old_entry" || destination.CurrentVersion.Side != "new_entry" ||
		destination.TargetVersion.EventID == destination.CurrentVersion.EventID {
		t.Fatalf("destination PITR item = %+v", destination)
	}
}

func TestBuildPitrPlanReportsButDoesNotStagePostTargetCreation(t *testing.T) {
	created := pitrTestEvent(20, "/data", "/data", nil, pitrTestFile("new", "new", 1))
	plan, err := buildPitrPlan("/data", time.Unix(0, 5), time.Unix(0, 30),
		pitrTestHistory(), []treewalk.RecoveryHistoryEvent{created}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Paths) != 1 {
		t.Fatalf("planned paths = %d, want one reported addition", len(plan.Paths))
	}
	item := plan.Paths[0]
	if item.TargetState != "absent" || item.Action != "omit" || item.Change != "created_after_target" ||
		item.TargetVersion.Side != "absent" {
		t.Fatalf("post-target creation = %+v", item)
	}
}

func TestBuildPitrPlanBlocksApplyingTheRootScope(t *testing.T) {
	deleted := pitrTestEvent(20, "/data", "/data", pitrTestFile("file", "before", 1), nil)
	plan, err := buildPitrPlan("/", time.Unix(0, 5), time.Unix(0, 30),
		pitrTestHistory(), []treewalk.RecoveryHistoryEvent{deleted}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if plan.CanApply || len(plan.Blockers) != 1 || plan.Blockers[0].Path != "/" {
		t.Fatalf("a / plan must preview changes but not be appliable: can_apply=%v blockers=%+v", plan.CanApply, plan.Blockers)
	}
	if len(plan.Paths) != 1 || plan.Paths[0].Path != "/data/file" || plan.Paths[0].Action != "stage" {
		t.Fatalf("a / plan must still preview the changed paths, got %+v", plan.Paths)
	}
}

func TestBuildPitrPlanReportsTypeRevert(t *testing.T) {
	deleted := pitrTestEvent(10, "/data", "/data", pitrTestFile("item", "file", 1), nil)
	created := pitrTestEvent(20, "/data", "/data", nil, &filer_pb.Entry{
		Name:        "item",
		IsDirectory: true,
		Attributes:  &filer_pb.FuseAttributes{FileMode: 0755},
	})
	plan, err := buildPitrPlan("/data", time.Unix(0, 5), time.Unix(0, 30),
		pitrTestHistory(), []treewalk.RecoveryHistoryEvent{deleted, created}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Paths) != 1 || plan.Paths[0].Change != "type_revert" ||
		plan.Paths[0].TargetKind != "file" || plan.Paths[0].CurrentKind != "directory" {
		t.Fatalf("type change plan = %+v", plan.Paths)
	}
}

func TestBuildPitrPlanTracksDirectoryAndChildMoves(t *testing.T) {
	moveDirectory := pitrTestEvent(10, "/data", "/data",
		&filer_pb.Entry{Name: "old", IsDirectory: true, Attributes: &filer_pb.FuseAttributes{FileMode: 0755}},
		&filer_pb.Entry{Name: "new", IsDirectory: true, Attributes: &filer_pb.FuseAttributes{FileMode: 0755}})
	moveChild := pitrTestEvent(20, "/data/old", "/data/new",
		pitrTestFile("file", "child", 1), pitrTestFile("file", "child", 2))
	plan, err := buildPitrPlan("/data", time.Unix(0, 5), time.Unix(0, 30),
		pitrTestHistory(), []treewalk.RecoveryHistoryEvent{moveDirectory, moveChild}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Paths) != 4 {
		t.Fatalf("planned paths = %d, want directory and child source/destination paths: %+v", len(plan.Paths), plan.Paths)
	}
	got := make(map[string]string, len(plan.Paths))
	for _, item := range plan.Paths {
		got[item.Path] = item.Action
	}
	for path, action := range map[string]string{
		"/data/new":      "omit",
		"/data/new/file": "omit",
		"/data/old":      "stage",
		"/data/old/file": "stage",
	} {
		if got[path] != action {
			t.Errorf("%s action = %q, want %q; all paths: %+v", path, got[path], action, plan.Paths)
		}
	}
}

func TestBuildPitrPlanBlocksUnsupportedHistoricalVersion(t *testing.T) {
	remote := &filer_pb.Entry{
		Name:       "remote",
		Attributes: &filer_pb.FuseAttributes{FileSize: 1},
		RemoteEntry: &filer_pb.RemoteEntry{
			StorageName: "remote-storage",
		},
	}
	deleted := pitrTestEvent(10, "/data", "/data", remote, nil)
	plan, err := buildPitrPlan("/data", time.Unix(0, 5), time.Unix(0, 20),
		pitrTestHistory(), []treewalk.RecoveryHistoryEvent{deleted}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if plan.CanApply || len(plan.Blockers) != 1 || plan.Paths[0].Blocked == "" {
		t.Fatalf("unsupported plan = %+v", plan)
	}
}

func TestBuildPitrPlanRejectsIncompleteRename(t *testing.T) {
	event := pitrTestEvent(10, "/data", "/moved", nil, pitrTestFile("item", "data", 1))
	if _, err := buildPitrPlan("/data", time.Unix(0, 5), time.Unix(0, 20),
		pitrTestHistory(), []treewalk.RecoveryHistoryEvent{event}, nil); err == nil {
		t.Fatal("expected an incomplete rename transition to be rejected")
	}
}

func pitrTestHistory() *treewalk.RecoveryHistoryResult {
	return &treewalk.RecoveryHistoryResult{
		CoverageStartNs:         1,
		DeliveryCursorThroughNs: 100,
	}
}

func pitrTestFile(name, content string, key uint64) *filer_pb.Entry {
	fileID := needle.NewFileId(7, key, uint32(key+100)).String()
	fid, err := filer_pb.ToFileIdObject(fileID)
	if err != nil {
		panic(err)
	}
	data := []byte(content)
	return &filer_pb.Entry{
		Name: name,
		Chunks: []*filer_pb.FileChunk{{
			Fid:  fid,
			Size: uint64(len(data)),
		}},
		Attributes: &filer_pb.FuseAttributes{FileSize: uint64(len(data)), FileMode: 0644},
	}
}

func pitrTestEvent(ts int64, sourceParent, targetParent string, oldEntry, newEntry *filer_pb.Entry) treewalk.RecoveryHistoryEvent {
	event := &filer_pb.SubscribeMetadataResponse{
		Directory:    sourceParent,
		TsNs:         ts,
		MutationTsNs: ts,
		EventNotification: &filer_pb.EventNotification{
			OldEntry:      oldEntry,
			NewEntry:      newEntry,
			NewParentPath: targetParent,
		},
	}
	return treewalk.RecoveryHistoryEvent{
		DeliveryTsNs: ts,
		MutationTsNs: ts,
		SourcePath:   filer_pb.MetadataEventSourceFullPath(event),
		TargetPath:   filer_pb.MetadataEventTargetFullPath(event),
		Event:        event,
	}
}
