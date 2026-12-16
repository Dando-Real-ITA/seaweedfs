package treewalk

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/seaweedfs/seaweedfs/weed/filer"
	"github.com/seaweedfs/seaweedfs/weed/filer/treewalk/treewalktest"
	"github.com/seaweedfs/seaweedfs/weed/util"
)

func TestReadRecoveryHistorySeparatesMutationAndDeliveryTimeAndTracksRenameSides(t *testing.T) {
	f := treewalktest.NewFiler()
	now := time.Now()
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

	result, err := ReadRecoveryHistory(ctx, client, "recovery-test", "/data", mutationTsNs-1, mutationTsNs, mutationTsNs-2, 100)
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

func TestReadRecoveryHistoryRequiresProvableCoverage(t *testing.T) {
	t.Run("activation unknown", func(t *testing.T) {
		_, err := ReadRecoveryHistory(context.Background(), nil, "recovery-test", "/data", 10, 20, 0, 10)
		if !errors.Is(err, ErrIncompleteRecoveryHistory) {
			t.Fatalf("error = %v, want incomplete history", err)
		}
	})
	t.Run("range invalid", func(t *testing.T) {
		_, err := ReadRecoveryHistory(context.Background(), nil, "recovery-test", "/data", 20, 10, 1, 10)
		if err == nil || errors.Is(err, ErrIncompleteRecoveryHistory) {
			t.Fatalf("invalid range error = %v, want argument error", err)
		}
	})
}
