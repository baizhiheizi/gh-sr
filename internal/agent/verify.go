package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

var (
	validRepoNameRe = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	validBaseRefRe  = regexp.MustCompile(`^[A-Za-z0-9._/@^{}~-]+$`)
)

// verifyStrippedExactKeys lists secret/token environment variable names that
// must NEVER be inherited by verification child processes.
var verifyStrippedExactKeys = map[string]bool{
	"GITHUB_TOKEN":                   true,
	"GH_TOKEN":                       true,
	EnvVarAgentToken:                 true,
	"INTERNAL_API_TOKEN":             true,
	"ACTIONS_RUNNER_INPUT_JITCONFIG": true,
}

// verifyStrippedPrefixes lists environment variable prefixes (signing,
// notarization, keychain, fastlane, railyard) stripped from verification runs.
var verifyStrippedPrefixes = []string{
	"APPLE_",
	"KEYCHAIN_",
	"NOTARY_",
	"MATCH_",
	"FASTLANE_",
	"RAILYARD_",
}

// VerifyResult summarizes the execution of a single remote verification task.
type VerifyResult struct {
	ExitCode        int
	DurationSeconds int
	OutputTail      string
	TimedOut        bool
	Cancelled       bool
	Err             error
}

// VerificationExecutor runs a leased remote verification task in a given slot.
type VerificationExecutor interface {
	ExecuteVerification(ctx context.Context, slotIndex int, lease *VerificationLease) VerifyResult
}

// VerificationRunner executes allowlisted local verification presets against
// persistent incremental git checkouts with strict environment sanitization,
// bounded UTF-8 output capture, timeouts, and OS-native process cleanup.
type VerificationRunner struct {
	Cfg         *Config
	Client      ControlPlane
	Logger      *slog.Logger
	HomeDirFunc func() (string, error)

	repoLocksMu sync.Mutex
	repoLocks   map[string]chan struct{}
}

// NewVerificationRunner constructs a VerificationRunner.
func NewVerificationRunner(cfg *Config, client ControlPlane, logger *slog.Logger) *VerificationRunner {
	if logger == nil {
		logger = slog.Default()
	}
	return &VerificationRunner{
		Cfg:         cfg,
		Client:      client,
		Logger:      logger,
		HomeDirFunc: os.UserHomeDir,
		repoLocks:   make(map[string]chan struct{}),
	}
}

const verifyManagedMarkerName = "gh-sr-verify-managed"

// ValidateRepoName enforces strict path-safe repository directory naming
// (^[A-Za-z0-9._-]+$, rejecting path traversal segments, separators, and
// reserved dot-prefixed names such as ".tmp").
func ValidateRepoName(name string) error {
	if name == "" {
		return fmt.Errorf("repo_name is empty")
	}
	if name == "." || name == ".." || strings.Contains(name, "..") {
		return fmt.Errorf("invalid repo_name %q: path traversal not allowed", name)
	}
	if strings.HasPrefix(name, ".") {
		return fmt.Errorf("invalid repo_name %q: leading dot is reserved", name)
	}
	if strings.ContainsAny(name, `/\`) || filepath.Base(name) != name {
		return fmt.Errorf("invalid repo_name %q: path separators not allowed", name)
	}
	if !validRepoNameRe.MatchString(name) {
		return fmt.Errorf("invalid repo_name %q: must match ^[A-Za-z0-9._-]+$", name)
	}
	return nil
}

// ValidateBaseRef validates the git refspec requested for bundle fetching,
// preventing git option injection and malformed refs.
func ValidateBaseRef(ref string) (string, error) {
	trimmed := strings.TrimSpace(ref)
	if trimmed == "" {
		return "HEAD", nil
	}
	if strings.HasPrefix(trimmed, "-") || strings.Contains(trimmed, "..") || !validBaseRefRe.MatchString(trimmed) {
		return "", fmt.Errorf("invalid base_ref %q", ref)
	}
	return trimmed, nil
}

// ExecuteVerification validates the verification lease, updates the persistent
// incremental repo checkout from the downloaded git bundle and diff_patch, runs
// the statically allowlisted preset command under a strict timeout and process
// guard, and captures the last 64 KiB of valid UTF-8 output.
func (r *VerificationRunner) ExecuteVerification(ctx context.Context, slotIndex int, lease *VerificationLease) VerifyResult {
	start := time.Now()
	finish := func(res VerifyResult) VerifyResult {
		res.DurationSeconds = int(time.Since(start).Seconds())
		return res
	}

	if lease == nil {
		return finish(VerifyResult{ExitCode: -1, Err: fmt.Errorf("nil verification lease")})
	}
	if err := ValidateRepoName(lease.RepoName); err != nil {
		return finish(VerifyResult{ExitCode: -1, Err: err})
	}
	baseRef, err := ValidateBaseRef(lease.BaseRef)
	if err != nil {
		return finish(VerifyResult{ExitCode: -1, Err: err})
	}
	if strings.TrimSpace(lease.BundleURL) == "" {
		return finish(VerifyResult{ExitCode: -1, Err: fmt.Errorf("verification %d missing bundle_url", lease.VerificationID)})
	}
	if _, ok := r.Cfg.Verify.Presets[lease.Preset]; !ok || len(r.Cfg.Verify.Presets[lease.Preset]) == 0 {
		return finish(VerifyResult{
			ExitCode: -1,
			Err:      fmt.Errorf("verification preset %q is not in local allowlist", lease.Preset),
		})
	}

	workDir := strings.TrimSpace(r.Cfg.Verify.WorkDir)
	if workDir == "" {
		return finish(VerifyResult{ExitCode: -1, Err: fmt.Errorf("verify.work_dir is not configured")})
	}
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		return finish(VerifyResult{ExitCode: -1, Err: fmt.Errorf("creating verify work_dir %s: %w", workDir, err)})
	}
	applyNoDataCow(workDir)

	repoDir := filepath.Join(workDir, lease.RepoName)
	if !isDirectChildDir(workDir, repoDir) {
		return finish(VerifyResult{ExitCode: -1, Err: fmt.Errorf("repo_name %q escapes verify work_dir", lease.RepoName)})
	}

	timeoutSec := clampVerifyTimeout(lease.TimeoutSeconds)

	// Serialize concurrent verifications targeting the same persistent repoDir.
	// Wait on the parent ctx so lock-queue wait time does not consume the
	// execution timeout budget (and shutdown cancellation reports Cancelled).
	releaseLock, err := r.acquireRepoLock(ctx, lease.RepoName)
	if err != nil {
		return finish(VerifyResult{
			ExitCode:  130,
			Cancelled: true,
			Err:       fmt.Errorf("verification cancelled while waiting for repo lock"),
		})
	}
	defer releaseLock()

	runCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSec)*time.Second)
	defer cancel()

	maxOutput := r.Cfg.Verify.MaxOutputBytes
	if maxOutput <= 0 || maxOutput > DefaultVerifyMaxOutputBytes {
		maxOutput = DefaultVerifyMaxOutputBytes
	}
	tail := newTailBuffer(maxOutput)

	tmpDir := filepath.Join(workDir, ".tmp")
	if tmpFi, lerr := os.Lstat(tmpDir); lerr == nil {
		if tmpFi.Mode()&os.ModeSymlink != 0 {
			return finish(VerifyResult{ExitCode: -1, Err: fmt.Errorf("refusing to use symlinked verify temp dir %s", tmpDir)})
		}
		if !tmpFi.IsDir() {
			return finish(VerifyResult{ExitCode: -1, Err: fmt.Errorf("verify temp path %s is not a directory", tmpDir)})
		}
	} else if !errors.Is(lerr, os.ErrNotExist) {
		return finish(VerifyResult{ExitCode: -1, Err: fmt.Errorf("stat verify temp dir %s: %w", tmpDir, lerr)})
	}
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		return finish(VerifyResult{ExitCode: -1, Err: fmt.Errorf("creating verify temp dir: %w", err)})
	}

	bundlePath, err := r.Client.DownloadVerificationBundle(runCtx, lease.BundleURL, tmpDir)
	if err != nil {
		return finish(r.classifyCtxError(ctx, runCtx, timeoutSec, tail.String(), fmt.Errorf("downloading bundle: %w", err)))
	}
	defer func() { _ = os.Remove(bundlePath) }()

	homeDir := ""
	if r.HomeDirFunc != nil {
		homeDir, _ = r.HomeDirFunc()
	}
	goOS := r.Cfg.OS
	if goOS == "" {
		goOS = runtime.GOOS
	}

	verifyEnv := BuildVerifyEnv(os.Environ(), goOS, homeDir, r.Cfg.ToolCacheDir, lease.Preset, r.Cfg.Env)
	gitEnv := append(append([]string(nil), verifyEnv...), "GIT_TERMINAL_PROMPT=0")

	if err := prepareVerifyCheckout(runCtx, repoDir, bundlePath, baseRef, lease.DiffPatch, tmpDir, gitEnv, tail); err != nil {
		return finish(r.classifyCtxError(ctx, runCtx, timeoutSec, tail.String(), err))
	}

	argv, err := resolveVerifyCommand(goOS, repoDir, lease.Preset, r.Cfg.Verify)
	if err != nil {
		return finish(VerifyResult{
			ExitCode:   -1,
			OutputTail: tail.String(),
			Err:        err,
		})
	}

	r.Logger.Info("executing verification preset",
		"verification_id", lease.VerificationID,
		"repo", lease.RepoName,
		"preset", lease.Preset,
		"slot", slotIndex,
		"timeout_seconds", timeoutSec,
	)

	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = repoDir
	cmd.Env = verifyEnv
	cmd.Stdout = tail
	cmd.Stderr = tail

	guard, err := newProcessGuard()
	if err != nil {
		return finish(VerifyResult{
			ExitCode:   -1,
			OutputTail: tail.String(),
			Err:        fmt.Errorf("initializing process guard: %w", err),
		})
	}
	defer func() {
		if cerr := guard.Close(); cerr != nil {
			r.Logger.Warn("closing verification process guard",
				"verification_id", lease.VerificationID, "slot", slotIndex, "err", cerr)
		}
		if killed := sweepWorkOrphans(repoDir, r.Logger); killed > 0 {
			r.Logger.Info("swept verification orphan processes",
				"verification_id", lease.VerificationID, "repo", lease.RepoName, "count", killed)
		}
	}()

	guard.Configure(cmd)
	if err := cmd.Start(); err != nil {
		return finish(VerifyResult{
			ExitCode:   -1,
			OutputTail: tail.String(),
			Err:        fmt.Errorf("starting verification preset %q: %w", lease.Preset, err),
		})
	}
	if err := guard.Attach(cmd.Process); err != nil {
		r.Logger.Warn("attaching verification process guard",
			"verification_id", lease.VerificationID, "pid", cmd.Process.Pid, "err", err)
	}

	waitDone := make(chan struct{})
	go func() {
		select {
		case <-runCtx.Done():
			_ = guard.Terminate()
		case <-waitDone:
		}
	}()

	waitErr := cmd.Wait()
	close(waitDone)

	outputTail := tail.String()
	if ctx.Err() != nil {
		return finish(VerifyResult{
			ExitCode:   exitCodeFromErr(waitErr, 130),
			OutputTail: outputTail,
			Cancelled:  true,
			Err:        fmt.Errorf("verification cancelled by agent shutdown"),
		})
	}
	if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		return finish(VerifyResult{
			ExitCode:   exitCodeFromErr(waitErr, 124),
			OutputTail: outputTail,
			TimedOut:   true,
			Err:        fmt.Errorf("verification timed out after %ds", timeoutSec),
		})
	}
	if waitErr == nil {
		return finish(VerifyResult{
			ExitCode:   0,
			OutputTail: outputTail,
		})
	}
	return finish(VerifyResult{
		ExitCode:   exitCodeFromErr(waitErr, 1),
		OutputTail: outputTail,
		Err:        waitErr,
	})
}

func clampVerifyTimeout(sec int) int {
	if sec <= 0 {
		return DefaultVerifyTimeoutSeconds
	}
	if sec > MaxVerifyTimeoutSeconds {
		return MaxVerifyTimeoutSeconds
	}
	return sec
}

func (r *VerificationRunner) classifyCtxError(parentCtx, runCtx context.Context, timeoutSec int, outputTail string, err error) VerifyResult {
	if parentCtx.Err() != nil {
		return VerifyResult{
			ExitCode:   130,
			OutputTail: outputTail,
			Cancelled:  true,
			Err:        fmt.Errorf("verification cancelled by agent shutdown"),
		}
	}
	if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		return VerifyResult{
			ExitCode:   124,
			OutputTail: outputTail,
			TimedOut:   true,
			Err:        fmt.Errorf("verification timed out after %ds", timeoutSec),
		}
	}
	return VerifyResult{
		ExitCode:   -1,
		OutputTail: outputTail,
		Err:        err,
	}
}

func (r *VerificationRunner) acquireRepoLock(ctx context.Context, repoName string) (func(), error) {
	r.repoLocksMu.Lock()
	if r.repoLocks == nil {
		r.repoLocks = make(map[string]chan struct{})
	}
	sem, ok := r.repoLocks[repoName]
	if !ok {
		sem = make(chan struct{}, 1)
		r.repoLocks[repoName] = sem
	}
	r.repoLocksMu.Unlock()

	select {
	case sem <- struct{}{}:
		return func() { <-sem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// ensureManagedVerifyRepo verifies that repoDir is either newly created by the
// agent or an existing directory carrying our ownership marker, rejecting
// symlinks and unmanaged pre-existing directories so git reset/clean can never
// destroy an unrelated checkout.
func ensureManagedVerifyRepo(ctx context.Context, repoDir string, gitEnv []string, logOut *tailBuffer) error {
	gitDir := filepath.Join(repoDir, ".git")
	markerPath := filepath.Join(gitDir, verifyManagedMarkerName)

	fi, err := os.Lstat(repoDir)
	if errors.Is(err, os.ErrNotExist) {
		if err := os.Mkdir(repoDir, 0o755); err != nil {
			return fmt.Errorf("creating repo dir %s: %w", repoDir, err)
		}
		applyNoDataCow(repoDir)
		if err := runGit(ctx, repoDir, gitEnv, logOut, "init", "--quiet"); err != nil {
			_ = os.RemoveAll(repoDir)
			return fmt.Errorf("git init: %w", err)
		}
		if err := os.WriteFile(markerPath, []byte("managed-by=gh-sr-verify\n"), 0o644); err != nil {
			_ = os.RemoveAll(repoDir)
			return fmt.Errorf("writing verify ownership marker: %w", err)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat repo dir %s: %w", repoDir, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refusing to use symlinked verify repo dir %s", repoDir)
	}
	if !fi.IsDir() {
		return fmt.Errorf("verify repo path %s is not a directory", repoDir)
	}

	gitFi, err := os.Lstat(gitDir)
	if err != nil {
		return fmt.Errorf("refusing to adopt unmanaged directory %s (missing agent-managed .git)", repoDir)
	}
	if gitFi.Mode()&os.ModeSymlink != 0 || !gitFi.IsDir() {
		return fmt.Errorf("refusing to adopt repo dir %s with invalid .git entry", repoDir)
	}

	markerFi, err := os.Lstat(markerPath)
	if err != nil || markerFi.Mode()&os.ModeSymlink != 0 || !markerFi.Mode().IsRegular() {
		return fmt.Errorf("refusing to adopt unmanaged git repository %s (missing %s marker)", repoDir, verifyManagedMarkerName)
	}

	// Recover cleanly from a stale index.lock left behind if a previous run
	// timed out or was killed mid-checkout (safe because we hold repoLock).
	indexLock := filepath.Join(gitDir, "index.lock")
	if lockFi, lerr := os.Lstat(indexLock); lerr == nil && lockFi.Mode().IsRegular() {
		_ = os.Remove(indexLock)
	}
	return nil
}

// prepareVerifyCheckout updates the persistent incremental git checkout in
// repoDir from bundlePath + optional diffPatch while preserving ignored build
// caches (target/, .dart_tool/, .nsh/, node_modules/).
func prepareVerifyCheckout(ctx context.Context, repoDir, bundlePath, baseRef, diffPatch, tmpDir string, gitEnv []string, logOut *tailBuffer) error {
	if err := ensureManagedVerifyRepo(ctx, repoDir, gitEnv, logOut); err != nil {
		return err
	}

	if err := fetchBundleRef(ctx, repoDir, bundlePath, baseRef, gitEnv, logOut); err != nil {
		return err
	}

	// Reset tracked state to FETCH_HEAD and clean ONLY non-ignored untracked
	// leftovers from prior patches while preserving ignored build caches and
	// standard toolchain cache directories.
	if err := runGit(ctx, repoDir, gitEnv, logOut, "checkout", "--detach", "--force", "FETCH_HEAD"); err != nil {
		return fmt.Errorf("git checkout FETCH_HEAD: %w", err)
	}
	if err := runGit(ctx, repoDir, gitEnv, logOut, "reset", "--hard", "FETCH_HEAD"); err != nil {
		return fmt.Errorf("git reset --hard FETCH_HEAD: %w", err)
	}
	if err := runGit(ctx, repoDir, gitEnv, logOut,
		"clean", "-fd",
		"-e", "target",
		"-e", ".dart_tool",
		"-e", ".nsh",
		"-e", "node_modules",
	); err != nil {
		return fmt.Errorf("git clean: %w", err)
	}

	if strings.TrimSpace(diffPatch) != "" {
		patchFile, err := os.CreateTemp(tmpDir, "verify-patch-*.patch")
		if err != nil {
			return fmt.Errorf("creating temp patch file: %w", err)
		}
		patchPath := patchFile.Name()
		defer func() { _ = os.Remove(patchPath) }()

		if _, err := patchFile.WriteString(diffPatch); err != nil {
			_ = patchFile.Close()
			return fmt.Errorf("writing temp patch file: %w", err)
		}
		if err := patchFile.Close(); err != nil {
			return fmt.Errorf("closing temp patch file: %w", err)
		}
		if err := runGit(ctx, repoDir, gitEnv, logOut, "apply", "--whitespace=nowarn", patchPath); err != nil {
			return fmt.Errorf("git apply diff_patch: %w", err)
		}
	}
	return nil
}

func fetchBundleRef(ctx context.Context, repoDir, bundlePath, baseRef string, gitEnv []string, logOut *tailBuffer) error {
	if baseRef != "HEAD" {
		if err := runGit(ctx, repoDir, gitEnv, logOut, "fetch", "--no-tags", "--force", bundlePath, baseRef); err != nil {
			return fmt.Errorf("git fetch bundle (%s): %w", baseRef, err)
		}
		return nil
	}

	firstErr := runGit(ctx, repoDir, gitEnv, nil, "fetch", "--no-tags", "--force", bundlePath, "HEAD")
	if firstErr == nil {
		return nil
	}

	// Fallback when base_ref is "HEAD" but the bundle only lists a branch ref.
	headRef, listErr := firstBundleRef(ctx, repoDir, bundlePath, gitEnv)
	if listErr != nil || headRef == "" {
		if logOut != nil {
			_, _ = logOut.Write([]byte("git fetch bundle (HEAD): " + firstErr.Error() + "\n"))
		}
		return fmt.Errorf("git fetch bundle (HEAD): %w", firstErr)
	}
	if err := runGit(ctx, repoDir, gitEnv, logOut, "fetch", "--no-tags", "--force", bundlePath, headRef); err != nil {
		return fmt.Errorf("git fetch bundle (%s): %w", headRef, err)
	}
	return nil
}

func firstBundleRef(ctx context.Context, repoDir, bundlePath string, gitEnv []string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", "-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "bundle", "list-heads", bundlePath)
	cmd.Dir = repoDir
	cmd.Env = gitEnv
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 {
			ref, verr := ValidateBaseRef(fields[1])
			if verr == nil {
				return ref, nil
			}
		}
	}
	return "", fmt.Errorf("bundle contains no refs")
}

func runGit(ctx context.Context, dir string, env []string, logOut *tailBuffer, args ...string) error {
	fullArgs := make([]string, 0, len(args)+4)
	fullArgs = append(fullArgs, "-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false")
	fullArgs = append(fullArgs, args...)
	cmd := exec.CommandContext(ctx, "git", fullArgs...)
	cmd.Dir = dir
	cmd.Env = env
	var outBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &outBuf
	err := cmd.Run()
	if err != nil {
		msg := strings.TrimSpace(outBuf.String())
		if logOut != nil && msg != "" {
			_, _ = logOut.Write([]byte("git " + strings.Join(args, " ") + ":\n" + msg + "\n"))
		}
		if msg != "" {
			return fmt.Errorf("%w: %s", err, msg)
		}
		return err
	}
	return nil
}

// resolveVerifyCommand maps an allowlisted preset name to an explicit, safe
// argv slice (never evaluated through a shell).
func resolveVerifyCommand(goOS, repoDir, preset string, verifyCfg VerifyConfig) ([]string, error) {
	rawArgv, ok := verifyCfg.Presets[preset]
	if !ok || len(rawArgv) == 0 {
		return nil, fmt.Errorf("verification preset %q is not allowlisted", preset)
	}
	argv := append([]string(nil), rawArgv...)

	if verifyCfg.defaultPresets {
		if strings.EqualFold(goOS, "windows") {
			ciScript := filepath.Join(repoDir, "bin", "ci.ps1")
			if isRegularFile(ciScript) {
				argv = []string{"powershell.exe", "-NoProfile", "-ExecutionPolicy", "Bypass", "-File", ciScript}
			} else if isRegularFile(filepath.Join(repoDir, "Cargo.toml")) && isCargoPreset(preset) {
				argv = []string{"cargo", preset}
			} else {
				return nil, fmt.Errorf("default verification script bin\\ci.ps1 not found in %s (and no Cargo.toml fallback)", repoDir)
			}
		} else {
			ciScript := filepath.Join(repoDir, "bin", "ci")
			if isRegularFile(ciScript) {
				argv = []string{ciScript}
			} else if isRegularFile(filepath.Join(repoDir, "Cargo.toml")) && isCargoPreset(preset) {
				argv = []string{"cargo", preset}
			} else {
				return nil, fmt.Errorf("default verification script ./bin/ci not found in %s (and no Cargo.toml fallback)", repoDir)
			}
		}
	}

	// Resolve repo-relative executables (e.g. "./bin/ci") against repoDir
	// because Go's exec.Command performs LookPath against the parent CWD.
	exe := argv[0]
	if !filepath.IsAbs(exe) && strings.ContainsAny(exe, `/\`) {
		if containsDotDotSegment(exe) {
			return nil, fmt.Errorf("preset %q command %q contains path traversal", preset, exe)
		}
		resolved := filepath.Join(repoDir, exe)
		if !isWithinDir(repoDir, resolved) {
			return nil, fmt.Errorf("preset %q command %q escapes repository directory", preset, exe)
		}
		argv[0] = resolved
	}
	return argv, nil
}

func isCargoPreset(preset string) bool {
	return preset == "check" || preset == "build" || preset == "test"
}

func isRegularFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func isDirectChildDir(parent, child string) bool {
	cleanParent := filepath.Clean(parent)
	cleanChild := filepath.Clean(child)
	return cleanChild != cleanParent && filepath.Dir(cleanChild) == cleanParent
}

func isWithinDir(baseDir, target string) bool {
	rel, err := filepath.Rel(filepath.Clean(baseDir), filepath.Clean(target))
	if err != nil {
		return false
	}
	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}

// isStrippedVerifyEnvKey reports whether an env key must be stripped from
// remote verification child processes.
func isStrippedVerifyEnvKey(key string) bool {
	upper := strings.ToUpper(key)
	if verifyStrippedExactKeys[upper] || verifyStrippedExactKeys[key] {
		return true
	}
	for _, prefix := range verifyStrippedPrefixes {
		if strings.HasPrefix(upper, prefix) {
			return true
		}
	}
	return false
}

// BuildVerifyEnv constructs the sanitized environment for a remote verification
// child process:
//   - Strips all APPLE_*, KEYCHAIN_*, NOTARY_*, MATCH_*, FASTLANE_*, RAILYARD_*,
//     GITHUB_TOKEN, GH_TOKEN, GH_SR_AGENT_TOKEN, INTERNAL_API_TOKEN, and
//     ACTIONS_RUNNER_INPUT_JITCONFIG variables from both host env and cfgEnv.
//   - Preserves shared concurrency-safe caches without overriding CARGO_TARGET_DIR
//     so incremental checkouts reuse their persistent target/ directory.
//   - On macOS (darwin), injects CARGO_PROFILE_DEV_DEBUG=0 and
//     CARGO_PROFILE_TEST_DEBUG=0 and ALWAYS forces CODE_SIGNING_ALLOWED=NO,
//     CODE_SIGNING_REQUIRED=NO, and EXPANDED_CODE_SIGN_IDENTITY="".
func BuildVerifyEnv(baseEnv []string, goOS, homeDir, toolCacheDir, preset string, cfgEnv map[string]string) []string {
	isWin := strings.EqualFold(goOS, "windows")
	isDarwin := strings.EqualFold(goOS, "darwin")

	envMap := make(map[string]string, len(baseEnv)+16)
	canonicalKey := make(map[string]string, len(baseEnv)+16)
	setKey := func(k, v string) {
		if isWin {
			upper := strings.ToUpper(k)
			if existing, ok := canonicalKey[upper]; ok && existing != k {
				delete(envMap, existing)
			}
			canonicalKey[upper] = k
		}
		envMap[k] = v
	}
	hasKey := func(k string) bool {
		if isWin {
			_, ok := canonicalKey[strings.ToUpper(k)]
			return ok
		}
		v, ok := envMap[k]
		return ok && v != ""
	}

	for _, entry := range baseEnv {
		k, v, ok := strings.Cut(entry, "=")
		if !ok || k == "" {
			continue
		}
		if isStrippedVerifyEnvKey(k) {
			continue
		}
		setKey(k, v)
	}

	if toolCacheDir != "" {
		setKey("RUNNER_TOOL_CACHE", toolCacheDir)
	}
	if homeDir != "" {
		if !hasKey("PUB_CACHE") {
			if isWin {
				if localAppData := envMap[canonicalKey["LOCALAPPDATA"]]; localAppData != "" {
					setKey("PUB_CACHE", filepath.Join(localAppData, "Pub", "Cache"))
				} else {
					setKey("PUB_CACHE", filepath.Join(homeDir, "AppData", "Local", "Pub", "Cache"))
				}
			} else {
				setKey("PUB_CACHE", filepath.Join(homeDir, ".pub-cache"))
			}
		}
		if !hasKey("GRADLE_USER_HOME") {
			setKey("GRADLE_USER_HOME", filepath.Join(homeDir, ".gradle"))
		}
		if !hasKey("npm_config_cache") {
			setKey("npm_config_cache", filepath.Join(homeDir, ".npm"))
		}
	}
	if !isWin && !hasKey("ANDROID_SDK_ROOT") && !hasKey("ANDROID_HOME") {
		if sdk := detectAndroidSDK(homeDir); sdk != "" {
			setKey("ANDROID_SDK_ROOT", sdk)
			setKey("ANDROID_HOME", sdk)
		}
	}

	if preset != "" {
		setKey("VERIFY_PRESET", preset)
	}

	// macOS 8 GiB RAM / disk safety defaults for Rust incremental builds.
	if isDarwin {
		setKey("CARGO_PROFILE_DEV_DEBUG", "0")
		setKey("CARGO_PROFILE_TEST_DEBUG", "0")
	}

	// Merge static non-secret config env (still strictly filtered).
	for k, v := range cfgEnv {
		if isStrippedVerifyEnvKey(k) {
			continue
		}
		setKey(k, v)
	}

	// Non-negotiable macOS security invariant: always disable Apple code signing
	// and notarization identity lookup, even if set in host env or agent.yml.
	if isDarwin {
		setKey("CODE_SIGNING_ALLOWED", "NO")
		setKey("CODE_SIGNING_REQUIRED", "NO")
		setKey("EXPANDED_CODE_SIGN_IDENTITY", "")
	}

	keys := make([]string, 0, len(envMap))
	for k := range envMap {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+envMap[k])
	}
	return out
}

func exitCodeFromErr(err error, fallback int) int {
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	return fallback
}

// tailBuffer is a concurrency-safe fixed-capacity ring buffer that retains only
// the last maxBytes written and produces valid UTF-8 on String().
type tailBuffer struct {
	mu       sync.Mutex
	buf      []byte
	maxBytes int
	pos      int
	full     bool
}

func newTailBuffer(maxBytes int) *tailBuffer {
	if maxBytes <= 0 || maxBytes > DefaultVerifyMaxOutputBytes {
		maxBytes = DefaultVerifyMaxOutputBytes
	}
	return &tailBuffer{
		buf:      make([]byte, maxBytes),
		maxBytes: maxBytes,
	}
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	n := len(p)
	if n == 0 {
		return 0, nil
	}
	if n >= b.maxBytes {
		copy(b.buf, p[n-b.maxBytes:])
		b.pos = 0
		b.full = true
		return n, nil
	}

	first := copy(b.buf[b.pos:], p)
	if first < n {
		copy(b.buf[0:], p[first:])
		b.pos = n - first
		b.full = true
	} else {
		b.pos += first
		if b.pos == b.maxBytes {
			b.pos = 0
			b.full = true
		}
	}
	return n, nil
}

// String returns the retained tail as a valid UTF-8 string whose byte length
// never exceeds b.maxBytes.
func (b *tailBuffer) String() string {
	b.mu.Lock()
	var raw []byte
	wrapped := b.full
	if !b.full {
		raw = append([]byte(nil), b.buf[:b.pos]...)
	} else {
		raw = make([]byte, b.maxBytes)
		n := copy(raw, b.buf[b.pos:])
		copy(raw[n:], b.buf[:b.pos])
	}
	b.mu.Unlock()

	if len(raw) == 0 {
		return ""
	}
	// If older bytes were evicted from the front, drop any leading UTF-8
	// continuation bytes left behind by a mid-rune cut.
	if wrapped {
		for len(raw) > 0 && !utf8.RuneStart(raw[0]) {
			raw = raw[1:]
		}
	}
	s := string(raw)
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "\uFFFD")
		for len(s) > b.maxBytes {
			_, size := utf8.DecodeRuneInString(s)
			if size <= 0 {
				break
			}
			s = s[size:]
		}
	}
	return s
}
