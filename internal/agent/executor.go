package agent

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

const jitConfigEnvKey = "ACTIONS_RUNNER_INPUT_JITCONFIG"

var utf8BOM = []byte{0xEF, 0xBB, 0xBF}

// ExecResult summarizes the execution of a single JIT runner lease.
type ExecResult struct {
	ExitCode      int
	RunnerVersion string
	Err           error
}

// JobExecutor executes a leased JIT GitHub Actions job in a given slot.
type JobExecutor interface {
	Execute(ctx context.Context, slotIndex int, lease *Lease, targetRunnerVersion string) ExecResult
}

// JITExecutor runs official actions/runner binaries in JIT mode using
// ACTIONS_RUNNER_INPUT_JITCONFIG (with disableUpdate enforced inside the
// .runner JIT payload), per-slot cache isolation, OS-native process tree
// cleanup (Win32 Job Objects on Windows, safe _work /proc sweep on Linux),
// and _work/_temp cleanup.
type JITExecutor struct {
	Cfg         *Config
	Cache       *RunnerCache
	Logger      *slog.Logger
	LogOutput   io.Writer // optional mirror writer (e.g. for tests)
	HomeDirFunc func() (string, error)
}

// NewJITExecutor constructs a JITExecutor using the given Config and RunnerCache.
func NewJITExecutor(cfg *Config, cache *RunnerCache, logger *slog.Logger) *JITExecutor {
	if logger == nil {
		logger = slog.Default()
	}
	return &JITExecutor{
		Cfg:         cfg,
		Cache:       cache,
		Logger:      logger,
		HomeDirFunc: os.UserHomeDir,
	}
}

// Execute prepares the slot runtime, launches actions/runner in JIT mode,
// enforces process-tree containment, and performs safe post-job cleanup.
func (e *JITExecutor) Execute(ctx context.Context, slotIndex int, lease *Lease, targetRunnerVersion string) ExecResult {
	if lease == nil {
		return ExecResult{ExitCode: -1, Err: fmt.Errorf("nil lease")}
	}
	if strings.TrimSpace(lease.EncodedJITConfig) == "" {
		return ExecResult{ExitCode: -1, Err: fmt.Errorf("lease %d missing encoded_jit_config", lease.LeaseID)}
	}

	paths := PathsForSlot(e.Cfg.WorkRoot, slotIndex)
	if err := EnsureSlotCacheDirs(paths, e.Cfg.ToolCacheDir); err != nil {
		return ExecResult{ExitCode: -1, Err: err}
	}

	desiredVersion := strings.TrimSpace(targetRunnerVersion)
	if desiredVersion == "" {
		desiredVersion = strings.TrimSpace(e.Cfg.RunnerVersion)
	}
	resolvedVersion, err := e.Cache.PrepareSlotRuntime(ctx, paths, desiredVersion)
	if err != nil {
		return ExecResult{ExitCode: -1, Err: fmt.Errorf("preparing slot %d runtime: %w", slotIndex, err)}
	}

	homeDir := ""
	if e.HomeDirFunc != nil {
		homeDir, _ = e.HomeDirFunc()
	}
	goOS := e.Cfg.OS
	if goOS == "" {
		goOS = runtime.GOOS
	}

	// Pass the JIT config via ACTIONS_RUNNER_INPUT_JITCONFIG (standard upstream
	// actions/runner & ARC convention: Runner.Listener reads, masks, and scrubs
	// it from env), avoiding leaking embedded RSA credentials in ps /proc/cmdline
	// and avoiding Windows cmd.exe delimiter/length limits. Also inject
	// disableUpdate: true into the .runner JSON inside the JIT blob so
	// Runner.Listener suppresses runner self-updates cleanly without passing
	// config-only CLI flags to `run`.
	jitConfig := ensureJITConfigDisableUpdate(lease.EncodedJITConfig)
	env := BuildSlotEnv(os.Environ(), goOS, homeDir, paths, e.Cfg.ToolCacheDir, e.Cfg.Env, lease.Env)
	env = append(env, jitConfigEnvKey+"="+jitConfig)

	cmd := buildRunnerCommand(goOS, paths.RunnerDir)
	cmd.Env = env

	// Open per-lease log file under <slotRoot>/logs/ so operators can inspect
	// recent runner output without streaming CI logs to the control plane.
	logDir := filepath.Join(paths.RootDir, "logs")
	var logFile *os.File
	if mkErr := os.MkdirAll(logDir, 0o755); mkErr == nil {
		logPath := filepath.Join(logDir, fmt.Sprintf("lease-%d.log", lease.LeaseID))
		if f, oerr := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644); oerr == nil {
			logFile = f
			defer logFile.Close()
		}
	}
	var outWriter io.Writer = io.Discard
	switch {
	case logFile != nil && e.LogOutput != nil:
		outWriter = io.MultiWriter(logFile, e.LogOutput)
	case logFile != nil:
		outWriter = logFile
	case e.LogOutput != nil:
		outWriter = e.LogOutput
	}
	cmd.Stdout = outWriter
	cmd.Stderr = outWriter

	guard, err := newProcessGuard()
	if err != nil {
		return ExecResult{ExitCode: -1, RunnerVersion: resolvedVersion, Err: fmt.Errorf("initializing process guard: %w", err)}
	}
	defer func() {
		// Always tear down the process tree and clean per-job artifacts.
		if cerr := guard.Close(); cerr != nil {
			e.Logger.Warn("closing process guard", "lease_id", lease.LeaseID, "slot", slotIndex, "err", cerr)
		}
		// Linux safe /proc _work-scoped orphan sweep (no-op on other OSes where
		// Win32 Job Objects or process-group teardown handles child processes).
		if killed := sweepWorkOrphans(paths.WorkDir, e.Logger); killed > 0 {
			e.Logger.Info("swept _work orphan processes", "lease_id", lease.LeaseID, "slot", slotIndex, "count", killed)
		}
		cleanStaleJITState(paths)
	}()

	guard.Configure(cmd)

	if err := cmd.Start(); err != nil {
		return ExecResult{ExitCode: -1, RunnerVersion: resolvedVersion, Err: fmt.Errorf("starting JIT runner: %w", err)}
	}
	if err := guard.Attach(cmd.Process); err != nil {
		e.Logger.Warn("attaching process guard", "lease_id", lease.LeaseID, "pid", cmd.Process.Pid, "err", err)
	}

	// Watch for explicit cancellation (e.g. force shutdown / double signal).
	waitDone := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = guard.Terminate()
		case <-waitDone:
		}
	}()

	waitErr := cmd.Wait()
	close(waitDone)

	if waitErr == nil {
		return ExecResult{ExitCode: 0, RunnerVersion: resolvedVersion}
	}

	exitCode := 1
	var exitErr *exec.ExitError
	if errors.As(waitErr, &exitErr) {
		exitCode = exitErr.ExitCode()
	}
	return ExecResult{
		ExitCode:      exitCode,
		RunnerVersion: resolvedVersion,
		Err:           waitErr,
	}
}

// buildRunnerCommand prefers invoking `bin/Runner.Listener[.exe] run` directly
// when present in runnerDir. Direct invocation preserves real Runner.Listener
// exit codes (such as 1=TerminatedError and 5=SessionConflict, which run.sh /
// run.cmd swallow as 0) and avoids run.sh's retry loop on exit codes 2/3/4.
// Falls back to run.sh / run.cmd when bin/Runner.Listener is absent (e.g.
// lightweight test fixtures). Never passes --disableupdate on the CLI, as
// actions/runner rejects --disableupdate on `run` (only valid for `config`).
func buildRunnerCommand(goOS, runnerDir string) *exec.Cmd {
	listenerName := "Runner.Listener"
	if goOS == "windows" {
		listenerName = "Runner.Listener.exe"
	}
	listenerPath := filepath.Join(runnerDir, "bin", listenerName)
	if info, err := os.Stat(listenerPath); err == nil && !info.IsDir() {
		cmd := exec.Command(listenerPath, "run")
		cmd.Dir = runnerDir
		return cmd
	}

	if goOS == "windows" {
		cmd := exec.Command("cmd.exe", "/c", "run.cmd")
		cmd.Dir = runnerDir
		return cmd
	}
	script := filepath.Join(runnerDir, "run.sh")
	cmd := exec.Command(script)
	cmd.Dir = runnerDir
	return cmd
}

// ensureJITConfigDisableUpdate parses an official GitHub Actions base64
// encoded_jit_config JSON map ({".runner": "<b64>", ...}) and sets
// `"disableUpdate": true` inside the `.runner` JSON entry so Runner.Listener
// suppresses runner self-updates during single-shot JIT execution. If encoded
// is not a valid base64 JSON JIT payload (e.g. opaque unit-test strings), it
// returns encoded unchanged.
func ensureJITConfigDisableUpdate(encoded string) string {
	trimmed := strings.TrimSpace(encoded)
	if trimmed == "" {
		return encoded
	}
	outerBytes, err := base64.StdEncoding.DecodeString(trimmed)
	if err != nil {
		return encoded
	}
	var outer map[string]string
	if err := json.Unmarshal(outerBytes, &outer); err != nil {
		return encoded
	}
	runnerB64, ok := outer[".runner"]
	if !ok || runnerB64 == "" {
		return encoded
	}
	runnerRaw, err := base64.StdEncoding.DecodeString(runnerB64)
	if err != nil {
		return encoded
	}
	hasBOM := bytes.HasPrefix(runnerRaw, utf8BOM)
	jsonBody := bytes.TrimPrefix(runnerRaw, utf8BOM)

	var runnerSettings map[string]any
	if err := json.Unmarshal(jsonBody, &runnerSettings); err != nil {
		return encoded
	}
	runnerSettings["disableUpdate"] = true
	patchedRunner, err := json.Marshal(runnerSettings)
	if err != nil {
		return encoded
	}
	if hasBOM {
		patchedRunner = append(append([]byte(nil), utf8BOM...), patchedRunner...)
	}
	outer[".runner"] = base64.StdEncoding.EncodeToString(patchedRunner)

	patchedOuter, err := json.Marshal(outer)
	if err != nil {
		return encoded
	}
	return base64.StdEncoding.EncodeToString(patchedOuter)
}
