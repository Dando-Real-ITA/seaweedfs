package treewalk

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/seaweedfs/seaweedfs/weed/filer"
	"github.com/seaweedfs/seaweedfs/weed/filer/treewalk/treewalktest"
	"github.com/seaweedfs/seaweedfs/weed/util"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestReadRecoveryHistorySeparatesMutationAndDeliveryTimeAndTracksRenameSides(t *testing.T) {
	f := treewalktest.NewFiler()
	now := time.Now()
	f.DeletionRetentionNs = int64(72 * time.Hour)
	f.RecoveryHistoryStartNs = now.Add(-time.Hour).UnixNano()
	f.Put(util.FullPath(filer.SystemLogDir+"/"+now.Format("2006-01-02")+"/"+now.Format("15-04")+".00000001"), 1, 0)
	f.Put("/data/old", 10, 0)
	f.Rename("/data/old", "/outside/new")
	deliveryTsNs := f.LastTs()
	mutationTsNs := deliveryTsNs - int64(time.Second)
	f.SetLastMutationTsNs(mutationTsNs)
	untilNs := f.LastTs()
	client := treewalktest.Serve(t, f)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	result, err := ReadRecoveryHistory(ctx, client, "recovery-test", "/data", mutationTsNs-1, mutationTsNs, 100)
	if err != nil {
		t.Fatalf("read history: %v", err)
	}
	if len(result.Events) != 1 {
		t.Fatalf("history events = %d, want the delayed mutation only", len(result.Events))
	}
	event := result.Events[0]
	if event.MutationTsNs != mutationTsNs || event.DeliveryTsNs != deliveryTsNs {
		t.Fatalf("mutation/delivery timestamps = %d/%d, want %d/%d", event.MutationTsNs, event.DeliveryTsNs, mutationTsNs, deliveryTsNs)
	}
	if event.SourcePath != "/data/old" || event.TargetPath != "/outside/new" {
		t.Fatalf("rename paths = %q -> %q", event.SourcePath, event.TargetPath)
	}
	if result.DeliveryCursorThroughNs < untilNs {
		t.Fatalf("delivery cursor through %d, want at least %d", result.DeliveryCursorThroughNs, untilNs)
	}
}

func TestReadRecoveryHistoryKeepsOverwriteRenameTogether(t *testing.T) {
	f := treewalktest.NewFiler()
	now := time.Now()
	f.DeletionRetentionNs = int64(72 * time.Hour)
	f.RecoveryHistoryStartNs = now.Add(-time.Hour).UnixNano()
	f.Skew = -time.Second
	f.Put(util.FullPath(filer.SystemLogDir+"/"+now.Format("2006-01-02")+"/"+now.Format("15-04")+".00000001"), 1, 0)
	f.Put("/data/target", 10, 0)
	f.Put("/data/source", 20, 0)
	f.Skew = 0
	f.Rename("/data/source", "/data/target")
	// The filer logs the replaced target's delete first and the rename after
	// it, but stamps the rename's mutation before the delete's.
	deleteTsNs := f.LastTs()
	renameTsNs := deleteTsNs - int64(time.Millisecond)
	f.SetMutationTsNs(1, deleteTsNs)
	f.SetMutationTsNs(0, renameTsNs)
	between := renameTsNs + int64(time.Microsecond)
	client := treewalktest.Serve(t, f)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	result, err := ReadRecoveryHistory(ctx, client, "recovery-test", "/data", between, f.LastTs(), 100)
	if err != nil {
		t.Fatalf("read history after the rename's stamp: %v", err)
	}
	if len(result.Events) != 0 {
		t.Fatalf("history after the rename's stamp = %+v, want the rename and its replaced delete both before it", result.Events)
	}

	result, err = ReadRecoveryHistory(ctx, client, "recovery-test", "/data", renameTsNs-1, between, 100)
	if err != nil {
		t.Fatalf("read history through the rename's stamp: %v", err)
	}
	if len(result.Events) != 2 {
		t.Fatalf("history through the rename's stamp = %d events, want the rename and its replaced delete", len(result.Events))
	}
	for _, event := range result.Events {
		if event.TargetPath != "/data/target" {
			t.Fatalf("history event targets %q, want /data/target", event.TargetPath)
		}
	}
}

func TestReadRecoveryHistoryRequiresProvableCoverage(t *testing.T) {
	t.Run("activation unknown", func(t *testing.T) {
		f := treewalktest.NewFiler()
		now := time.Now()
		f.DeletionRetentionNs = int64(72 * time.Hour)
		f.Put(util.FullPath(filer.SystemLogDir+"/"+now.Format("2006-01-02")+"/"+now.Format("15-04")+".00000001"), 1, 0)
		f.Put("/data/file", 1, 0)
		client := treewalktest.Serve(t, f)
		_, err := ReadRecoveryHistory(context.Background(), client, "recovery-test", "/data", now.Add(-time.Minute).UnixNano(), now.UnixNano(), 10)
		if !errors.Is(err, ErrIncompleteRecoveryHistory) {
			t.Fatalf("error = %v, want incomplete history", err)
		}
	})
	t.Run("outside retention window", func(t *testing.T) {
		f := treewalktest.NewFiler()
		now := time.Now()
		f.DeletionRetentionNs = int64(72 * time.Hour)
		f.RecoveryHistoryStartNs = now.Add(-7 * 24 * time.Hour).UnixNano()
		logTime := now.Add(-4 * 24 * time.Hour)
		f.Put(util.FullPath(filer.SystemLogDir+"/"+logTime.Format("2006-01-02")+"/"+logTime.Format("15-04")+".00000001"), 1, 0)
		f.Put("/data/file", 1, 0)
		client := treewalktest.Serve(t, f)
		_, err := ReadRecoveryHistory(context.Background(), client, "recovery-test", "/data",
			logTime.UnixNano(), now.Add(-time.Hour).UnixNano(), 10)
		if !errors.Is(err, ErrIncompleteRecoveryHistory) {
			t.Fatalf("error = %v, want incomplete history", err)
		}
	})
	t.Run("metadata log TTL shorter than retention", func(t *testing.T) {
		f := treewalktest.NewFiler()
		now := time.Now()
		f.DeletionRetentionNs = int64(72 * time.Hour)
		f.RecoveryHistoryStartNs = now.Add(-time.Hour).UnixNano()
		logTime := now.Add(-10 * time.Minute)
		logPath := util.FullPath(filer.SystemLogDir + "/" + logTime.Format("2006-01-02") + "/" + logTime.Format("15-04") + ".00000001")
		f.PutTTL(logPath, 1, now, time.Hour)
		f.Put("/data/file", 1, 0)
		client := treewalktest.Serve(t, f)
		_, err := ReadRecoveryHistory(context.Background(), client, "recovery-test", "/data",
			now.Add(-time.Minute).UnixNano(), now.UnixNano(), 10)
		if !errors.Is(err, ErrIncompleteRecoveryHistory) || !strings.Contains(err.Error(), "metadata log TTL") {
			t.Fatalf("error = %v, want incomplete history due to short metadata-log TTL", err)
		}
	})
	t.Run("range invalid", func(t *testing.T) {
		_, err := ReadRecoveryHistory(context.Background(), nil, "recovery-test", "/data", 20, 10, 10)
		if err == nil || errors.Is(err, ErrIncompleteRecoveryHistory) {
			t.Fatalf("invalid range error = %v, want argument error", err)
		}
	})
}

func TestReadRecoveryHistoryTreatsPeerInterruptionAsIncomplete(t *testing.T) {
	f := treewalktest.NewFiler()
	now := time.Now()
	f.DeletionRetentionNs = int64(72 * time.Hour)
	f.RecoveryHistoryStartNs = now.Add(-time.Hour).UnixNano()
	f.Put(util.FullPath(filer.SystemLogDir+"/"+now.Format("2006-01-02")+"/"+now.Format("15-04")+".00000001"), 1, 0)
	f.Put("/data/file", 1, 0)
	f.FailSubscribe = status.Error(codes.Unavailable, "remote filer restarted")
	client := treewalktest.Serve(t, f)
	sinceNs := now.Truncate(time.Minute).UnixNano()
	untilNs := f.LastTs()

	_, err := ReadRecoveryHistory(context.Background(), client, "recovery-test", "/data",
		sinceNs, untilNs, 10)
	if !errors.Is(err, ErrIncompleteRecoveryHistory) || status.Code(err) != codes.Unavailable {
		t.Fatalf("error = %v, want incomplete history wrapping unavailable peer error", err)
	}
}
