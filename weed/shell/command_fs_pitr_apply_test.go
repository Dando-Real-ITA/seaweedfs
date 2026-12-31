package shell

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/seaweedfs/seaweedfs/weed/filer/treewalk"
	"github.com/seaweedfs/seaweedfs/weed/pb/filer_pb"
)

func TestValidatePitrSavedPlanChecksIntegrityAndCoverage(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	plan := &pitrPlanDocument{
		SchemaVersion:  1,
		Scope:          "/data",
		TargetTime:     now.Add(-3 * time.Hour).Format(time.RFC3339Nano),
		PlannedThrough: now.Add(-time.Hour).Format(time.RFC3339Nano),
		Coverage: recoveryListCoverage{
			Scope:                 "connected-filer",
			Start:                 now.Add(-4 * time.Hour).Format(time.RFC3339Nano),
			DeliveryCursorThrough: now.Format(time.RFC3339Nano),
		},
		CanApply:       true,
		SkippedBuckets: []recoverySkippedBucket{},
		Blockers:       []pitrPlanBlocker{},
		Paths:          []pitrPathPlan{},
	}
	id, err := pitrPlanID(plan)
	if err != nil {
		t.Fatal(err)
	}
	plan.PlanID = id
	if _, _, err := validatePitrSavedPlan(plan); err != nil {
		t.Fatalf("valid plan rejected: %v", err)
	}

	tampered := *plan
	tampered.Scope = "/other"
	if _, _, err := validatePitrSavedPlan(&tampered); err == nil {
		t.Fatal("tampered plan content was accepted")
	}

	incomplete := *plan
	incomplete.Coverage.Start = now.Add(-2 * time.Hour).Format(time.RFC3339Nano)
	incomplete.PlanID, err = pitrPlanID(&incomplete)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := validatePitrSavedPlan(&incomplete); err == nil {
		t.Fatal("plan target before its declared coverage start was accepted")
	}
}

func TestPitrPlansMatchForApplyAllowsWatermarkAdvanceOnly(t *testing.T) {
	saved := &pitrPlanDocument{
		SchemaVersion: 1,
		Scope:         "/data",
		TargetTime:    "2026-01-01T00:00:00Z",
		Paths:         []pitrPathPlan{{Path: "/data/file", Action: "stage"}},
		CanApply:      true,
	}
	current := *saved
	current.PlannedThrough = "2026-01-01T01:00:00Z"
	current.Coverage.DeliveryCursorThrough = "2026-01-01T01:00:00Z"
	if !pitrPlansMatchForApply(saved, &current) {
		t.Fatal("matching path plan rejected after coverage watermark advanced")
	}
	current.Paths = []pitrPathPlan{{Path: "/data/file", Action: "omit"}}
	if pitrPlansMatchForApply(saved, &current) {
		t.Fatal("changed path actions were accepted")
	}
}

func TestPitrDestinationPathPreservesScopeRelativePath(t *testing.T) {
	tests := []struct {
		scope       string
		source      string
		destination string
		want        string
	}{
		{"/data", "/data/file", "/recovery/data", "/recovery/data/file"},
		{"/data/subtree", "/data/subtree/dir/file", "/recovery/copy", "/recovery/copy/dir/file"},
		{"/", "/data/file", "/recovery", "/recovery/data/file"},
		{"/data/file", "/data/file", "/recovery/file", "/recovery/file"},
	}
	for _, test := range tests {
		if got := pitrDestinationPath(test.scope, test.source, test.destination); got != test.want {
			t.Errorf("pitrDestinationPath(%q, %q, %q) = %q, want %q",
				test.scope, test.source, test.destination, got, test.want)
		}
	}
}

func TestPitrBucketDeleteCheckScansEachBucketOnceUntilItPasses(t *testing.T) {
	scans := make(map[string]int)
	failing := map[string]bool{"/buckets/flaky/x": true}
	check := newPitrBucketDeleteCheck("/buckets", func(sourcePath string) error {
		scans[sourcePath]++
		if failing[sourcePath] {
			delete(failing, sourcePath)
			return fmt.Errorf("transient history read failure")
		}
		return nil
	})
	for _, sourcePath := range []string{"/buckets/a/1", "/buckets/a/dir/2", "/buckets/a/3", "/data/plain", "/buckets/b/1"} {
		if err := check(sourcePath); err != nil {
			t.Fatalf("check(%s): %v", sourcePath, err)
		}
	}
	if want := map[string]int{"/buckets/a/1": 1, "/buckets/b/1": 1}; !reflect.DeepEqual(scans, want) {
		t.Fatalf("history scans = %v, want one per bucket %v", scans, want)
	}
	if err := check("/buckets/flaky/x"); err == nil {
		t.Fatalf("a failed bucket check must be reported")
	}
	if err := check("/buckets/flaky/x"); err != nil {
		t.Fatalf("a failed bucket check must be retried, not kept: %v", err)
	}
	if scans["/buckets/flaky/x"] != 2 {
		t.Fatalf("flaky bucket scans = %d, want 2", scans["/buckets/flaky/x"])
	}
}

func TestResolvePitrPlanPathsUsesReferencedEntrySide(t *testing.T) {
	oldEntry := pitrTestFile("file", "old", 10)
	newEntry := pitrTestFile("file", "new", 11)
	event := pitrTestEvent(20, "/data", "/data", oldEntry, newEntry)
	eventID, err := recoveryEventID(event.Event)
	if err != nil {
		t.Fatal(err)
	}
	ref := pitrVersionReference(eventID, "new_entry", 20)
	plan := &pitrPlanDocument{
		Scope: "/data",
		Paths: []pitrPathPlan{{
			Path:          "/data/file",
			Action:        "stage",
			TargetState:   "present",
			TargetKind:    "file",
			TargetVersion: ref,
		}},
	}
	resolved, omitted, err := resolvePitrPlanPaths(plan, &treewalk.RecoveryHistoryResult{
		Events: []treewalk.RecoveryHistoryEvent{event},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resolved) != 1 || len(omitted) != 0 ||
		resolved[0].entry.Chunks[0].GetFileIdString() != newEntry.Chunks[0].GetFileIdString() {
		t.Fatalf("resolved PITR version = %+v, omitted=%v", resolved, omitted)
	}
}

func TestRestorePitrDirectoryPreservesMetadataAtNewPath(t *testing.T) {
	fixture := newRecoveryRestoreTestFixture()
	historical := &filer_pb.Entry{
		Name:        "old-dir",
		IsDirectory: true,
		Attributes: &filer_pb.FuseAttributes{
			Mtime:    123,
			Crtime:   100,
			FileMode: 0750,
		},
	}
	restored, err := restorePitrDirectory(context.Background(), historical, "/data/old-dir", "/recovery/new-dir", fixture.ops())
	if err != nil {
		t.Fatal(err)
	}
	if restored.Name != "new-dir" || restored.Attributes.Mtime != 123 ||
		fixture.createRequest.Directory != "/recovery" || !fixture.createRequest.OExcl {
		t.Fatalf("restored directory=%+v request=%+v", restored, fixture.createRequest)
	}
}

func TestRestoreRecoveryHistoricalEntryUsesSuppliedVersion(t *testing.T) {
	fixture := newRecoveryRestoreTestFixture()
	historical := &filer_pb.Entry{
		Name:       "file",
		Content:    []byte("target-time bytes"),
		Attributes: &filer_pb.FuseAttributes{FileSize: uint64(len("target-time bytes")), FileMode: 0644},
	}
	restored, err := restoreRecoveryHistoricalEntry(context.Background(), historical,
		"/data/file", "/recovery/file", fixture.ops())
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(restored.Content, historical.Content) || fixture.createRequest.Entry.Name != "file" {
		t.Fatalf("restored entry = %+v", restored)
	}
}

func TestWritePitrApplyResultReportsPartialFailureAndNeverClaimsCompleteness(t *testing.T) {
	var output bytes.Buffer
	err := writePitrApplyResult(&output, pitrApplyResult{
		Status:           "partial",
		CompleteRecovery: false,
		Failures:         []pitrApplyFailure{{Path: "/data/file", Cause: "payload unavailable"}},
	})
	if err == nil {
		t.Fatal("partial failure should produce a command error")
	}
	var result pitrApplyResult
	if decodeErr := json.Unmarshal(output.Bytes(), &result); decodeErr != nil {
		t.Fatal(decodeErr)
	}
	if result.CompleteRecovery || len(result.Failures) != 1 || result.Failures[0].Path != "/data/file" {
		t.Fatalf("partial apply result = %+v", result)
	}
}

func TestReadPitrPlanFileRejectsUnknownFields(t *testing.T) {
	filename := filepath.Join(t.TempDir(), "plan.json")
	if err := os.WriteFile(filename, []byte(`{"schema_version":1,"unexpected":true}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := readPitrPlanFile(filename); err == nil {
		t.Fatal("unknown plan field was accepted")
	}
}

func TestReadPitrPlanFileReadsGeneratedShape(t *testing.T) {
	plan := pitrPlanDocument{
		SchemaVersion: 1,
		PlanID:        "id",
		Scope:         "/data",
	}
	data, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	filename := filepath.Join(t.TempDir(), "plan.json")
	if err := os.WriteFile(filename, data, 0600); err != nil {
		t.Fatal(err)
	}
	loaded, err := readPitrPlanFile(filename)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.SchemaVersion != plan.SchemaVersion || loaded.Scope != plan.Scope {
		t.Fatalf("loaded plan = %+v", loaded)
	}
}
