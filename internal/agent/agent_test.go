package agent

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func createTestRunnerTarGz(t *testing.T, scriptBody string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gzw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gzw)

	content := []byte(scriptBody)
	hdr := &tar.Header{
		Name: "run.sh",
		Mode: 0o755,
		Size: int64(len(content)),
	}
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gzw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestAgent_EndToEndJITExecutionWithFakeRunnerScript(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX fake run.sh E2E test runs on Unix")
	}

	tmp := t.TempDir()
	markerFile := filepath.Join(tmp, "job-ran.txt")

	// Fake actions/runner run.sh script that verifies:
	// 1. --jitconfig <encoded> and --disableupdate flags are passed
	// 2. Per-slot cache env vars & shared RUNNER_TOOL_CACHE are set
	// 3. GH_SR_AGENT_TOKEN is NOT leaked
	// 4. Writes a temp file inside _temp so we can verify post-job cleanup
	fakeScript := fmt.Sprintf(`#!/bin/sh
set -e
printf "ARGS=%%s\n" "$*" > %q
printf "GOCACHE=%%s\n" "$GOCACHE" >> %q
printf "PIP_CACHE_DIR=%%s\n" "$PIP_CACHE_DIR" >> %q
printf "CARGO_TARGET_DIR=%%s\n" "$CARGO_TARGET_DIR" >> %q
printf "BUNDLE_PATH=%%s\n" "$BUNDLE_PATH" >> %q
printf "RUNNER_TOOL_CACHE=%%s\n" "$RUNNER_TOOL_CACHE" >> %q
printf "AGENT_TOKEN=%%s\n" "${GH_SR_AGENT_TOKEN:-}" >> %q
printf "LEASE_CUSTOM=%%s\n" "${LEASE_CUSTOM:-}" >> %q
mkdir -p _temp
echo "scratch" > _temp/leftover.tmp
exit 0
`, markerFile, markerFile, markerFile, markerFile, markerFile, markerFile, markerFile, markerFile)

	archiveBytes := createTestRunnerTarGz(t, fakeScript)
	var downloadHits atomic.Int32
	archiveSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		downloadHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(archiveBytes)
	}))
	defer archiveSrv.Close()

	var (
		mu             sync.Mutex
		heartbeats     []HeartbeatRequest
		leaseUpdates   []LeaseUpdateRequest
		leaseIssued    bool
		completedCh    = make(chan struct{})
		completedOnce  sync.Once
		expectedBearer = "Bearer test-node-secret"
	)

	cpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != expectedBearer {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/nodes/api/v1/heartbeats":
			var req HeartbeatRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			mu.Lock()
			heartbeats = append(heartbeats, req)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(HeartbeatResponse{
				NodeID:              7,
				Status:              "online",
				PollIntervalSeconds: 1,
				TargetRunnerVersion: "2.330.0",
			})

		case r.Method == http.MethodPost && r.URL.Path == "/nodes/api/v1/leases":
			var req LeaseRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			mu.Lock()
			if leaseIssued || req.AvailableSlots < 1 {
				mu.Unlock()
				w.WriteHeader(http.StatusNoContent)
				return
			}
			leaseIssued = true
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(Lease{
				LeaseID:          42,
				GitHubJobID:      999,
				RepoKey:          "baizhiheizi/ohmyxin",
				WorkflowName:     "CI",
				JobName:          "test",
				RunnerName:       "x1-jit-42",
				EncodedJITConfig: "BASE64_JIT_PAYLOAD",
				Labels:           []string{"self-hosted", "Linux", "X64", "ci"},
				SlotIndex:        1,
				Env:              map[string]string{"LEASE_CUSTOM": "hello-railyard"},
			})

		case r.Method == http.MethodPatch && r.URL.Path == "/nodes/api/v1/leases/42":
			var upd LeaseUpdateRequest
			if err := json.NewDecoder(r.Body).Decode(&upd); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			mu.Lock()
			leaseUpdates = append(leaseUpdates, upd)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(LeaseUpdateResponse{LeaseID: 42, Status: upd.Status})
			if upd.Status == "completed" || upd.Status == "failed" {
				completedOnce.Do(func() { close(completedCh) })
			}

		default:
			http.NotFound(w, r)
		}
	}))
	defer cpSrv.Close()

	t.Setenv(EnvVarAgentToken, "test-node-secret")
	cfg := &Config{
		ControlPlaneURL:     cpSrv.URL,
		Labels:              []string{"self-hosted", "Linux", "X64", "ci"},
		MaxSlots:            2,
		PollIntervalSeconds: 1,
		WorkRoot:            filepath.Join(tmp, "work"),
		RunnerCacheDir:      filepath.Join(tmp, "runner-cache"),
		ToolCacheDir:        filepath.Join(tmp, "toolcache"),
		OS:                  runtime.GOOS,
		Arch:                runtime.GOARCH,
	}

	cache := NewRunnerCache(cfg.RunnerCacheDir, cfg.OS, cfg.Arch)
	cache.ArchiveURLFunc = func(version, goOS, arch string) string {
		return archiveSrv.URL + "/actions-runner-" + version + ".tar.gz"
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	client := NewClient(cfg.ControlPlaneURL, "test-node-secret", "1.0.0-test", cpSrv.Client())
	ag, err := New(Options{
		Config:       cfg,
		Client:       client,
		Cache:        cache,
		Logger:       logger,
		AgentVersion: "1.0.0-test",
		BaseBackoff:  10 * time.Millisecond,
		MaxBackoff:   50 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- ag.Run(ctx)
	}()

	select {
	case <-completedCh:
		cancel()
	case <-time.After(10 * time.Second):
		cancel()
		t.Fatal("timed out waiting for JIT lease completion")
	}

	if err := <-done; err != nil {
		t.Fatalf("ag.Run returned error: %v", err)
	}

	// Verify heartbeat wire contract.
	mu.Lock()
	defer mu.Unlock()
	if len(heartbeats) == 0 {
		t.Fatal("expected at least one heartbeat")
	}
	hb := heartbeats[0]
	if hb.OS != WireOS(runtime.GOOS) || hb.Arch != WireArch(runtime.GOARCH) {
		t.Errorf("heartbeat os/arch = %s/%s", hb.OS, hb.Arch)
	}
	if hb.MaxSlots != 2 || hb.AgentVersion != "1.0.0-test" {
		t.Errorf("heartbeat metadata unexpected: %+v", hb)
	}
	if hb.Metrics.CPUCores < 1 {
		t.Errorf("heartbeat metrics.cpu_cores = %d, want >= 1", hb.Metrics.CPUCores)
	}

	// Verify lease status lifecycle: running -> completed (exit_code=0, error=nil).
	if len(leaseUpdates) != 2 {
		t.Fatalf("expected 2 lease updates (running, completed), got %d: %+v", len(leaseUpdates), leaseUpdates)
	}
	if leaseUpdates[0].Status != "running" {
		t.Errorf("first lease update status = %q, want running", leaseUpdates[0].Status)
	}
	if leaseUpdates[1].Status != "completed" || leaseUpdates[1].ExitCode == nil || *leaseUpdates[1].ExitCode != 0 || leaseUpdates[1].Error != nil {
		t.Errorf("second lease update unexpected: %+v", leaseUpdates[1])
	}

	// Verify fake runner script observed exact flags, isolated caches, and no secret leak.
	markerBytes, err := os.ReadFile(markerFile)
	if err != nil {
		t.Fatalf("reading marker file: %v", err)
	}
	marker := string(markerBytes)
	for _, want := range []string{
		"ARGS=--jitconfig BASE64_JIT_PAYLOAD --disableupdate",
		"GOCACHE=" + filepath.Join(cfg.WorkRoot, "slots", "slot-1", "cache", "go-build"),
		"PIP_CACHE_DIR=" + filepath.Join(cfg.WorkRoot, "slots", "slot-1", "cache", "pip"),
		"CARGO_TARGET_DIR=" + filepath.Join(cfg.WorkRoot, "slots", "slot-1", "cache", "cargo-target"),
		"BUNDLE_PATH=" + filepath.Join(cfg.WorkRoot, "slots", "slot-1", "cache", "bundle"),
		"RUNNER_TOOL_CACHE=" + cfg.ToolCacheDir,
		"AGENT_TOKEN=\n",
		"LEASE_CUSTOM=hello-railyard",
	} {
		if !strings.Contains(marker, want) {
			t.Errorf("fake runner output missing %q;\ngot:\n%s", want, marker)
		}
	}

	// Verify _temp was cleaned after the job finished.
	tempLeftover := filepath.Join(cfg.WorkRoot, "slots", "slot-1", "runner", "_temp", "leftover.tmp")
	if _, err := os.Stat(tempLeftover); !os.IsNotExist(err) {
		t.Errorf("expected _temp/leftover.tmp to be cleaned post-job, stat err=%v", err)
	}

	// Verify archive was cached under runner-cache and downloaded once.
	if got := downloadHits.Load(); got != 1 {
		t.Errorf("archive download count = %d, want 1", got)
	}
	if _, err := os.Stat(cache.ArchivePath("2.330.0")); err != nil {
		t.Errorf("cached archive missing: %v", err)
	}
}

func TestAgent_FailedRunnerReportsExitCodeAndError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX fake run.sh test runs on Unix")
	}

	tmp := t.TempDir()
	archiveBytes := createTestRunnerTarGz(t, "#!/bin/sh\necho 'boom' >&2\nexit 42\n")
	archiveSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(archiveBytes)
	}))
	defer archiveSrv.Close()

	var (
		mu         sync.Mutex
		updates    []LeaseUpdateRequest
		issued     bool
		finishedCh = make(chan struct{})
		finishOnce sync.Once
	)
	cpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/nodes/api/v1/heartbeats":
			_ = json.NewEncoder(w).Encode(HeartbeatResponse{NodeID: 1, Status: "online", PollIntervalSeconds: 1, TargetRunnerVersion: "2.330.0"})
		case r.URL.Path == "/nodes/api/v1/leases":
			mu.Lock()
			if issued {
				mu.Unlock()
				w.WriteHeader(http.StatusNoContent)
				return
			}
			issued = true
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(Lease{LeaseID: 99, EncodedJITConfig: "CFG", SlotIndex: 1})
		case r.URL.Path == "/nodes/api/v1/leases/99":
			var upd LeaseUpdateRequest
			_ = json.NewDecoder(r.Body).Decode(&upd)
			mu.Lock()
			updates = append(updates, upd)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(LeaseUpdateResponse{LeaseID: 99, Status: upd.Status})
			if upd.Status == "failed" {
				finishOnce.Do(func() { close(finishedCh) })
			}
		}
	}))
	defer cpSrv.Close()

	cfg := &Config{
		ControlPlaneURL:     cpSrv.URL,
		MaxSlots:            1,
		PollIntervalSeconds: 1,
		WorkRoot:            filepath.Join(tmp, "work"),
		RunnerCacheDir:      filepath.Join(tmp, "cache"),
		ToolCacheDir:        filepath.Join(tmp, "tools"),
		OS:                  runtime.GOOS,
		Arch:                runtime.GOARCH,
	}
	cache := NewRunnerCache(cfg.RunnerCacheDir, cfg.OS, cfg.Arch)
	cache.ArchiveURLFunc = func(v, _, _ string) string { return archiveSrv.URL + "/" + v + ".tar.gz" }

	ag, err := New(Options{
		Config: cfg,
		Client: NewClient(cpSrv.URL, "tok", "test", cpSrv.Client()),
		Cache:  cache,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- ag.Run(ctx) }()

	select {
	case <-finishedCh:
		cancel()
	case <-time.After(10 * time.Second):
		cancel()
		t.Fatal("timed out waiting for failed lease report")
	}
	<-done

	mu.Lock()
	defer mu.Unlock()
	if len(updates) < 2 {
		t.Fatalf("expected >= 2 updates, got %+v", updates)
	}
	last := updates[len(updates)-1]
	if last.Status != "failed" || last.ExitCode == nil || *last.ExitCode != 42 || last.Error == nil || *last.Error == "" {
		t.Fatalf("unexpected failed lease update: %+v", last)
	}
}

type fakeJobExecutor struct {
	fn func(ctx context.Context, slot int, lease *Lease) ExecResult
}

func (f fakeJobExecutor) Execute(ctx context.Context, slot int, lease *Lease, _ string) ExecResult {
	return f.fn(ctx, slot, lease)
}

func TestAgent_DrainingModeSkipsLeaseAcquire(t *testing.T) {
	var (
		hbCount    atomic.Int32
		leasePolls atomic.Int32
	)
	cpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/nodes/api/v1/heartbeats":
			hbCount.Add(1)
			_ = json.NewEncoder(w).Encode(HeartbeatResponse{
				NodeID:              1,
				Status:              "draining",
				PollIntervalSeconds: 1,
			})
		case "/nodes/api/v1/leases":
			leasePolls.Add(1)
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer cpSrv.Close()

	cfg := &Config{
		ControlPlaneURL:     cpSrv.URL,
		MaxSlots:            2,
		PollIntervalSeconds: 1,
		WorkRoot:            t.TempDir(),
		OS:                  "linux",
		Arch:                "amd64",
	}
	ag, err := New(Options{
		Config:   cfg,
		Client:   NewClient(cpSrv.URL, "tok", "test", cpSrv.Client()),
		Executor: fakeJobExecutor{fn: func(context.Context, int, *Lease) ExecResult { return ExecResult{} }},
		Metrics:  func(string) MetricsPayload { return MetricsPayload{CPUCores: 4} },
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	if err := ag.Run(ctx); err != nil {
		t.Fatalf("ag.Run: %v", err)
	}

	if hbCount.Load() < 1 {
		t.Errorf("expected at least 1 heartbeat, got %d", hbCount.Load())
	}
	if leasePolls.Load() != 0 {
		t.Errorf("expected 0 lease polls while draining, got %d", leasePolls.Load())
	}
}

func TestAgent_SlotCapEnforcementAndDistinctSlotAssignment(t *testing.T) {
	const maxSlots = 2
	const totalJobs = 4

	var (
		mu             sync.Mutex
		nextLeaseID    int64 = 1
		completedCount int
		currentRunning int32
		peakRunning    int32
		activeSlotMap  = map[int]bool{}
		slotCollision  bool
		allDoneCh      = make(chan struct{})
		allDoneOnce    sync.Once
	)

	cpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/nodes/api/v1/heartbeats":
			_ = json.NewEncoder(w).Encode(HeartbeatResponse{NodeID: 1, Status: "online", PollIntervalSeconds: 1})
		case r.URL.Path == "/nodes/api/v1/leases":
			var req LeaseRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			if nextLeaseID > totalJobs || req.AvailableSlots < 1 {
				mu.Unlock()
				w.WriteHeader(http.StatusNoContent)
				return
			}
			id := nextLeaseID
			nextLeaseID++
			mu.Unlock()
			// Intentionally send SlotIndex=0 to test local distinct slot assignment.
			_ = json.NewEncoder(w).Encode(Lease{LeaseID: id, EncodedJITConfig: "JIT", SlotIndex: 0})
		case strings.HasPrefix(r.URL.Path, "/nodes/api/v1/leases/"):
			var upd LeaseUpdateRequest
			_ = json.NewDecoder(r.Body).Decode(&upd)
			_ = json.NewEncoder(w).Encode(LeaseUpdateResponse{Status: upd.Status})
			if upd.Status == "completed" {
				mu.Lock()
				completedCount++
				if completedCount >= totalJobs {
					allDoneOnce.Do(func() { close(allDoneCh) })
				}
				mu.Unlock()
			}
		}
	}))
	defer cpSrv.Close()

	cfg := &Config{
		ControlPlaneURL:     cpSrv.URL,
		MaxSlots:            maxSlots,
		PollIntervalSeconds: 1,
		WorkRoot:            t.TempDir(),
		OS:                  "linux",
		Arch:                "amd64",
	}
	ag, err := New(Options{
		Config: cfg,
		Client: NewClient(cpSrv.URL, "tok", "test", cpSrv.Client()),
		Executor: fakeJobExecutor{fn: func(_ context.Context, slot int, _ *Lease) ExecResult {
			cur := atomic.AddInt32(&currentRunning, 1)
			for {
				peak := atomic.LoadInt32(&peakRunning)
				if cur <= peak || atomic.CompareAndSwapInt32(&peakRunning, peak, cur) {
					break
				}
			}
			mu.Lock()
			if activeSlotMap[slot] {
				slotCollision = true
			}
			activeSlotMap[slot] = true
			mu.Unlock()

			time.Sleep(80 * time.Millisecond)

			mu.Lock()
			delete(activeSlotMap, slot)
			mu.Unlock()
			atomic.AddInt32(&currentRunning, -1)
			return ExecResult{ExitCode: 0}
		}},
		Metrics: func(string) MetricsPayload { return MetricsPayload{CPUCores: 8} },
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- ag.Run(ctx) }()

	select {
	case <-allDoneCh:
		cancel()
	case <-time.After(10 * time.Second):
		cancel()
		t.Fatal("timed out waiting for all 4 jobs to complete")
	}
	<-done

	if peak := atomic.LoadInt32(&peakRunning); peak > maxSlots {
		t.Errorf("peak concurrent jobs = %d, exceeded max_slots=%d", peak, maxSlots)
	}
	if peak := atomic.LoadInt32(&peakRunning); peak < 2 {
		t.Errorf("expected parallel execution across 2 slots, peak=%d", peak)
	}
	if slotCollision {
		t.Errorf("detected concurrent slot index collision!")
	}
}

func TestAgent_ExponentialBackoffAndReconnect(t *testing.T) {
	// Pure backoff math check.
	if got := computeBackoff(2*time.Second, 60*time.Second, 1); got != 2*time.Second {
		t.Errorf("attempt 1 backoff = %v, want 2s", got)
	}
	if got := computeBackoff(2*time.Second, 60*time.Second, 3); got != 8*time.Second {
		t.Errorf("attempt 3 backoff = %v, want 8s", got)
	}
	if got := computeBackoff(2*time.Second, 60*time.Second, 10); got != 60*time.Second {
		t.Errorf("attempt 10 backoff = %v, want cap 60s", got)
	}

	// Live reconnect test: fail first 2 heartbeats with 503, succeed on 3rd.
	var attempts atomic.Int32
	recoveredCh := make(chan struct{})
	var recoveredOnce sync.Once

	cpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/nodes/api/v1/heartbeats":
			n := attempts.Add(1)
			if n <= 2 {
				http.Error(w, "control plane restarting", http.StatusServiceUnavailable)
				return
			}
			_ = json.NewEncoder(w).Encode(HeartbeatResponse{NodeID: 1, Status: "online", PollIntervalSeconds: 1})
			recoveredOnce.Do(func() { close(recoveredCh) })
		case "/nodes/api/v1/leases":
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer cpSrv.Close()

	cfg := &Config{
		ControlPlaneURL:     cpSrv.URL,
		MaxSlots:            1,
		PollIntervalSeconds: 1,
		WorkRoot:            t.TempDir(),
		OS:                  "linux",
		Arch:                "amd64",
	}
	ag, err := New(Options{
		Config:      cfg,
		Client:      NewClient(cpSrv.URL, "tok", "test", cpSrv.Client()),
		Executor:    fakeJobExecutor{fn: func(context.Context, int, *Lease) ExecResult { return ExecResult{} }},
		Metrics:     func(string) MetricsPayload { return MetricsPayload{CPUCores: 2} },
		Logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
		BaseBackoff: 15 * time.Millisecond,
		MaxBackoff:  60 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- ag.Run(ctx) }()

	select {
	case <-recoveredCh:
		cancel()
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("timed out waiting for reconnect after 503 failures")
	}
	if err := <-done; err != nil {
		t.Fatalf("ag.Run: %v", err)
	}
	if got := attempts.Load(); got < 3 {
		t.Errorf("expected >= 3 heartbeat attempts, got %d", got)
	}
}

func TestAgent_GracefulDrainFinishesActiveJobBeforeExit(t *testing.T) {
	jobStarted := make(chan struct{})
	allowFinish := make(chan struct{})

	var (
		mu          sync.Mutex
		issued      bool
		finalStatus string
	)
	cpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/nodes/api/v1/heartbeats":
			_ = json.NewEncoder(w).Encode(HeartbeatResponse{NodeID: 1, Status: "online", PollIntervalSeconds: 1})
		case r.URL.Path == "/nodes/api/v1/leases":
			mu.Lock()
			if issued {
				mu.Unlock()
				w.WriteHeader(http.StatusNoContent)
				return
			}
			issued = true
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(Lease{LeaseID: 77, EncodedJITConfig: "JIT", SlotIndex: 1})
		case r.URL.Path == "/nodes/api/v1/leases/77":
			var upd LeaseUpdateRequest
			_ = json.NewDecoder(r.Body).Decode(&upd)
			mu.Lock()
			finalStatus = upd.Status
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(LeaseUpdateResponse{LeaseID: 77, Status: upd.Status})
		}
	}))
	defer cpSrv.Close()

	cfg := &Config{
		ControlPlaneURL:     cpSrv.URL,
		MaxSlots:            1,
		PollIntervalSeconds: 1,
		WorkRoot:            t.TempDir(),
		OS:                  "linux",
		Arch:                "amd64",
	}
	ag, err := New(Options{
		Config: cfg,
		Client: NewClient(cpSrv.URL, "tok", "test", cpSrv.Client()),
		Executor: fakeJobExecutor{fn: func(ctx context.Context, _ int, _ *Lease) ExecResult {
			close(jobStarted)
			// Must NOT see ctx cancelled during graceful drain!
			select {
			case <-allowFinish:
				return ExecResult{ExitCode: 0}
			case <-ctx.Done():
				return ExecResult{ExitCode: 130, Err: ctx.Err()}
			}
		}},
		Metrics: func(string) MetricsPayload { return MetricsPayload{CPUCores: 4} },
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- ag.Run(ctx) }()

	<-jobStarted
	// Simulate SIGTERM (cancel loop ctx while job is active).
	cancel()

	// Agent must NOT exit while the job is still running.
	select {
	case err := <-done:
		t.Fatalf("agent exited early during graceful drain (err=%v)", err)
	case <-time.After(100 * time.Millisecond):
	}

	// Let in-flight job finish cleanly.
	close(allowFinish)

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("agent returned error on clean drain: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("agent failed to exit after active job finished")
	}

	mu.Lock()
	defer mu.Unlock()
	if finalStatus != "completed" {
		t.Errorf("final lease status = %q, want completed (active CI job must never be killed on graceful drain)", finalStatus)
	}
}

func TestExtractArchive_ZipAndZipSlipProtection(t *testing.T) {
	t.Run("extracts valid zip archive", func(t *testing.T) {
		zipPath := filepath.Join(t.TempDir(), "runner.zip")
		f, err := os.Create(zipPath)
		if err != nil {
			t.Fatal(err)
		}
		zw := zip.NewWriter(f)
		w, err := zw.Create("run.cmd")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte("@echo off\r\necho ok\r\n"))
		_ = zw.Close()
		_ = f.Close()

		dest := t.TempDir()
		if err := extractZip(zipPath, dest); err != nil {
			t.Fatalf("extractZip: %v", err)
		}
		data, err := os.ReadFile(filepath.Join(dest, "run.cmd"))
		if err != nil || !strings.Contains(string(data), "echo ok") {
			t.Fatalf("extracted run.cmd mismatch: data=%q err=%v", data, err)
		}
	})

	t.Run("rejects zip path traversal", func(t *testing.T) {
		zipPath := filepath.Join(t.TempDir(), "evil.zip")
		f, err := os.Create(zipPath)
		if err != nil {
			t.Fatal(err)
		}
		zw := zip.NewWriter(f)
		w, _ := zw.Create("../escape.txt")
		_, _ = w.Write([]byte("pwned"))
		_ = zw.Close()
		_ = f.Close()

		if err := extractZip(zipPath, t.TempDir()); err == nil || !strings.Contains(err.Error(), "escapes target directory") {
			t.Fatalf("expected zip-slip rejection, got: %v", err)
		}
	})

	t.Run("rejects tar.gz path traversal", func(t *testing.T) {
		tarPath := filepath.Join(t.TempDir(), "evil.tar.gz")
		var buf bytes.Buffer
		gzw := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gzw)
		_ = tw.WriteHeader(&tar.Header{Name: "../../etc/evil", Mode: 0o644, Size: 3})
		_, _ = tw.Write([]byte("bad"))
		_ = tw.Close()
		_ = gzw.Close()
		if err := os.WriteFile(tarPath, buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}

		if err := extractTarGz(tarPath, t.TempDir()); err == nil || !strings.Contains(err.Error(), "escapes target directory") {
			t.Fatalf("expected tar path-traversal rejection, got: %v", err)
		}
	})

	t.Run("cached versions discovery", func(t *testing.T) {
		cacheDir := t.TempDir()
		rc := NewRunnerCache(cacheDir, "linux", "amd64")
		for _, name := range []string{
			"actions-runner-linux-x64-2.329.0.tar.gz",
			"actions-runner-linux-x64-2.330.0.tar.gz",
			"actions-runner-linux-x64-2.331.0.tar.gz.tmp",
		} {
			if err := os.WriteFile(filepath.Join(cacheDir, name), []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		versions := rc.CachedVersions()
		if strings.Join(versions, ",") != "2.329.0,2.330.0" {
			t.Errorf("CachedVersions() = %v, want [2.329.0 2.330.0]", versions)
		}
	})

	t.Run("resolve latest version via GitHub releases API", func(t *testing.T) {
		ghSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/repos/actions/runner/releases/latest" {
				http.NotFound(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"tag_name": "v2.331.5"})
		}))
		defer ghSrv.Close()

		rc := NewRunnerCache(t.TempDir(), "linux", "amd64")
		rc.ReleaseAPIBase = ghSrv.URL
		rc.HTTPClient = ghSrv.Client()

		v, err := rc.ResolveVersion(context.Background(), "")
		if err != nil {
			t.Fatalf("ResolveVersion: %v", err)
		}
		if v != "2.331.5" {
			t.Errorf("ResolveVersion = %q, want 2.331.5", v)
		}
	})

	_ = strconv.Itoa(0)
}
