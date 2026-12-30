package shell

import (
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
	"github.com/seaweedfs/seaweedfs/weed/s3api/s3_constants"
	"github.com/seaweedfs/seaweedfs/weed/util"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func init() {
	Commands = append(Commands, &commandFsRecoveryList{})
}

type commandFsRecoveryList struct{}

func (c *commandFsRecoveryList) Name() string {
	return "fs.recovery.list"
}

func (c *commandFsRecoveryList) Help() string {
	return `list retained deleted or overwritten file candidates

	fs.recovery.list -path /data -since <RFC3339-time> [-until <RFC3339-time>] [-max-events=10000]

	Prints one JSON document containing matching candidates and stable event IDs.
	Payload availability is not verified by this command.
	Without -until, the scan ends at the filer's safe snapshot watermark, which
	may lag behind the current time. Explicit bounds must already be covered.
	Versioned, suspended, Object-Lock, and unknown-versioning S3 buckets are
	excluded. Coverage is conservative and is not yet proven cluster-wide.
`
}

func (c *commandFsRecoveryList) HasTag(CommandTag) bool {
	return false
}

func (c *commandFsRecoveryList) Do(args []string, commandEnv *CommandEnv, writer io.Writer) error {
	flags := flag.NewFlagSet(c.Name(), flag.ContinueOnError)
	pathFlag := flags.String("path", "", "absolute filer path or subtree to inspect")
	sinceFlag := flags.String("since", "", "exclusive start time in RFC3339 format")
	untilFlag := flags.String("until", "", "inclusive end time in RFC3339 format (default: now)")
	maxEvents := flags.Int("max-events", 10000, "maximum metadata events to scan")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *pathFlag == "" || !strings.HasPrefix(*pathFlag, "/") || path.Clean(*pathFlag) != *pathFlag {
		return fmt.Errorf("-path must be an absolute, clean filer path")
	}
	if *sinceFlag == "" {
		return fmt.Errorf("-since is required")
	}
	since, err := time.Parse(time.RFC3339Nano, *sinceFlag)
	if err != nil {
		return fmt.Errorf("parse -since: %w", err)
	}
	until := time.Now()
	if *untilFlag != "" {
		until, err = time.Parse(time.RFC3339Nano, *untilFlag)
		if err != nil {
			return fmt.Errorf("parse -until: %w", err)
		}
	}
	if !until.After(since) || until.After(time.Now()) {
		return fmt.Errorf("-until must be after -since and not in the future")
	}
	if *maxEvents <= 0 {
		return fmt.Errorf("-max-events must be positive")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	bucketsRoot, err := recoveryBucketsRoot(ctx, commandEnv)
	if err != nil {
		return err
	}

	directBucket, isDirectBucket := recoveryBucketName(*pathFlag, bucketsRoot)
	if isDirectBucket {
		state := readRecoveryBucketState(ctx, commandEnv, bucketsRoot, directBucket)
		if reason := recoveryBucketExclusionReason(state); reason != "" {
			return fmt.Errorf("recovery is unsupported for requested bucket %q: %s", directBucket, reason)
		}
	}

	if *untilFlag == "" {
		until, err = recoveryDefaultUntil(ctx, commandEnv, since, until)
		if err != nil {
			return err
		}
	}
	history, err := treewalk.ReadRecoveryHistory(ctx, commandEnv, "weed-shell-recovery-list", *pathFlag,
		since.UnixNano(), until.UnixNano(), *maxEvents)
	if err != nil {
		return fmt.Errorf("list recovery history: %w", err)
	}

	bucketNames := make(map[string]struct{})
	deletedBuckets := make(map[string]struct{})
	for _, event := range history.Events {
		if bucket, deleted := recoveryWholeBucketDelete(event, bucketsRoot); deleted {
			bucketNames[bucket] = struct{}{}
			deletedBuckets[bucket] = struct{}{}
		}
		if !recoveryEventHasOldFile(event) {
			continue
		}
		for _, eventPath := range []string{event.SourcePath, event.TargetPath} {
			if bucket, ok := recoveryBucketName(eventPath, bucketsRoot); ok {
				bucketNames[bucket] = struct{}{}
			}
		}
	}
	if isDirectBucket && path.Clean(*pathFlag) != path.Join(bucketsRoot, directBucket) {
		bucketHistory, err := treewalk.ReadRecoveryHistory(ctx, commandEnv, "weed-shell-recovery-list",
			path.Join(bucketsRoot, directBucket), since.UnixNano(), until.UnixNano(), *maxEvents)
		if err != nil {
			return fmt.Errorf("check bucket deletion history: %w", err)
		}
		for _, event := range bucketHistory.Events {
			if bucket, deleted := recoveryWholeBucketDelete(event, bucketsRoot); deleted {
				bucketNames[bucket] = struct{}{}
				deletedBuckets[bucket] = struct{}{}
			}
		}
	}
	states, err := loadRecoveryBucketStates(ctx, commandEnv, bucketsRoot, bucketNames,
		recoveryScanIncludesBucketRoot(*pathFlag, bucketsRoot))
	if err != nil {
		return fmt.Errorf("read S3 bucket versioning states: %w", err)
	}
	for bucket := range deletedBuckets {
		state := states[bucket]
		state.unsupportedReason = "whole-bucket deletion is not supported"
		states[bucket] = state
	}
	if isDirectBucket {
		if reason := recoveryBucketExclusionReason(states[directBucket]); reason != "" {
			return fmt.Errorf("recovery is unsupported for requested bucket %q: %s", directBucket, reason)
		}
	}
	document := recoveryListDocument{
		Coverage: recoveryListCoverage{
			Scope:                 "connected-filer",
			Complete:              false,
			Start:                 time.Unix(0, history.CoverageStartNs).UTC().Format(time.RFC3339Nano),
			DeliveryCursorThrough: time.Unix(0, history.DeliveryCursorThroughNs).UTC().Format(time.RFC3339Nano),
			Note:                  "cluster-wide coverage and forced or manual mid-window log deletions are not proven",
		},
		SkippedBuckets: recoverySkippedBuckets(states),
		Events:         make([]recoveryListItem, 0, len(history.Events)),
	}
	for _, event := range history.Events {
		if !recoveryEventHasOldFile(event) {
			continue
		}
		if recoveryEventUsesExcludedBucket(event, bucketsRoot, states) {
			continue
		}
		id, err := recoveryEventID(event.Event)
		if err != nil {
			return fmt.Errorf("encode recovery event: %w", err)
		}
		document.Events = append(document.Events, recoveryListItem{
			ID:              id,
			MutationTime:    time.Unix(0, event.MutationTsNs).UTC().Format(time.RFC3339Nano),
			Action:          recoveryEventAction(event),
			PayloadVerified: false,
			Source:          event.SourcePath,
			Target:          event.TargetPath,
		})
	}
	return json.NewEncoder(writer).Encode(document)
}

func recoveryDefaultUntil(ctx context.Context, commandEnv *CommandEnv, since, until time.Time) (time.Time, error) {
	watermark, err := treewalk.SnapshotTsNs(ctx, commandEnv, util.FullPath("/"))
	if err != nil {
		return time.Time{}, fmt.Errorf("read recovery snapshot watermark: %w", err)
	}
	if watermark <= 0 {
		return time.Time{}, fmt.Errorf("%w: filer returned no recovery snapshot watermark", treewalk.ErrIncompleteRecoveryHistory)
	}
	if until.UnixNano() > watermark {
		until = time.Unix(0, watermark)
	}
	if !until.After(since) {
		return time.Time{}, fmt.Errorf("%w: requested since is not before the recovery snapshot watermark", treewalk.ErrIncompleteRecoveryHistory)
	}
	return until, nil
}

func recoveryBucketsRoot(ctx context.Context, commandEnv *CommandEnv) (string, error) {
	var config *filer_pb.GetFilerConfigurationResponse
	err := commandEnv.WithFilerClient(false, func(client filer_pb.SeaweedFilerClient) error {
		var err error
		config, err = client.GetFilerConfiguration(ctx, &filer_pb.GetFilerConfigurationRequest{})
		return err
	})
	if err != nil {
		return "", fmt.Errorf("get filer configuration: %w", err)
	}
	if config == nil {
		return "", fmt.Errorf("filer returned no configuration")
	}
	root := config.GetDirBuckets()
	if root == "" {
		root = "/buckets"
	}
	if !strings.HasPrefix(root, "/") || path.Clean(root) != root {
		return "", fmt.Errorf("filer returned invalid S3 bucket root %q", root)
	}
	return root, nil
}

type recoveryListDocument struct {
	Coverage       recoveryListCoverage    `json:"coverage"`
	SkippedBuckets []recoverySkippedBucket `json:"skipped_buckets"`
	Events         []recoveryListItem      `json:"events"`
}

type recoveryListCoverage struct {
	Scope                 string `json:"scope"`
	Complete              bool   `json:"complete"`
	Start                 string `json:"start"`
	DeliveryCursorThrough string `json:"delivery_cursor_through"`
	Note                  string `json:"note"`
}

type recoverySkippedBucket struct {
	Bucket string `json:"bucket"`
	Reason string `json:"reason"`
}

type recoveryListItem struct {
	ID              string `json:"id"`
	MutationTime    string `json:"mutation_time"`
	Action          string `json:"action"`
	PayloadVerified bool   `json:"payload_verified"`
	Source          string `json:"source,omitempty"`
	Target          string `json:"target,omitempty"`
}

type recoveryBucketState struct {
	status            string
	objectLock        bool
	err               error
	unsupportedReason string
}

func recoveryBucketName(fullPath, bucketsRoot string) (string, bool) {
	cleanPath, cleanRoot := path.Clean(fullPath), path.Clean(bucketsRoot)
	if cleanPath == cleanRoot {
		return "", false
	}
	prefix := cleanRoot + "/"
	if cleanRoot == "/" {
		prefix = "/"
	}
	if !strings.HasPrefix(cleanPath, prefix) {
		return "", false
	}
	relative := strings.TrimPrefix(cleanPath, prefix)
	bucket, _, _ := strings.Cut(relative, "/")
	return bucket, bucket != ""
}

func recoveryScanIncludesBucketRoot(scanPath, bucketsRoot string) bool {
	scanPath, bucketsRoot = path.Clean(scanPath), path.Clean(bucketsRoot)
	return scanPath == "/" || scanPath == bucketsRoot || strings.HasPrefix(bucketsRoot, scanPath+"/")
}

func readRecoveryBucketState(ctx context.Context, commandEnv *CommandEnv, bucketsRoot, bucket string) recoveryBucketState {
	var state recoveryBucketState
	callErr := commandEnv.WithFilerClient(false, func(client filer_pb.SeaweedFilerClient) error {
		resp, err := client.LookupDirectoryEntry(ctx, &filer_pb.LookupDirectoryEntryRequest{
			Directory: bucketsRoot,
			Name:      bucket,
		})
		if err != nil {
			state.err = err
			return nil
		}
		if resp == nil || resp.Entry == nil {
			state.err = fmt.Errorf("bucket metadata is missing")
			return nil
		}
		if !resp.Entry.IsDirectory {
			state.err = fmt.Errorf("bucket entry is not a directory")
			return nil
		}
		state = recoveryBucketStateFromEntry(resp.Entry)
		return nil
	})
	if callErr != nil {
		state.err = callErr
	}
	return state
}

func loadRecoveryBucketStates(ctx context.Context, commandEnv *CommandEnv, bucketsRoot string, names map[string]struct{}, includeAll bool) (map[string]recoveryBucketState, error) {
	states := make(map[string]recoveryBucketState, len(names))
	if len(names) == 0 && !includeAll {
		return states, nil
	}
	found := make(map[string]bool)
	err := filer_pb.ReadDirAllEntries(ctx, commandEnv, util.FullPath(bucketsRoot), "", func(entry *filer_pb.Entry, _ bool) error {
		if !includeAll {
			if _, wanted := names[entry.Name]; !wanted {
				return nil
			}
		}
		state := recoveryBucketStateFromEntry(entry)
		states[entry.Name] = state
		found[entry.Name] = true
		return nil
	})
	if err != nil {
		return nil, err
	}
	for name := range names {
		if !found[name] {
			states[name] = recoveryBucketState{err: status.Error(codes.NotFound, "bucket metadata is missing")}
		}
	}
	return states, nil
}

func recoveryBucketStateFromEntry(entry *filer_pb.Entry) recoveryBucketState {
	if entry == nil {
		return recoveryBucketState{err: fmt.Errorf("bucket metadata is missing")}
	}
	if !entry.IsDirectory {
		return recoveryBucketState{err: fmt.Errorf("bucket entry is not a directory")}
	}
	var state recoveryBucketState
	if versioning, exists := entry.Extended[s3_constants.ExtVersioningKey]; exists {
		state.status = string(versioning)
		if state.status != s3_constants.VersioningEnabled && state.status != s3_constants.VersioningSuspended {
			state.err = fmt.Errorf("unknown versioning status %q", state.status)
		}
	}
	if objectLock, exists := entry.Extended[s3_constants.ExtObjectLockEnabledKey]; exists {
		switch string(objectLock) {
		case s3_constants.ObjectLockEnabled:
			state.objectLock = true
		default:
			state.err = fmt.Errorf("unknown Object Lock status %q", string(objectLock))
		}
	}
	return state
}

func recoveryBucketExclusionReason(state recoveryBucketState) string {
	if state.unsupportedReason != "" {
		return state.unsupportedReason
	}
	if state.err != nil {
		if status.Code(state.err) == codes.NotFound {
			return "bucket metadata is missing, so versioning status is unknown"
		}
		return fmt.Sprintf("cannot determine versioning status: %v", state.err)
	}
	if state.objectLock {
		return "Object Lock requires versioning"
	}
	switch state.status {
	case s3_constants.VersioningEnabled:
		return "versioning is enabled"
	case s3_constants.VersioningSuspended:
		return "versioning is suspended"
	case "":
		return ""
	default:
		return fmt.Sprintf("versioning status %q is unknown", state.status)
	}
}

func recoverySkippedBuckets(states map[string]recoveryBucketState) []recoverySkippedBucket {
	names := make([]string, 0, len(states))
	for name := range states {
		names = append(names, name)
	}
	sort.Strings(names)
	skipped := make([]recoverySkippedBucket, 0, len(names))
	for _, name := range names {
		if reason := recoveryBucketExclusionReason(states[name]); reason != "" {
			skipped = append(skipped, recoverySkippedBucket{Bucket: name, Reason: reason})
		}
	}
	return skipped
}

func recoveryEventUsesExcludedBucket(event treewalk.RecoveryHistoryEvent, bucketsRoot string, states map[string]recoveryBucketState) bool {
	for _, eventPath := range []string{event.SourcePath, event.TargetPath} {
		if bucket, ok := recoveryBucketName(eventPath, bucketsRoot); ok {
			if _, found := states[bucket]; !found || recoveryBucketExclusionReason(states[bucket]) != "" {
				return true
			}
		}
	}
	return false
}

func recoveryEventHasOldFile(event treewalk.RecoveryHistoryEvent) bool {
	oldEntry := event.Event.GetEventNotification().GetOldEntry()
	return oldEntry != nil && !oldEntry.IsDirectory
}

func recoveryWholeBucketDelete(event treewalk.RecoveryHistoryEvent, bucketsRoot string) (string, bool) {
	notification := event.Event.GetEventNotification()
	oldEntry := notification.GetOldEntry()
	if oldEntry == nil || !oldEntry.IsDirectory || notification.GetNewEntry() != nil {
		return "", false
	}
	source := filer_pb.MetadataEventSourceFullPath(event.Event)
	bucket, ok := recoveryBucketName(source, bucketsRoot)
	if !ok || path.Clean(source) != path.Join(path.Clean(bucketsRoot), bucket) {
		return "", false
	}
	return bucket, true
}

func recoveryEventAction(event treewalk.RecoveryHistoryEvent) string {
	notification := event.Event.GetEventNotification()
	switch {
	case notification.GetOldEntry() == nil && notification.GetNewEntry() == nil:
		return "unknown"
	case notification.GetOldEntry() == nil && notification.GetNewEntry() != nil:
		return "create"
	case notification.GetOldEntry() != nil && notification.GetNewEntry() == nil:
		return "delete"
	case event.SourcePath != event.TargetPath:
		return "rename"
	default:
		return "update"
	}
}

// recoveryEventID names an event by what it changed and when it was committed.
// The delivery stamp and the batched sibling events a backlog response carries
// depend on how a scan read the log, so they are left out: a later scan of the
// same history must yield the same ID.
func recoveryEventID(event *filer_pb.SubscribeMetadataResponse) (string, error) {
	mutationTsNs := event.GetMutationTsNs()
	if mutationTsNs == 0 {
		mutationTsNs = event.GetTsNs()
	}
	canonical := &filer_pb.SubscribeMetadataResponse{
		Directory:         event.GetDirectory(),
		EventNotification: event.GetEventNotification(),
		MutationTsNs:      mutationTsNs,
	}
	data, err := (proto.MarshalOptions{Deterministic: true}).Marshal(canonical)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}
