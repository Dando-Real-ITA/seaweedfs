package shell

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/seaweedfs/seaweedfs/weed/filer/treewalk"
	"github.com/seaweedfs/seaweedfs/weed/pb/filer_pb"
	"github.com/seaweedfs/seaweedfs/weed/util"
	"google.golang.org/protobuf/proto"
)

const pitrMaxPlanBytes = 16 << 20

func init() {
	Commands = append(Commands, &commandFsPitrApply{})
}

type commandFsPitrApply struct{}

func (c *commandFsPitrApply) Name() string {
	return "fs.pitr.apply"
}

func (c *commandFsPitrApply) Help() string {
	return `stage target-time versions into a fresh, separate filer path

	fs.pitr.apply -plan <file> -to /recovery/data [-max-events=10000]

	The destination must not exist and must be disjoint from the plan scope.
	Only changed paths in the saved plan are staged; post-target additions are
	omitted. This is a partial side copy, not a full snapshot or rollback.
	The destination's parent must already exist. History, plan contents, and
	source/destination bucket eligibility are rechecked; unavailable payloads
	fail per path. Versioned, suspended, Object-Lock, and unknown S3 buckets,
	TTL entries, symlinks, hard links, remote entries, and encrypted chunks are
	not supported. If the plan is stale, generate a new one. Path failures are
	reported in JSON and return a command error.
`
}

func (c *commandFsPitrApply) HasTag(CommandTag) bool {
	return false
}

func (c *commandFsPitrApply) Do(args []string, commandEnv *CommandEnv, writer io.Writer) error {
	flags := flag.NewFlagSet(c.Name(), flag.ContinueOnError)
	planFile := flags.String("plan", "", "saved JSON plan from fs.pitr.plan")
	destination := flags.String("to", "", "fresh absolute filer path for the side copy")
	maxEvents := flags.Int("max-events", 10000, "maximum metadata events to scan")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected positional arguments: %s", strings.Join(flags.Args(), " "))
	}
	if *planFile == "" {
		return fmt.Errorf("-plan is required")
	}
	if *destination == "" || !strings.HasPrefix(*destination, "/") ||
		path.Clean(*destination) != *destination || *destination == "/" {
		return fmt.Errorf("-to must be an absolute, clean filer path other than /")
	}
	if *maxEvents <= 0 {
		return fmt.Errorf("-max-events must be positive")
	}
	plan, err := readPitrPlanFile(*planFile)
	if err != nil {
		return err
	}
	at, plannedThrough, err := validatePitrSavedPlan(plan)
	if err != nil {
		return err
	}
	if pitrPathWithinScope(*destination, plan.Scope) || pitrPathWithinScope(plan.Scope, *destination) {
		return fmt.Errorf("destination %s overlaps PITR scope %s; choose a disjoint path", *destination, plan.Scope)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	now := time.Now()
	currentPlan, history, err := createPitrPlan(ctx, commandEnv, plan.Scope, at, now, *maxEvents)
	if err != nil {
		return fmt.Errorf("revalidate PITR plan: %w", err)
	}
	effectiveThrough, err := time.Parse(time.RFC3339Nano, currentPlan.PlannedThrough)
	if err != nil {
		return fmt.Errorf("parse revalidated PITR through time: %w", err)
	}
	if !pitrPlansMatchForApply(plan, currentPlan) {
		return fmt.Errorf("saved PITR plan is stale or no longer matches retained history; generate a new plan")
	}
	if plannedThrough.After(now) {
		return fmt.Errorf("saved plan's planned-through time is in the future")
	}

	resolved, omitted, err := resolvePitrPlanPaths(plan, history)
	if err != nil {
		return err
	}
	for i := range resolved {
		resolved[i].destination = pitrDestinationPath(plan.Scope, resolved[i].plan.Path, *destination)
	}
	result := pitrApplyResult{
		PlanID:           plan.PlanID,
		Scope:            plan.Scope,
		Destination:      *destination,
		Status:           "staged",
		CompleteRecovery: false,
		Omitted:          omitted,
		Staged:           make([]pitrApplyPathResult, 0, len(resolved)),
		Failures:         make([]pitrApplyFailure, 0),
	}
	if len(resolved) == 0 {
		result.Status = "no_changes"
		return json.NewEncoder(writer).Encode(result)
	}

	bucketsRoot, err := recoveryBucketsRoot(ctx, commandEnv)
	if err != nil {
		return err
	}
	checkNoWholeBucketDelete := newPitrBucketDeleteCheck(bucketsRoot, func(sourcePath string) error {
		return recoveryCheckNoWholeBucketDelete(ctx, commandEnv, bucketsRoot, sourcePath,
			at.UnixNano(), effectiveThrough.UnixNano(), *maxEvents)
	})
	if err := validatePitrDestination(ctx, commandEnv, bucketsRoot, *destination, plan.Scope, resolved,
		checkNoWholeBucketDelete); err != nil {
		return err
	}
	ops := newRecoveryRestoreOps(commandEnv)
	madeDirectories := make(map[string]bool)
	plannedKinds := pitrDestinationKinds(plan.Scope, *destination, resolved)
	rootWasPlanned := false
	if kind, found := plannedKinds[*destination]; found && kind == "directory" {
		rootWasPlanned = true
	}
	if !rootWasPlanned && pitrNeedsDestinationRoot(plan.Scope, resolved) {
		if err := createPitrContainerDirectory(ctx, commandEnv, bucketsRoot, *destination, ops); err != nil {
			result.Status = "partial"
			for _, item := range resolved {
				result.Failures = append(result.Failures, pitrApplyFailure{Path: item.plan.Path, Cause: err.Error()})
			}
			return writePitrApplyResult(writer, result)
		}
		madeDirectories[*destination] = true
	}

	sort.Slice(resolved, func(i, j int) bool {
		depthI, depthJ := strings.Count(resolved[i].destination, "/"), strings.Count(resolved[j].destination, "/")
		if depthI != depthJ {
			return depthI < depthJ
		}
		return resolved[i].destination < resolved[j].destination
	})
	for _, item := range resolved {
		if err := ensurePitrParentDirectories(ctx, commandEnv, bucketsRoot, *destination, item.destination,
			ops, madeDirectories, plannedKinds); err != nil {
			result.Failures = append(result.Failures, pitrApplyFailure{Path: item.plan.Path, Cause: err.Error()})
			continue
		}
		ops.beforeCreate = func(ctx context.Context) error {
			if err := recoveryCheckBucketEligible(ctx, commandEnv, bucketsRoot, item.sourcePath, "source"); err != nil {
				return err
			}
			if err := recoveryCheckBucketEligible(ctx, commandEnv, bucketsRoot, item.destination, "destination"); err != nil {
				return err
			}
			if err := checkNoWholeBucketDelete(item.sourcePath); err != nil {
				return err
			}
			return recoveryCheckNoTtl(commandEnv, util.FullPath(item.destination))
		}
		if item.entry.IsDirectory {
			_, err = restorePitrDirectory(ctx, item.entry, item.sourcePath, item.destination, ops)
		} else {
			_, err = restoreRecoveryHistoricalEntry(ctx, item.entry, item.sourcePath, item.destination, ops)
		}
		if err != nil {
			result.Failures = append(result.Failures, pitrApplyFailure{Path: item.plan.Path, Cause: err.Error()})
			continue
		}
		if item.entry.IsDirectory {
			madeDirectories[item.destination] = true
		}
		result.Staged = append(result.Staged, pitrApplyPathResult{
			Source:      item.plan.Path,
			Destination: item.destination,
			Kind:        item.plan.TargetKind,
		})
	}
	if len(result.Failures) > 0 {
		result.Status = "partial"
	}
	return writePitrApplyResult(writer, result)
}

type pitrResolvedPath struct {
	plan        pitrPathPlan
	entry       *filer_pb.Entry
	sourcePath  string
	destination string
}

type pitrApplyResult struct {
	PlanID           string                `json:"plan_id"`
	Scope            string                `json:"scope"`
	Destination      string                `json:"destination"`
	Status           string                `json:"status"`
	CompleteRecovery bool                  `json:"complete_recovery"`
	Staged           []pitrApplyPathResult `json:"staged"`
	Omitted          []string              `json:"omitted"`
	Failures         []pitrApplyFailure    `json:"failures"`
}

type pitrApplyPathResult struct {
	Source      string `json:"source"`
	Destination string `json:"destination"`
	Kind        string `json:"kind"`
}

type pitrApplyFailure struct {
	Path  string `json:"path"`
	Cause string `json:"cause"`
}

func readPitrPlanFile(filename string) (*pitrPlanDocument, error) {
	file, err := os.Open(filename)
	if err != nil {
		return nil, fmt.Errorf("open PITR plan: %w", err)
	}
	defer file.Close()

	data, err := io.ReadAll(io.LimitReader(file, pitrMaxPlanBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read PITR plan: %w", err)
	}
	if len(data) > pitrMaxPlanBytes {
		return nil, fmt.Errorf("PITR plan exceeds the %d-byte limit", pitrMaxPlanBytes)
	}
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.DisallowUnknownFields()
	var plan pitrPlanDocument
	if err := decoder.Decode(&plan); err != nil {
		return nil, fmt.Errorf("decode PITR plan: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return nil, fmt.Errorf("PITR plan contains multiple JSON values")
		}
		return nil, fmt.Errorf("read trailing PITR plan data: %w", err)
	}
	return &plan, nil
}

func validatePitrSavedPlan(plan *pitrPlanDocument) (time.Time, time.Time, error) {
	if plan.SchemaVersion != 1 {
		return time.Time{}, time.Time{}, fmt.Errorf("unsupported PITR plan schema version %d", plan.SchemaVersion)
	}
	if plan.Scope == "" || !strings.HasPrefix(plan.Scope, "/") || path.Clean(plan.Scope) != plan.Scope {
		return time.Time{}, time.Time{}, fmt.Errorf("PITR plan has an invalid scope %q", plan.Scope)
	}
	planID, err := hex.DecodeString(plan.PlanID)
	if err != nil || len(planID) != 32 || strings.ToLower(plan.PlanID) != plan.PlanID {
		return time.Time{}, time.Time{}, fmt.Errorf("PITR plan ID must be 64 lowercase hexadecimal characters")
	}
	expectedID, err := pitrPlanID(plan)
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("validate PITR plan ID: %w", err)
	}
	if expectedID != plan.PlanID {
		return time.Time{}, time.Time{}, fmt.Errorf("PITR plan ID does not match its contents")
	}
	if !plan.CanApply || len(plan.Blockers) != 0 {
		return time.Time{}, time.Time{}, fmt.Errorf("PITR plan contains blockers and cannot be applied")
	}
	if plan.Coverage.Scope != "connected-filer" || plan.Coverage.Complete {
		return time.Time{}, time.Time{}, fmt.Errorf("PITR plan has an unsupported coverage declaration")
	}
	at, err := time.Parse(time.RFC3339Nano, plan.TargetTime)
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("parse PITR target time: %w", err)
	}
	through, err := time.Parse(time.RFC3339Nano, plan.PlannedThrough)
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("parse PITR planned-through time: %w", err)
	}
	coverageStart, err := time.Parse(time.RFC3339Nano, plan.Coverage.Start)
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("parse PITR coverage start: %w", err)
	}
	deliveryThrough, err := time.Parse(time.RFC3339Nano, plan.Coverage.DeliveryCursorThrough)
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("parse PITR history watermark: %w", err)
	}
	if !at.Before(through) || at.Before(coverageStart) || deliveryThrough.Before(through) {
		return time.Time{}, time.Time{}, fmt.Errorf("PITR plan has inconsistent target, coverage, or history times")
	}
	return at, through, nil
}

func pitrPlansMatchForApply(saved, current *pitrPlanDocument) bool {
	return current.CanApply &&
		saved.Scope == current.Scope &&
		saved.TargetTime == current.TargetTime &&
		reflect.DeepEqual(saved.Paths, current.Paths) &&
		reflect.DeepEqual(saved.Blockers, current.Blockers) &&
		reflect.DeepEqual(saved.SkippedBuckets, current.SkippedBuckets)
}

func resolvePitrPlanPaths(plan *pitrPlanDocument, history *treewalk.RecoveryHistoryResult) ([]pitrResolvedPath, []string, error) {
	eventByID := make(map[string]treewalk.RecoveryHistoryEvent, len(history.Events))
	ambiguous := make(map[string]bool)
	for _, event := range history.Events {
		id, err := recoveryEventID(event.Event)
		if err != nil {
			return nil, nil, fmt.Errorf("encode retained PITR event: %w", err)
		}
		if _, exists := eventByID[id]; exists {
			ambiguous[id] = true
		} else {
			eventByID[id] = event
		}
	}
	seen := make(map[string]struct{}, len(plan.Paths))
	var resolved []pitrResolvedPath
	var omitted []string
	for _, item := range plan.Paths {
		if !pitrPathWithinScope(item.Path, plan.Scope) || path.Clean(item.Path) != item.Path {
			return nil, nil, fmt.Errorf("PITR plan path %q is outside its scope or invalid", item.Path)
		}
		if _, exists := seen[item.Path]; exists {
			return nil, nil, fmt.Errorf("PITR plan contains duplicate path %s", item.Path)
		}
		seen[item.Path] = struct{}{}
		switch item.Action {
		case "omit":
			if item.TargetState != "absent" || item.Change != "created_after_target" || item.TargetVersion.Side != "absent" {
				return nil, nil, fmt.Errorf("PITR plan has an invalid omit action for %s", item.Path)
			}
			omitted = append(omitted, item.Path)
			continue
		case "stage":
			if item.TargetState != "present" || item.Blocked != "" {
				return nil, nil, fmt.Errorf("PITR plan has an invalid stage action for %s", item.Path)
			}
		default:
			return nil, nil, fmt.Errorf("PITR plan has unsupported action %q for %s", item.Action, item.Path)
		}
		ref := item.TargetVersion
		if ambiguous[ref.EventID] {
			return nil, nil, fmt.Errorf("PITR version event %s is ambiguous", ref.EventID)
		}
		historyEvent, found := eventByID[ref.EventID]
		if !found {
			return nil, nil, fmt.Errorf("PITR version event %s is no longer retained", ref.EventID)
		}
		notification := historyEvent.Event.GetEventNotification()
		if notification == nil {
			return nil, nil, fmt.Errorf("PITR version event %s has no notification", ref.EventID)
		}
		mutationTime := historyEvent.Event.GetMutationTsNs()
		if mutationTime == 0 {
			mutationTime = historyEvent.Event.GetTsNs()
		}
		if pitrVersionReference(ref.EventID, ref.Side, mutationTime) != ref {
			return nil, nil, fmt.Errorf("PITR version reference for %s does not match retained event metadata", item.Path)
		}
		var entry *filer_pb.Entry
		var sourcePath string
		switch ref.Side {
		case "old_entry":
			entry = notification.GetOldEntry()
			sourcePath = filer_pb.MetadataEventSourceFullPath(historyEvent.Event)
		case "new_entry":
			entry = notification.GetNewEntry()
			sourcePath = filer_pb.MetadataEventTargetFullPath(historyEvent.Event)
		default:
			return nil, nil, fmt.Errorf("PITR stage path %s refers to unsupported version side %q", item.Path, ref.Side)
		}
		if entry == nil || sourcePath != item.Path || pitrEntryKind(entry) != item.TargetKind {
			return nil, nil, fmt.Errorf("PITR version event %s does not contain the planned entry at %s", ref.EventID, item.Path)
		}
		if err := validatePitrEntry(entry); err != nil {
			return nil, nil, fmt.Errorf("historical version for %s is unavailable: %w", item.Path, err)
		}
		resolved = append(resolved, pitrResolvedPath{
			plan:       item,
			entry:      proto.Clone(entry).(*filer_pb.Entry),
			sourcePath: sourcePath,
		})
	}
	sort.Strings(omitted)
	return resolved, omitted, nil
}

func pitrDestinationPath(scope, source, destination string) string {
	if source == scope {
		return destination
	}
	relative := strings.TrimPrefix(source, strings.TrimSuffix(scope, "/"))
	if scope == "/" {
		relative = strings.TrimPrefix(source, "/")
	}
	relative = strings.TrimPrefix(relative, "/")
	return path.Join(destination, relative)
}

// newPitrBucketDeleteCheck runs check at most once per bucket while it
// passes. Apply checks a fixed history range behind the snapshot watermark, so
// a bucket that passed passes for every path in it; a failure is not kept, so
// a transient history read is retried by the next path.
func newPitrBucketDeleteCheck(bucketsRoot string, check func(sourcePath string) error) func(sourcePath string) error {
	passed := make(map[string]bool)
	return func(sourcePath string) error {
		bucket, ok := recoveryBucketName(sourcePath, bucketsRoot)
		if !ok {
			return nil
		}
		if passed[bucket] {
			return nil
		}
		if err := check(sourcePath); err != nil {
			return err
		}
		passed[bucket] = true
		return nil
	}
}

func validatePitrDestination(ctx context.Context, commandEnv *CommandEnv, bucketsRoot, destination, scope string,
	paths []pitrResolvedPath, checkNoWholeBucketDelete func(sourcePath string) error) error {
	if err := recoveryCheckBucketEligible(ctx, commandEnv, bucketsRoot, destination, "destination"); err != nil {
		return err
	}
	if err := recoveryCheckNoTtl(commandEnv, util.FullPath(destination)); err != nil {
		return err
	}
	ops := newRecoveryRestoreOps(commandEnv)
	if ops.lookupEntry == nil {
		return fmt.Errorf("PITR filer lookup is unavailable")
	}
	if _, err := ops.lookupEntry(ctx, path.Dir(destination), path.Base(destination)); !errors.Is(err, filer_pb.ErrNotFound) {
		if err == nil {
			return fmt.Errorf("PITR destination %s already exists", destination)
		}
		return fmt.Errorf("check PITR destination %s: %w", destination, err)
	}
	parent := path.Dir(destination)
	if parent != "/" {
		entry, err := ops.lookupEntry(ctx, path.Dir(parent), path.Base(parent))
		if err != nil {
			return fmt.Errorf("read PITR destination parent %s: %w", parent, err)
		}
		if entry == nil || !entry.IsDirectory {
			return fmt.Errorf("PITR destination parent %s is not a directory", parent)
		}
	}
	for _, item := range paths {
		if err := recoveryCheckBucketEligible(ctx, commandEnv, bucketsRoot, item.sourcePath, "source"); err != nil {
			return err
		}
		if err := recoveryCheckBucketEligible(ctx, commandEnv, bucketsRoot, item.destination, "destination"); err != nil {
			return err
		}
		if err := recoveryCheckNoTtl(commandEnv, util.FullPath(item.destination)); err != nil {
			return err
		}
		if err := checkNoWholeBucketDelete(item.sourcePath); err != nil {
			return err
		}
	}
	if pitrPathWithinScope(destination, scope) || pitrPathWithinScope(scope, destination) {
		return fmt.Errorf("PITR destination %s overlaps scope %s", destination, scope)
	}
	plannedKinds := pitrDestinationKinds(scope, destination, paths)
	for parentPath, kind := range plannedKinds {
		if kind == "directory" {
			continue
		}
		for childPath := range plannedKinds {
			if childPath != parentPath && pitrPathWithinScope(childPath, parentPath) {
				return fmt.Errorf("PITR plan stages %s below non-directory %s", childPath, parentPath)
			}
		}
	}
	return nil
}

func pitrDestinationKinds(scope, destination string, paths []pitrResolvedPath) map[string]string {
	kinds := make(map[string]string, len(paths))
	for _, item := range paths {
		kinds[pitrDestinationPath(scope, item.plan.Path, destination)] = item.plan.TargetKind
	}
	return kinds
}

func pitrNeedsDestinationRoot(scope string, paths []pitrResolvedPath) bool {
	for _, item := range paths {
		if item.plan.Path != scope {
			return true
		}
	}
	return false
}

func createPitrContainerDirectory(ctx context.Context, commandEnv *CommandEnv, bucketsRoot, destination string, ops recoveryRestoreOps) error {
	if err := recoveryCheckBucketEligible(ctx, commandEnv, bucketsRoot, destination, "destination"); err != nil {
		return err
	}
	if err := recoveryCheckNoTtl(commandEnv, util.FullPath(destination)); err != nil {
		return err
	}
	now := time.Now().Unix()
	entry := &filer_pb.Entry{
		Name:        path.Base(destination),
		IsDirectory: true,
		Attributes: &filer_pb.FuseAttributes{
			Mtime:    now,
			Crtime:   now,
			FileMode: uint32(0777 | os.ModeDir),
		},
	}
	request := &filer_pb.CreateEntryRequest{
		Directory:    path.Dir(destination),
		Entry:        entry,
		OExcl:        true,
		Fsync:        true,
		RequireNoTtl: true,
	}
	if ops.createEntry == nil {
		return fmt.Errorf("PITR destination directory writer is unavailable")
	}
	if err := ops.createEntry(ctx, request); err != nil {
		return fmt.Errorf("create PITR destination directory %s: %w", destination, err)
	}
	return nil
}

func ensurePitrParentDirectories(ctx context.Context, commandEnv *CommandEnv, bucketsRoot, root, destination string,
	ops recoveryRestoreOps, made map[string]bool, plannedKinds map[string]string) error {
	var parents []string
	for current := path.Dir(destination); current != path.Dir(root); current = path.Dir(current) {
		parents = append(parents, current)
		if current == root {
			break
		}
	}
	for i := len(parents) - 1; i >= 0; i-- {
		dir := parents[i]
		if made[dir] {
			continue
		}
		if kind, planned := plannedKinds[dir]; planned {
			if kind != "directory" {
				return fmt.Errorf("required parent %s is planned as a %s", dir, kind)
			}
			return fmt.Errorf("required historical directory %s was not staged", dir)
		}
		if err := createPitrContainerDirectory(ctx, commandEnv, bucketsRoot, dir, ops); err != nil {
			return err
		}
		made[dir] = true
	}
	return nil
}

func restorePitrDirectory(ctx context.Context, historical *filer_pb.Entry, sourcePath, destination string, ops recoveryRestoreOps) (*filer_pb.Entry, error) {
	if historical == nil || !historical.IsDirectory {
		return nil, fmt.Errorf("historical PITR entry at %s is not a directory", sourcePath)
	}
	if err := validatePitrEntry(historical); err != nil {
		return nil, err
	}
	entry := proto.Clone(historical).(*filer_pb.Entry)
	entry.Name = path.Base(destination)
	entry.CommitTsNs = 0
	filer_pb.BeforeEntrySerialization(entry.Chunks)
	if ops.beforeCreate != nil {
		if err := ops.beforeCreate(ctx); err != nil {
			return nil, fmt.Errorf("recheck PITR directory eligibility: %w", err)
		}
	}
	request := &filer_pb.CreateEntryRequest{
		Directory:    path.Dir(destination),
		Entry:        entry,
		OExcl:        true,
		Fsync:        true,
		RequireNoTtl: true,
	}
	if ops.createEntry == nil || ops.lookupEntry == nil {
		return nil, fmt.Errorf("PITR directory writer is unavailable")
	}
	createErr := ops.createEntry(ctx, request)
	if createErr == nil {
		return entry, nil
	}
	current, lookupErr := ops.lookupEntry(ctx, path.Dir(destination), entry.Name)
	if lookupErr == nil && recoveryEntriesEqual(current, entry) {
		return entry, nil
	}
	if lookupErr != nil && !errors.Is(lookupErr, filer_pb.ErrNotFound) {
		return nil, fmt.Errorf("create PITR directory: %v; cannot resolve commit outcome: %w", createErr, lookupErr)
	}
	return nil, fmt.Errorf("create PITR directory %s: %w", destination, createErr)
}

func writePitrApplyResult(writer io.Writer, result pitrApplyResult) error {
	if err := json.NewEncoder(writer).Encode(result); err != nil {
		return err
	}
	if len(result.Failures) > 0 {
		return fmt.Errorf("PITR apply partially failed for %d path(s); see the JSON result", len(result.Failures))
	}
	return nil
}
