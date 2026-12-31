package shell

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/seaweedfs/seaweedfs/weed/filer"
	"github.com/seaweedfs/seaweedfs/weed/filer/treewalk"
	"github.com/seaweedfs/seaweedfs/weed/operation"
	"github.com/seaweedfs/seaweedfs/weed/pb/filer_pb"
	"github.com/seaweedfs/seaweedfs/weed/security"
	"github.com/seaweedfs/seaweedfs/weed/storage/needle"
	"github.com/seaweedfs/seaweedfs/weed/storage/types"
	"github.com/seaweedfs/seaweedfs/weed/util"
	util_http "github.com/seaweedfs/seaweedfs/weed/util/http"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"
)

const (
	recoveryMaxChunkBytes = 1 << 30
	// The .idx fallback fetches the whole needle in one gRPC message, which is
	// capped at 1 GiB, so leave headroom for needle header, padding, and framing.
	recoveryMaxIndexedNeedleBytes = recoveryMaxChunkBytes - 1<<20
	recoveryMaxChunkCount         = 100000
	recoveryMaxManifestDepth      = 64
)

func init() {
	Commands = append(Commands, &commandFsRecoveryRestore{})
}

type commandFsRecoveryRestore struct{}

func (c *commandFsRecoveryRestore) Name() string {
	return "fs.recovery.restore"
}

func (c *commandFsRecoveryRestore) Help() string {
	return `restore one historical file to a new path

	fs.recovery.restore -event <id> -path /data -since <RFC3339-time> -to /recovery/file [-until <RFC3339-time>] [-max-events=10000]

	Use the same -path, -since, and -until history scope used to list the event.
	Without -until, the scan ends at the filer's safe snapshot watermark, which
	may lag behind the current time. Explicit bounds must already be covered.
	The destination must not exist. Source and destination S3 buckets are
	rechecked and versioned, suspended, Object-Lock, or unknown buckets are
	refused. Encrypted data, TTL files, remote entries, and chunks larger than
	1 GiB are not restored. Every copied chunk is assigned a new file ID and
	verified before the entry is created.
`
}

func (c *commandFsRecoveryRestore) HasTag(CommandTag) bool {
	return false
}

func (c *commandFsRecoveryRestore) Do(args []string, commandEnv *CommandEnv, writer io.Writer) error {
	flags := newRecoveryFlags(c.Name())
	eventID := flags.flagSet.String("event", "", "stable event ID returned by fs.recovery.list")
	destination := flags.flagSet.String("to", "", "new absolute filer path; must not already exist")
	if err := flags.flagSet.Parse(args); err != nil {
		return err
	}
	if flags.flagSet.NArg() != 0 {
		return fmt.Errorf("unexpected positional arguments: %s", strings.Join(flags.flagSet.Args(), " "))
	}
	if err := flags.validate(); err != nil {
		return err
	}
	if *destination == "" || !strings.HasPrefix(*destination, "/") ||
		path.Clean(*destination) != *destination || *destination == "/" {
		return fmt.Errorf("-to must be an absolute, clean file path other than /")
	}
	decodedID, err := hex.DecodeString(*eventID)
	if err != nil || len(decodedID) != 32 || strings.ToLower(*eventID) != *eventID {
		return fmt.Errorf("-event must be a 64-character lowercase hexadecimal event ID")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	bucketsRoot, err := recoveryBucketsRoot(ctx, commandEnv)
	if err != nil {
		return err
	}
	if *flags.untilInput == "" {
		flags.until, err = recoveryDefaultUntil(ctx, commandEnv, flags.since, flags.until)
		if err != nil {
			return err
		}
	}
	history, err := treewalk.ReadRecoveryHistory(ctx, commandEnv, "weed-shell-recovery-restore",
		flags.path, flags.since.UnixNano(), flags.until.UnixNano(), flags.maxEvents)
	if err != nil {
		return fmt.Errorf("resolve recovery event: %w", err)
	}
	var selected *treewalk.RecoveryHistoryEvent
	for i := range history.Events {
		event := &history.Events[i]
		if !recoveryEventHasOldFile(*event) {
			continue
		}
		id, err := recoveryEventID(event.Event)
		if err != nil {
			return fmt.Errorf("encode recovery event: %w", err)
		}
		if id == *eventID {
			if selected != nil {
				return fmt.Errorf("event ID %s is ambiguous within the requested history scope", *eventID)
			}
			selected = event
		}
	}
	if selected == nil {
		return fmt.Errorf("event ID %s was not found in the requested history scope", *eventID)
	}

	sourcePath := filer_pb.MetadataEventSourceFullPath(selected.Event)
	if sourcePath == "" || path.Clean(sourcePath) != sourcePath {
		return fmt.Errorf("recovery event has an invalid source path %q", sourcePath)
	}
	if sourcePath == *destination {
		return fmt.Errorf("in-place rollback is not supported; choose a different -to path")
	}
	if err := recoveryCheckBucketEligible(ctx, commandEnv, bucketsRoot, sourcePath, "source"); err != nil {
		return err
	}
	if err := recoveryCheckBucketEligible(ctx, commandEnv, bucketsRoot, *destination, "destination"); err != nil {
		return err
	}
	if err := recoveryCheckNoWholeBucketDelete(ctx, commandEnv, bucketsRoot, sourcePath,
		flags.since.UnixNano(), flags.until.UnixNano(), flags.maxEvents); err != nil {
		return err
	}
	if err := recoveryCheckNoTtl(commandEnv, util.FullPath(*destination)); err != nil {
		return err
	}

	ops := newRecoveryRestoreOps(commandEnv)
	ops.beforeCreate = func(ctx context.Context) error {
		if err := recoveryCheckBucketEligible(ctx, commandEnv, bucketsRoot, sourcePath, "source"); err != nil {
			return err
		}
		if err := recoveryCheckBucketEligible(ctx, commandEnv, bucketsRoot, *destination, "destination"); err != nil {
			return err
		}
		if err := recoveryCheckNoWholeBucketDelete(ctx, commandEnv, bucketsRoot, sourcePath,
			flags.since.UnixNano(), flags.until.UnixNano(), flags.maxEvents); err != nil {
			return err
		}
		return recoveryCheckNoTtl(commandEnv, util.FullPath(*destination))
	}
	if _, err := restoreRecoveryEntry(ctx, selected.Event, sourcePath, *destination, ops); err != nil {
		return err
	}
	return json.NewEncoder(writer).Encode(recoveryRestoreResult{
		EventID:          *eventID,
		Source:           sourcePath,
		Destination:      *destination,
		Status:           "restored",
		PayloadVerified:  true,
		CoverageComplete: false,
	})
}

type recoveryFlags struct {
	flagSet    *flag.FlagSet
	path       string
	since      time.Time
	until      time.Time
	maxEvents  int
	sinceInput *string
	untilInput *string
}

func newRecoveryFlags(name string) *recoveryFlags {
	flags := &recoveryFlags{flagSet: flag.NewFlagSet(name, flag.ContinueOnError)}
	flags.flagSet.StringVar(&flags.path, "path", "", "absolute filer path or subtree to inspect")
	since := flags.flagSet.String("since", "", "exclusive start time in RFC3339 format")
	until := flags.flagSet.String("until", "", "inclusive end time in RFC3339 format (default: now)")
	flags.flagSet.IntVar(&flags.maxEvents, "max-events", 10000, "maximum metadata events to scan")
	flags.since = time.Time{}
	flags.until = time.Time{}
	flags.sinceInput = since
	flags.untilInput = until
	return flags
}

func (flags *recoveryFlags) validate() error {
	if flags.path == "" || !strings.HasPrefix(flags.path, "/") || path.Clean(flags.path) != flags.path {
		return fmt.Errorf("-path must be an absolute, clean filer path")
	}
	if *flags.sinceInput == "" {
		return fmt.Errorf("-since is required")
	}
	since, err := time.Parse(time.RFC3339Nano, *flags.sinceInput)
	if err != nil {
		return fmt.Errorf("parse -since: %w", err)
	}
	until := time.Now()
	if *flags.untilInput != "" {
		until, err = time.Parse(time.RFC3339Nano, *flags.untilInput)
		if err != nil {
			return fmt.Errorf("parse -until: %w", err)
		}
	}
	if !until.After(since) || until.After(time.Now()) {
		return fmt.Errorf("-until must be after -since and not in the future")
	}
	if flags.maxEvents <= 0 {
		return fmt.Errorf("-max-events must be positive")
	}
	flags.since, flags.until = since, until
	return nil
}

type recoveryRestoreResult struct {
	EventID          string `json:"event_id"`
	Source           string `json:"source"`
	Destination      string `json:"destination"`
	Status           string `json:"status"`
	PayloadVerified  bool   `json:"payload_verified"`
	CoverageComplete bool   `json:"coverage_complete"`
}

type recoveryRestoreOps struct {
	readChunk    func(context.Context, *filer_pb.FileChunk) (recoveryChunkPayload, error)
	uploadChunk  func(context.Context, restoreTarget, []byte, bool, string, bool, map[string]struct{}) (string, string, error)
	createEntry  func(context.Context, *filer_pb.CreateEntryRequest) error
	lookupEntry  func(context.Context, string, string) (*filer_pb.Entry, error)
	lookupFileID func(context.Context, string) ([]string, error)
	cleanup      func(string, []orphanedNeedle)
	beforeCreate func(context.Context) error
}

type recoveryChunkPayload struct {
	data           []byte
	gzipped        bool
	mimeType       string
	volumeManifest bool
}

type recoveryChunkCopy struct {
	fid            *filer_pb.FileId
	filerManifest  bool
	volumeManifest bool
	size           uint64
	exactSize      bool
}

type recoveryCopyState struct {
	ctx                    context.Context
	ops                    recoveryRestoreOps
	target                 restoreTarget
	avoid                  map[string]struct{}
	auth                   map[string]string
	uploaded               []orphanedNeedle
	cache                  map[string]recoveryChunkCopy
	inProgress             map[string]bool
	volumeManifestChildren map[string]map[string]struct{}
	count                  int
}

func newRecoveryRestoreOps(commandEnv *CommandEnv) recoveryRestoreOps {
	uploader := &commandFsVerify{env: commandEnv}
	indexReader := &recoveryIndexedChunkReader{
		commandEnv: commandEnv,
		source: &liveNeedleSource{
			grpcDialOption: commandEnv.option.GrpcDialOption,
			volumes:        make(map[needle.VolumeId]*liveVolume),
		},
	}
	return recoveryRestoreOps{
		readChunk: func(ctx context.Context, chunk *filer_pb.FileChunk) (recoveryChunkPayload, error) {
			return readRecoveryChunk(ctx, commandEnv, indexReader, chunk)
		},
		uploadChunk: func(ctx context.Context, target restoreTarget, data []byte, gzipped bool, mimeType string, volumeManifest bool, avoid map[string]struct{}) (string, string, error) {
			if volumeManifest {
				return uploader.uploadRestoredVolumeManifestWithAuthAvoid(ctx, target, data, gzipped, mimeType, avoid)
			}
			return uploader.uploadRestoredBytesWithAuthAvoid(ctx, target, data, gzipped, mimeType, avoid)
		},
		createEntry: func(ctx context.Context, request *filer_pb.CreateEntryRequest) error {
			return commandEnv.WithFilerClient(false, func(client filer_pb.SeaweedFilerClient) error {
				return filer_pb.CreateEntry(ctx, client, request)
			})
		},
		lookupEntry: func(ctx context.Context, directory, name string) (*filer_pb.Entry, error) {
			var entry *filer_pb.Entry
			err := commandEnv.WithFilerClient(false, func(client filer_pb.SeaweedFilerClient) error {
				response, err := filer_pb.LookupEntry(ctx, client, &filer_pb.LookupDirectoryEntryRequest{
					Directory: directory,
					Name:      name,
				})
				if err != nil {
					return err
				}
				entry = response.Entry
				return nil
			})
			return entry, err
		},
		lookupFileID: filer.LookupFn(commandEnv),
		cleanup: func(destination string, uploads []orphanedNeedle) {
			deleteOrphanedNeedles(commandEnv, util.FullPath(destination), uploads, true)
		},
	}
}

func restoreRecoveryEntry(ctx context.Context, event *filer_pb.SubscribeMetadataResponse, sourcePath, destination string, ops recoveryRestoreOps) (*filer_pb.Entry, error) {
	oldEntry := event.GetEventNotification().GetOldEntry()
	if oldEntry == nil || oldEntry.IsDirectory {
		return nil, fmt.Errorf("event does not contain a historical regular file")
	}
	return restoreRecoveryHistoricalEntry(ctx, oldEntry, sourcePath, destination, ops)
}

func restoreRecoveryHistoricalEntry(ctx context.Context, oldEntry *filer_pb.Entry, sourcePath, destination string, ops recoveryRestoreOps) (*filer_pb.Entry, error) {
	if oldEntry == nil || oldEntry.IsDirectory {
		return nil, fmt.Errorf("historical entry is not a regular file")
	}
	if path.Base(sourcePath) != oldEntry.Name {
		return nil, fmt.Errorf("historical entry name %q does not match source path %q", oldEntry.Name, sourcePath)
	}
	if sourcePath == destination {
		return nil, fmt.Errorf("in-place rollback is not supported")
	}

	entry := proto.Clone(oldEntry).(*filer_pb.Entry)
	filer_pb.AfterEntryDeserialization(entry.Chunks)
	if err := validateRecoveryEntry(entry); err != nil {
		return nil, err
	}

	state := &recoveryCopyState{
		ctx:                    ctx,
		ops:                    ops,
		target:                 restoreTarget{path: util.FullPath(destination)},
		avoid:                  make(map[string]struct{}),
		auth:                   make(map[string]string),
		cache:                  make(map[string]recoveryChunkCopy),
		inProgress:             make(map[string]bool),
		volumeManifestChildren: make(map[string]map[string]struct{}),
	}
	for _, chunk := range entry.Chunks {
		if chunk == nil {
			return nil, fmt.Errorf("historical entry contains a nil chunk")
		}
		if id := chunk.GetFileIdString(); id != "" {
			state.avoid[id] = struct{}{}
		}
	}
	fail := func(err error) (*filer_pb.Entry, error) {
		if ops.cleanup != nil {
			ops.cleanup(destination, state.cleanupUploads())
		}
		return nil, err
	}
	for i, chunk := range entry.Chunks {
		copied, err := state.copyChunk(chunk, 0, false)
		if err != nil {
			return fail(fmt.Errorf("restore chunk %s for %s: %w", chunk.GetFileIdString(), destination, err))
		}
		entry.Chunks[i] = copied
	}
	entry.Name = path.Base(destination)
	entry.CommitTsNs = 0
	filer_pb.BeforeEntrySerialization(entry.Chunks)
	if ops.beforeCreate != nil {
		if err := ops.beforeCreate(ctx); err != nil {
			return fail(fmt.Errorf("recheck recovery eligibility: %w", err))
		}
	}
	directory := path.Dir(destination)
	request := &filer_pb.CreateEntryRequest{
		Directory:    directory,
		Entry:        entry,
		OExcl:        true,
		Fsync:        true,
		RequireNoTtl: true,
		ChunkAuth:    state.auth,
	}
	if ops.createEntry == nil || ops.lookupEntry == nil {
		return fail(fmt.Errorf("recovery restore entry writer is unavailable"))
	}
	createErr := ops.createEntry(ctx, request)
	if createErr == nil {
		return entry, nil
	}
	current, lookupErr := ops.lookupEntry(ctx, directory, entry.Name)
	if lookupErr == nil && recoveryEntriesEqual(current, entry) {
		return entry, nil
	}
	if lookupErr != nil && !errors.Is(lookupErr, filer_pb.ErrNotFound) {
		return nil, fmt.Errorf("create restored entry: %v; cannot resolve commit outcome: %w; uploaded chunks were left in place", createErr, lookupErr)
	}
	if lookupErr != nil && len(state.uploaded) > 0 && !recoveryCreateRejected(createErr) {
		return nil, fmt.Errorf("create restored entry at %s: %w; commit outcome unknown while the destination is still empty; uploaded chunks were left in place",
			destination, createErr)
	}
	if lookupErr == nil && len(state.uploaded) > 0 {
		referenced, err := recoveryEntryReferencesUploads(ctx, current, state.uploaded, ops)
		if err != nil {
			return nil, fmt.Errorf("create restored entry: %v; cannot resolve chunk references: %w; uploaded chunks were left in place", createErr, err)
		}
		if referenced == len(state.uploaded) {
			return entry, nil
		}
		if referenced > 0 {
			return nil, fmt.Errorf("create restored entry: %v; destination references only %d of %d uploaded chunks; uploaded chunks were left in place",
				createErr, referenced, len(state.uploaded))
		}
	}
	if ops.cleanup != nil {
		ops.cleanup(destination, state.cleanupUploads())
	}
	return nil, fmt.Errorf("create restored entry at %s: %w", destination, createErr)
}

// recoveryCreateRejected reports whether a failed create is known not to have
// committed: the filer answered with a verdict, the request never left the
// client, or gRPC returned a code a filer sends only before it applies a
// mutation. A transport failure, timeout or cancellation can hide a create the
// filer still commits after the lookup, so the uploads it names must stay.
func recoveryCreateRejected(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if filer_pb.IsFilerVerdict(err) {
		return true
	}
	st, ok := util.ServerStatus(err)
	if !ok {
		return true
	}
	switch st.Code() {
	case codes.InvalidArgument, codes.NotFound, codes.AlreadyExists, codes.PermissionDenied,
		codes.FailedPrecondition, codes.OutOfRange, codes.Unimplemented, codes.Unauthenticated:
		return true
	}
	return false
}

func validateRecoveryEntry(entry *filer_pb.Entry) error {
	if entry.Attributes == nil {
		return fmt.Errorf("historical file has no attributes")
	}
	if entry.Attributes.TtlSec != 0 {
		return fmt.Errorf("TTL files are not supported")
	}
	if entry.Attributes.SymlinkTarget != "" {
		return fmt.Errorf("symlinks are not supported")
	}
	if len(entry.HardLinkId) != 0 || entry.HardLinkCounter != 0 {
		return fmt.Errorf("hard-linked files are not supported")
	}
	if entry.RemoteEntry != nil {
		return fmt.Errorf("remote-only entries are not supported")
	}
	if len(entry.Content) != 0 && len(entry.Chunks) != 0 {
		return fmt.Errorf("historical entry has both inline content and chunks")
	}
	if len(entry.Content) != 0 && uint64(len(entry.Content)) != entry.Attributes.FileSize {
		return fmt.Errorf("inline content length %d does not match metadata size %d", len(entry.Content), entry.Attributes.FileSize)
	}
	if len(entry.Content) == 0 && len(entry.Chunks) == 0 && entry.Attributes.FileSize != 0 {
		return fmt.Errorf("historical file has size %d but no content or chunks", entry.Attributes.FileSize)
	}
	return nil
}

func (state *recoveryCopyState) copyChunk(chunk *filer_pb.FileChunk, depth int, exactSize bool) (*filer_pb.FileChunk, error) {
	if chunk == nil {
		return nil, fmt.Errorf("manifest contains a nil chunk")
	}
	if depth > recoveryMaxManifestDepth {
		return nil, fmt.Errorf("manifest nesting exceeds %d levels", recoveryMaxManifestDepth)
	}
	if len(chunk.CipherKey) != 0 || chunk.SseType != filer_pb.SSEType_NONE || len(chunk.SseMetadata) != 0 {
		return nil, fmt.Errorf("encrypted chunks are not supported")
	}
	oldID := chunk.GetFileIdString()
	if oldID == "" {
		return nil, fmt.Errorf("chunk has no file ID")
	}
	state.avoid[oldID] = struct{}{}
	if cached, ok := state.cache[oldID]; ok {
		if cached.filerManifest != chunk.IsChunkManifest || cached.size != chunk.Size || exactSize && !cached.exactSize {
			return nil, fmt.Errorf("file ID %s has conflicting chunk metadata", oldID)
		}
		copied := recoveryChunkWithFid(chunk, cached.fid)
		if cached.filerManifest || cached.volumeManifest {
			copied.IsCompressed = false
		}
		return copied, nil
	}
	if state.inProgress[oldID] {
		return nil, fmt.Errorf("manifest cycle at %s", oldID)
	}
	state.count++
	if state.count > recoveryMaxChunkCount {
		return nil, fmt.Errorf("file exceeds the recovery limit of %d unique chunks", recoveryMaxChunkCount)
	}
	state.inProgress[oldID] = true
	defer delete(state.inProgress, oldID)

	if state.ops.readChunk == nil || state.ops.uploadChunk == nil {
		return nil, fmt.Errorf("recovery chunk reader or writer is unavailable")
	}
	payload, err := state.ops.readChunk(state.ctx, chunk)
	if err != nil {
		return nil, err
	}
	if chunk.IsChunkManifest && payload.volumeManifest {
		return nil, fmt.Errorf("file ID %s is marked as both a filer and volume-level manifest", oldID)
	}
	if len(payload.data) > recoveryMaxChunkBytes {
		return nil, fmt.Errorf("chunk exceeds the %d MiB buffered recovery limit", recoveryMaxChunkBytes>>20)
	}
	plain, err := recoveryPlainChunk(payload.data, payload.gzipped || chunk.IsCompressed)
	if err != nil {
		return nil, err
	}

	uploadData := payload.data
	uploadGzip := payload.gzipped
	uploadVolumeManifest := false
	var volumeChildren map[string]struct{}
	if payload.volumeManifest {
		manifest, children, err := state.rewriteVolumeManifest(plain, chunk.Size, depth)
		if err != nil {
			return nil, err
		}
		uploadData, err = manifest.Marshal()
		if err != nil {
			return nil, fmt.Errorf("encode rewritten volume manifest: %w", err)
		}
		uploadGzip = false
		uploadVolumeManifest = true
		volumeChildren = children
	} else if chunk.IsChunkManifest {
		manifest := &filer_pb.FileChunkManifest{}
		if err := proto.Unmarshal(plain, manifest); err != nil {
			return nil, fmt.Errorf("decode file chunk manifest: %w", err)
		}
		filer_pb.AfterEntryDeserialization(manifest.Chunks)
		for i, child := range manifest.Chunks {
			copied, err := state.copyChunk(child, depth+1, false)
			if err != nil {
				return nil, fmt.Errorf("copy manifest child %d: %w", i, err)
			}
			manifest.Chunks[i] = copied
		}
		filer_pb.BeforeEntrySerialization(manifest.Chunks)
		uploadData, err = proto.Marshal(manifest)
		if err != nil {
			return nil, fmt.Errorf("encode rewritten chunk manifest: %w", err)
		}
		uploadGzip = false
	} else {
		if (exactSize && uint64(len(plain)) != chunk.Size) || (!exactSize && uint64(len(plain)) < chunk.Size) {
			if exactSize {
				return nil, fmt.Errorf("payload holds %d bytes, volume manifest chunk needs exactly %d", len(plain), chunk.Size)
			}
			return nil, fmt.Errorf("payload holds %d bytes, chunk needs %d", len(plain), chunk.Size)
		}
		if !chunkETagMatches(chunk.ETag, plain) {
			return nil, fmt.Errorf("payload does not match chunk etag %s", chunk.ETag)
		}
	}

	mimeType := payload.mimeType
	if uploadVolumeManifest && mimeType == "" {
		mimeType = "application/json"
	}
	newID, auth, err := state.ops.uploadChunk(state.ctx, state.target, uploadData, uploadGzip, mimeType, uploadVolumeManifest, state.avoid)
	if err != nil {
		return nil, err
	}
	newFid, err := filer_pb.ToFileIdObject(newID)
	if err != nil {
		return nil, fmt.Errorf("upload returned invalid file ID %q: %w", newID, err)
	}
	newOrphan := orphanedNeedle{volumeId: newFid.VolumeId, fileId: newID}
	state.uploaded = append(state.uploaded, newOrphan)
	state.avoid[newID] = struct{}{}
	if auth != "" {
		state.auth[newID] = auth
	}
	state.cache[oldID] = recoveryChunkCopy{
		fid:            proto.Clone(newFid).(*filer_pb.FileId),
		filerManifest:  chunk.IsChunkManifest,
		volumeManifest: payload.volumeManifest,
		size:           chunk.Size,
		exactSize:      exactSize,
	}
	if uploadVolumeManifest {
		state.volumeManifestChildren[newID] = volumeChildren
	}
	copied := recoveryChunkWithFid(chunk, newFid)
	if chunk.IsChunkManifest || payload.volumeManifest {
		copied.IsCompressed = false
	}
	return copied, nil
}

func (state *recoveryCopyState) rewriteVolumeManifest(data []byte, expectedSize uint64, depth int) (*operation.ChunkManifest, map[string]struct{}, error) {
	manifest := &operation.ChunkManifest{}
	if err := json.Unmarshal(data, manifest); err != nil {
		return nil, nil, fmt.Errorf("decode volume-level chunk manifest: %w", err)
	}
	if len(manifest.Chunks) > recoveryMaxChunkCount-state.count {
		return nil, nil, fmt.Errorf("volume manifest exceeds the recovery limit of %d unique chunks", recoveryMaxChunkCount)
	}
	for i, child := range manifest.Chunks {
		if child == nil {
			return nil, nil, fmt.Errorf("volume manifest contains a nil chunk at index %d", i)
		}
	}
	sort.Sort(manifest.Chunks)
	if manifest.Size < 0 || uint64(manifest.Size) != expectedSize {
		return nil, nil, fmt.Errorf("volume manifest size %d does not match filer chunk size %d", manifest.Size, expectedSize)
	}
	manifest.Name = path.Base(string(state.target.path))
	if manifest.Size == 0 && len(manifest.Chunks) != 0 {
		return nil, nil, fmt.Errorf("empty volume manifest has %d chunks", len(manifest.Chunks))
	}
	children := make(map[string]struct{}, len(manifest.Chunks))
	nextOffset := int64(0)
	for i, child := range manifest.Chunks {
		if child.Size <= 0 || child.Offset != nextOffset || child.Offset > math.MaxInt64-child.Size {
			return nil, nil, fmt.Errorf("volume manifest chunk %d has invalid extent offset=%d size=%d", i, child.Offset, child.Size)
		}
		oldID := child.Fid
		childFid, err := filer_pb.ToFileIdObject(oldID)
		if err != nil {
			return nil, nil, fmt.Errorf("volume manifest chunk %d has invalid file ID %q: %w", i, oldID, err)
		}
		if _, duplicate := children[oldID]; duplicate {
			return nil, nil, fmt.Errorf("volume manifest references file ID %s more than once", oldID)
		}
		children[oldID] = struct{}{}
		copied, err := state.copyChunk(&filer_pb.FileChunk{Fid: childFid, Size: uint64(child.Size)}, depth+1, true)
		if err != nil {
			return nil, nil, fmt.Errorf("copy volume manifest chunk %d: %w", i, err)
		}
		child.Fid = copied.GetFileIdString()
		nextOffset += child.Size
	}
	if nextOffset != manifest.Size {
		return nil, nil, fmt.Errorf("volume manifest chunks cover %d bytes, manifest declares %d", nextOffset, manifest.Size)
	}
	rewrittenChildren := make(map[string]struct{}, len(manifest.Chunks))
	for _, child := range manifest.Chunks {
		rewrittenChildren[child.Fid] = struct{}{}
	}
	return manifest, rewrittenChildren, nil
}

func (state *recoveryCopyState) cleanupUploads() []orphanedNeedle {
	covered := make(map[string]struct{})
	for _, children := range state.volumeManifestChildren {
		for childID := range children {
			covered[childID] = struct{}{}
		}
	}
	uploads := make([]orphanedNeedle, 0, len(state.uploaded))
	for _, upload := range state.uploaded {
		if _, found := covered[upload.fileId]; !found {
			uploads = append(uploads, upload)
		}
	}
	return uploads
}

func recoveryChunkWithFid(chunk *filer_pb.FileChunk, fid *filer_pb.FileId) *filer_pb.FileChunk {
	copied := proto.Clone(chunk).(*filer_pb.FileChunk)
	copied.Fid = proto.Clone(fid).(*filer_pb.FileId)
	copied.FileId = ""
	return copied
}

func recoveryPlainChunk(data []byte, compressed bool) ([]byte, error) {
	if !compressed {
		return data, nil
	}
	reader, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("decompress chunk: %w", err)
	}
	defer reader.Close()
	plain, err := io.ReadAll(io.LimitReader(reader, recoveryMaxChunkBytes+1))
	if err != nil {
		return nil, fmt.Errorf("decompress chunk: %w", err)
	}
	if len(plain) > recoveryMaxChunkBytes {
		return nil, fmt.Errorf("decompressed chunk exceeds the %d MiB recovery limit", recoveryMaxChunkBytes>>20)
	}
	return plain, nil
}

func recoveryEntriesEqual(current, expected *filer_pb.Entry) bool {
	if current == nil || expected == nil {
		return false
	}
	current = proto.Clone(current).(*filer_pb.Entry)
	expected = proto.Clone(expected).(*filer_pb.Entry)
	current.CommitTsNs, expected.CommitTsNs = 0, 0
	filer_pb.AfterEntryDeserialization(current.Chunks)
	filer_pb.AfterEntryDeserialization(expected.Chunks)
	return proto.Equal(current, expected)
}

func recoveryEntryReferencesUploads(ctx context.Context, entry *filer_pb.Entry, uploaded []orphanedNeedle, ops recoveryRestoreOps) (int, error) {
	if entry == nil || len(entry.Chunks) == 0 {
		return 0, nil
	}
	if ops.lookupFileID == nil {
		return 0, fmt.Errorf("filer chunk lookup is unavailable")
	}
	dataChunks, manifestChunks, err := filer.ResolveChunkManifest(ctx, func(ctx context.Context, fileID string) ([]string, error) {
		return ops.lookupFileID(ctx, fileID)
	}, entry.Chunks, 0, math.MaxInt64, nil, false)
	if err != nil {
		return 0, err
	}
	referenced := make(map[string]struct{}, len(entry.Chunks)+len(dataChunks)+len(manifestChunks))
	for _, chunk := range append(append(append([]*filer_pb.FileChunk{}, entry.Chunks...), dataChunks...), manifestChunks...) {
		if chunk != nil {
			referenced[chunk.GetFileIdString()] = struct{}{}
		}
	}
	count := 0
	for _, item := range uploaded {
		if _, ok := referenced[item.fileId]; ok {
			count++
		}
	}
	return count, nil
}

func recoveryCheckBucketEligible(ctx context.Context, commandEnv *CommandEnv, bucketsRoot, fullPath, role string) error {
	bucket, ok := recoveryBucketName(fullPath, bucketsRoot)
	if !ok {
		return nil
	}
	if reason := recoveryBucketExclusionReason(readRecoveryBucketState(ctx, commandEnv, bucketsRoot, bucket)); reason != "" {
		return fmt.Errorf("recovery %s bucket %q is unsupported: %s", role, bucket, reason)
	}
	return nil
}

func recoveryCheckNoWholeBucketDelete(ctx context.Context, commandEnv *CommandEnv, bucketsRoot, sourcePath string, sinceNs, untilNs int64, maxEvents int) error {
	bucket, ok := recoveryBucketName(sourcePath, bucketsRoot)
	if !ok {
		return nil
	}
	history, err := treewalk.ReadRecoveryHistory(ctx, commandEnv, "weed-shell-recovery-restore",
		path.Join(bucketsRoot, bucket), sinceNs, untilNs, maxEvents)
	if err != nil {
		return fmt.Errorf("check whole-bucket deletion history: %w", err)
	}
	for _, event := range history.Events {
		if deletedBucket, deleted := recoveryWholeBucketDelete(event, bucketsRoot); deleted && deletedBucket == bucket {
			return fmt.Errorf("recovery from bucket %q is unsupported because it was deleted during the requested history range", bucket)
		}
	}
	return nil
}

func recoveryCheckNoTtl(commandEnv *CommandEnv, destination util.FullPath) error {
	verifier := &commandFsVerify{env: commandEnv}
	ttlSec, err := verifier.pathRuleTtlSec(destination)
	if err != nil {
		return fmt.Errorf("check destination TTL rule: %w", err)
	}
	if ttlSec > 0 {
		return fmt.Errorf("destination path has a TTL rule; recovery does not support expiring restored data")
	}
	return nil
}

type recoveryIndexedChunkReader struct {
	commandEnv *CommandEnv
	source     *liveNeedleSource
}

func readRecoveryChunk(ctx context.Context, commandEnv *CommandEnv, indexReader *recoveryIndexedChunkReader, chunk *filer_pb.FileChunk) (recoveryChunkPayload, error) {
	if chunk == nil {
		return recoveryChunkPayload{}, fmt.Errorf("nil chunk")
	}
	fileID := chunk.GetFileIdString()
	fid, err := filer_pb.ToFileIdObject(fileID)
	if err != nil {
		return recoveryChunkPayload{}, fmt.Errorf("parse chunk file ID %q: %w", fileID, err)
	}
	if commandEnv.MasterClient == nil {
		return recoveryChunkPayload{}, fmt.Errorf("master client is unavailable")
	}
	locations, err := commandEnv.MasterClient.LookupVolumeServerUrl(needle.VolumeId(fid.VolumeId).String())
	if err != nil {
		return recoveryChunkPayload{}, fmt.Errorf("locate volume %d: %w", fid.VolumeId, err)
	}
	if len(locations) == 0 {
		return recoveryChunkPayload{}, fmt.Errorf("no volume servers for volume %d", fid.VolumeId)
	}
	var readErrors []error
	for _, location := range locations {
		payload, readErr := readRecoveryChunkFromHTTP(ctx, location, fileID)
		if readErr != nil {
			readErrors = append(readErrors, fmt.Errorf("%s: %w", location, readErr))
			continue
		}
		return payload, nil
	}
	if indexReader != nil {
		payload, indexErr := indexReader.read(ctx, fid)
		if indexErr == nil {
			return payload, nil
		}
		return recoveryChunkPayload{}, fmt.Errorf("read deleted chunk %s from HTTP replicas: %v; read retained .idx payload: %w",
			fileID, errors.Join(readErrors...), indexErr)
	}
	return recoveryChunkPayload{}, fmt.Errorf("read deleted chunk %s from all replicas: %w", fileID, errors.Join(readErrors...))
}

func readRecoveryChunkFromHTTP(ctx context.Context, location, fileID string) (recoveryChunkPayload, error) {
	read := func(rawManifest bool) (*http.Response, error) {
		requestURL := fmt.Sprintf("http://%s/%s", location, fileID)
		parsed, err := url.Parse(requestURL)
		if err != nil {
			return nil, err
		}
		query := parsed.Query()
		query.Set("readDeleted", "true")
		if rawManifest {
			query.Set("cm", "false")
		}
		parsed.RawQuery = query.Encode()
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, parsed.String(), nil)
		if err != nil {
			return nil, err
		}
		request.Header.Set("Accept-Encoding", "gzip")
		if jwt := filer.JwtForVolumeServer(fileID); jwt != "" {
			request.Header.Set("Authorization", security.BearerPrefix+jwt)
		}
		return util_http.GetGlobalHttpClient().Do(request)
	}

	response, err := read(false)
	if err != nil {
		return recoveryChunkPayload{}, err
	}
	if response.StatusCode >= http.StatusBadRequest {
		status := response.Status
		util_http.CloseResponse(response)
		return recoveryChunkPayload{}, fmt.Errorf("%s", status)
	}
	volumeManifest := response.Header.Get("X-File-Store") == "chunked"
	if volumeManifest {
		response.Body.Close()
		response, err = read(true)
		if err != nil {
			return recoveryChunkPayload{}, fmt.Errorf("read raw volume manifest: %w", err)
		}
		if response.StatusCode >= http.StatusBadRequest {
			status := response.Status
			util_http.CloseResponse(response)
			return recoveryChunkPayload{}, fmt.Errorf("read raw volume manifest: %s", status)
		}
		if response.Header.Get("X-File-Store") == "chunked" {
			util_http.CloseResponse(response)
			return recoveryChunkPayload{}, fmt.Errorf("volume server assembled the manifest despite cm=false")
		}
	}
	data, readErr := io.ReadAll(io.LimitReader(response.Body, recoveryMaxChunkBytes+1))
	payload := recoveryChunkPayload{
		data:           data,
		gzipped:        response.Header.Get("Content-Encoding") == "gzip",
		mimeType:       response.Header.Get("Content-Type"),
		volumeManifest: volumeManifest,
	}
	util_http.CloseResponse(response)
	if readErr != nil {
		return recoveryChunkPayload{}, fmt.Errorf("read chunk: %w", readErr)
	}
	if len(data) > recoveryMaxChunkBytes {
		return recoveryChunkPayload{}, fmt.Errorf("chunk exceeds the %d MiB buffered recovery limit", recoveryMaxChunkBytes>>20)
	}
	return payload, nil
}

func (reader *recoveryIndexedChunkReader) read(ctx context.Context, fid *filer_pb.FileId) (recoveryChunkPayload, error) {
	if reader == nil || reader.commandEnv == nil || reader.commandEnv.MasterClient == nil || reader.source == nil {
		return recoveryChunkPayload{}, fmt.Errorf("retained index reader is unavailable")
	}
	volumeID := needle.VolumeId(fid.VolumeId)
	volume, found := reader.source.volumes[volumeID]
	if !found {
		volumeIDString := volumeID.String()
		locationsByVolume, lookupErr := reader.commandEnv.MasterClient.LookupVolumeIdsWithFallback(ctx, []string{volumeIDString})
		locations := locationsByVolume[volumeIDString]
		if len(locations) == 0 {
			if lookupErr != nil {
				return recoveryChunkPayload{}, fmt.Errorf("locate volume %d for .idx recovery: %w", fid.VolumeId, lookupErr)
			}
			return recoveryChunkPayload{}, fmt.Errorf("no local volume servers for .idx recovery of volume %d", fid.VolumeId)
		}
		copies := make([]*liveVolumeCopy, 0, len(locations))
		for _, location := range locations {
			if !location.DataInRemote {
				copies = append(copies, &liveVolumeCopy{server: location.ServerAddress()})
			}
		}
		if len(copies) == 0 {
			return recoveryChunkPayload{}, fmt.Errorf("volume %d is only available in remote storage", fid.VolumeId)
		}
		volume = &liveVolume{copies: copies}
		reader.source.volumes[volumeID] = volume
	}
	if len(volume.copies) == 0 {
		return recoveryChunkPayload{}, fmt.Errorf("volume %d has no local copies for .idx recovery", fid.VolumeId)
	}
	n, err := reader.source.readNeedleLimited(
		volumeID, types.NeedleId(fid.FileKey), types.Cookie(fid.Cookie), types.Size(recoveryMaxIndexedNeedleBytes))
	if err != nil {
		return recoveryChunkPayload{}, fmt.Errorf("find retained needle %s in volume %d .idx: %w", needle.NewFileId(volumeID, fid.FileKey, fid.Cookie), fid.VolumeId, err)
	}
	if len(n.Data) > recoveryMaxChunkBytes {
		return recoveryChunkPayload{}, fmt.Errorf("chunk exceeds the %d MiB buffered recovery limit", recoveryMaxChunkBytes>>20)
	}
	return recoveryChunkPayload{
		data:           n.Data,
		gzipped:        n.IsCompressed(),
		mimeType:       string(n.Mime),
		volumeManifest: n.IsChunkedManifest(),
	}, nil
}
