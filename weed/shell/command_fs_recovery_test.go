package shell

import (
	"errors"
	"testing"

	"github.com/seaweedfs/seaweedfs/weed/filer/treewalk"
	"github.com/seaweedfs/seaweedfs/weed/pb/filer_pb"
	"github.com/seaweedfs/seaweedfs/weed/s3api/s3_constants"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func TestRecoveryEventIDIsStable(t *testing.T) {
	event := &filer_pb.SubscribeMetadataResponse{
		Directory:    "/dir",
		TsNs:         123,
		MutationTsNs: 100,
		EventNotification: &filer_pb.EventNotification{
			NewEntry: &filer_pb.Entry{Name: "file"},
		},
	}
	first, err := recoveryEventID(event)
	if err != nil {
		t.Fatal(err)
	}
	// A later scan may deliver the event under another stream position, or
	// as the head of a backlog batch carrying its siblings.
	redelivered := proto.Clone(event).(*filer_pb.SubscribeMetadataResponse)
	redelivered.TsNs = 456
	redelivered.Events = []*filer_pb.SubscribeMetadataResponse{{Directory: "/dir", MutationTsNs: 101}}
	second, err := recoveryEventID(redelivered)
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Fatalf("recovery event IDs differ across deliveries: %q and %q", first, second)
	}
	event.MutationTsNs++
	third, err := recoveryEventID(event)
	if err != nil {
		t.Fatal(err)
	}
	if third == first {
		t.Fatal("events committed at different times share an ID")
	}
}

func TestRecoveryBucketNameUsesPathComponents(t *testing.T) {
	tests := []struct {
		path string
		root string
		want string
		ok   bool
	}{
		{path: "/buckets", root: "/buckets", ok: false},
		{path: "/buckets/bucket/file", root: "/buckets", want: "bucket", ok: true},
		{path: "/buckets2/bucket/file", root: "/buckets", ok: false},
		{path: "/custom/buckets/bucket/file", root: "/custom/buckets", want: "bucket", ok: true},
		{path: "/bucket/file", root: "/", want: "bucket", ok: true},
	}
	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			got, ok := recoveryBucketName(tt.path, tt.root)
			if got != tt.want || ok != tt.ok {
				t.Fatalf("recoveryBucketName(%q) = %q, %v; want %q, %v", tt.path, got, ok, tt.want, tt.ok)
			}
		})
	}
}

func TestRecoveryScanIncludesBucketRoot(t *testing.T) {
	if !recoveryScanIncludesBucketRoot("/", "/buckets") {
		t.Fatal("root scan should include the S3 bucket root")
	}
	if !recoveryScanIncludesBucketRoot("/buckets", "/buckets") {
		t.Fatal("bucket-root scan should include the S3 bucket root")
	}
	if recoveryScanIncludesBucketRoot("/data", "/buckets") {
		t.Fatal("unrelated path scan should not include the S3 bucket root")
	}
}

func TestRecoveryBucketExclusionFailsClosed(t *testing.T) {
	tests := []struct {
		name  string
		state recoveryBucketState
		want  bool
	}{
		{name: "never versioned", state: recoveryBucketState{}, want: false},
		{name: "enabled", state: recoveryBucketState{status: s3_constants.VersioningEnabled}, want: true},
		{name: "suspended", state: recoveryBucketState{status: s3_constants.VersioningSuspended}, want: true},
		{name: "object lock", state: recoveryBucketState{objectLock: true}, want: true},
		{name: "unknown status", state: recoveryBucketState{status: "unexpected"}, want: true},
		{name: "missing metadata", state: recoveryBucketState{err: status.Error(codes.NotFound, "missing")}, want: true},
		{name: "lookup failure", state: recoveryBucketState{err: errors.New("unavailable")}, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := recoveryBucketExclusionReason(tt.state) != ""
			if got != tt.want {
				t.Fatalf("excluded = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestRecoveryEventSkipsWhenEitherRenameSideIsExcluded(t *testing.T) {
	event := treewalk.RecoveryHistoryEvent{
		SourcePath: "/buckets/versioned/file",
		TargetPath: "/data/file",
	}
	states := map[string]recoveryBucketState{
		"versioned": {status: s3_constants.VersioningEnabled},
	}
	if !recoveryEventUsesExcludedBucket(event, "/buckets", states) {
		t.Fatal("rename from a versioned bucket must be excluded")
	}
	if recoveryEventUsesExcludedBucket(event, "/buckets", map[string]recoveryBucketState{
		"versioned": {},
	}) {
		t.Fatal("rename from an unversioned bucket must remain eligible")
	}
	if !recoveryEventUsesExcludedBucket(event, "/buckets", nil) {
		t.Fatal("missing bucket status must fail closed")
	}
}

func TestRecoveryEventAction(t *testing.T) {
	tests := []struct {
		name  string
		event treewalk.RecoveryHistoryEvent
		want  string
	}{
		{
			name: "create",
			event: treewalk.RecoveryHistoryEvent{Event: &filer_pb.SubscribeMetadataResponse{
				EventNotification: &filer_pb.EventNotification{NewEntry: &filer_pb.Entry{Name: "file"}},
			}},
			want: "create",
		},
		{
			name: "delete",
			event: treewalk.RecoveryHistoryEvent{Event: &filer_pb.SubscribeMetadataResponse{
				EventNotification: &filer_pb.EventNotification{OldEntry: &filer_pb.Entry{Name: "file"}},
			}},
			want: "delete",
		},
		{
			name: "rename",
			event: treewalk.RecoveryHistoryEvent{
				SourcePath: "/data/old",
				TargetPath: "/data/new",
				Event: &filer_pb.SubscribeMetadataResponse{
					EventNotification: &filer_pb.EventNotification{
						OldEntry: &filer_pb.Entry{Name: "old"},
						NewEntry: &filer_pb.Entry{Name: "new"},
					},
				},
			},
			want: "rename",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := recoveryEventAction(tt.event); got != tt.want {
				t.Fatalf("recoveryEventAction() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestRecoveryEventHasOldFile(t *testing.T) {
	tests := []struct {
		name  string
		event *filer_pb.SubscribeMetadataResponse
		want  bool
	}{
		{
			name: "delete",
			event: &filer_pb.SubscribeMetadataResponse{
				EventNotification: &filer_pb.EventNotification{OldEntry: &filer_pb.Entry{Name: "file"}},
			},
			want: true,
		},
		{
			name: "create",
			event: &filer_pb.SubscribeMetadataResponse{
				EventNotification: &filer_pb.EventNotification{NewEntry: &filer_pb.Entry{Name: "file"}},
			},
		},
		{
			name: "directory",
			event: &filer_pb.SubscribeMetadataResponse{
				EventNotification: &filer_pb.EventNotification{OldEntry: &filer_pb.Entry{Name: "dir", IsDirectory: true}},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := recoveryEventHasOldFile(treewalk.RecoveryHistoryEvent{Event: tt.event})
			if got != tt.want {
				t.Fatalf("recoveryEventHasOldFile() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestRecoveryWholeBucketDelete(t *testing.T) {
	event := treewalk.RecoveryHistoryEvent{
		Event: &filer_pb.SubscribeMetadataResponse{
			Directory: "/buckets",
			EventNotification: &filer_pb.EventNotification{
				OldEntry: &filer_pb.Entry{Name: "bucket", IsDirectory: true},
			},
		},
	}
	if bucket, deleted := recoveryWholeBucketDelete(event, "/buckets"); !deleted || bucket != "bucket" {
		t.Fatalf("recoveryWholeBucketDelete() = %q, %v; want bucket, true", bucket, deleted)
	}
	event.Event.EventNotification.NewEntry = &filer_pb.Entry{Name: "bucket", IsDirectory: true}
	if _, deleted := recoveryWholeBucketDelete(event, "/buckets"); deleted {
		t.Fatal("bucket rename must not be classified as whole-bucket deletion")
	}
}

func TestRecoveryBucketStateFailsClosed(t *testing.T) {
	tests := []struct {
		name  string
		entry *filer_pb.Entry
		want  string
	}{
		{
			name:  "never versioned",
			entry: &filer_pb.Entry{IsDirectory: true},
			want:  "",
		},
		{
			name: "enabled",
			entry: &filer_pb.Entry{
				IsDirectory: true,
				Extended:    map[string][]byte{s3_constants.ExtVersioningKey: []byte(s3_constants.VersioningEnabled)},
			},
			want: "versioning is enabled",
		},
		{
			name: "unknown versioning",
			entry: &filer_pb.Entry{
				IsDirectory: true,
				Extended:    map[string][]byte{s3_constants.ExtVersioningKey: []byte("unknown")},
			},
			want: `cannot determine versioning status: unknown versioning status "unknown"`,
		},
		{
			name: "unknown object lock",
			entry: &filer_pb.Entry{
				IsDirectory: true,
				Extended:    map[string][]byte{s3_constants.ExtObjectLockEnabledKey: []byte("unknown")},
			},
			want: `cannot determine versioning status: unknown Object Lock status "unknown"`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := recoveryBucketExclusionReason(recoveryBucketStateFromEntry(tt.entry))
			if got != tt.want {
				t.Fatalf("recoveryBucketExclusionReason() = %q, want %q", got, tt.want)
			}
		})
	}
}
