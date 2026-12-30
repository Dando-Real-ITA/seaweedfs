package shell

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/seaweedfs/seaweedfs/weed/filer/treewalk"
	"github.com/seaweedfs/seaweedfs/weed/pb/filer_pb"
	"github.com/seaweedfs/seaweedfs/weed/util"
	"google.golang.org/protobuf/proto"
)

func init() {
	Commands = append(Commands, &commandFsPitrPlan{})
}

type commandFsPitrPlan struct{}

func (c *commandFsPitrPlan) Name() string {
	return "fs.pitr.plan"
}

func (c *commandFsPitrPlan) Help() string {
	return `preview historical state for changed paths without writing data

	fs.pitr.plan -path /data -at <RFC3339-time> [-max-events=10000] > /tmp/pitr.json
	fs.pitr.apply -plan /tmp/pitr.json -to /recovery/data

	Prints a JSON plan to stdout. Save it and pass it to fs.pitr.apply.
	The target must be within the available history window; -master.deletionRetention
	sets the retention floor. Retaining deleted and replaced data increases
	storage use with the volume of changes during that window. The plan
	identifies versions by event ID and side, not file IDs or chunk keys. It
	covers changed paths only, omits post-target additions, excludes unsupported
	S3 buckets, and does not prove cluster-wide history coverage. A plan of /
	is a preview only: the side copy needs a destination outside the scope.
`
}

func (c *commandFsPitrPlan) HasTag(CommandTag) bool {
	return false
}

func (c *commandFsPitrPlan) Do(args []string, commandEnv *CommandEnv, writer io.Writer) error {
	flags := flag.NewFlagSet(c.Name(), flag.ContinueOnError)
	pathFlag := flags.String("path", "", "absolute filer path or subtree to inspect")
	atFlag := flags.String("at", "", "target time in RFC3339 format")
	maxEvents := flags.Int("max-events", 10000, "maximum metadata events to scan")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected positional arguments: %s", strings.Join(flags.Args(), " "))
	}
	if *pathFlag == "" || !strings.HasPrefix(*pathFlag, "/") || path.Clean(*pathFlag) != *pathFlag {
		return fmt.Errorf("-path must be an absolute, clean filer path")
	}
	if *atFlag == "" {
		return fmt.Errorf("-at is required")
	}
	at, err := time.Parse(time.RFC3339Nano, *atFlag)
	if err != nil {
		return fmt.Errorf("parse -at: %w", err)
	}
	now := time.Now()
	if !at.Before(now) {
		return fmt.Errorf("-at must be in the past")
	}
	if *maxEvents <= 0 {
		return fmt.Errorf("-max-events must be positive")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	plan, _, err := createPitrPlan(ctx, commandEnv, *pathFlag, at, now, *maxEvents)
	if err != nil {
		return err
	}
	encoder := json.NewEncoder(writer)
	encoder.SetIndent("", "  ")
	return encoder.Encode(plan)
}

func createPitrPlan(ctx context.Context, commandEnv *CommandEnv, scope string, at, through time.Time, maxEvents int) (*pitrPlanDocument, *treewalk.RecoveryHistoryResult, error) {
	snapshotThroughNs, err := readPitrSnapshotThrough(ctx, commandEnv)
	if err != nil {
		return nil, nil, fmt.Errorf("read PITR snapshot watermark: %w", err)
	}
	if snapshotThroughNs <= 0 {
		return nil, nil, fmt.Errorf("%w: filer returned no PITR snapshot watermark", treewalk.ErrIncompleteRecoveryHistory)
	}
	if through.UnixNano() > snapshotThroughNs {
		through = time.Unix(0, snapshotThroughNs)
	}
	if !at.Before(through) {
		return nil, nil, fmt.Errorf("PITR target time is not before the available snapshot watermark")
	}

	bucketsRoot, err := recoveryBucketsRoot(ctx, commandEnv)
	if err != nil {
		return nil, nil, err
	}
	directBucket, isBucketPath := recoveryBucketName(scope, bucketsRoot)
	if isBucketPath {
		state := readRecoveryBucketState(ctx, commandEnv, bucketsRoot, directBucket)
		if reason := recoveryBucketExclusionReason(state); reason != "" {
			return nil, nil, fmt.Errorf("PITR is unsupported for requested bucket %q: %s", directBucket, reason)
		}
	}

	history, err := treewalk.ReadRecoveryHistory(ctx, commandEnv, "weed-shell-pitr-plan", scope,
		at.UnixNano(), through.UnixNano(), maxEvents)
	if err != nil {
		return nil, nil, fmt.Errorf("read PITR history: %w", err)
	}

	bucketNames := make(map[string]struct{})
	deletedBuckets := make(map[string]struct{})
	for _, event := range history.Events {
		if bucket, deleted := recoveryWholeBucketDelete(event, bucketsRoot); deleted {
			bucketNames[bucket] = struct{}{}
			deletedBuckets[bucket] = struct{}{}
		}
		for _, eventPath := range []string{event.SourcePath, event.TargetPath} {
			if bucket, ok := recoveryBucketName(eventPath, bucketsRoot); ok {
				bucketNames[bucket] = struct{}{}
			}
		}
	}
	if isBucketPath && path.Clean(scope) != path.Join(bucketsRoot, directBucket) {
		bucketHistory, err := treewalk.ReadRecoveryHistory(ctx, commandEnv, "weed-shell-pitr-plan",
			path.Join(bucketsRoot, directBucket), at.UnixNano(), through.UnixNano(), maxEvents)
		if err != nil {
			return nil, nil, fmt.Errorf("check bucket deletion history: %w", err)
		}
		for _, event := range bucketHistory.Events {
			if bucket, deleted := recoveryWholeBucketDelete(event, bucketsRoot); deleted {
				bucketNames[bucket] = struct{}{}
				deletedBuckets[bucket] = struct{}{}
			}
		}
	}
	states, err := loadRecoveryBucketStates(ctx, commandEnv, bucketsRoot, bucketNames,
		recoveryScanIncludesBucketRoot(scope, bucketsRoot))
	if err != nil {
		return nil, nil, fmt.Errorf("read S3 bucket versioning states: %w", err)
	}
	for bucket := range deletedBuckets {
		state := states[bucket]
		state.unsupportedReason = "whole-bucket deletion is not supported"
		states[bucket] = state
	}
	if isBucketPath {
		if reason := recoveryBucketExclusionReason(states[directBucket]); reason != "" {
			return nil, nil, fmt.Errorf("PITR is unsupported for requested bucket %q: %s", directBucket, reason)
		}
	}

	eligible := make([]treewalk.RecoveryHistoryEvent, 0, len(history.Events))
	var blockers []pitrPlanBlocker
	for _, event := range history.Events {
		if !pitrPathWithinScope(event.SourcePath, scope) && !pitrPathWithinScope(event.TargetPath, scope) {
			continue
		}
		sourceExcluded := pitrPathUsesExcludedBucket(event.SourcePath, bucketsRoot, states)
		targetExcluded := pitrPathUsesExcludedBucket(event.TargetPath, bucketsRoot, states)
		if sourceExcluded || targetExcluded {
			if sourceExcluded != targetExcluded {
				eventID, err := recoveryEventID(event.Event)
				if err != nil {
					return nil, nil, fmt.Errorf("encode excluded PITR transition: %w", err)
				}
				blockers = append(blockers, pitrPlanBlocker{
					Path:    pitrEligibleEventPath(event, scope, sourceExcluded),
					EventID: eventID,
					Reason:  "transition crosses an excluded or unknown S3 bucket boundary",
				})
			}
			continue
		}
		if event.Event.GetEventNotification().GetIsFromOtherCluster() {
			eventID, err := recoveryEventID(event.Event)
			if err != nil {
				return nil, nil, fmt.Errorf("encode cross-cluster PITR transition: %w", err)
			}
			blockers = append(blockers, pitrPlanBlocker{
				Path:    pitrEligibleEventPath(event, scope, false),
				EventID: eventID,
				Reason:  "cross-cluster transitions are not supported",
			})
			continue
		}
		eligible = append(eligible, event)
	}

	plan, err := buildPitrPlan(scope, at, through, history, eligible, recoverySkippedBuckets(states))
	if err != nil {
		return nil, nil, err
	}
	plan.Blockers = append(plan.Blockers, blockers...)
	sort.Slice(plan.Blockers, func(i, j int) bool {
		if plan.Blockers[i].Path != plan.Blockers[j].Path {
			return plan.Blockers[i].Path < plan.Blockers[j].Path
		}
		return plan.Blockers[i].Reason < plan.Blockers[j].Reason
	})
	plan.CanApply = len(plan.Blockers) == 0
	plan.PlanID, err = pitrPlanID(plan)
	if err != nil {
		return nil, nil, fmt.Errorf("encode PITR plan ID: %w", err)
	}
	return plan, history, nil
}

func readPitrSnapshotThrough(ctx context.Context, commandEnv *CommandEnv) (int64, error) {
	var snapshot int64
	err := commandEnv.WithFilerClient(false, func(client filer_pb.SeaweedFilerClient) error {
		var err error
		snapshot, err = filer_pb.DoSeaweedListWithSnapshot(ctx, client, util.FullPath("/"), "", func(*filer_pb.Entry, bool) error {
			return nil
		}, "", false, 1, 0)
		return err
	})
	return snapshot, err
}

type pitrPlanDocument struct {
	SchemaVersion  int                     `json:"schema_version"`
	PlanID         string                  `json:"plan_id,omitempty"`
	Scope          string                  `json:"scope"`
	TargetTime     string                  `json:"target_time"`
	PlannedThrough string                  `json:"planned_through"`
	Coverage       recoveryListCoverage    `json:"coverage"`
	CanApply       bool                    `json:"can_apply"`
	SkippedBuckets []recoverySkippedBucket `json:"skipped_buckets"`
	Blockers       []pitrPlanBlocker       `json:"blockers"`
	Paths          []pitrPathPlan          `json:"paths"`
}

type pitrVersionRef struct {
	EventID      string `json:"event_id"`
	Side         string `json:"side"`
	MutationTime string `json:"mutation_time"`
}

type pitrPathPlan struct {
	Path           string         `json:"path"`
	Action         string         `json:"action"`
	Change         string         `json:"change"`
	TargetState    string         `json:"target_state"`
	TargetKind     string         `json:"target_kind"`
	CurrentKind    string         `json:"current_kind"`
	TargetVersion  pitrVersionRef `json:"target_version"`
	CurrentVersion pitrVersionRef `json:"current_version"`
	Blocked        string         `json:"blocked,omitempty"`
}

type pitrPlanBlocker struct {
	Path    string `json:"path"`
	EventID string `json:"event_id,omitempty"`
	Reason  string `json:"reason"`
}

type pitrPathState struct {
	initialized  bool
	targetEntry  *filer_pb.Entry
	targetRef    pitrVersionRef
	currentEntry *filer_pb.Entry
	currentRef   pitrVersionRef
}

func buildPitrPlan(scope string, at, through time.Time, history *treewalk.RecoveryHistoryResult, events []treewalk.RecoveryHistoryEvent, skipped []recoverySkippedBucket) (*pitrPlanDocument, error) {
	events = append([]treewalk.RecoveryHistoryEvent(nil), events...)
	// Fold in log order: a rename onto an existing file publishes the
	// overwritten file's delete before the rename, yet stamps that delete
	// after the rename's commit, so mutation order would see the rename first.
	sort.SliceStable(events, func(i, j int) bool {
		if events[i].DeliveryTsNs != events[j].DeliveryTsNs {
			return events[i].DeliveryTsNs < events[j].DeliveryTsNs
		}
		return events[i].MutationTsNs < events[j].MutationTsNs
	})
	states := make(map[string]*pitrPathState)
	for _, event := range events {
		notification := event.Event.GetEventNotification()
		if notification == nil || notification.GetOldEntry() == nil && notification.GetNewEntry() == nil {
			continue
		}
		eventID, err := recoveryEventID(event.Event)
		if err != nil {
			return nil, fmt.Errorf("encode PITR event: %w", err)
		}
		sourcePath, targetPath := event.SourcePath, event.TargetPath
		oldEntry, newEntry := notification.GetOldEntry(), notification.GetNewEntry()
		if sourcePath == "" || targetPath == "" || path.Clean(sourcePath) != sourcePath || path.Clean(targetPath) != targetPath {
			return nil, fmt.Errorf("PITR event %s has invalid paths %q -> %q", eventID, sourcePath, targetPath)
		}
		if oldEntry != nil && path.Base(sourcePath) != oldEntry.Name {
			return nil, fmt.Errorf("PITR event %s old entry name %q does not match path %q", eventID, oldEntry.Name, sourcePath)
		}
		if newEntry != nil && path.Base(targetPath) != newEntry.Name {
			return nil, fmt.Errorf("PITR event %s new entry name %q does not match path %q", eventID, newEntry.Name, targetPath)
		}

		if sourcePath == targetPath {
			state := pitrStateForPath(states, sourcePath)
			if !state.initialized {
				state.targetEntry = pitrCloneEntry(oldEntry)
				side := "old_entry"
				if oldEntry == nil {
					side = "absent"
				}
				state.targetRef = pitrVersionReference(eventID, side, event.MutationTsNs)
				state.initialized = true
			}
			state.currentEntry = pitrCloneEntry(newEntry)
			side := "new_entry"
			if newEntry == nil {
				side = "absent"
			}
			state.currentRef = pitrVersionReference(eventID, side, event.MutationTsNs)
			continue
		}
		if oldEntry == nil || newEntry == nil {
			return nil, fmt.Errorf("PITR event %s has an incomplete rename transition %q -> %q", eventID, sourcePath, targetPath)
		}
		if pitrPathWithinScope(sourcePath, scope) {
			state := pitrStateForPath(states, sourcePath)
			if !state.initialized {
				state.targetEntry = pitrCloneEntry(oldEntry)
				state.targetRef = pitrVersionReference(eventID, "old_entry", event.MutationTsNs)
				state.initialized = true
			}
			state.currentEntry = nil
			state.currentRef = pitrVersionReference(eventID, "absent", event.MutationTsNs)
		}
		if pitrPathWithinScope(targetPath, scope) {
			state := pitrStateForPath(states, targetPath)
			if !state.initialized {
				state.targetEntry = nil
				state.targetRef = pitrVersionReference(eventID, "absent", event.MutationTsNs)
				state.initialized = true
			}
			state.currentEntry = pitrCloneEntry(newEntry)
			state.currentRef = pitrVersionReference(eventID, "new_entry", event.MutationTsNs)
		}
	}

	paths := make([]string, 0, len(states))
	for fullPath := range states {
		paths = append(paths, fullPath)
	}
	sort.Strings(paths)
	planned := make([]pitrPathPlan, 0, len(paths))
	var blockers []pitrPlanBlocker
	for _, fullPath := range paths {
		state := states[fullPath]
		if pitrEntriesEqual(state.targetEntry, state.currentEntry) {
			continue
		}
		targetKind := pitrEntryKind(state.targetEntry)
		currentKind := pitrEntryKind(state.currentEntry)
		item := pitrPathPlan{
			Path:           fullPath,
			TargetState:    "present",
			TargetKind:     targetKind,
			CurrentKind:    currentKind,
			TargetVersion:  state.targetRef,
			CurrentVersion: state.currentRef,
		}
		switch {
		case state.targetEntry == nil:
			item.TargetState = "absent"
			item.Action = "omit"
			item.Change = "created_after_target"
		case state.currentEntry == nil:
			item.Action = "stage"
			item.Change = "deleted_after_target"
		case targetKind != currentKind:
			item.Action = "stage"
			item.Change = "type_revert"
		case !pitrEntryContentEqual(state.targetEntry, state.currentEntry):
			item.Action = "stage"
			item.Change = "content_revert"
		default:
			item.Action = "stage"
			item.Change = "metadata_revert"
		}
		if item.Action == "stage" {
			if err := validatePitrEntry(state.targetEntry); err != nil {
				item.Blocked = err.Error()
				blockers = append(blockers, pitrPlanBlocker{Path: fullPath, EventID: state.targetRef.EventID, Reason: err.Error()})
			}
		}
		planned = append(planned, item)
	}
	if scope == "/" {
		// fs.pitr.apply needs a destination outside the scope, and no path is.
		blockers = append(blockers, pitrPlanBlocker{
			Path:   scope,
			Reason: "a side copy needs a destination outside the scope; plan a subtree instead of /",
		})
	}

	doc := &pitrPlanDocument{
		SchemaVersion:  1,
		Scope:          scope,
		TargetTime:     at.UTC().Format(time.RFC3339Nano),
		PlannedThrough: through.UTC().Format(time.RFC3339Nano),
		Coverage: recoveryListCoverage{
			Scope:                 "connected-filer",
			Complete:              false,
			Start:                 time.Unix(0, history.CoverageStartNs).UTC().Format(time.RFC3339Nano),
			DeliveryCursorThrough: time.Unix(0, history.DeliveryCursorThroughNs).UTC().Format(time.RFC3339Nano),
			Note:                  "cluster-wide coverage and forced or manual mid-window log deletions are not proven",
		},
		SkippedBuckets: skipped,
		Blockers:       blockers,
		Paths:          planned,
	}
	doc.CanApply = len(doc.Blockers) == 0
	return doc, nil
}

func pitrStateForPath(states map[string]*pitrPathState, fullPath string) *pitrPathState {
	state := states[fullPath]
	if state == nil {
		state = &pitrPathState{}
		states[fullPath] = state
	}
	return state
}

func pitrCloneEntry(entry *filer_pb.Entry) *filer_pb.Entry {
	if entry == nil {
		return nil
	}
	return proto.Clone(entry).(*filer_pb.Entry)
}

func pitrVersionReference(eventID, side string, mutationTsNs int64) pitrVersionRef {
	return pitrVersionRef{
		EventID:      eventID,
		Side:         side,
		MutationTime: time.Unix(0, mutationTsNs).UTC().Format(time.RFC3339Nano),
	}
}

func pitrPathWithinScope(fullPath, scope string) bool {
	scope = path.Clean(scope)
	fullPath = path.Clean(fullPath)
	return fullPath == scope || scope == "/" || strings.HasPrefix(fullPath, scope+"/")
}

func pitrEntryKind(entry *filer_pb.Entry) string {
	switch {
	case entry == nil:
		return "absent"
	case entry.IsDirectory:
		return "directory"
	case entry.Attributes != nil && entry.Attributes.SymlinkTarget != "":
		return "symlink"
	case entry.RemoteEntry != nil:
		return "remote"
	case len(entry.HardLinkId) > 0:
		return "hard_link"
	default:
		return "file"
	}
}

func pitrEntriesEqual(left, right *filer_pb.Entry) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	left = proto.Clone(left).(*filer_pb.Entry)
	right = proto.Clone(right).(*filer_pb.Entry)
	left.CommitTsNs, right.CommitTsNs = 0, 0
	filer_pb.AfterEntryDeserialization(left.Chunks)
	filer_pb.AfterEntryDeserialization(right.Chunks)
	return proto.Equal(left, right)
}

func pitrEntryContentEqual(left, right *filer_pb.Entry) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	left = proto.Clone(left).(*filer_pb.Entry)
	right = proto.Clone(right).(*filer_pb.Entry)
	filer_pb.AfterEntryDeserialization(left.Chunks)
	filer_pb.AfterEntryDeserialization(right.Chunks)
	return bytes.Equal(left.Content, right.Content) && pitrChunksEqual(left.Chunks, right.Chunks) &&
		proto.Equal(left.RemoteEntry, right.RemoteEntry)
}

func pitrChunksEqual(left, right []*filer_pb.FileChunk) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if !proto.Equal(left[i], right[i]) {
			return false
		}
	}
	return true
}

func validatePitrEntry(entry *filer_pb.Entry) error {
	if entry == nil {
		return fmt.Errorf("historical version is absent")
	}
	if entry.Attributes == nil {
		return fmt.Errorf("historical entry has no attributes")
	}
	if entry.Attributes.TtlSec != 0 {
		return fmt.Errorf("TTL entries are not supported")
	}
	if entry.Attributes.SymlinkTarget != "" {
		return fmt.Errorf("symlinks are not supported")
	}
	if len(entry.HardLinkId) != 0 || entry.HardLinkCounter != 0 {
		return fmt.Errorf("hard-linked entries are not supported")
	}
	if entry.RemoteEntry != nil {
		return fmt.Errorf("remote-only entries are not supported")
	}
	if entry.IsDirectory {
		if len(entry.Content) != 0 || len(entry.Chunks) != 0 {
			return fmt.Errorf("directory entry unexpectedly contains file data")
		}
		return nil
	}
	return validateRecoveryEntry(entry)
}

func pitrPathUsesExcludedBucket(fullPath, bucketsRoot string, states map[string]recoveryBucketState) bool {
	bucket, ok := recoveryBucketName(fullPath, bucketsRoot)
	if !ok {
		return false
	}
	state, found := states[bucket]
	return !found || recoveryBucketExclusionReason(state) != ""
}

func pitrEligibleEventPath(event treewalk.RecoveryHistoryEvent, scope string, sourceExcluded bool) string {
	if sourceExcluded && pitrPathWithinScope(event.TargetPath, scope) {
		return event.TargetPath
	}
	if pitrPathWithinScope(event.SourcePath, scope) {
		return event.SourcePath
	}
	return event.TargetPath
}

func pitrPlanID(plan *pitrPlanDocument) (string, error) {
	copy := *plan
	copy.PlanID = ""
	data, err := json.Marshal(copy)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}
