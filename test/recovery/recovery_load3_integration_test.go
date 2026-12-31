package recovery

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	mrand "math/rand"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/seaweedfs/seaweedfs/weed/filer"
	"github.com/seaweedfs/seaweedfs/weed/pb"
	"github.com/seaweedfs/seaweedfs/weed/shell"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

type load3Node struct {
	name string
	port int
	cmd  *exec.Cmd
}

type load3Cluster struct {
	ctx     context.Context
	weed    string
	root    string
	retain  string
	masters []*load3Node
	volumes []*load3Node
	filers  []*load3Node
	logf    func(string, ...any)
}

func (c *load3Cluster) addr(n *load3Node) string { return "127.0.0.1:" + strconv.Itoa(n.port) }

func (c *load3Cluster) list(nodes []*load3Node) string {
	var out []string
	for _, n := range nodes {
		out = append(out, c.addr(n))
	}
	return strings.Join(out, ",")
}

func (c *load3Cluster) start(n *load3Node, args []string) error {
	logFile, err := os.OpenFile(filepath.Join(c.root, n.name+".log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return err
	}
	defer logFile.Close()
	cmd := exec.CommandContext(c.ctx, c.weed, args...)
	cmd.Dir = c.root
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	if err := cmd.Start(); err != nil {
		return err
	}
	n.cmd = cmd
	return nil
}

func (c *load3Cluster) wait(n *load3Node) error {
	ctx, cancel := context.WithTimeout(c.ctx, 60*time.Second)
	defer cancel()
	for _, p := range []int{n.port, n.port + 10000} {
		if err := waitPitrTcp(ctx, "127.0.0.1:"+strconv.Itoa(p)); err != nil {
			return fmt.Errorf("wait %s:%d: %w", n.name, p, err)
		}
	}
	return nil
}

func (c *load3Cluster) startMaster(n *load3Node) error {
	dir := filepath.Join(c.root, n.name)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	return c.start(n, []string{"master", "-port", strconv.Itoa(n.port), "-mdir", dir, "-ip", "127.0.0.1",
		"-peers", c.list(c.masters), "-volumeSizeLimitMB", "32", "-defaultReplication", "001",
		"-deletionRetention", c.retain, "-garbageThreshold", "0"})
}

func (c *load3Cluster) startVolume(n *load3Node) error {
	dir := filepath.Join(c.root, n.name)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	if err := c.start(n, []string{"volume", "-port", strconv.Itoa(n.port), "-dir", dir, "-max", "100",
		"-master", c.list(c.masters), "-ip", "127.0.0.1"}); err != nil {
		return err
	}
	return c.wait(n)
}

func (c *load3Cluster) startFiler(n *load3Node) error {
	dir := filepath.Join(c.root, n.name)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	if err := c.start(n, []string{"filer", "-port", strconv.Itoa(n.port), "-master", c.list(c.masters),
		"-ip", "127.0.0.1", "-defaultStoreDir", dir}); err != nil {
		return err
	}
	return c.wait(n)
}

func (c *load3Cluster) stopAll() {
	for _, group := range [][]*load3Node{c.filers, c.volumes, c.masters} {
		for _, n := range group {
			stopPitrProcess(n.cmd)
			n.cmd = nil
		}
	}
}

// leader asks every running master for the current raft leader.
func (c *load3Cluster) leader() string {
	for _, m := range c.masters {
		if m.cmd == nil {
			continue
		}
		resp, err := httpClient.Get("http://" + c.addr(m) + "/cluster/status")
		if err != nil {
			continue
		}
		var status struct {
			Leader string `json:"Leader"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&status)
		resp.Body.Close()
		if status.Leader != "" {
			return pb.ServerAddress(status.Leader).ToHttpAddress()
		}
	}
	return ""
}

var httpClient = &http.Client{Timeout: 20 * time.Second}

func load3Request(ctx context.Context, method, url string, body []byte) (int, []byte, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, method, url, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	return resp.StatusCode, data, err
}

func sha(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

type load3Failure struct {
	at  time.Time
	op  string
	err string
}

type load3Stats struct {
	mu        sync.Mutex
	puts      int64
	deletes   int64
	latencies []time.Duration
	failures  []load3Failure
}

func (s *load3Stats) fail(op string, err string) {
	s.mu.Lock()
	s.failures = append(s.failures, load3Failure{at: time.Now(), op: op, err: err})
	s.mu.Unlock()
}

func newLoad3Shell(t *testing.T, ctx context.Context, c *load3Cluster, filerNode *load3Node) (*shell.CommandEnv, context.CancelFunc) {
	t.Helper()
	masters := c.list(c.masters)
	group := ""
	env := shell.NewCommandEnv(&shell.ShellOptions{
		Masters:        &masters,
		GrpcDialOption: grpc.WithTransportCredentials(insecure.NewCredentials()),
		FilerAddress:   pb.ServerAddress(c.addr(filerNode)),
		FilerGroup:     &group,
		Directory:      "/",
		ConnectTimeout: 10 * time.Second,
	})
	env.SetNoLock(true)
	shellCtx, cancel := context.WithCancel(ctx)
	go env.MasterClient.KeepConnectedToMaster(shellCtx)
	connectCtx, connectCancel := context.WithTimeout(ctx, 60*time.Second)
	defer connectCancel()
	env.MasterClient.WaitUntilConnected(connectCtx)
	if env.MasterClient.GetMaster(connectCtx) == "" {
		cancel()
		t.Fatal("shell did not connect to masters")
	}
	waitForPitrHistoryActivation(t, ctx, env)
	return env, cancel
}

// load3MarkerCount counts marker occurrences in the volume .dat files.
func load3MarkerCount(c *load3Cluster, marker []byte) (int, []string, error) {
	total := 0
	var hits []string
	for _, v := range c.volumes {
		err := filepath.WalkDir(filepath.Join(c.root, v.name), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".dat") {
				return err
			}
			data, err := os.ReadFile(path)
			if err != nil {
				if os.IsNotExist(err) {
					return nil
				}
				return err
			}
			if n := bytes.Count(data, marker); n > 0 {
				total += n
				hits = append(hits, fmt.Sprintf("%s x%d", strings.TrimPrefix(path, c.root+"/"), n))
			}
			return nil
		})
		if err != nil {
			return 0, nil, err
		}
	}
	return total, hits, nil
}

// load3ReadDeleted returns how many volume servers still serve the deleted
// probe needle with the original payload.
func load3ReadDeleted(ctx context.Context, c *load3Cluster, fid, wantSha string) (int, []string) {
	served := 0
	var detail []string
	for _, v := range c.volumes {
		status, body, err := load3Request(ctx, http.MethodGet, "http://"+c.addr(v)+"/"+fid+"?readDeleted=true", nil)
		ok := err == nil && status == http.StatusOK && sha(body) == wantSha
		if ok {
			served++
		}
		detail = append(detail, fmt.Sprintf("%s=%d(%v)", v.name, status, ok))
	}
	return served, detail
}

func load3Allocated(root string) int64 {
	var total int64
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		if st, ok := info.Sys().(*syscall.Stat_t); ok {
			total += st.Blocks * 512
		}
		return nil
	})
	return total
}

func load3Free(root string) uint64 {
	var st syscall.Statfs_t
	if err := syscall.Statfs(root, &st); err != nil {
		return 0
	}
	return st.Bavail * uint64(st.Bsize)
}

// TestRecoveryLoad3x3x3 is a long-running deletion-retention load test on a local
// cluster of 3 masters, 3 volume servers and 3 filers, started from the weed
// binary (WEED_BINARY, or weed on PATH). Under concurrent puts and deletes it
// restores a deleted probe through one filer and verifies it through another,
// vacuums, restarts volume servers, a filer and the master leader, then checks
// that the probe is reclaimed once retention expires and that live data is intact.
//
// It is skipped unless RECOVERY_LOAD3=1. Other settings:
//
//	LOAD3_RETENTION  -master.deletionRetention, e.g. 1h (required)
//	LOAD3_ROOT       parent directory of the cluster data; progress.log goes there
//	LOAD3_KEEP=1     keep the cluster data after a passing run
//
// Example:
//
//	RECOVERY_LOAD3=1 LOAD3_RETENTION=1h LOAD3_ROOT=/data/load3 \
//	  go test ./test/recovery -run TestRecoveryLoad3x3x3 -timeout 0 -v
func TestRecoveryLoad3x3x3(t *testing.T) {
	if os.Getenv("RECOVERY_LOAD3") != "1" {
		t.Skip("set RECOVERY_LOAD3=1")
	}
	weed := findWeedBinary()
	if weed == "" {
		t.Fatal("WEED_BINARY not set")
	}
	retention, err := time.ParseDuration(os.Getenv("LOAD3_RETENTION"))
	if err != nil {
		t.Fatalf("LOAD3_RETENTION: %v", err)
	}
	root, err := os.MkdirTemp(os.Getenv("LOAD3_ROOT"), "load3-")
	if err != nil {
		t.Fatal(err)
	}
	keepData := os.Getenv("LOAD3_KEEP") == "1"
	defer func() {
		if !keepData && !t.Failed() {
			os.RemoveAll(root)
		}
	}()
	progress, err := os.Create(filepath.Join(os.Getenv("LOAD3_ROOT"), "progress.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer progress.Close()
	var progressMu sync.Mutex
	begin := time.Now()
	logf := func(format string, args ...any) {
		progressMu.Lock()
		defer progressMu.Unlock()
		fmt.Fprintf(progress, "[%7.1fs] %s\n", time.Since(begin).Seconds(), fmt.Sprintf(format, args...))
		progress.Sync()
	}

	ctx, cancel := context.WithTimeout(context.Background(), retention+30*time.Minute)
	defer cancel()
	if err := os.WriteFile(filepath.Join(root, "security.toml"), []byte("# load test\n"), 0600); err != nil {
		t.Fatal(err)
	}
	reserved := make(map[int]struct{})
	newNodes := func(prefix string) []*load3Node {
		var nodes []*load3Node
		for i := 0; i < 3; i++ {
			port, err := pitrFreeHttpGrpcPort(reserved)
			if err != nil {
				t.Fatal(err)
			}
			nodes = append(nodes, &load3Node{name: fmt.Sprintf("%s%d", prefix, i), port: port})
		}
		return nodes
	}
	c := &load3Cluster{ctx: ctx, weed: weed, root: root, retain: retention.String(), logf: logf,
		masters: newNodes("master"), volumes: newNodes("volume"), filers: newNodes("filer")}
	defer c.stopAll()
	for _, m := range c.masters {
		if err := c.startMaster(m); err != nil {
			t.Fatal(err)
		}
	}
	for _, m := range c.masters {
		if err := c.wait(m); err != nil {
			t.Fatal(err)
		}
	}
	for deadline := time.Now().Add(60 * time.Second); c.leader() == ""; {
		if time.Now().After(deadline) {
			t.Fatal("no master leader elected")
		}
		time.Sleep(500 * time.Millisecond)
	}
	logf("masters up, leader %s", c.leader())
	for _, v := range c.volumes {
		if err := c.startVolume(v); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(2 * time.Second)
	for _, f := range c.filers {
		if err := c.startFiler(f); err != nil {
			t.Fatal(err)
		}
	}
	logf("cluster up: masters %s volumes %s filers %s root %s", c.list(c.masters), c.list(c.volumes), c.list(c.filers), root)

	var envs []*shell.CommandEnv
	for _, f := range c.filers {
		env, envCancel := newLoad3Shell(t, ctx, c, f)
		defer envCancel()
		envs = append(envs, env)
	}
	runPitrShellCommand(t, envs[0], "fs.mkdir", "/load")
	runPitrShellCommand(t, envs[0], "fs.mkdir", "/recovery")
	time.Sleep(3 * time.Second)

	filerURL := func(i int, path string) string { return "http://" + c.addr(c.filers[i]) + path }
	waitContent := func(i int, path string, wantSha string, timeout time.Duration) error {
		deadline := time.Now().Add(timeout)
		for {
			status, body, err := load3Request(ctx, http.MethodGet, filerURL(i, path), nil)
			if err == nil && wantSha == "" && status == http.StatusNotFound {
				return nil
			}
			if err == nil && wantSha != "" && status == http.StatusOK && sha(body) == wantSha {
				return nil
			}
			if time.Now().After(deadline) {
				got := ""
				if status == http.StatusOK {
					got = sha(body)
				}
				return fmt.Errorf("filer%d %s: status=%d sha=%s err=%v want sha=%q", i, path, status, got, err, wantSha)
			}
			time.Sleep(500 * time.Millisecond)
		}
	}

	// Probe: written through filer0, deleted through filer1.
	probe := make([]byte, 1<<20)
	if _, err := rand.Read(probe); err != nil {
		t.Fatal(err)
	}
	probeSha := sha(probe)
	marker := append([]byte(nil), probe[512<<10:512<<10+64]...)
	const probePath = "/load/probe/probe.bin"
	if status, body, err := load3Request(ctx, http.MethodPut, filerURL(0, probePath), probe); err != nil || status >= 300 {
		t.Fatalf("PUT probe: %d %v %s", status, err, body)
	}
	for i := range c.filers {
		if err := waitContent(i, probePath, probeSha, 60*time.Second); err != nil {
			t.Fatal(err)
		}
	}
	probeEntry := lookupPitrEntry(t, envs[0], probePath)
	if len(probeEntry.GetChunks()) != 1 {
		t.Fatalf("probe has %d chunks, want 1", len(probeEntry.GetChunks()))
	}
	probeFid := probeEntry.GetChunks()[0].GetFileIdString()
	since := time.Now().UTC().Format(time.RFC3339Nano)
	time.Sleep(10 * time.Millisecond)
	if status, body, err := load3Request(ctx, http.MethodDelete, filerURL(1, probePath), nil); err != nil || status >= 300 {
		t.Fatalf("DELETE probe via filer1: %d %v %s", status, err, body)
	}
	deletedAt := time.Now()
	time.Sleep(10 * time.Millisecond)
	until := time.Now().UTC().Format(time.RFC3339Nano)
	for i := range c.filers {
		if err := waitContent(i, probePath, "", 60*time.Second); err != nil {
			t.Fatal(err)
		}
	}
	logf("probe %s (%s) put via filer0, deleted via filer1 at %s (sha %s)", probePath, probeFid, deletedAt.UTC().Format(time.RFC3339Nano), probeSha[:16])
	restores := 0
	checkRetained := func(label string) {
		served, detail := load3ReadDeleted(ctx, c, probeFid, probeSha)
		count, hits, err := load3MarkerCount(c, marker)
		if err != nil || served < 2 || count < 2+2*restores {
			t.Errorf("%s: probe not retained: readDeleted %d %v, marker %d (want >= %d) %v %v", label, served, detail, count, 2+2*restores, hits, err)
			return
		}
		logf("%s: probe retained: readDeleted served by %d replicas %v; marker x%d %v", label, served, detail, count, hits)
	}

	// Load workers: each pinned to one filer and its own key space.
	const workers = 6
	const keysPerWorker = 100
	stats := &load3Stats{}
	var gate sync.RWMutex
	filerGates := []*sync.RWMutex{{}, {}, {}}
	expected := make([]map[string]string, workers)
	loadCtx, stopLoad := context.WithCancel(ctx)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		expected[w] = make(map[string]string)
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			rng := mrand.New(mrand.NewSource(int64(w) + time.Now().UnixNano()))
			fi := w % 3
			payload := make([]byte, 32<<10)
			for loadCtx.Err() == nil {
				key := fmt.Sprintf("/load/w%d/f%03d", w, rng.Intn(keysPerWorker))
				_, exists := expected[w][key]
				doDelete := exists && rng.Intn(3) == 0
				var data []byte
				if !doDelete {
					rand.Read(payload)
					data = append([]byte(nil), payload...)
				}
				gate.RLock()
				filerGates[fi].RLock()
				for attempt := 0; loadCtx.Err() == nil; attempt++ {
					start := time.Now()
					var status int
					var body []byte
					var err error
					if doDelete {
						status, body, err = load3Request(loadCtx, http.MethodDelete, filerURL(fi, key), nil)
					} else {
						status, body, err = load3Request(loadCtx, http.MethodPut, filerURL(fi, key), data)
					}
					elapsed := time.Since(start)
					if err == nil && status < 300 {
						stats.mu.Lock()
						if doDelete {
							stats.deletes++
						} else {
							stats.puts++
						}
						stats.latencies = append(stats.latencies, elapsed)
						stats.mu.Unlock()
						if doDelete {
							delete(expected[w], key)
						} else {
							expected[w][key] = sha(data)
						}
						break
					}
					if loadCtx.Err() != nil {
						break
					}
					op := "PUT"
					if doDelete {
						op = "DELETE"
					}
					msg := fmt.Sprintf("status=%d err=%v body=%.200s", status, err, body)
					stats.fail(fmt.Sprintf("%s filer%d %s attempt %d", op, fi, key, attempt), msg)
					logf("FAIL %s filer%d %s: %s", op, fi, key, msg)
					time.Sleep(time.Second)
				}
				filerGates[fi].RUnlock()
				gate.RUnlock()
				select {
				case <-loadCtx.Done():
				case <-time.After(300 * time.Millisecond):
				}
			}
		}(w)
	}

	var peakAlloc atomic.Int64
	samplerCtx, stopSampler := context.WithCancel(ctx)
	defer stopSampler()
	go func() {
		for {
			alloc := load3Allocated(root)
			if alloc > peakAlloc.Load() {
				peakAlloc.Store(alloc)
			}
			free := load3Free(root)
			stats.mu.Lock()
			puts, deletes, failures := stats.puts, stats.deletes, len(stats.failures)
			stats.mu.Unlock()
			logf("sample: allocated %.2f GiB, free %.1f GiB, puts %d deletes %d failures %d",
				float64(alloc)/(1<<30), float64(free)/(1<<30), puts, deletes, failures)
			if free < 20<<30 {
				logf("free space guard tripped")
				cancel()
				return
			}
			select {
			case <-samplerCtx.Done():
				return
			case <-time.After(time.Minute):
			}
		}
	}()

	restoreCheck := func(label string, via int, verifyVia int) {
		env := envs[via]
		list := listRecoveryEvents(t, env, "/load/probe", since, until)
		eventID := recoveryEventFor(t, list, probePath, "delete")
		dest := fmt.Sprintf("/recovery/%s.bin", label)
		output := runPitrShellCommand(t, env, "fs.recovery.restore", "-path", "/load/probe", "-since", since,
			"-until", until, "-event", eventID, "-to", dest)
		var result struct {
			Status          string `json:"status"`
			PayloadVerified bool   `json:"payload_verified"`
		}
		if err := json.Unmarshal(output, &result); err != nil || result.Status != "restored" || !result.PayloadVerified {
			t.Errorf("%s restore via filer%d: %v %s", label, via, err, output)
			return
		}
		if err := waitContent(verifyVia, dest, probeSha, 60*time.Second); err != nil {
			t.Errorf("%s restore content: %v", label, err)
			return
		}
		restores++
		logf("%s: listed and restored via filer%d, sha256 verified via filer%d", label, via, verifyVia)
	}
	listAll := func(label string, expectFail map[int]bool) {
		for i, env := range envs {
			output, err := runPitrShellCommandResult(env, "fs.recovery.list", "-path", "/load/probe", "-since", since, "-until", until)
			if expectFail[i] {
				if err == nil || !strings.Contains(strings.ToLower(err.Error()), "incomplete") {
					t.Errorf("%s: list via filer%d should fail closed, got err=%v output=%s", label, i, err, output)
				} else {
					logf("%s: list via filer%d failed closed as expected: %v", label, i, err)
				}
				continue
			}
			if err != nil {
				t.Errorf("%s: list via filer%d: %v", label, i, err)
				continue
			}
			var list recoveryIntegrationList
			if err := json.Unmarshal(output, &list); err != nil {
				t.Errorf("%s: decode list via filer%d: %v", label, i, err)
				continue
			}
			found := false
			for _, e := range list.Events {
				if e.Source == probePath && e.Action == "delete" {
					found = true
				}
			}
			if !found {
				t.Errorf("%s: list via filer%d is missing the probe delete: %s", label, i, output)
				continue
			}
			logf("%s: list via filer%d found the probe delete (%d events, scope %s)", label, i, len(list.Events), list.Coverage.Scope)
		}
	}
	vacuum := func(label string) {
		start := time.Now()
		var lastErr error
		for attempt := 0; attempt < 5; attempt++ {
			for _, env := range envs {
				output, err := runPitrShellCommandResult(env, "volume.vacuum", "-garbageThreshold=0")
				if err == nil {
					logf("vacuum (%s) took %s", label, time.Since(start).Round(time.Millisecond))
					return
				}
				lastErr = fmt.Errorf("%v: %s", err, output)
			}
			time.Sleep(5 * time.Second)
		}
		t.Errorf("vacuum (%s) failed: %v", label, lastErr)
	}

	// Let the metadata log flush, then make sure every filer sees the delete.
	time.Sleep(filer.LogFlushInterval + 5*time.Second)
	listAll("initial", nil)

	vacuumEvery := min(5*time.Minute, retention/6)
	type step struct {
		at   time.Duration
		name string
		run  func()
	}
	filer2Restarted := false
	steps := []step{
		{retention * 15 / 100, "rolling volume restart", func() {
			gate.Lock()
			for _, v := range c.volumes {
				stopPitrProcess(v.cmd)
				v.cmd = nil
				if err := c.startVolume(v); err != nil {
					t.Errorf("restart %s: %v", v.name, err)
				}
				time.Sleep(3 * time.Second)
			}
			time.Sleep(5 * time.Second)
			gate.Unlock()
			logf("rolling volume restart done")
		}},
		{retention * 25 / 100, "early restore", func() {
			checkRetained("early")
			restoreCheck("early-via-filer2", 2, 0)
		}},
		{retention * 30 / 100, "master leader failover", func() {
			old := c.leader()
			var victim *load3Node
			for _, m := range c.masters {
				if c.addr(m) == old {
					victim = m
				}
			}
			if victim == nil {
				t.Errorf("leader %q not found", old)
				return
			}
			stopPitrProcess(victim.cmd)
			victim.cmd = nil
			killed := time.Now()
			for c.leader() == "" || c.leader() == old {
				if time.Since(killed) > 2*time.Minute {
					t.Errorf("no new leader after killing %s", old)
					break
				}
				time.Sleep(500 * time.Millisecond)
			}
			logf("killed leader %s, new leader %s after %s", old, c.leader(), time.Since(killed).Round(time.Millisecond))
			time.Sleep(30 * time.Second)
			if err := c.startMaster(victim); err != nil {
				t.Errorf("restart %s: %v", victim.name, err)
			}
			if err := c.wait(victim); err != nil {
				t.Errorf("wait %s: %v", victim.name, err)
			}
			logf("restarted %s; leader %s", victim.name, c.leader())
		}},
		{retention * 45 / 100, "filer2 restart", func() {
			filerGates[2].Lock()
			stopPitrProcess(c.filers[2].cmd)
			c.filers[2].cmd = nil
			time.Sleep(5 * time.Second)
			if err := c.startFiler(c.filers[2]); err != nil {
				t.Errorf("restart filer2: %v", err)
			}
			filerGates[2].Unlock()
			waitForPitrHistoryActivation(t, ctx, envs[2])
			filer2Restarted = true
			logf("filer2 restarted")
		}},
		{retention * 85 / 100, "late restore", func() {
			checkRetained("late")
			listAll("late", map[int]bool{2: filer2Restarted})
			restoreCheck("late-via-filer0", 0, 2)
			restoreCheck("late-via-filer1", 1, 0)
		}},
	}
	nextVacuum := time.Now().Add(vacuumEvery)
	vacuums := 0
	for _, s := range steps {
		for time.Since(deletedAt) < s.at && ctx.Err() == nil {
			if time.Now().After(nextVacuum) {
				vacuum(fmt.Sprintf("periodic #%d", vacuums+1))
				vacuums++
				nextVacuum = time.Now().Add(vacuumEvery)
			}
			time.Sleep(time.Second)
		}
		if ctx.Err() != nil {
			t.Fatalf("context ended before %s: %v", s.name, ctx.Err())
		}
		logf("step: %s", s.name)
		s.run()
	}
	for time.Since(deletedAt) < retention+2*time.Minute && ctx.Err() == nil {
		if time.Now().After(nextVacuum) {
			vacuum(fmt.Sprintf("periodic #%d", vacuums+1))
			vacuums++
			nextVacuum = time.Now().Add(vacuumEvery)
		}
		time.Sleep(time.Second)
	}

	// Expiry: the probe must be reclaimed from every replica.
	logf("retention expired for probe; forcing vacuum")
	expiredAt := time.Now()
	reclaimed := false
	for attempt := 0; attempt < 10 && ctx.Err() == nil; attempt++ {
		vacuum(fmt.Sprintf("expiry #%d", attempt+1))
		vacuums++
		served, detail := load3ReadDeleted(ctx, c, probeFid, probeSha)
		count, hits, err := load3MarkerCount(c, marker)
		if err != nil {
			t.Errorf("scan for probe marker: %v", err)
			break
		}
		if served == 0 && count == 2*restores {
			reclaimed = true
			logf("probe reclaimed from all replicas %s after expiry vacuum start: readDeleted %v; marker x%d only in the %d restored copies %v",
				time.Since(expiredAt).Round(time.Second), detail, count, restores, hits)
			break
		}
		logf("probe not yet reclaimed: readDeleted %v; marker x%d (restored copies account for %d) %v", detail, count, 2*restores, hits)
		time.Sleep(time.Minute)
	}
	if !reclaimed {
		t.Errorf("probe was not reclaimed after expiry")
	}
	if output, err := runPitrShellCommandResult(envs[0], "fs.recovery.list", "-path", "/load/probe", "-since", since, "-until", until); err == nil {
		t.Errorf("list after expiry should fail closed: %s", output)
	} else {
		logf("list after expiry failed closed: %v", err)
	}

	stopLoad()
	wg.Wait()
	stopSampler()

	// Live data must match through every filer.
	mismatches := 0
	checked := 0
	for w := 0; w < workers; w++ {
		for k := 0; k < keysPerWorker; k++ {
			key := fmt.Sprintf("/load/w%d/f%03d", w, k)
			want := expected[w][key]
			for i := range c.filers {
				checked++
				if err := waitContent(i, key, want, 60*time.Second); err != nil {
					mismatches++
					t.Errorf("live data: %v", err)
				}
			}
		}
	}
	logf("live data verified: %d checks, %d mismatches", checked, mismatches)

	stats.mu.Lock()
	defer stats.mu.Unlock()
	sort.Slice(stats.latencies, func(i, j int) bool { return stats.latencies[i] < stats.latencies[j] })
	pct := func(p float64) time.Duration {
		if len(stats.latencies) == 0 {
			return 0
		}
		return stats.latencies[int(float64(len(stats.latencies)-1)*p)]
	}
	logf("SUMMARY retention=%s duration=%s puts=%d deletes=%d failures=%d vacuums=%d peakAllocated=%.2fGiB p50=%s p99=%s max=%s",
		retention, time.Since(begin).Round(time.Second), stats.puts, stats.deletes, len(stats.failures), vacuums,
		float64(peakAlloc.Load())/(1<<30), pct(0.5), pct(0.99), pct(1))
	for _, f := range stats.failures {
		logf("failure at %s: %s: %s", f.at.Format(time.RFC3339), f.op, f.err)
	}
}
