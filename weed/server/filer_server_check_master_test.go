package weed_server

import (
	"context"
	"testing"
	"time"

	"github.com/seaweedfs/seaweedfs/weed/filer"
	"github.com/seaweedfs/seaweedfs/weed/pb"
	"github.com/seaweedfs/seaweedfs/weed/pb/filer_pb"
	"github.com/seaweedfs/seaweedfs/weed/pb/master_pb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

type fakeMetricsConfigServer struct {
	master_pb.UnimplementedSeaweedServer
	deletionRetentionNs int64
}

func (s *fakeMetricsConfigServer) GetMasterConfiguration(_ context.Context, _ *master_pb.GetMasterConfigurationRequest) (*master_pb.GetMasterConfigurationResponse, error) {
	return &master_pb.GetMasterConfigurationResponse{
		MetricsAddress:         "gateway:9091",
		MetricsIntervalSeconds: 15,
		DeletionRetentionNs:    s.deletionRetentionNs,
	}, nil
}

func newCheckWithMasterFilerServer(masters ...pb.ServerAddress) *FilerServer {
	discovery := &pb.ServerDiscovery{}
	discovery.SetInstances(masters)
	return &FilerServer{
		filer:          &filer.Filer{},
		option:         &FilerOption{Masters: discovery},
		grpcDialOption: grpc.WithTransportCredentials(insecure.NewCredentials()),
	}
}

func checkWithMasterWithin(t *testing.T, fs *FilerServer, limit time.Duration) {
	t.Helper()
	done := make(chan struct{})
	start := time.Now()
	go func() {
		fs.checkWithMaster()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(limit):
		t.Fatalf("checkWithMaster still running after %v", limit)
	}
	t.Logf("checkWithMaster took %v", time.Since(start))
	if fs.metricsAddress != "gateway:9091" || fs.metricsIntervalSec != 15 {
		t.Fatalf("metrics = %q every %ds, want gateway:9091 every 15s", fs.metricsAddress, fs.metricsIntervalSec)
	}
}

func TestCheckWithMasterStopsAtFirstAnswer(t *testing.T) {
	live := startFakeMasterServerForLeaderLookup(t, &fakeMetricsConfigServer{})
	fs := newCheckWithMasterFilerServer(live, startUnresponsiveMaster(t))
	checkWithMasterWithin(t, fs, 3*time.Second)
	if fs.recoveryHistoryStartNs != 0 {
		t.Fatalf("recovery history start = %d, want unset when retention is disabled", fs.recoveryHistoryStartNs)
	}
}

func TestCheckWithMasterMovesPastUnresponsiveMaster(t *testing.T) {
	live := startFakeMasterServerForLeaderLookup(t, &fakeMetricsConfigServer{})
	fs := newCheckWithMasterFilerServer(startUnresponsiveMaster(t), live)
	checkWithMasterWithin(t, fs, 10*time.Second)
}

func TestCheckWithMasterReadsDeletionRetention(t *testing.T) {
	const retention = 72 * time.Hour
	live := startFakeMasterServerForLeaderLookup(t, &fakeMetricsConfigServer{deletionRetentionNs: int64(retention)})
	fs := newCheckWithMasterFilerServer(live)
	checkWithMasterWithin(t, fs, 3*time.Second)
	if fs.deletionRetention != retention {
		t.Fatalf("deletion retention = %s, want %s", fs.deletionRetention, retention)
	}
	if fs.recoveryHistoryStartNs <= 0 {
		t.Fatalf("recovery history start = %d, want a positive timestamp", fs.recoveryHistoryStartNs)
	}
	resp, err := fs.GetFilerConfiguration(context.Background(), &filer_pb.GetFilerConfigurationRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if got := time.Duration(resp.GetDeletionRetentionNs()); got != retention {
		t.Fatalf("filer configuration deletion retention = %s, want %s", got, retention)
	}
	if got := resp.GetRecoveryHistoryStartNs(); got != fs.recoveryHistoryStartNs {
		t.Fatalf("filer configuration recovery history start = %d, want %d", got, fs.recoveryHistoryStartNs)
	}
}
