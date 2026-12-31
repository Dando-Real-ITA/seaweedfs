package recovery

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/seaweedfs/seaweedfs/weed/filer"
	"github.com/seaweedfs/seaweedfs/weed/pb"
	"github.com/seaweedfs/seaweedfs/weed/pb/filer_pb"
	"github.com/seaweedfs/seaweedfs/weed/shell"
	"github.com/seaweedfs/seaweedfs/weed/util"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/proto"
)

type pitrIntegrationCluster struct {
	ctx        context.Context
	weed       string
	root       string
	retention  string
	masterPort int
	volumes    []*pitrVolumeServer
	filerPort  int
	masterCmd  *exec.Cmd
	filerCmd   *exec.Cmd
}

type pitrVolumeServer struct {
	name  string
	index string
	port  int
	cmd   *exec.Cmd
}

// pitrClusterOptions shapes a disposable cluster: the master's deletion
// retention and one volume server per needle-map index type.
type pitrClusterOptions struct {
	retention string
	indexes   []string
}

func TestPITRDisposableCluster(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping disposable-cluster integration test in short mode")
	}
	weed := findWeedBinary()
	if weed == "" {
		t.Skip("weed binary not found; set WEED_BINARY to a built binary to run this integration test")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	cluster, err := startPitrIntegrationCluster(ctx, weed, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer cluster.stop()

	env, shellCancel := newPitrShellEnv(t, ctx, cluster)
	defer shellCancel()

	for _, directory := range []string{"/data", "/data/subtree", "/data/outside", "/recovery"} {
		runPitrShellCommand(t, env, "fs.mkdir", directory)
	}
	runPitrShellCommand(t, env, "s3.bucket.create", "-name", "pitr-versioned")
	runPitrShellCommand(t, env, "s3.bucket.create", "-name", "pitr-eligible")
	bucketsRoot := pitrBucketsRoot(t, env)
	versionedObject := bucketsRoot + "/pitr-versioned/object.txt"
	eligibleObject := bucketsRoot + "/pitr-eligible/object.txt"

	putPitrFile(t, cluster, "/data/subtree/overwritten.txt", []byte("target-overwrite"))
	putPitrFile(t, cluster, "/data/subtree/deleted.txt", []byte("target-deleted"))
	putPitrFile(t, cluster, "/data/subtree/move-out.txt", []byte("target-moved-out"))
	putPitrFile(t, cluster, "/data/subtree/unchanged.txt", []byte("unchanged"))
	createPitrSymlink(t, env, "/data/unsupported-link")
	putPitrFile(t, cluster, "/data/outside/move-in.txt", []byte("target-outside"))
	putPitrFile(t, cluster, versionedObject, []byte("target-versioned"))
	putPitrFile(t, cluster, eligibleObject, []byte("target-eligible"))
	targetAttributes := lookupPitrEntry(t, env, "/data/subtree/overwritten.txt").Attributes

	time.Sleep(500 * time.Millisecond)
	targetTime := time.Now().UTC()
	time.Sleep(20 * time.Millisecond)

	putPitrFile(t, cluster, "/data/subtree/overwritten.txt", []byte("live-overwrite"))
	deletePitrFile(t, cluster, "/data/subtree/deleted.txt")
	runPitrShellCommand(t, env, "fs.mv", "/data/subtree/move-out.txt", "/data/outside/moved-out.txt")
	runPitrShellCommand(t, env, "fs.mv", "/data/outside/move-in.txt", "/data/subtree/move-in.txt")
	putPitrFile(t, cluster, "/data/subtree/created-after.txt", []byte("post-target"))
	runPitrShellCommand(t, env, "fs.rm", "/data/unsupported-link")
	putPitrFile(t, cluster, "/data/unsupported-link", []byte("current-regular-file"))
	putPitrFile(t, cluster, versionedObject, []byte("live-versioned"))
	putPitrFile(t, cluster, eligibleObject, []byte("live-eligible"))

	// Persisted metadata logs are flushed on the filer's periodic interval.
	select {
	case <-ctx.Done():
		t.Fatal("timed out waiting for periodic metadata-log flush")
	case <-time.After(filer.LogFlushInterval + 5*time.Second):
	}
	runPitrShellCommand(t, env, "volume.vacuum", "-garbageThreshold=0")
	if err := cluster.restartVolume(); err != nil {
		t.Fatalf("restart volume server after vacuum: %v", err)
	}

	target := targetTime.Format(time.RFC3339Nano)
	linkPlanOutput := runPitrShellCommand(t, env, "fs.pitr.plan", "-path", "/data/unsupported-link", "-at", target)
	var linkPlan struct {
		CanApply bool `json:"can_apply"`
		Blockers []struct {
			Reason string `json:"reason"`
		} `json:"blockers"`
	}
	if err := json.Unmarshal(linkPlanOutput, &linkPlan); err != nil {
		t.Fatalf("decode unsupported-layout PITR plan: %v\n%s", err, linkPlanOutput)
	}
	if linkPlan.CanApply || len(linkPlan.Blockers) == 0 {
		t.Fatalf("PITR plan did not block a historical symlink: %s", linkPlanOutput)
	}

	versionedPlanOutput := runPitrShellCommand(t, env, "fs.pitr.plan", "-path", versionedObject, "-at", target)
	versionedPlanFile := filepath.Join(cluster.root, "pitr-versioned-plan.json")
	if err := os.WriteFile(versionedPlanFile, versionedPlanOutput, 0600); err != nil {
		t.Fatalf("save unversioned-bucket PITR plan: %v", err)
	}
	eligiblePlanOutput := runPitrShellCommand(t, env, "fs.pitr.plan", "-path", eligibleObject, "-at", target)
	eligiblePlanFile := filepath.Join(cluster.root, "pitr-eligible-plan.json")
	if err := os.WriteFile(eligiblePlanFile, eligiblePlanOutput, 0600); err != nil {
		t.Fatalf("save eligible-bucket PITR plan: %v", err)
	}
	runPitrShellCommand(t, env, "s3.bucket.versioning", "-name", "pitr-versioned", "-enable")
	if _, err := runPitrShellCommandResult(env, "fs.pitr.plan", "-path", versionedObject, "-at", target); err == nil {
		t.Fatal("PITR planner accepted a direct request for a versioning-enabled bucket")
	}
	if _, err := runPitrShellCommandResult(env, "fs.pitr.apply", "-plan", versionedPlanFile, "-to", "/recovery/versioned"); err == nil {
		t.Fatal("PITR apply accepted a plan made before its source bucket enabled versioning")
	}
	if _, err := runPitrShellCommandResult(env, "fs.pitr.apply", "-plan", eligiblePlanFile,
		"-to", bucketsRoot+"/pitr-versioned/recovered"); err == nil {
		t.Fatal("PITR apply accepted a versioning-enabled destination bucket")
	}
	mixedBucketPlanOutput := runPitrShellCommand(t, env, "fs.pitr.plan", "-path", bucketsRoot, "-at", target)
	var mixedBucketPlan struct {
		CanApply bool `json:"can_apply"`
		Paths    []struct {
			Path        string `json:"path"`
			TargetState string `json:"target_state"`
		} `json:"paths"`
		SkippedBuckets []struct {
			Bucket string `json:"bucket"`
			Reason string `json:"reason"`
		} `json:"skipped_buckets"`
	}
	if err := json.Unmarshal(mixedBucketPlanOutput, &mixedBucketPlan); err != nil {
		t.Fatalf("decode mixed-bucket PITR plan: %v\n%s", err, mixedBucketPlanOutput)
	}
	if !mixedBucketPlan.CanApply ||
		!pitrPlanContainsPath(mixedBucketPlan.Paths, eligibleObject) ||
		pitrPlanContainsPath(mixedBucketPlan.Paths, versionedObject) ||
		!pitrHasSkippedBucket(mixedBucketPlan.SkippedBuckets, "pitr-versioned") {
		t.Fatalf("PITR did not skip only the versioned bucket in a mixed-scope plan: %s", mixedBucketPlanOutput)
	}
	runPitrShellCommand(t, env, "s3.bucket.versioning", "-name", "pitr-versioned", "-suspend")
	if _, err := runPitrShellCommandResult(env, "fs.pitr.plan", "-path", versionedObject, "-at", target); err == nil ||
		!strings.Contains(err.Error(), "versioning is suspended") {
		t.Fatalf("PITR planner did not refuse a versioning-suspended bucket: %v", err)
	}
	if _, err := runPitrShellCommandResult(env, "fs.pitr.apply", "-plan", versionedPlanFile, "-to", "/recovery/suspended"); err == nil {
		t.Fatal("PITR apply accepted a plan whose source bucket is versioning-suspended")
	}
	if _, err := runPitrShellCommandResult(env, "fs.pitr.apply", "-plan", eligiblePlanFile,
		"-to", bucketsRoot+"/pitr-versioned/suspended-recovered"); err == nil {
		t.Fatal("PITR apply accepted a versioning-suspended destination bucket")
	}
	suspendedPlanOutput := runPitrShellCommand(t, env, "fs.pitr.plan", "-path", bucketsRoot, "-at", target)
	if err := json.Unmarshal(suspendedPlanOutput, &mixedBucketPlan); err != nil {
		t.Fatalf("decode suspended mixed-bucket PITR plan: %v\n%s", err, suspendedPlanOutput)
	}
	if pitrPlanContainsPath(mixedBucketPlan.Paths, versionedObject) ||
		!pitrHasSkippedBucket(mixedBucketPlan.SkippedBuckets, "pitr-versioned") {
		t.Fatalf("PITR did not skip the versioning-suspended bucket in a mixed-scope plan: %s", suspendedPlanOutput)
	}

	planOutput := runPitrShellCommand(t, env, "fs.pitr.plan", "-path", "/data/subtree", "-at", target)
	var plan struct {
		CanApply bool `json:"can_apply"`
		Paths    []struct {
			Path        string `json:"path"`
			TargetState string `json:"target_state"`
		} `json:"paths"`
	}
	if err := json.Unmarshal(planOutput, &plan); err != nil {
		t.Fatalf("decode PITR plan: %v\n%s", err, planOutput)
	}
	if !plan.CanApply {
		t.Fatalf("PITR plan unexpectedly has blockers: %s", planOutput)
	}
	for _, expected := range []string{
		"/data/subtree/overwritten.txt",
		"/data/subtree/deleted.txt",
		"/data/subtree/move-out.txt",
		"/data/subtree/move-in.txt",
		"/data/subtree/created-after.txt",
	} {
		if !pitrPlanContainsPath(plan.Paths, expected) {
			t.Errorf("PITR plan omitted changed path %s: %s", expected, planOutput)
		}
	}
	if pitrPlanContainsPath(plan.Paths, "/data/subtree/unchanged.txt") {
		t.Fatalf("PITR plan unexpectedly includes an unchanged file: %s", planOutput)
	}

	planFile := filepath.Join(cluster.root, "pitr-plan.json")
	if err := os.WriteFile(planFile, planOutput, 0600); err != nil {
		t.Fatalf("save PITR plan: %v", err)
	}
	if _, err := runPitrShellCommandResult(env, "fs.pitr.apply", "-plan", planFile, "-to", "/data/subtree/recovery"); err == nil {
		t.Fatal("PITR apply accepted a destination overlapping its source scope")
	}
	if _, err := runPitrShellCommandResult(env, "fs.pitr.plan", "-path", "/data/subtree",
		"-at", time.Now().Add(-2*time.Hour).UTC().Format(time.RFC3339Nano)); err == nil {
		t.Fatal("PITR planner accepted a target outside the retained history window")
	}
	if _, err := runPitrShellCommandResult(env, "fs.pitr.plan", "-path", "/data/subtree",
		"-at", target, "-max-events=1"); err == nil {
		t.Fatal("PITR planner accepted an incomplete bounded history scan")
	}

	applyOutput := runPitrShellCommand(t, env, "fs.pitr.apply", "-plan", planFile, "-to", "/recovery/data")
	var applied struct {
		Status           string   `json:"status"`
		CompleteRecovery bool     `json:"complete_recovery"`
		Omitted          []string `json:"omitted"`
		Failures         []struct {
			Path  string `json:"path"`
			Cause string `json:"cause"`
		} `json:"failures"`
	}
	if err := json.Unmarshal(applyOutput, &applied); err != nil {
		t.Fatalf("decode PITR apply result: %v\n%s", err, applyOutput)
	}
	if applied.Status != "staged" || applied.CompleteRecovery || len(applied.Failures) != 0 {
		t.Fatalf("unexpected PITR apply result: %s", applyOutput)
	}
	for _, omittedPath := range []string{
		"/data/subtree/move-in.txt",
		"/data/subtree/created-after.txt",
	} {
		if !containsString(applied.Omitted, omittedPath) {
			t.Errorf("PITR apply did not report post-target path %s as omitted: %s", omittedPath, applyOutput)
		}
	}

	assertPitrFile(t, cluster, "/recovery/data/overwritten.txt", "target-overwrite")
	assertPitrFile(t, cluster, "/recovery/data/deleted.txt", "target-deleted")
	assertPitrFile(t, cluster, "/recovery/data/move-out.txt", "target-moved-out")
	assertPitrStatus(t, cluster, "/recovery/data/unchanged.txt", http.StatusNotFound)
	assertPitrStatus(t, cluster, "/recovery/data/move-in.txt", http.StatusNotFound)
	assertPitrStatus(t, cluster, "/recovery/data/created-after.txt", http.StatusNotFound)

	restoredAttributes := lookupPitrEntry(t, env, "/recovery/data/overwritten.txt").Attributes
	if !proto.Equal(targetAttributes, restoredAttributes) {
		t.Errorf("restored file metadata differs from target-time metadata:\nwant: %v\ngot:  %v", targetAttributes, restoredAttributes)
	}

	assertPitrFile(t, cluster, "/data/subtree/overwritten.txt", "live-overwrite")
	assertPitrStatus(t, cluster, "/data/subtree/deleted.txt", http.StatusNotFound)
	assertPitrStatus(t, cluster, "/data/subtree/move-out.txt", http.StatusNotFound)
	assertPitrFile(t, cluster, "/data/outside/moved-out.txt", "target-moved-out")
	assertPitrFile(t, cluster, "/data/subtree/move-in.txt", "target-outside")
	assertPitrFile(t, cluster, "/data/subtree/created-after.txt", "post-target")
	assertPitrFile(t, cluster, "/data/subtree/unchanged.txt", "unchanged")
}

func startPitrIntegrationCluster(ctx context.Context, weed, root string) (*pitrIntegrationCluster, error) {
	return startPitrIntegrationClusterWith(ctx, weed, root, pitrClusterOptions{retention: "1h", indexes: []string{"memory"}})
}

func startPitrIntegrationClusterWith(ctx context.Context, weed, root string, options pitrClusterOptions) (*pitrIntegrationCluster, error) {
	if err := os.WriteFile(filepath.Join(root, "security.toml"), []byte("# integration test\n"), 0600); err != nil {
		return nil, fmt.Errorf("write test security config: %w", err)
	}
	reserved := make(map[int]struct{})
	masterPort, err := pitrFreeHttpGrpcPort(reserved)
	if err != nil {
		return nil, err
	}
	var volumes []*pitrVolumeServer
	for i, index := range options.indexes {
		port, err := pitrFreeHttpGrpcPort(reserved)
		if err != nil {
			return nil, err
		}
		name := "volume"
		if i > 0 {
			name = fmt.Sprintf("volume%d", i)
		}
		volumes = append(volumes, &pitrVolumeServer{name: name, index: index, port: port})
	}
	filerPort, err := pitrFreeHttpGrpcPort(reserved)
	if err != nil {
		return nil, err
	}
	cluster := &pitrIntegrationCluster{
		ctx:        ctx,
		weed:       weed,
		root:       root,
		retention:  options.retention,
		masterPort: masterPort,
		volumes:    volumes,
		filerPort:  filerPort,
	}
	if err := cluster.startMaster(); err != nil {
		cluster.stop()
		return nil, err
	}
	for _, volume := range cluster.volumes {
		if err := cluster.startVolume(volume); err != nil {
			cluster.stop()
			return nil, err
		}
	}
	if err := cluster.startFiler(); err != nil {
		cluster.stop()
		return nil, err
	}
	return cluster, nil
}

func (c *pitrIntegrationCluster) address(port int) string {
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
}

func (c *pitrIntegrationCluster) startMaster() error {
	masterDir := filepath.Join(c.root, "master")
	if err := os.MkdirAll(masterDir, 0700); err != nil {
		return err
	}
	args := []string{
		"master",
		"-port", strconv.Itoa(c.masterPort),
		"-mdir", masterDir,
		"-ip", "127.0.0.1",
		"-volumeSizeLimitMB", "32",
		"-deletionRetention", c.retention,
		"-garbageThreshold", "0",
	}
	cmd, err := c.startProcess("master", args)
	if err != nil {
		return err
	}
	c.masterCmd = cmd
	return c.waitForService("master", c.masterPort)
}

func (c *pitrIntegrationCluster) volumeDir(volume *pitrVolumeServer) string {
	return filepath.Join(c.root, volume.name)
}

func (c *pitrIntegrationCluster) startVolume(volume *pitrVolumeServer) error {
	volumeDir := c.volumeDir(volume)
	if err := os.MkdirAll(volumeDir, 0700); err != nil {
		return err
	}
	args := []string{
		"volume",
		"-port", strconv.Itoa(volume.port),
		"-dir", volumeDir,
		"-index", volume.index,
		"-max", "50",
		"-master", c.address(c.masterPort),
		"-ip", "127.0.0.1",
	}
	cmd, err := c.startProcess(volume.name, args)
	if err != nil {
		return err
	}
	volume.cmd = cmd
	if err := c.waitForService(volume.name, volume.port); err != nil {
		return err
	}
	time.Sleep(500 * time.Millisecond)
	return nil
}

func (c *pitrIntegrationCluster) startFiler() error {
	filerDir := filepath.Join(c.root, "filer")
	if err := os.MkdirAll(filerDir, 0700); err != nil {
		return err
	}
	args := []string{
		"filer",
		"-port", strconv.Itoa(c.filerPort),
		"-master", c.address(c.masterPort),
		"-ip", "127.0.0.1",
		"-defaultStoreDir", filerDir,
	}
	cmd, err := c.startProcess("filer", args)
	if err != nil {
		return err
	}
	c.filerCmd = cmd
	return c.waitForService("filer", c.filerPort)
}

func (c *pitrIntegrationCluster) startProcess(name string, args []string) (*exec.Cmd, error) {
	logFile, err := os.Create(filepath.Join(c.root, name+".log"))
	if err != nil {
		return nil, fmt.Errorf("create %s log: %w", name, err)
	}
	cmd := exec.CommandContext(c.ctx, c.weed, args...)
	cmd.Dir = c.root
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	if err := cmd.Start(); err != nil {
		logFile.Close()
		return nil, fmt.Errorf("start %s: %w", name, err)
	}
	if err := logFile.Close(); err != nil {
		return nil, fmt.Errorf("close %s log: %w", name, err)
	}
	return cmd, nil
}

func (c *pitrIntegrationCluster) waitForService(name string, port int) error {
	for _, candidate := range []int{port, port + 10000} {
		if err := waitPitrTcp(c.ctx, c.address(candidate)); err != nil {
			log, _ := os.ReadFile(filepath.Join(c.root, name+".log"))
			return fmt.Errorf("wait for %s on %s: %w\n%s", name, c.address(candidate), err, log)
		}
	}
	return nil
}

// restartVolume restarts every volume server.
func (c *pitrIntegrationCluster) restartVolume() error {
	for _, volume := range c.volumes {
		c.stopVolume(volume)
		if err := c.startVolume(volume); err != nil {
			log, _ := os.ReadFile(filepath.Join(c.root, volume.name+".log"))
			return fmt.Errorf("%w\n%s", err, log)
		}
	}
	return nil
}

func (c *pitrIntegrationCluster) stopVolume(volume *pitrVolumeServer) {
	stopPitrProcess(volume.cmd)
	volume.cmd = nil
}

func (c *pitrIntegrationCluster) stop() {
	stopPitrProcess(c.filerCmd)
	for _, volume := range c.volumes {
		stopPitrProcess(volume.cmd)
	}
	stopPitrProcess(c.masterCmd)
}

func stopPitrProcess(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
}

func pitrFreeHttpGrpcPort(reserved map[int]struct{}) (int, error) {
	for attempt := 0; attempt < 20; attempt++ {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return 0, err
		}
		port := listener.Addr().(*net.TCPAddr).Port
		_ = listener.Close()
		grpcPort := port + 10000
		if grpcPort > 65535 {
			continue
		}
		if _, exists := reserved[port]; exists {
			continue
		}
		if _, exists := reserved[grpcPort]; exists {
			continue
		}
		if !pitrPortAvailable(grpcPort) {
			continue
		}
		reserved[port] = struct{}{}
		reserved[grpcPort] = struct{}{}
		return port, nil
	}
	return 0, fmt.Errorf("could not select an available HTTP/gRPC port pair")
}

func pitrPortAvailable(port int) bool {
	listener, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return false
	}
	_ = listener.Close()
	return true
}

func waitPitrTcp(ctx context.Context, address string) error {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		connection, err := net.DialTimeout("tcp", address, 250*time.Millisecond)
		if err == nil {
			_ = connection.Close()
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func findWeedBinary() string {
	if configured := os.Getenv("WEED_BINARY"); configured != "" {
		absolute, err := filepath.Abs(configured)
		if err == nil {
			if info, statErr := os.Stat(absolute); statErr == nil && !info.IsDir() {
				return absolute
			}
		}
	}
	if path, err := exec.LookPath("weed"); err == nil {
		return path
	}
	return ""
}

func newPitrShellEnv(t *testing.T, ctx context.Context, cluster *pitrIntegrationCluster) (*shell.CommandEnv, context.CancelFunc) {
	t.Helper()
	masters := cluster.address(cluster.masterPort)
	filerGroup := ""
	env := shell.NewCommandEnv(&shell.ShellOptions{
		Masters:        &masters,
		GrpcDialOption: grpc.WithTransportCredentials(insecure.NewCredentials()),
		FilerAddress:   pb.ServerAddress(cluster.address(cluster.filerPort)),
		FilerGroup:     &filerGroup,
		Directory:      "/",
		ConnectTimeout: 10 * time.Second,
	})
	env.SetNoLock(true)
	shellCtx, shellCancel := context.WithCancel(ctx)
	go env.MasterClient.KeepConnectedToMaster(shellCtx)
	connectCtx, connectCancel := context.WithTimeout(ctx, 20*time.Second)
	env.MasterClient.WaitUntilConnected(connectCtx)
	if env.MasterClient.GetMaster(connectCtx) == "" {
		connectCancel()
		shellCancel()
		t.Fatal("shell did not connect to the disposable master")
	}
	connectCancel()
	waitForPitrHistoryActivation(t, ctx, env)
	return env, shellCancel
}

func runPitrShellCommand(t *testing.T, env *shell.CommandEnv, name string, args ...string) []byte {
	t.Helper()
	output, err := runPitrShellCommandResult(env, name, args...)
	if err != nil {
		t.Fatalf("%s failed: %v\n%s", name, err, output)
	}
	return output
}

func runPitrShellCommandResult(env *shell.CommandEnv, name string, args ...string) ([]byte, error) {
	var output bytes.Buffer
	for _, command := range shell.Commands {
		if command.Name() == name {
			err := command.Do(args, env, &output)
			return output.Bytes(), err
		}
	}
	return nil, fmt.Errorf("shell command %q is not registered", name)
}

func putPitrFile(t *testing.T, cluster *pitrIntegrationCluster, path string, contents []byte) {
	t.Helper()
	status, body, err := pitrHttpRequest(cluster, http.MethodPut, path, contents)
	if err != nil {
		t.Fatalf("PUT %s: %v", path, err)
	}
	if status < 200 || status >= 300 {
		t.Fatalf("PUT %s returned %d: %s", path, status, body)
	}
}

func deletePitrFile(t *testing.T, cluster *pitrIntegrationCluster, path string) {
	t.Helper()
	status, body, err := pitrHttpRequest(cluster, http.MethodDelete, path, nil)
	if err != nil {
		t.Fatalf("DELETE %s: %v", path, err)
	}
	if status < 200 || status >= 300 {
		t.Fatalf("DELETE %s returned %d: %s", path, status, body)
	}
}

func assertPitrFile(t *testing.T, cluster *pitrIntegrationCluster, path, expected string) {
	t.Helper()
	status, body, err := pitrHttpRequest(cluster, http.MethodGet, path, nil)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	if status != http.StatusOK {
		t.Fatalf("GET %s returned %d: %s", path, status, body)
	}
	if string(body) != expected {
		t.Errorf("GET %s returned %q, want %q", path, body, expected)
	}
}

func assertPitrStatus(t *testing.T, cluster *pitrIntegrationCluster, path string, expected int) {
	t.Helper()
	status, body, err := pitrHttpRequest(cluster, http.MethodGet, path, nil)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	if status != expected {
		t.Errorf("GET %s returned %d, want %d: %s", path, status, expected, body)
	}
}

func pitrHttpRequest(cluster *pitrIntegrationCluster, method, path string, body []byte) (int, []byte, error) {
	ctx, cancel := context.WithTimeout(cluster.ctx, 15*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, method, "http://"+cluster.address(cluster.filerPort)+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return 0, nil, err
	}
	defer response.Body.Close()
	responseBody, err := io.ReadAll(response.Body)
	return response.StatusCode, responseBody, err
}

func lookupPitrEntry(t *testing.T, env *shell.CommandEnv, fullPath string) *filer_pb.Entry {
	t.Helper()
	directory, name := util.FullPath(fullPath).DirAndName()
	var entry *filer_pb.Entry
	err := env.WithFilerClient(false, func(client filer_pb.SeaweedFilerClient) error {
		response, err := filer_pb.LookupEntry(context.Background(), client, &filer_pb.LookupDirectoryEntryRequest{
			Directory: directory,
			Name:      name,
		})
		if err != nil {
			return err
		}
		entry = response.Entry
		return nil
	})
	if err != nil {
		t.Fatalf("lookup %s: %v", fullPath, err)
	}
	return entry
}

func pitrBucketsRoot(t *testing.T, env *shell.CommandEnv) string {
	t.Helper()
	var root string
	err := env.WithFilerClient(false, func(client filer_pb.SeaweedFilerClient) error {
		config, err := client.GetFilerConfiguration(context.Background(), &filer_pb.GetFilerConfigurationRequest{})
		if err != nil {
			return err
		}
		root = config.GetDirBuckets()
		if root == "" {
			root = "/buckets"
		}
		return nil
	})
	if err != nil {
		t.Fatalf("read S3 bucket root: %v", err)
	}
	return root
}

func createPitrSymlink(t *testing.T, env *shell.CommandEnv, fullPath string) {
	t.Helper()
	directory, name := util.FullPath(fullPath).DirAndName()
	err := env.WithFilerClient(false, func(client filer_pb.SeaweedFilerClient) error {
		_, err := client.CreateEntry(context.Background(), &filer_pb.CreateEntryRequest{
			Directory: directory,
			OExcl:     true,
			Entry: &filer_pb.Entry{
				Name: name,
				Attributes: &filer_pb.FuseAttributes{
					Mtime:         time.Now().Unix(),
					Crtime:        time.Now().Unix(),
					FileMode:      uint32(0777 | os.ModeSymlink),
					SymlinkTarget: "/target",
				},
			},
		})
		return err
	})
	if err != nil {
		t.Fatalf("create historical symlink %s: %v", fullPath, err)
	}
}

func waitForPitrHistoryActivation(t *testing.T, ctx context.Context, env *shell.CommandEnv) {
	t.Helper()
	deadline, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		var config *filer_pb.GetFilerConfigurationResponse
		err := env.WithFilerClient(false, func(client filer_pb.SeaweedFilerClient) error {
			var err error
			config, err = client.GetFilerConfiguration(deadline, &filer_pb.GetFilerConfigurationRequest{})
			return err
		})
		if err == nil && config.GetDeletionRetentionNs() > 0 && config.GetRecoveryHistoryStartNs() > 0 {
			return
		}
		select {
		case <-deadline.Done():
			t.Fatalf("filer did not activate retained history: %v", err)
		case <-ticker.C:
		}
	}
}

func pitrPlanContainsPath(paths []struct {
	Path        string `json:"path"`
	TargetState string `json:"target_state"`
}, expected string) bool {
	for _, item := range paths {
		if item.Path == expected {
			return true
		}
	}
	return false
}

func pitrHasSkippedBucket(buckets []struct {
	Bucket string `json:"bucket"`
	Reason string `json:"reason"`
}, expected string) bool {
	for _, bucket := range buckets {
		if bucket.Bucket == expected {
			return true
		}
	}
	return false
}

func containsString(values []string, expected string) bool {
	for _, value := range values {
		if value == expected {
			return true
		}
	}
	return false
}
