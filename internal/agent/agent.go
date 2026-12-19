package agent

import (
	"context"
	"fmt"
	"log/slog"
	"runtime"
	"strings"
	"sync"
	"time"
)

const (
	defaultBaseBackoff       = 2 * time.Second
	defaultMaxBackoff        = 60 * time.Second
	defaultUpdateMaxAttempts = 5
	defaultUpdateBaseRetry   = 1 * time.Second
)

// MetricsCollector gathers live host resource and GUI-session metrics.
type MetricsCollector func(workRoot string) MetricsPayload

// Options configures an Agent instance.
type Options struct {
	Config            *Config
	Client            ControlPlane
	Executor          JobExecutor
	Verifier          VerificationExecutor
	Cache             *RunnerCache
	Metrics           MetricsCollector
	Logger            *slog.Logger
	AgentVersion      string
	BaseBackoff       time.Duration
	MaxBackoff        time.Duration
	UpdateMaxAttempts int
	UpdateBaseRetry   time.Duration
}

// Agent runs the outbound heartbeat, JIT lease polling, opt-in remote
// verification polling, slot concurrency management, exponential backoff, and
// graceful draining loop.
type Agent struct {
	cfg               *Config
	client            ControlPlane
	executor          JobExecutor
	verifier          VerificationExecutor
	cache             *RunnerCache
	metrics           MetricsCollector
	logger            *slog.Logger
	agentVersion      string
	baseBackoff       time.Duration
	maxBackoff        time.Duration
	updateMaxAttempts int
	updateBaseRetry   time.Duration

	mu                  sync.Mutex
	occupiedSlots       []bool // index 0 -> slot 1, ..., maxSlots-1 -> slot maxSlots
	activeSlots         int
	runnerVersion       string
	targetRunnerVersion string
	remoteStatus        string // "online" | "draining"
	pollInterval        time.Duration
	prefetching         map[string]bool

	wg sync.WaitGroup
}

// New constructs an Agent with sensible defaults for omitted optional hooks.
func New(opts Options) (*Agent, error) {
	if opts.Config == nil {
		return nil, fmt.Errorf("agent config is required")
	}
	if opts.Client == nil {
		return nil, fmt.Errorf("control plane client is required")
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	cache := opts.Cache
	if cache == nil {
		cache = NewRunnerCache(opts.Config.RunnerCacheDir, opts.Config.OS, opts.Config.Arch)
	}
	executor := opts.Executor
	if executor == nil {
		executor = NewJITExecutor(opts.Config, cache, logger)
	}
	verifier := opts.Verifier
	if verifier == nil {
		verifier = NewVerificationRunner(opts.Config, opts.Client, logger)
	}
	metricsFn := opts.Metrics
	if metricsFn == nil {
		metricsFn = CollectMetrics
	}
	agentVersion := opts.AgentVersion
	if agentVersion == "" {
		agentVersion = "dev"
	}
	baseBackoff := opts.BaseBackoff
	if baseBackoff <= 0 {
		baseBackoff = defaultBaseBackoff
	}
	maxBackoff := opts.MaxBackoff
	if maxBackoff <= 0 {
		maxBackoff = defaultMaxBackoff
	}
	updateAttempts := opts.UpdateMaxAttempts
	if updateAttempts <= 0 {
		updateAttempts = defaultUpdateMaxAttempts
	}
	updateBase := opts.UpdateBaseRetry
	if updateBase <= 0 {
		updateBase = defaultUpdateBaseRetry
	}

	initialRunnerVersion := strings.TrimPrefix(strings.TrimSpace(opts.Config.RunnerVersion), "v")
	if initialRunnerVersion == "" {
		if cached := cache.CachedVersions(); len(cached) > 0 {
			initialRunnerVersion = cached[len(cached)-1]
		}
	}

	pollSec := opts.Config.PollIntervalSeconds
	if pollSec < 1 {
		pollSec = DefaultPollIntervalSeconds
	}

	return &Agent{
		cfg:               opts.Config,
		client:            opts.Client,
		executor:          executor,
		verifier:          verifier,
		cache:             cache,
		metrics:           metricsFn,
		logger:            logger,
		agentVersion:      agentVersion,
		baseBackoff:       baseBackoff,
		maxBackoff:        maxBackoff,
		updateMaxAttempts: updateAttempts,
		updateBaseRetry:   updateBase,
		occupiedSlots:     make([]bool, opts.Config.MaxSlots),
		runnerVersion:     initialRunnerVersion,
		remoteStatus:      "online",
		pollInterval:      time.Duration(pollSec) * time.Second,
		prefetching:       make(map[string]bool),
	}, nil
}

// Run executes the agent control loop until ctx is cancelled (graceful drain).
// When ctx is cancelled, the agent stops acquiring new leases and waits for
// all active in-flight JIT jobs to complete and report final status before
// returning nil. To abort in-flight jobs immediately, pass a cancellable
// jobCtx via RunWithJobContext.
func (a *Agent) Run(ctx context.Context) error {
	return a.RunWithJobContext(ctx, context.Background())
}

// RunWithJobContext runs the agent loop with separate contexts for control-loop
// shutdown (ctx -> graceful drain) and active job execution (jobCtx -> force
// abort on double-signal).
func (a *Agent) RunWithJobContext(ctx, jobCtx context.Context) error {
	goOS := a.cfg.OS
	if goOS == "" {
		goOS = runtime.GOOS
	}
	goArch := a.cfg.Arch
	if goArch == "" {
		goArch = runtime.GOARCH
	}

	initialMetrics := a.metrics(a.cfg.WorkRoot)
	a.logger.Info("starting railyard node agent",
		"control_plane", a.cfg.ControlPlaneURL,
		"os", WireOS(goOS),
		"arch", WireArch(goArch),
		"labels", a.cfg.Labels,
		"max_slots", a.cfg.MaxSlots,
		"gui_session", initialMetrics.GUISession,
		"verify_enabled", a.cfg.Verify.Enabled,
		"agent_version", a.agentVersion,
	)

	consecutiveFailures := 0

	for {
		if ctx.Err() != nil {
			break
		}

		hbResp, err := a.sendHeartbeat(ctx, goOS, goArch)
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			consecutiveFailures++
			backoff := computeBackoff(a.baseBackoff, a.maxBackoff, consecutiveFailures)
			if IsAuthError(err) {
				a.logger.Error("heartbeat authentication rejected by control plane; check token",
					"err", err, "retry_in", backoff)
			} else {
				a.logger.Warn("heartbeat failed; backing off",
					"err", err, "failures", consecutiveFailures, "retry_in", backoff)
			}
			if !sleepContext(ctx, backoff) {
				break
			}
			continue
		}

		if consecutiveFailures > 0 {
			a.logger.Info("reconnected to control plane", "node_id", hbResp.NodeID, "status", hbResp.Status)
		}
		consecutiveFailures = 0
		a.applyHeartbeatResponse(ctx, hbResp)

		if ctx.Err() == nil && a.isOnline() {
			a.pollLeases(ctx, jobCtx)
		}

		wait := a.currentPollInterval()
		if !sleepContext(ctx, wait) {
			break
		}
	}

	active := a.ActiveSlots()
	if active > 0 {
		a.logger.Info("draining in-flight jobs before exit", "active_slots", active)
	}
	a.wg.Wait()

	// Send one short best-effort heartbeat reporting 0 active slots on clean exit.
	finalCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, _ = a.sendHeartbeat(finalCtx, goOS, goArch)

	a.logger.Info("node agent stopped cleanly")
	return nil
}

// ActiveSlots returns the number of currently executing JIT jobs.
func (a *Agent) ActiveSlots() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.activeSlots
}

func (a *Agent) availableSlots() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	avail := len(a.occupiedSlots) - a.activeSlots
	if avail < 0 {
		return 0
	}
	return avail
}

func (a *Agent) isOnline() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.remoteStatus == "" || a.remoteStatus == "online"
}

func (a *Agent) currentPollInterval() time.Duration {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.pollInterval
}

func (a *Agent) sendHeartbeat(ctx context.Context, goOS, goArch string) (*HeartbeatResponse, error) {
	a.mu.Lock()
	active := a.activeSlots
	runnerVer := a.runnerVersion
	a.mu.Unlock()

	metrics := a.metrics(a.cfg.WorkRoot)
	req := HeartbeatRequest{
		OS:            WireOS(goOS),
		Arch:          WireArch(goArch),
		Labels:        a.cfg.Labels,
		MaxSlots:      a.cfg.MaxSlots,
		ActiveSlots:   active,
		AgentVersion:  a.agentVersion,
		RunnerVersion: runnerVer,
		Metrics:       metrics,
	}
	return a.client.Heartbeat(ctx, req)
}

func (a *Agent) applyHeartbeatResponse(ctx context.Context, resp *HeartbeatResponse) {
	if resp == nil {
		return
	}
	var prefetchVersion string

	a.mu.Lock()
	if resp.Status != "" {
		if a.remoteStatus != resp.Status {
			a.logger.Info("node status updated by control plane", "status", resp.Status, "node_id", resp.NodeID)
		}
		a.remoteStatus = resp.Status
	}
	if resp.PollIntervalSeconds > 0 {
		a.pollInterval = time.Duration(resp.PollIntervalSeconds) * time.Second
	}
	if tv := strings.TrimPrefix(strings.TrimSpace(resp.TargetRunnerVersion), "v"); tv != "" {
		a.targetRunnerVersion = tv
		if tv != a.runnerVersion && a.cache != nil && !a.prefetching[tv] {
			a.prefetching[tv] = true
			prefetchVersion = tv
		}
	}
	a.mu.Unlock()

	// Warm the runner archive cache in the background when the control plane
	// advertises a new target_runner_version, without disrupting active jobs.
	if prefetchVersion != "" {
		go a.prefetchRunnerVersion(ctx, prefetchVersion)
	}
}

func (a *Agent) prefetchRunnerVersion(ctx context.Context, version string) {
	defer func() {
		a.mu.Lock()
		delete(a.prefetching, version)
		a.mu.Unlock()
	}()
	if _, err := a.cache.EnsureArchive(ctx, version); err != nil {
		if ctx.Err() == nil {
			a.logger.Warn("background runner cache prefetch failed", "version", version, "err", err)
		}
		return
	}
	a.mu.Lock()
	a.runnerVersion = version
	a.mu.Unlock()
	a.logger.Info("cached target actions/runner version", "version", version)
}

func (a *Agent) pollLeases(ctx, jobCtx context.Context) {
	for {
		if ctx.Err() != nil || !a.isOnline() {
			return
		}
		avail := a.availableSlots()
		if avail <= 0 {
			return
		}
		lease, err := a.client.AcquireLease(ctx, avail)
		if err != nil {
			if ctx.Err() == nil {
				a.logger.Warn("lease poll failed", "err", err)
			}
			return
		}
		if lease != nil {
			slotIdx, ok := a.reserveSlot(lease.SlotIndex)
			if !ok {
				// Defensive guard: never exceed max_slots even if server raced.
				a.logger.Warn("received lease while all slots occupied; rejecting", "lease_id", lease.LeaseID)
				errMsg := "node has no free execution slots"
				a.reportLeaseUpdate(lease.LeaseID, LeaseUpdateRequest{
					Status: "failed",
					Error:  &errMsg,
				})
				return
			}

			a.mu.Lock()
			targetVer := a.targetRunnerVersion
			a.mu.Unlock()

			a.wg.Add(1)
			go a.runLease(jobCtx, slotIdx, lease, targetVer)
			continue
		}

		// AcquireLease returned 204 No Content (no queued GitHub CI/Release jobs).
		// Only now — when verify is enabled, not draining, and slots remain free —
		// poll for a remote verification lease so CI/Release jobs always preempt.
		if !a.cfg.Verify.Enabled || ctx.Err() != nil || !a.isOnline() {
			return
		}
		presets := a.cfg.Verify.SupportedPresets()
		if len(presets) == 0 {
			return
		}
		avail = a.availableSlots()
		if avail <= 0 {
			return
		}
		vlease, err := a.client.RequestVerificationLease(ctx, avail, presets)
		if err != nil {
			if ctx.Err() == nil {
				a.logger.Warn("verification lease poll failed", "err", err)
			}
			return
		}
		if vlease == nil {
			// 204 No Content: control plane has no matching queued verification.
			return
		}

		slotIdx, ok := a.reserveSlot(0)
		if !ok {
			a.logger.Warn("received verification lease while all slots occupied; rejecting",
				"verification_id", vlease.VerificationID)
			errMsg := "node has no free execution slots"
			a.reportVerificationUpdate(vlease.VerificationID, VerificationUpdateRequest{
				Status: "failed",
				Error:  &errMsg,
			})
			return
		}

		a.wg.Add(1)
		go a.runVerification(jobCtx, slotIdx, vlease)
	}
}

func (a *Agent) reserveSlot(preferred int) (int, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if preferred >= 1 && preferred <= len(a.occupiedSlots) && !a.occupiedSlots[preferred-1] {
		a.occupiedSlots[preferred-1] = true
		a.activeSlots++
		return preferred, true
	}
	for i := range a.occupiedSlots {
		if !a.occupiedSlots[i] {
			a.occupiedSlots[i] = true
			a.activeSlots++
			return i + 1, true
		}
	}
	return 0, false
}

func (a *Agent) releaseSlot(slotIndex int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if slotIndex >= 1 && slotIndex <= len(a.occupiedSlots) && a.occupiedSlots[slotIndex-1] {
		a.occupiedSlots[slotIndex-1] = false
		a.activeSlots--
	}
}

func (a *Agent) runLease(jobCtx context.Context, slotIndex int, lease *Lease, targetRunnerVersion string) {
	defer a.wg.Done()
	defer a.releaseSlot(slotIndex)

	a.logger.Info("starting JIT lease",
		"lease_id", lease.LeaseID,
		"github_job_id", lease.GitHubJobID,
		"repo", lease.RepoKey,
		"workflow", lease.WorkflowName,
		"job", lease.JobName,
		"runner_name", lease.RunnerName,
		"slot", slotIndex,
	)

	a.reportLeaseUpdate(lease.LeaseID, LeaseUpdateRequest{
		Status: "running",
		Error:  nil,
	})

	res := a.executor.Execute(jobCtx, slotIndex, lease, targetRunnerVersion)
	if res.RunnerVersion != "" {
		a.mu.Lock()
		a.runnerVersion = res.RunnerVersion
		a.mu.Unlock()
	}

	exitCode := res.ExitCode
	update := LeaseUpdateRequest{
		ExitCode: &exitCode,
	}
	switch {
	case jobCtx.Err() != nil:
		update.Status = "cancelled"
		msg := "job cancelled by agent shutdown"
		if res.Err != nil {
			msg = res.Err.Error()
		}
		update.Error = &msg
	case res.Err == nil && res.ExitCode == 0:
		update.Status = "completed"
		update.Error = nil
	default:
		update.Status = "failed"
		msg := fmt.Sprintf("runner exited with code %d", res.ExitCode)
		if res.Err != nil {
			msg = res.Err.Error()
		}
		update.Error = &msg
	}

	a.logger.Info("finished JIT lease",
		"lease_id", lease.LeaseID,
		"slot", slotIndex,
		"status", update.Status,
		"exit_code", exitCode,
	)
	a.reportLeaseUpdate(lease.LeaseID, update)
}

func (a *Agent) runVerification(jobCtx context.Context, slotIndex int, lease *VerificationLease) {
	defer a.wg.Done()
	defer a.releaseSlot(slotIndex)

	a.logger.Info("starting remote verification",
		"verification_id", lease.VerificationID,
		"repo_key", lease.RepoKey,
		"repo_name", lease.RepoName,
		"preset", lease.Preset,
		"slot", slotIndex,
	)

	a.reportVerificationUpdate(lease.VerificationID, VerificationUpdateRequest{
		Status: "running",
		Error:  nil,
	})

	res := a.verifier.ExecuteVerification(jobCtx, slotIndex, lease)

	exitCode := res.ExitCode
	durationSec := res.DurationSeconds
	outputTail := res.OutputTail
	update := VerificationUpdateRequest{
		ExitCode:        &exitCode,
		DurationSeconds: &durationSec,
		OutputTail:      &outputTail,
	}

	switch {
	case res.Cancelled || jobCtx.Err() != nil:
		update.Status = "cancelled"
		msg := "verification cancelled by agent shutdown"
		if res.Err != nil {
			msg = res.Err.Error()
		}
		update.Error = &msg
	case res.TimedOut:
		update.Status = "timed_out"
		msg := "verification timed out"
		if res.Err != nil {
			msg = res.Err.Error()
		}
		update.Error = &msg
	case res.Err == nil && res.ExitCode == 0:
		update.Status = "completed"
		update.Error = nil
	default:
		update.Status = "failed"
		msg := fmt.Sprintf("verification exited with code %d", res.ExitCode)
		if res.Err != nil {
			msg = res.Err.Error()
		}
		update.Error = &msg
	}

	a.logger.Info("finished remote verification",
		"verification_id", lease.VerificationID,
		"repo_name", lease.RepoName,
		"preset", lease.Preset,
		"slot", slotIndex,
		"status", update.Status,
		"exit_code", exitCode,
		"duration_seconds", durationSec,
	)
	a.reportVerificationUpdate(lease.VerificationID, update)
}

func (a *Agent) reportVerificationUpdate(verificationID int64, req VerificationUpdateRequest) {
	for attempt := 1; attempt <= a.updateMaxAttempts; attempt++ {
		callCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		_, err := a.client.UpdateVerificationStatus(callCtx, verificationID, req)
		cancel()
		if err == nil {
			return
		}
		if IsAuthError(err) || attempt == a.updateMaxAttempts {
			a.logger.Error("failed to report verification status",
				"verification_id", verificationID, "status", req.Status, "attempt", attempt, "err", err)
			return
		}
		delay := computeBackoff(a.updateBaseRetry, a.maxBackoff, attempt)
		a.logger.Warn("verification status update failed; retrying",
			"verification_id", verificationID, "status", req.Status, "attempt", attempt, "retry_in", delay, "err", err)
		time.Sleep(delay)
	}
}

func (a *Agent) reportLeaseUpdate(leaseID int64, req LeaseUpdateRequest) {
	for attempt := 1; attempt <= a.updateMaxAttempts; attempt++ {
		callCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		_, err := a.client.UpdateLease(callCtx, leaseID, req)
		cancel()
		if err == nil {
			return
		}
		if IsAuthError(err) || attempt == a.updateMaxAttempts {
			a.logger.Error("failed to report lease status",
				"lease_id", leaseID, "status", req.Status, "attempt", attempt, "err", err)
			return
		}
		delay := computeBackoff(a.updateBaseRetry, a.maxBackoff, attempt)
		a.logger.Warn("lease status update failed; retrying",
			"lease_id", leaseID, "status", req.Status, "attempt", attempt, "retry_in", delay, "err", err)
		time.Sleep(delay)
	}
}

// computeBackoff returns base * 2^(attempt-1), capped at max.
func computeBackoff(base, max time.Duration, attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	d := base
	for i := 1; i < attempt; i++ {
		if d >= max/2 {
			return max
		}
		d *= 2
	}
	if d > max {
		return max
	}
	return d
}

func sleepContext(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
