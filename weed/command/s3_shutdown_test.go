package command

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"sync"
	"testing"
	"time"

	"github.com/seaweedfs/seaweedfs/weed/pb/filer_pb"
	"github.com/seaweedfs/seaweedfs/weed/s3api"
)

type blockingS3ConfigurationFiler struct {
	filer_pb.UnimplementedSeaweedFilerServer
	entered chan struct{}
}

func (f *blockingS3ConfigurationFiler) GetFilerConfiguration(ctx context.Context, _ *filer_pb.GetFilerConfigurationRequest) (*filer_pb.GetFilerConfigurationResponse, error) {
	close(f.entered)
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestS3StartupStopsWhileWaitingForFiler(t *testing.T) {
	if os.Getenv("WEED_TEST_S3_STARTUP_CANCELLATION") == "" {
		// startS3Server configures a process-wide outbound address once.
		cmd := exec.Command(os.Args[0], "-test.run=^TestS3StartupStopsWhileWaitingForFiler$", "-test.count=1")
		cmd.Env = append(os.Environ(), "WEED_TEST_S3_STARTUP_CANCELLATION=1")
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("S3 startup cancellation subprocess: %v\n%s", err, output)
		}
		return
	}
	filerServer := &blockingS3ConfigurationFiler{entered: make(chan struct{})}
	address, _ := startFiler(t, filerServer)
	filerAddress, bindIP := string(address), "127.0.0.1"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	options := &S3Options{filer: &filerAddress, bindIp: &bindIP, shutdownCtx: ctx}
	done := make(chan bool, 1)
	go func() { done <- options.startS3Server() }()
	select {
	case <-filerServer.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("S3 did not request filer configuration")
	}
	cancel()
	select {
	case started := <-done:
		if started {
			t.Fatal("S3 reported successful startup after cancellation")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("S3 did not stop after cancellation")
	}
}

func TestS3ShutdownDrainsActiveRequestBeforeServeReturns(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(entered)
		<-release
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)
	t.Cleanup(finish)
	httpClosing := make(chan struct{})
	server.Config.RegisterOnShutdown(func() { close(httpClosing) })

	requestDone := make(chan struct{})
	go func() {
		defer close(requestDone)
		response, err := server.Client().Get(server.URL)
		if err != nil {
			t.Error(err)
			return
		}
		response.Body.Close()
		if response.StatusCode != http.StatusNoContent {
			t.Errorf("active request returned %s", response.Status)
		}
	}()
	select {
	case <-entered:
	case <-requestDone:
		t.Fatal("request ended before reaching the handler")
	case <-time.After(5 * time.Second):
		t.Fatal("request did not reach the handler")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	grpcStopped := make(chan struct{})
	cacheClosed := make(chan struct{})
	s3opt := &S3Options{shutdownCtx: ctx, closeDownloadCache: func() { close(cacheClosed) }}
	shutdown := s3opt.newShutdown(func() { close(grpcStopped) }, &s3api.S3ApiServer{}, []*http.Server{server.Config})
	s3Stopped := make(chan struct{})
	filerClosed := make(chan struct{})
	filerShutdown := (&FilerOptions{shutdownCtx: ctx, s3Stopped: s3Stopped}).afterCacheClientsStop(func() {}, func() { close(filerClosed) })

	cancel()
	go filerShutdown()
	select {
	case <-httpClosing:
	case <-time.After(5 * time.Second):
		t.Fatal("cancelling shutdownCtx did not start the HTTP drain")
	}
	<-grpcStopped

	// Model the main Serve path joining shutdown once its listener closes.
	serveReturned := make(chan struct{})
	go func() { shutdown(); close(s3Stopped); close(serveReturned) }()
	select {
	case <-serveReturned:
		t.Fatal("Serve exit path returned while a request was still active")
	case <-cacheClosed:
		t.Fatal("download cache closed while a request was still active")
	case <-filerClosed:
		t.Fatal("filer closed while an S3 request was still active")
	case <-requestDone:
		t.Fatal("active request ended before it was released")
	case <-time.After(100 * time.Millisecond):
	}

	finish()
	<-requestDone
	select {
	case <-serveReturned:
	case <-time.After(5 * time.Second):
		t.Fatal("Serve exit path did not return after the request drained")
	}
	select {
	case <-filerClosed:
	case <-time.After(5 * time.Second):
		t.Fatal("filer did not shut down after S3 stopped")
	}
	select {
	case <-cacheClosed:
	default:
		t.Fatal("owned download cache was not closed during shutdown")
	}
}

func TestS3PreStopRunsBeforeMiniCancelsClients(t *testing.T) {
	savedClients, savedClusterCtx := miniClients, MiniClusterCtx
	t.Cleanup(func() { miniClients, MiniClusterCtx = savedClients, savedClusterCtx })
	clusterCtx, stopCluster := context.WithCancel(context.Background())
	t.Cleanup(stopCluster)
	MiniClusterCtx = clusterCtx
	resetMiniClients()

	s3a := &s3api.S3ApiServer{}
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", s3a.StatusHandler)
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	httpClosing := make(chan struct{})
	server.Config.RegisterOnShutdown(func() { close(httpClosing) })

	get := func(path string) int {
		t.Helper()
		response, err := server.Client().Get(server.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		return response.StatusCode
	}
	if code := get("/healthz"); code != http.StatusOK {
		t.Fatalf("probe before shutdown returned %d", code)
	}

	preStopSeconds := 3600
	s3opt := &S3Options{shutdownCtx: miniClientsCtx(), preStopSeconds: &preStopSeconds}
	s3opt.newShutdown(func() {}, s3a, []*http.Server{server.Config})

	// weed mini's interrupt hook, which runs before the S3 one.
	triggerDone := make(chan struct{})
	go func() { triggerMiniClientsShutdown(5 * time.Second); close(triggerDone) }()

	deadline := time.Now().Add(5 * time.Second)
	for get("/healthz") != http.StatusServiceUnavailable {
		if time.Now().After(deadline) {
			t.Fatal("probe did not start failing before mini cancelled its clients")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if code := get("/bucket/key"); code != http.StatusNoContent {
		t.Fatalf("request during the pre-stop wait returned %d", code)
	}
	select {
	case <-httpClosing:
		t.Fatal("HTTP drain started during the pre-stop wait")
	default:
	}

	stopCluster()
	select {
	case <-httpClosing:
	case <-time.After(5 * time.Second):
		t.Fatal("HTTP drain did not start once the wait ended")
	}
	select {
	case <-triggerDone:
	case <-time.After(5 * time.Second):
		t.Fatal("mini client shutdown did not finish")
	}
}

func TestS3PreStopWaitZeroDelay(t *testing.T) {
	drained := false
	preStopWait(func() { drained = true }, 0, nil)()
	if drained {
		t.Error("probes failed with no pre-stop delay")
	}
}

func TestS3PreStopWaitElapses(t *testing.T) {
	const delay = 50 * time.Millisecond
	drained := false
	started := time.Now()
	preStopWait(func() { drained = true }, delay, nil)()
	if !drained {
		t.Error("probes did not fail during the pre-stop delay")
	}
	if elapsed := time.Since(started); elapsed < delay {
		t.Fatalf("wait returned after %s, want at least %s", elapsed, delay)
	}
}

func TestS3PreStopDelay(t *testing.T) {
	seconds := func(n int) *int { return &n }
	for _, tc := range []struct {
		name    string
		seconds *int
		want    time.Duration
	}{
		{"unset", nil, 0},
		{"zero", seconds(0), 0},
		{"negative", seconds(-1), 0},
		{"set", seconds(20), 20 * time.Second},
	} {
		if got := (&S3Options{preStopSeconds: tc.seconds}).preStopDelay(); got != tc.want {
			t.Errorf("%s: preStopDelay() = %s, want %s", tc.name, got, tc.want)
		}
	}
}

func TestS3ShutdownStopsWaitingAtTheStopTimeout(t *testing.T) {
	release := make(chan struct{})
	entered := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(entered)
		<-release
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(release) })
	go func() {
		if response, err := server.Client().Get(server.URL); err == nil {
			response.Body.Close()
		}
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("request did not reach the handler")
	}

	s3opt := &S3Options{gracefulStopTimeout: 100 * time.Millisecond}
	shutdown := s3opt.newShutdown(func() {}, &s3api.S3ApiServer{}, []*http.Server{server.Config})
	returned := make(chan struct{})
	go func() { shutdown(); close(returned) }()
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown still waits for the request after the stop timeout")
	}
}

func TestS3StopTimeout(t *testing.T) {
	for _, tc := range []struct {
		set, want time.Duration
	}{
		{0, 15 * time.Second},
		{-time.Second, 15 * time.Second},
		{time.Second, time.Second},
	} {
		if got := (&S3Options{gracefulStopTimeout: tc.set}).stopTimeout(); got != tc.want {
			t.Errorf("stopTimeout() with %s = %s, want %s", tc.set, got, tc.want)
		}
	}
}
