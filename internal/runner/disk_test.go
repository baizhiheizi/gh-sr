package runner

import (
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/an-lee/gh-sr/internal/config"
	"github.com/an-lee/gh-sr/internal/host"
	"github.com/an-lee/gh-sr/internal/testutil"
)

// decodeEncodedPowerShellCommand extracts the script body from a wrapped
// `powershell.exe -NoProfile -NonInteractive -EncodedCommand <base64>` shell
// command produced by host.Host.RunShell on a non-local Windows host.
// Mirrors encodePowerShellScript's UTF-16LE + base64 encoding. Returns the
// decoded script and ok=false if the command isn't a recognised EncodedCommand
// wrapper (e.g. tests that exercise the unsupported-host-OS branch).
func decodeEncodedPowerShellCommand(cmd string) (string, bool) {
	const marker = "-EncodedCommand "
	idx := strings.Index(cmd, marker)
	if idx < 0 {
		return "", false
	}
	payload := strings.TrimSpace(cmd[idx+len(marker):])
	raw, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		return "", false
	}
	if len(raw)%2 != 0 {
		return "", false
	}
	u16 := make([]uint16, len(raw)/2)
	for i := range u16 {
		u16[i] = uint16(raw[i*2]) | uint16(raw[i*2+1])<<8
	}
	return string(utf16.Decode(u16)), true
}

func diskMockHost(os string, mock *testutil.MockExecutor) *host.Host {
	h := host.NewHost("test", config.HostConfig{OS: os, Addr: "local"})
	h.SetConn(mock)
	return h
}

// TestParseDirSizesBatch_happyPath pins the parser contract used by
// dirSizesBatchPOSIX: tab-separated `<inst>\t<total>\t<work>\t<temp>\t<docker>`
// lines (5-field legacy/Windows shape), one per requested instance. Missing
// instances → error. The 6-field POSIX shape is covered by
// TestParseDirSizesBatch_sixFields.
func TestParseDirSizesBatch_happyPath(t *testing.T) {
	t.Parallel()
	out := "ci-1\t1000\t200\t100\t300\nci-2\t2500\t500\t250\t750\n"
	res, err := parseDirSizesBatch(out, []string{"ci-1", "ci-2"})
	if err != nil {
		t.Fatal(err)
	}
	if res["ci-1"].total != 1000 || res["ci-1"].work != 200 || res["ci-1"].temp != 100 || res["ci-1"].dockerData != 300 || res["ci-1"].dangling != 0 {
		t.Errorf("ci-1: %+v", res["ci-1"])
	}
	if res["ci-2"].total != 2500 || res["ci-2"].work != 500 || res["ci-2"].temp != 250 || res["ci-2"].dockerData != 750 || res["ci-2"].dangling != 0 {
		t.Errorf("ci-2: %+v", res["ci-2"])
	}
}

// TestParseDirSizesBatch_sixFields pins the POSIX 6-field shape
// `<inst>\t<total>\t<work>\t<temp>\t<docker>\t<dangling>`: the trailing
// dangling anonymous volume count must land in dirSizesResult.dangling, and
// a non-numeric sixth field is a parse error rather than a silent 0.
func TestParseDirSizesBatch_sixFields(t *testing.T) {
	t.Parallel()
	res, err := parseDirSizesBatch("ci-1\t1000\t200\t100\t300\t4936\n", []string{"ci-1"})
	if err != nil {
		t.Fatal(err)
	}
	if res["ci-1"].dangling != 4936 || res["ci-1"].dockerData != 300 || res["ci-1"].nocow != -1 {
		t.Errorf("ci-1: %+v", res["ci-1"])
	}
	if _, err := parseDirSizesBatch("ci-1\t1000\t200\t100\t300\tmany\n", []string{"ci-1"}); err == nil {
		t.Fatal("expected parse error for non-numeric dangling field")
	}
	// Seventh field: nodatacow status (1 set / 0 missing / -1 unknown).
	res, err = parseDirSizesBatch("a\t1\t0\t0\t0\t0\t0\nb\t1\t0\t0\t0\t0\t1\n", []string{"a", "b"})
	if err != nil {
		t.Fatal(err)
	}
	if res["a"].nocow != 0 || res["b"].nocow != 1 {
		t.Errorf("nocow field: a=%d b=%d", res["a"].nocow, res["b"].nocow)
	}
	if _, err := parseDirSizesBatch("ci-1\t1000\t200\t100\t300\t1\t1\textra\n", []string{"ci-1"}); err == nil {
		t.Fatal("expected too-many-fields error for 8-field line")
	}
}

// TestParseDirSizesBatch_missingInstance covers the truncation-detection
// branch: the script was supposed to emit one line per instance but only
// N-1 lines came back. The parser must surface an explicit error rather
// than silently dropping the missing instance.
func TestParseDirSizesBatch_missingInstance(t *testing.T) {
	t.Parallel()
	out := "ci-1\t1000\t0\t0\t0\n"
	_, err := parseDirSizesBatch(out, []string{"ci-1", "ci-2"})
	if err == nil {
		t.Fatal("expected error for missing instance")
	}
	if !strings.Contains(err.Error(), "ci-2") {
		t.Errorf("error should mention missing instance: %v", err)
	}
}

// TestParseDirSizesBatch_tooFewFields rejects lines that don't have the
// 5-field contract. Defends against a future script change that drops a
// column.
func TestParseDirSizesBatch_tooFewFields(t *testing.T) {
	t.Parallel()
	out := "ci-1\t1000\t0\t0\n"
	_, err := parseDirSizesBatch(out, []string{"ci-1"})
	if err == nil {
		t.Fatal("expected error for too-few-fields line")
	}
	if !strings.Contains(err.Error(), "too few fields") {
		t.Errorf("error should mention field count: %v", err)
	}
}

// TestBuildDirSizesBatchPOSIXScript_structure pins the structural
// contract of the batch script: a single `for inst in ...; do` loop with
// the ghsr-batch-disk-v2 sentinel and the same `du --max-depth`/`du -d`
// probe as the single-instance script. Pinned separately so a future
// refactor that re-introduces a per-instance dispatch trips this test.
func TestBuildDirSizesBatchPOSIXScript_structure(t *testing.T) {
	t.Parallel()
	s := buildDirSizesBatchPOSIXScript([]string{"ci-1", "ci-2"}, nil)
	if !strings.Contains(s, "# ghsr-batch-disk-v3") {
		t.Errorf("missing batch sentinel: %q", s)
	}
	if strings.Contains(s, "docker exec") {
		t.Errorf("native-only batch must not docker exec: %q", s)
	}
	if !strings.Contains(s, "for inst in") {
		t.Errorf("missing for-loop: %q", s)
	}
	if strings.Count(s, "for inst in") != 1 {
		t.Errorf("expected exactly one for-loop, got %d", strings.Count(s, "for inst in"))
	}
	if !strings.Contains(s, "du --max-depth") || !strings.Contains(s, "du -d 1") {
		t.Errorf("missing du GNU/BSD probe: %q", s)
	}
	// Only ONE `du` invocation per instance is needed (the loop reuses
	// the same body). The structural sentinel guards against a future
	// refactor that re-introduces a per-instance `du` outside the loop.
	if strings.Count(s, "du --max-depth=1") != 1 {
		t.Errorf("expected exactly one du --max-depth=1 invocation: %q", s)
	}
}

// TestMeasureDiskUsageBatch_linux covers the happy path on Linux: one
// SSH round-trip, three instances, sizes match the batch mock's response.
func TestMeasureDiskUsageBatch_linux(t *testing.T) {
	t.Parallel()
	h := diskMockHost("linux", &testutil.MockExecutor{
		RunFn: func(cmd string) (string, error) {
			if !strings.Contains(cmd, "for inst in") {
				t.Errorf("unexpected non-batch command: %q", cmd)
			}
			return "ci-1\t1000\t200\t100\t300\nci-2\t2500\t500\t250\t750\nstale-orphan\t500\t0\t0\t0\n", nil
		},
	})
	ci1 := config.RunnerConfig{Name: "ci", Count: 2, Repo: "o/r"}
	rcByInstance := map[string]*config.RunnerConfig{
		"ci-1": &ci1,
		"ci-2": &ci1,
	}
	entries := MeasureDiskUsageBatch(h, "host1", []string{"ci-1", "ci-2", "stale-orphan"}, rcByInstance)
	if len(entries) != 3 {
		t.Fatalf("expected 3 entries, got %d", len(entries))
	}
	if e := entries["ci-1"]; e.TotalBytes != 1000 || e.WorkBytes != 200 || e.TempBytes != 100 || e.DockerDataBytes != 300 || e.Orphan {
		t.Errorf("ci-1 unexpected: %+v", e)
	}
	if e := entries["ci-2"]; e.TotalBytes != 2500 || e.WorkBytes != 500 || e.TempBytes != 250 || e.DockerDataBytes != 750 || e.Orphan {
		t.Errorf("ci-2 unexpected: %+v", e)
	}
	if e := entries["stale-orphan"]; e.TotalBytes != 500 || !e.Orphan || e.Mode != "unknown" {
		t.Errorf("stale-orphan unexpected: %+v", e)
	}
	// Other = total - work - temp - docker. For ci-1: 1000 - 200 - 100 - 300 = 400.
	if entries["ci-1"].OtherBytes != 400 {
		t.Errorf("ci-1 OtherBytes = %d, want 400", entries["ci-1"].OtherBytes)
	}
}

// TestMeasureDiskUsageBatch_unsafeInstanceName surfaces unsafe instance
// names with Err set without spending a shell round-trip on them. Mirrors
// the per-instance API's contract.
func TestMeasureDiskUsageBatch_unsafeInstanceName(t *testing.T) {
	t.Parallel()
	var calls int
	h := diskMockHost("linux", &testutil.MockExecutor{
		RunFn: func(cmd string) (string, error) {
			calls++
			return "ok-1\t0\t0\t0\t0\n", nil
		},
	})
	entries := MeasureDiskUsageBatch(h, "host1", []string{"ok-1", "bad;name"}, nil)
	if calls != 1 {
		t.Errorf("expected 1 SSH round-trip (only safe names shipped), got %d", calls)
	}
	if entries["bad;name"].Err == nil {
		t.Errorf("expected Err for unsafe name, got %+v", entries["bad;name"])
	}
	if entries["ok-1"].Err != nil {
		t.Errorf("unexpected error for safe name: %v", entries["ok-1"].Err)
	}
}

// TestMeasureDiskUsageBatch_hostError propagates the SSH-round-trip error
// to every safe entry's Err field. Matches the per-instance API's
// "Err set, other fields zero" contract.
func TestMeasureDiskUsageBatch_hostError(t *testing.T) {
	t.Parallel()
	sentinel := errors.New("ssh: connection reset")
	h := diskMockHost("linux", &testutil.MockExecutor{
		RunFn: func(string) (string, error) {
			return "", sentinel
		},
	})
	entries := MeasureDiskUsageBatch(h, "host1", []string{"ci-1", "ci-2"}, nil)
	if len(entries) != 2 {
		t.Fatalf("expected 2 entries, got %d", len(entries))
	}
	if !errors.Is(entries["ci-1"].Err, sentinel) {
		t.Errorf("ci-1 err = %v, want sentinel", entries["ci-1"].Err)
	}
	if !errors.Is(entries["ci-2"].Err, sentinel) {
		t.Errorf("ci-2 err = %v, want sentinel", entries["ci-2"].Err)
	}
}

// TestMeasureDiskUsageBatch_windows forces the Windows dispatch branch
// on a host with OS="windows". The mocked RunFn returns the four-bucket
// layout wrapped in RunShell's UTF-16LE + base64 encoded command path;
// the mock intercepts the encoded command and returns the same tab-
// separated shape the POSIX branch would emit.
func TestMeasureDiskUsageBatch_windows(t *testing.T) {
	t.Parallel()
	h := diskMockHost("windows", &testutil.MockExecutor{
		RunFn: func(cmd string) (string, error) {
			// The Windows path uses h.RunShell which base64-encodes the
			// script; the mock returns the tabular output for any
			// invocation. We don't need to validate the script shape
			// here — the structural test for the generator guards the
			// dispatch contract.
			return "ci-1\t42\t10\t0\t5\n", nil
		},
	})
	entries := MeasureDiskUsageBatch(h, "host1", []string{"ci-1"}, nil)
	if len(entries) != 1 {
		t.Fatalf("expected 1 entry, got %d", len(entries))
	}
	if e := entries["ci-1"]; e.TotalBytes != 42 || e.WorkBytes != 10 || e.TempBytes != 0 || e.DockerDataBytes != 5 {
		t.Errorf("ci-1 unexpected: %+v", e)
	}
}

// TestClearWorkTemp_posixDispatchesToRunnerDir covers the POSIX branch of
// clearWorkTemp's runOnHostOS dispatch: on a Linux host, the dispatcher
// must invoke h.Run exactly once with the clearWorkTempPOSIX(...) script
// (recognisable by the shared `set -e` header) and propagate the runner's
// exit error verbatim. The previous coverage only exercised the
// unsupported-OS path, leaving the POSIX callback's host-side error
// propagation unverified.
func TestClearWorkTemp_posixDispatchesToRunnerDir(t *testing.T) {
	t.Parallel()
	var calls []string
	mock := &testutil.MockExecutor{
		RunFn: func(cmd string) (string, error) {
			calls = append(calls, cmd)
			return "", nil
		},
	}
	h := diskMockHost("linux", mock)
	if _, err := clearWorkTemp(h, "ci-1", false, false, false); err != nil {
		t.Fatalf("clearWorkTemp: %v", err)
	}
	if len(calls) != 1 {
		t.Fatalf("clearWorkTemp POSIX calls = %d, want 1; calls=%v", len(calls), calls)
	}
	if !strings.Contains(calls[0], "set -e") {
		t.Fatalf("clearWorkTemp POSIX script missing set -e: %q", calls[0])
	}
	if !strings.Contains(calls[0], "ci-1") {
		t.Fatalf("clearWorkTemp POSIX script should include the instance name: %q", calls[0])
	}
}

// TestClearWorkTemp_posixPropagatesRunnerError pins that clearWorkTemp's
// POSIX branch bubbles host-side failures up to the caller rather than
// silently returning nil: the dispatcher in disk.go treats a remote exec
// error as a fatal prune failure.
func TestClearWorkTemp_posixPropagatesRunnerError(t *testing.T) {
	t.Parallel()
	sentinel := fmt.Errorf("ssh connection refused")
	mock := &testutil.MockExecutor{RunFn: func(string) (string, error) {
		return "", sentinel
	}}
	h := diskMockHost("linux", mock)
	_, err := clearWorkTemp(h, "ci-1", false, false, false)
	if err == nil {
		t.Fatal("clearWorkTemp POSIX: expected propagated error, got nil")
	}
	if !strings.Contains(err.Error(), "ssh connection refused") {
		t.Fatalf("clearWorkTemp POSIX: error should wrap sentinel, got %v", err)
	}
}

// TestClearWorkTemp_windowsBranch pins the Windows-side branch of
// clearWorkTemp's runOnHostOS dispatch: a PowerShell foreach-with-Test-Path
// script that targets the same _work/_temp subdirectories. The host shim
// routes RunShell through Run with a base64 wrapper, so we assert exactly
// one host invocation carrying the encoded PowerShell payload. Requires a
// remote addr so IsLocal is false and the wrapper activates.
func TestClearWorkTemp_windowsBranch(t *testing.T) {
	t.Parallel()
	var calls []string
	mock := &testutil.MockExecutor{
		RunFn: func(cmd string) (string, error) {
			calls = append(calls, cmd)
			return "", nil
		},
	}
	h := host.NewHost("win", config.HostConfig{Addr: "runner@vps", OS: "windows", Arch: "amd64"})
	h.SetConn(mock)
	if _, err := clearWorkTemp(h, "win-ci-1", false, false, false); err != nil {
		t.Fatalf("clearWorkTemp Windows: %v", err)
	}
	if len(calls) != 1 {
		t.Fatalf("clearWorkTemp Windows calls = %d, want 1; calls=%v", len(calls), calls)
	}
	if !strings.Contains(calls[0], "powershell") || !strings.Contains(calls[0], "EncodedCommand") {
		t.Fatalf("clearWorkTemp Windows script must be base64-wrapped via powershell -EncodedCommand: %q", calls[0])
	}
}

// TestRemoveDirTree_posixDispatchesOnce pins the POSIX branch of
// removeDirTree's runOnHostOS dispatch: on Linux the dispatcher must
// issue exactly one h.Run containing the removeDirTreePOSIX(...) script
// (recognisable by the shared `set -e` header and docker-exec
// escalation block) and propagate the runner's exit error verbatim.
func TestRemoveDirTree_posixDispatchesOnce(t *testing.T) {
	t.Parallel()
	var calls []string
	mock := &testutil.MockExecutor{
		RunFn: func(cmd string) (string, error) {
			calls = append(calls, cmd)
			return "", nil
		},
	}
	h := diskMockHost("linux", mock)
	if err := removeDirTree(h, "rune-orphan-7"); err != nil {
		t.Fatalf("removeDirTree POSIX: %v", err)
	}
	if len(calls) != 1 {
		t.Fatalf("removeDirTree POSIX calls = %d, want 1; calls=%v", len(calls), calls)
	}
	if !strings.Contains(calls[0], "set -e") {
		t.Fatalf("removeDirTree POSIX script missing set -e: %q", calls[0])
	}
	if !strings.Contains(calls[0], "docker exec") {
		t.Fatalf("removeDirTree POSIX script should include docker exec escalation: %q", calls[0])
	}
	if !strings.Contains(calls[0], "rune-orphan-7") {
		t.Fatalf("removeDirTree POSIX script should include instance name: %q", calls[0])
	}
}

// TestRemoveDirTree_posixPropagatesRunnerError pins that removeDirTree's
// POSIX branch bubbles host-side failures up to the caller (the prune path
// uses this error to mark the instance failed in PruneResult.Err).
func TestRemoveDirTree_posixPropagatesRunnerError(t *testing.T) {
	t.Parallel()
	sentinel := fmt.Errorf("ssh connection reset")
	mock := &testutil.MockExecutor{RunFn: func(string) (string, error) {
		return "", sentinel
	}}
	h := diskMockHost("linux", mock)
	err := removeDirTree(h, "rune-orphan-7")
	if err == nil {
		t.Fatal("removeDirTree POSIX: expected propagated error, got nil")
	}
	if !strings.Contains(err.Error(), "ssh connection reset") {
		t.Fatalf("removeDirTree POSIX: error should wrap sentinel, got %v", err)
	}
}

// TestPruneInstance_orphanIncludeOrphans_noAutostart covers the
// orphan-with-IncludeOrphans branch in PruneInstance when the orphan has
// NO autostart unit: the branch must report the would-be `remove orphan
// directory ...` action and skip removeDirTree under --dry-run. RC is nil
// to flag the instance as orphan; --include-orphans opts in.
func TestPruneInstance_orphanIncludeOrphans_noAutostart(t *testing.T) {
	t.Parallel()
	m := newManager("")
	mock := &testutil.MockExecutor{RunFn: func(cmd string) (string, error) {
		// Autostart helpers probe for known service names; return "no" so
		// the uninstall skip-path is taken.
		if strings.Contains(cmd, "&& echo yes || echo no") {
			return "no\n", nil
		}
		return "", nil
	}}
	h := diskMockHost("linux", mock)
	res := m.PruneInstance(h, "host1", "orphan-7", nil, false, PruneOptions{DryRun: true, IncludeOrphans: true})
	if res.Err != nil {
		t.Fatalf("dry-run orphan prune: %v", res.Err)
	}
	if res.Skipped {
		t.Fatalf("IncludeOrphans must not skip; got %+v", res)
	}
	if len(res.Actions) != 1 {
		t.Fatalf("orphan prune actions = %d, want 1; got %+v", len(res.Actions), res)
	}
	if !strings.Contains(res.Actions[0], "orphan") {
		t.Fatalf("orphan prune action should mention orphan: %q", res.Actions[0])
	}
}

// TestDiskDispatchers_unsupportedHostOS locks in the runOnHostOS fallback for
// the dispatchers in disk.go (#229): when h.OS is neither "windows" nor
// "linux"/"darwin", clearWorkTemp / removeDirTree must both return
// the "unsupported host OS" error and never invoke the remote host. The
// refactor that moved the hand-rolled switches onto runOnHostOS would be
// a regression if it dropped the error.
func TestDiskDispatchers_unsupportedHostOS(t *testing.T) {
	t.Parallel()
	mock := &testutil.MockExecutor{}
	h := diskMockHost("freebsd", mock)

	if _, err := clearWorkTemp(h, "ci-1", false, false, false); err == nil {
		t.Fatal("clearWorkTemp: expected unsupported-host-OS error, got nil")
	}
	if err := removeDirTree(h, "ci-1"); err == nil {
		t.Fatal("removeDirTree: expected unsupported-host-OS error, got nil")
	}
	if len(mock.Calls) != 0 {
		t.Fatalf("unsupported OS must not invoke the host, got %d call(s)", len(mock.Calls))
	}
	_, e1 := clearWorkTemp(h, "ci-1", false, false, false)
	for _, err := range []error{
		e1,
		removeDirTree(h, "ci-1"),
	} {
		if !strings.Contains(err.Error(), "freebsd") {
			t.Fatalf("error should mention the offending OS, got: %v", err)
		}
	}
}

func TestPOSIXScripts_includeSetE(t *testing.T) {
	t.Parallel()
	for name, script := range map[string]string{
		"clearWorkTemp": clearWorkTempPOSIX("ci-1", false, false, false),
		"removeDir":     removeDirTreePOSIX("ci-1"),
	} {
		if !strings.Contains(script, "set -e") {
			t.Fatalf("%s script missing set -e", name)
		}
	}
}

func TestPruneInstance_skipsBusy(t *testing.T) {
	t.Parallel()
	m := newManager("")
	h := diskMockHost("linux", &testutil.MockExecutor{})
	rc := config.RunnerConfig{Name: "ci", Count: 1}
	res := m.PruneInstance(h, "host1", "ci-1", &rc, true, PruneOptions{})
	if !res.Skipped || res.Reason != "busy" {
		t.Fatalf("got %+v", res)
	}
}

func TestPruneInstance_clearWorkTemp_dryRun(t *testing.T) {
	t.Parallel()
	m := newManager("")
	mock := &testutil.MockExecutor{}
	h := diskMockHost("linux", mock)
	rc := config.RunnerConfig{Name: "ci", Count: 1}
	res := m.PruneInstance(h, "host1", "ci-1", &rc, false, PruneOptions{DryRun: true})
	if res.Skipped {
		t.Fatalf("unexpected skip: %+v", res)
	}
	if len(res.Actions) == 0 {
		t.Fatal("expected actions")
	}
	if len(mock.Calls) > 0 {
		t.Fatalf("dry-run should not run remote commands, got %d calls", len(mock.Calls))
	}
}

func TestPruneInstance_defaultKeepsDockerCache(t *testing.T) {
	t.Parallel()
	m := newManager("")
	mock := &testutil.MockExecutor{}
	h := diskMockHost("linux", mock)
	rc := config.RunnerConfig{Name: "ci", Count: 1, Profile: "agentic"}
	res := m.PruneInstance(h, "host1", "ci-1", &rc, false, PruneOptions{DryRun: true})
	for _, a := range res.Actions {
		if strings.Contains(a, "docker cache") {
			t.Fatalf("default should keep docker cache: %q", a)
		}
	}
}

func TestPruneInstance_pruneCacheIncludesDockerPrune(t *testing.T) {
	t.Parallel()
	m := newManager("")
	mock := &testutil.MockExecutor{}
	h := diskMockHost("linux", mock)
	rc := config.RunnerConfig{Name: "ci", Count: 1, Profile: "agentic"}
	res := m.PruneInstance(h, "host1", "ci-1", &rc, false, PruneOptions{DryRun: true, PruneCache: true})
	found := false
	for _, a := range res.Actions {
		if strings.Contains(a, "docker cache") {
			found = true
		}
	}
	if !found {
		t.Fatal("expected inner docker cache prune action with --prune-cache")
	}
}

// TestPruneInnerDockerCache_innerDockerDown covers the guard branch:
// clearWorkTempPOSIX's appended prune block runs `docker info` first;
// if the inner dockerd isn't responding, the script must short-circuit
// with a descriptive error and NOT run the destructive
// `docker system prune -af --volumes`.
//
// As of the 2026-08-15 clear+prune fold the clear and prune run inside
// one SSH round-trip; the inner `docker info` probe keeps the destructive
// prune from running when the inner dockerd is down. The real
// `runWithCapture` helper in internal/host/exec.go appends the captured
// stderr to the returned error, so the "inner dockerd not responding"
// message reaches the caller through the wrapped err. The MockExecutor
// used here doesn't capture stderr, so the test injects the descriptive
// message directly via the returned error to mirror the production
// stderr surface.
func TestPruneInnerDockerCache_innerDockerDown(t *testing.T) {
	t.Parallel()
	var calls []string
	h := diskMockHost("linux", &testutil.MockExecutor{
		RunFn: func(cmd string) (string, error) {
			calls = append(calls, cmd)
			// Single combined clear+prune SSH call: probe fails (exit 1).
			// The error embeds the descriptive message to mirror
			// production stderr capture.
			return "", errors.New("exit status 1: inner dockerd not responding in gh-sr-my-1; skipped cache prune")
		},
	})
	m := newManager("")
	rc := config.RunnerConfig{Name: "ag", Count: 1, Profile: "agentic"}
	res := m.PruneInstance(h, "host1", "ci-1", &rc, false, PruneOptions{PruneCache: true})
	if res.Err == nil {
		t.Fatal("expected error when inner dockerd is down")
	}
	if !strings.Contains(res.Err.Error(), "inner dockerd not responding") {
		t.Errorf("expected descriptive error, got %v", res.Err)
	}
	if len(calls) != 1 {
		t.Errorf("expected 1 SSH call (folded clear+prune), got %d: %v", len(calls), calls)
	}
	if len(calls) == 1 && !strings.Contains(calls[0], `docker exec "gh-sr-ci-1" sh -c '`) {
		t.Errorf("folded probe+prune must run under docker exec sh -c, got %q", calls[0])
	}
}

// TestPruneInnerDockerCache_happyPath covers the happy path: probe
// returns "ok" so the destructive prune runs. After the 2026-08-15
// clear+prune fold, the clear AND the probe+prune live inside one SSH
// round-trip. The test verifies PruneInstance returns nil on success and
// that the single SSH call carries both `docker info` and
// `docker system prune` (alongside the clear script's `clear_one` body).
func TestPruneInnerDockerCache_happyPath(t *testing.T) {
	t.Parallel()
	var calls []string
	h := diskMockHost("linux", &testutil.MockExecutor{
		RunFn: func(cmd string) (string, error) {
			calls = append(calls, cmd)
			return "", nil
		},
	})
	m := newManager("")
	rc := config.RunnerConfig{Name: "ag", Count: 1, Profile: "agentic"}
	res := m.PruneInstance(h, "host1", "ci-1", &rc, false, PruneOptions{PruneCache: true})
	if res.Err != nil {
		t.Fatalf("unexpected error: %v", res.Err)
	}
	if len(calls) != 1 {
		t.Fatalf("expected 1 SSH call (folded clear+prune), got %d: %v", len(calls), calls)
	}
	if !strings.Contains(calls[0], "clear_one") {
		t.Errorf("single SSH call should include the clear body, got %q", calls[0])
	}
	if !strings.Contains(calls[0], `docker exec "gh-sr-ci-1" sh -c '`) {
		t.Errorf("single SSH call must run under docker exec sh -c, got %q", calls[0])
	}
	if !strings.Contains(calls[0], "docker info") {
		t.Errorf("single SSH call should include the probe, got %q", calls[0])
	}
	if !strings.Contains(calls[0], "docker system prune") {
		t.Errorf("single SSH call should include the prune, got %q", calls[0])
	}
}

// TestPruneInnerDockerCache_probeError covers the case where the underlying
// SSH call fails (e.g. host unreachable). PruneInstance must surface a
// non-nil error and must not silently succeed — destructive `docker system
// prune` lives behind the probe branch on the remote side, so the same
// script handles probe-error and prune-error uniformly.
//
// After the 2026-08-15 clear+prune fold, the "inner docker cache prune in
// <name>:" wrapper prefix lives inside the script body. When SSH itself
// fails (this case), the script never runs and the wrapper prefix is not
// emitted — only the raw SSH error reaches the caller. The test asserts
// the non-nil error; the script-side wrapper is exercised by
// TestPruneInnerDockerCache_innerDockerDown which probes a healthy SSH
// with a deliberately-failing inner command.
func TestPruneInnerDockerCache_probeError(t *testing.T) {
	t.Parallel()
	h := diskMockHost("linux", &testutil.MockExecutor{
		RunFn: func(cmd string) (string, error) {
			return "", errors.New("ssh: connection reset")
		},
	})
	m := newManager("")
	rc := config.RunnerConfig{Name: "ag", Count: 1, Profile: "agentic"}
	res := m.PruneInstance(h, "host1", "ci-1", &rc, false, PruneOptions{PruneCache: true})
	if res.Err == nil {
		t.Fatal("expected error when SSH fails")
	}
	if !strings.Contains(res.Err.Error(), "ssh: connection reset") {
		t.Errorf("err = %v, want raw SSH error surfaced", res.Err)
	}
}

func TestClearWorkTempPOSIX_escalatesForContainerMode(t *testing.T) {
	t.Parallel()
	script := clearWorkTempPOSIX("rune-agentic-3", true, false, false)
	if !strings.Contains(script, "docker exec") {
		t.Fatal("container mode should try docker exec for root-owned _work files")
	}
	if !strings.Contains(script, "gh-sr-rune-agentic-3") {
		t.Fatalf("expected container name in script, got: %s", script)
	}
	if !strings.Contains(script, "sudo -n") {
		t.Fatal("expected host sudo fallback")
	}
}

func TestClearWorkTempPOSIX_nativeSkipsDockerExec(t *testing.T) {
	t.Parallel()
	script := clearWorkTempPOSIX("ci-1", false, false, false)
	if strings.Contains(script, "docker exec") {
		t.Fatal("native mode should not use docker exec")
	}
	if !strings.Contains(script, "sudo -n") {
		t.Fatal("expected host sudo fallback")
	}
}

// TestClearWorkTempPOSIX_containerPruneCache_emitsPruneBlock pins the
// 2026-08-15 clear+prune fold: when both containerMode and pruneCache are
// true, the generated script carries the inner docker prune block (probe +
// `docker system prune`) in addition to the clear body — all inside one
// SSH round-trip. The single-SSH invariant matters on
// `gh sr prune --prune-cache` against a fleet of container-mode runners.
func TestClearWorkTempPOSIX_containerPruneCache_emitsPruneBlock(t *testing.T) {
	t.Parallel()
	script := clearWorkTempPOSIX("rune-agentic-3", true, true, false)
	if !strings.Contains(script, "clear_one") {
		t.Fatal("expected clear body in script")
	}
	if !strings.Contains(script, "docker info") {
		t.Fatal("expected inner dockerd probe in prune block")
	}
	if !strings.Contains(script, "docker system prune") {
		t.Fatal("expected destructive prune in prune block")
	}
	if !strings.Contains(script, "gh-sr-rune-agentic-3") {
		t.Fatal("expected container name in script")
	}
}

// TestClearWorkTempPOSIX_containerPruneCache_runsAfterPlainClear catches the
// control-flow case where _work/_temp were already clearable by the host user:
// the script must still run the requested inner Docker prune instead of
// returning success immediately after the clear loop.
func TestClearWorkTempPOSIX_containerPruneCache_runsAfterPlainClear(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	runnerDir := filepath.Join(home, ".gh-sr", "runners", "ci-1")
	if err := os.MkdirAll(filepath.Join(runnerDir, "_work"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(runnerDir, "_temp"), 0o755); err != nil {
		t.Fatal(err)
	}

	binDir := t.TempDir()
	dockerLog := filepath.Join(t.TempDir(), "docker.log")
	dockerPath := filepath.Join(binDir, "docker")
	dockerScript := `#!/bin/sh
printf '%s\n' "$*" >> "$DOCKER_LOG"
exit 0
`
	if err := os.WriteFile(dockerPath, []byte(dockerScript), 0o755); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command("sh", "-c", clearWorkTempPOSIX("ci-1", true, true, false))
	cmd.Env = append(os.Environ(),
		"HOME="+home,
		"PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"DOCKER_LOG="+dockerLog,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("script failed: %v\n%s", err, out)
	}

	log, err := os.ReadFile(dockerLog)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(log), "exec gh-sr-ci-1 sh -c") {
		t.Fatalf("expected prune docker exec after plain clear, log:\n%s", log)
	}
	if !strings.Contains(string(log), "docker system prune") {
		t.Fatalf("expected inner prune script in docker exec args, log:\n%s", log)
	}
}

// TestClearWorkTempPOSIX_containerNoPruneCache_skipsPruneBlock guards
// against an over-eager fold: when pruneCache is false the script must NOT
// emit the inner docker prune block, even on container-mode runners.
// Otherwise a default `gh sr prune` against agentic runners would
// accidentally drop the inner docker cache — the explicit --prune-cache
// gate is what preserves the "default keeps cache" behaviour that
// `TestPruneInstance_defaultKeepsDockerCache` pins at the Go level.
func TestClearWorkTempPOSIX_containerNoPruneCache_skipsPruneBlock(t *testing.T) {
	t.Parallel()
	script := clearWorkTempPOSIX("rune-agentic-3", true, false, false)
	if strings.Contains(script, "docker system prune") {
		t.Fatal("container mode without pruneCache must not emit the destructive prune")
	}
}

// TestClearWorkTempPOSIX_nativePruneCache_skipsPruneBlock covers the
// shape mismatch where the caller asks for pruneCache on a native (not
// container-mode) runner: pruneCache is only meaningful when the inner
// dockerd is reachable, so the script must NOT emit the prune block.
// The Go-level PruneInstance already guards containerMode &&
// opts.PruneCache before reaching this code path; the test pins that the
// script generator respects the same gate.
func TestClearWorkTempPOSIX_nativePruneCache_skipsPruneBlock(t *testing.T) {
	t.Parallel()
	script := clearWorkTempPOSIX("ci-1", false, true, false)
	if strings.Contains(script, "docker system prune") {
		t.Fatal("native mode with pruneCache must not emit the destructive prune")
	}
}

// TestClearWorkTempPOSIX_containerPruneCache_wrapsPruneScriptInSh_c pins
// the 2026-08-17 safety property that the folded prune block wraps the inner
// prune script in `sh -c '…'`. Without the sh -c boundary, dockerExecCommand
// concatenates `docker exec <name> <multi-line-script>` and the host-side
// shell (which is parsing clearWorkTempPOSIX) consumes the if/then/fi
// branches and the `docker system prune` line itself, running them against
// the host's dockerd instead of the container's. PR #412 applies the same
// fix to the standalone pruneInnerDockerCache; this test guards the folded
// variant.
func TestClearWorkTempPOSIX_containerPruneCache_wrapsPruneScriptInSh_c(t *testing.T) {
	t.Parallel()
	script := clearWorkTempPOSIX("rune-agentic-3", true, true, false)
	// The prune docker exec must wrap the inner script in `sh -c '…'`.
	// The inner script's leading byte is a newline (it starts with
	// "\nif ! docker info …"), so we look for the boundary between the
	// exec invocation and the sh -c wrapper rather than for an immediately-
	// adjacent `sh -c 'docker info`. The literal `sh -c '` followed by a
	// newline is unambiguous: no host-side shell construct in the clear
	// body emits that exact sequence.
	if !strings.Contains(script, "sh -c '\n") {
		t.Fatalf("prune docker exec must wrap inner script in sh -c, got: %s", script)
	}
}

func TestContainerEscalation_quotesContainerAndCommand(t *testing.T) {
	t.Parallel()
	script := containerEscalation("gh-sr-rune-1", `for sub in _work _temp; do rm -rf "$sub"; done`)
	if !strings.Contains(script, "docker exec") {
		t.Fatal("expected docker exec invocation")
	}
	if !strings.Contains(script, "docker start") {
		t.Fatal("expected docker start fallback")
	}
	// QuoteContainerName wraps the name in Go-style double quotes via strconv.Quote.
	if !strings.Contains(script, `"gh-sr-rune-1"`) {
		t.Fatalf("expected double-quoted container name, got: %s", script)
	}
	if !strings.Contains(script, "sh -c") {
		t.Fatal("expected shell wrapper for the inner command")
	}
	if !strings.Contains(script, `for sub in _work _temp; do rm -rf "$sub"; done`) {
		t.Fatalf("inner command should appear verbatim inside the sh -c quote, got: %s", script)
	}
}

func TestContainerEscalation_handlesSpacesInName(t *testing.T) {
	t.Parallel()
	script := containerEscalation("weird name", `echo hi`)
	// QuoteContainerName wraps spaces in Go-style double quotes via strconv.Quote.
	if !strings.Contains(script, `"weird name"`) {
		t.Fatalf("expected double-quoted container name with spaces, got: %s", script)
	}
}

func TestPasswordlessSudo_setsSUDOVariable(t *testing.T) {
	t.Parallel()
	script := passwordlessSudo()
	if !strings.Contains(script, "SUDO=") {
		t.Fatal("expected SUDO variable assignment")
	}
	if !strings.Contains(script, "sudo -n true") {
		t.Fatal("expected passwordless sudo probe")
	}
	if !strings.Contains(script, "sudo -n'") {
		t.Fatal("expected sudo -n prefix assignment when probe succeeds")
	}
}

func TestRemoveDirTreePOSIX_usesSharedEscalationHelpers(t *testing.T) {
	t.Parallel()
	script := removeDirTreePOSIX("rune-orphan-7")
	// Both helpers should appear: docker exec escalation + sudo probe.
	if !strings.Contains(script, "docker exec") {
		t.Fatal("expected docker exec escalation in removeDirTreePOSIX")
	}
	if !strings.Contains(script, "sudo -n true") {
		t.Fatal("expected passwordless sudo probe in removeDirTreePOSIX")
	}
	if !strings.Contains(script, "rm -rf /runner-state") {
		t.Fatal("expected inner command to reach the container")
	}
	if !strings.Contains(script, "runner-state/rune-orphan-7") && !strings.Contains(script, `runners/rune-orphan-7`) {
		t.Fatalf("expected runner dir var to point at rune-orphan-7, got: %s", script)
	}
}

func TestPruneInstance_neverTouchesRunnerRegistration(t *testing.T) {
	t.Parallel()
	m := newManager("")
	mock := &testutil.MockExecutor{Responses: []string{""}}
	h := diskMockHost("linux", mock)
	rc := config.RunnerConfig{Name: "ci", Count: 1}
	_ = m.PruneInstance(h, "host1", "ci-1", &rc, false, PruneOptions{})
	for _, cmd := range mock.Calls {
		if strings.Contains(cmd, ".runner") {
			t.Fatalf("prune must not touch .runner: %q", cmd)
		}
	}
}

func TestFormatBytesHuman(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in   int64
		want string
	}{
		{0, "0 B"},
		{1, "1 B"},
		{512, "512 B"},
		{1023, "1023 B"},
		{1024, "1.0 KiB"},
		{2 * 1024, "2.0 KiB"},
		{1024*1024 - 1, "1024.0 KiB"}, // boundary: just under MiB still renders as KiB
		{1024 * 1024, "1.0 MiB"},
		{500 * 1024 * 1024, "500.0 MiB"},
		{1024*1024*1024 - 1, "1024.0 MiB"}, // boundary: just under GiB still renders as MiB
		{1024 * 1024 * 1024, "1.0 GiB"},
		{2 * 1024 * 1024 * 1024, "2.0 GiB"},
		{50 * 1024 * 1024 * 1024, "50.0 GiB"},
		{-1, "0 B"}, // negative input clamps to zero
		{-1024, "0 B"},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(fmt.Sprintf("%d_to_%s", tc.in, tc.want), func(t *testing.T) {
			t.Parallel()
			if got := FormatBytesHuman(tc.in); got != tc.want {
				t.Errorf("FormatBytesHuman(%d) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestAppendFormatBytesHuman(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in   int64
		want string
	}{
		{0, "0 B"},
		{512, "512 B"},
		{1024, "1.0 KiB"},
		{1024 * 1024, "1.0 MiB"},
		{1024 * 1024 * 1024, "1.0 GiB"},
		{-1, "0 B"},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(fmt.Sprintf("%d_to_%s", tc.in, tc.want), func(t *testing.T) {
			t.Parallel()
			got := string(appendFormatBytesHuman(nil, tc.in))
			if got != tc.want {
				t.Errorf("appendFormatBytesHuman(%d) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// BenchmarkFormatBytesHuman exercises the per-row size formatter that runs
// 5× per runner instance per `gh sr disk` listing plus once per host for the
// doctor disk-entry path. Per-call alloc drops compound across listings with
// many runners, so this benchmark pins the cost on the hot path.
func BenchmarkFormatBytesHuman(b *testing.B) {
	samples := []int64{
		0, 512, 2 * 1024, 5 * 1024 * 1024, 500 * 1024 * 1024,
		2 * 1024 * 1024 * 1024, 50 * 1024 * 1024 * 1024,
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for _, sz := range samples {
			_ = FormatBytesHuman(sz)
		}
	}
}

func BenchmarkAppendFormatBytesHuman(b *testing.B) {
	samples := []int64{
		0, 512, 2 * 1024, 5 * 1024 * 1024, 500 * 1024 * 1024,
		2 * 1024 * 1024 * 1024, 50 * 1024 * 1024 * 1024,
	}
	dst := make([]byte, 0, 24)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for _, sz := range samples {
			dst = appendFormatBytesHuman(dst[:0], sz)
		}
	}
}

func TestDiskWarnThresholdBytes(t *testing.T) {
	t.Parallel()
	want := int64(50) * 1024 * 1024 * 1024
	if got := DiskWarnThresholdBytes(); got != want {
		t.Fatalf("got %d want %d", got, want)
	}
}

func TestSafeRunnerInstanceName(t *testing.T) {
	t.Parallel()
	if err := SafeRunnerInstanceName("ci-1"); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", ".", "..", "a/b", "a\nb", `a";rm -rf`} {
		if err := SafeRunnerInstanceName(bad); err == nil {
			t.Fatalf("expected error for %q", bad)
		}
	}
}

// TestPosixRunnerDirVar locks the POSIX double-quoted shell escape contract
// that posixRunnerDirVar feeds into posixScriptHeader (and through it into the
// disk-prune scripts that `gh sr disk` and `gh sr prune` send to the host).
// The escape runes — backslash, double-quote, dollar, backtick — must each be
// neutralised; if any one slips through, the resulting script can break out of
// the quoted string and execute attacker-controlled content on the host.
// The refactor that introduced posixInstanceEscaper (see commit
// repo-assist/perf-posix-dir-var-no-allocs-2026-07-10) replaced a per-call
// strings.NewReplacer with a shared package-level value; this test guards
// against accidental shape changes during future edits.
func TestPosixRunnerDirVar(t *testing.T) {
	t.Parallel()
	// Expected output bytes are computed by feeding the input through the
	// package's posixInstanceEscaper and stitching on the constant prefix
	// and suffix. The metacharacter escapes mirror strings.NewReplacer's
	// first-match order: backslash is doubled, then double-quote, dollar,
	// and backtick each get a leading backslash.
	cases := []struct {
		name     string
		instance string
		want     string
	}{
		{"plain", "ci-1", `dir="$HOME/.gh-sr/runners/ci-1"`},
		{"with_hyphen", "ci-runner-prod-01", `dir="$HOME/.gh-sr/runners/ci-runner-prod-01"`},
		// Each metacharacter must be backslash-escaped so it cannot break
		// out of the surrounding double-quoted string. The expected output
		// below mirrors what `posixInstanceEscaper.Replace` produces when
		// run against the input byte sequence (see commit message for the
		// canonical "before/after" trace).
		{"backslash", "a\\b", `dir="$HOME/.gh-sr/runners/a\\b"`},
		{"double_quote", "a\"b", `dir="$HOME/.gh-sr/runners/a\"b"`},
		{"dollar", "a$b", `dir="$HOME/.gh-sr/runners/a\$b"`},
		{"backtick", "a`b", "dir=\"$HOME/.gh-sr/runners/a\\`b\""},
		{"all_meta", "$\"\\`", "dir=\"$HOME/.gh-sr/runners/\\$\\\"\\\\\\`\""},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := posixRunnerDirVar(tc.instance)
			if got != tc.want {
				t.Fatalf("posixRunnerDirVar(%q):\n  got:  %s\n  want: %s", tc.instance, got, tc.want)
			}
			// Defensive: the returned string must always start with the
			// well-known `dir="$HOME/.gh-sr/runners/` prefix and end with a
			// closing double-quote; downstream scripts grep for these
			// anchors when parsing the variable.
			if !strings.HasPrefix(got, `dir="$HOME/.gh-sr/runners/`) || !strings.HasSuffix(got, `"`) {
				t.Fatalf("posixRunnerDirVar(%q) shape changed: %s", tc.instance, got)
			}
		})
	}
}

// TestPosixRunnerDirVar_concurrent exercises the shared posixInstanceEscaper
// under -race to confirm strings.Replacer.Replace is safe for the concurrent
// caller pattern (each host.Run call inside the disk-prune path can fire from
// its own goroutine when a Manager fans out across hosts).
func TestPosixRunnerDirVar_concurrent(t *testing.T) {
	t.Parallel()
	const goroutines = 16
	const iters = 200
	done := make(chan error, goroutines)
	for g := 0; g < goroutines; g++ {
		g := g
		go func() {
			for i := 0; i < iters; i++ {
				want := `dir="$HOME/.gh-sr/runners/ci-1"`
				if got := posixRunnerDirVar("ci-1"); got != want {
					done <- fmt.Errorf("g=%d i=%d: got %q want %q", g, i, got, want)
					return
				}
			}
			done <- nil
		}()
	}
	for g := 0; g < goroutines; g++ {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
}

// TestBuildDirSizesBatchPOSIXScript_containerMeasurement pins the
// container-mode measurement block: every container-mode instance gets a
// `[ "$inst" = <name> ]` string comparison (not a glob pattern), the derived
// `gh-sr-<inst>` container name, and ONE docker exec that prints the
// in-container docker-data size followed by the dangling anonymous volume
// count. Instances outside the containers map take no exec at all.
func TestBuildDirSizesBatchPOSIXScript_containerMeasurement(t *testing.T) {
	t.Parallel()
	s := buildDirSizesBatchPOSIXScript([]string{"ci-1", "ci-2", "a*b"}, map[string]bool{"ci-1": true, "a*b": true})
	// names are sorted so the emitted comparisons are deterministic
	if !strings.Contains(s, `[ "$inst" = "a*b" ] || [ "$inst" = "ci-1" ]`) {
		t.Fatalf("expected [ = ] comparisons for the container-mode instances, got:\n%s", s)
	}
	if strings.Contains(s, `[ "$inst" = "ci-2" ]`) {
		t.Fatalf("native instance must not be measured via docker exec:\n%s", s)
	}
	if strings.Count(s, "docker exec") != 1 {
		t.Fatalf("expected exactly one docker exec in the loop body, got %d:\n%s", strings.Count(s, "docker exec"), s)
	}
	for _, want := range []string{
		`docker exec "$cname"`, `cname="gh-sr-$inst"`, "du -sk /runner-state/docker-data",
		"docker volume ls -qf dangling=true", `grep -cE "^[0-9a-f]{64}$"`,
		`printf '%s\t%s\t%s\t%s\t%s\t%s\t%s\n'`, "total=$((total - docker_du + docker))",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %q in script:\n%s", want, s)
		}
	}
	if strings.Contains(s, `case "$inst" in`) {
		t.Fatalf("instance matching must not use a case/glob pattern (a `*` in a safe-set name would over-match):\n%s", s)
	}
	// nodatacow probe: btrfs-only, instance dir + docker-data, 7th field.
	for _, want := range []string{`stat -f -c %T "$dir"`, "command -v lsattr", `lsattr -d "$dir"`, "lsattr -d /runner-state/docker-data", `sed -n 3p`, `"$cdock"`, "*C*) nocow=1", `"$nocow"`} {
		if !strings.Contains(s, want) {
			t.Errorf("missing nodatacow probe %q in script:\n%s", want, s)
		}
	}
}

// TestPosixNoDataCowScript pins the create-time nodatacow application: the
// instance dir and its docker-data/_work/_temp subdirs each get the btrfs
// guarded `chattr +C` snippet, and the post-rebuild in-container variant
// targets the root-owned docker-data tree through docker exec on the
// `gh-sr-<instance>` container.
func TestPosixNoDataCowScript(t *testing.T) {
	t.Parallel()
	s := posixNoDataCowScript("/home/u/.gh-sr/runners/ci-1")
	for _, want := range []string{
		"chattr +C '/home/u/.gh-sr/runners/ci-1'",
		"chattr +C '/home/u/.gh-sr/runners/ci-1/docker-data'",
		"chattr +C '/home/u/.gh-sr/runners/ci-1/_work'",
		"chattr +C '/home/u/.gh-sr/runners/ci-1/_temp'",
		`[ "$(stat -f -c %T '/home/u/.gh-sr/runners/ci-1' 2>/dev/null)" = "btrfs" ]`,
		"|| true",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %q in:\n%s", want, s)
		}
	}
	if strings.Count(s, "chattr +C") != 4 {
		t.Errorf("expected 4 chattr invocations, got %d", strings.Count(s, "chattr +C"))
	}
	in := applyNoDataCowInContainerScript("ci-1")
	for _, want := range []string{`docker exec "gh-sr-ci-1" sh -c '`, "find /runner-state/docker-data -type d -exec chattr +C {} +"} {
		if !strings.Contains(in, want) {
			t.Errorf("in-container script missing %q: %s", want, in)
		}
	}
}

// TestMeasureDiskUsageBatch_containerDanglingCount covers the 6-field
// output end to end: container-mode instances get DanglingVolumes populated
// from the in-container count, native instances keep the short shape, and
// only container-mode + orphan instances are routed to the docker exec path.
func TestMeasureDiskUsageBatch_containerDanglingCount(t *testing.T) {
	t.Parallel()
	var gotScript string
	h := diskMockHost("linux", &testutil.MockExecutor{
		RunFn: func(cmd string) (string, error) {
			gotScript = cmd
			return "ag-1\t9000\t1000\t0\t8000\t4936\nnat-1\t5000\t1000\t0\t0\ngone-1\t0\t0\t0\t0\t0\n", nil
		},
	})
	agentic := config.RunnerConfig{Name: "ag", Count: 1, Profile: "agentic"}
	native := config.RunnerConfig{Name: "nat", Count: 1}
	entries := MeasureDiskUsageBatch(h, "host1", []string{"ag-1", "nat-1", "gone-1"}, map[string]*config.RunnerConfig{"ag-1": &agentic, "nat-1": &native})
	if e := entries["ag-1"]; e.Err != nil || e.DanglingVolumes != 4936 || e.DockerDataBytes != 8000 || e.OtherBytes != 0 || e.Mode != "container" {
		t.Errorf("ag-1 unexpected: %+v", e)
	}
	if e := entries["nat-1"]; e.Err != nil || e.DanglingVolumes != 0 || e.Mode != "native" {
		t.Errorf("nat-1 unexpected: %+v", e)
	}
	if !strings.Contains(gotScript, `[ "$inst" = "ag-1" ] || [ "$inst" = "gone-1" ]`) {
		t.Errorf("container-mode + orphan instances must take the docker exec path:\n%s", gotScript)
	}
	if strings.Contains(gotScript, `[ "$inst" = "nat-1" ]`) {
		t.Errorf("native instance must not take the docker exec path:\n%s", gotScript)
	}
}

// TestPruneInstance_busyContainerRunnerStillSweeps pins the busy branch for
// container-mode runners: _work/_temp stay untouched (Skipped, reason busy)
// but the inner-Docker garbage sweep runs — dangling anonymous volumes and
// untagged images are referenced by nothing, so a mid-job sweep is safe and
// exactly when leaks accumulate. KeepVolumes restores the plain skip.
func TestPruneInstance_busyContainerRunnerStillSweeps(t *testing.T) {
	t.Parallel()
	var calls []string
	h := diskMockHost("linux", &testutil.MockExecutor{RunFn: func(cmd string) (string, error) {
		calls = append(calls, cmd)
		return "ghsr-swept-volumes=12\n", nil
	}})
	m := newManager("")
	rc := config.RunnerConfig{Name: "ag", Count: 1, Profile: "agentic"}
	res := m.PruneInstance(h, "host1", "ci-1", &rc, true, PruneOptions{})
	if !res.Skipped || res.Reason != "busy" {
		t.Fatalf("busy container runner must stay skipped for _work/_temp: %+v", res)
	}
	if res.Err != nil {
		t.Fatalf("unexpected error: %v", res.Err)
	}
	if len(res.Actions) != 1 || !strings.Contains(res.Actions[0], "sweep 12 dangling anonymous volume(s)") || !strings.Contains(res.Actions[0], "gh-sr-ci-1") {
		t.Fatalf("expected the sweep action with the volume count, got %+v", res)
	}
	if len(calls) != 1 || !strings.Contains(calls[0], `docker exec "gh-sr-ci-1" sh -c '`) || strings.Contains(calls[0], "clear_one") {
		t.Fatalf("busy runner must only get the standalone sweep, got %d call(s): %v", len(calls), calls)
	}

	// KeepVolumes → plain skip, no host call.
	calls = nil
	res = m.PruneInstance(h, "host1", "ci-1", &rc, true, PruneOptions{KeepVolumes: true})
	if !res.Skipped || len(res.Actions) != 0 || len(calls) != 0 {
		t.Fatalf("KeepVolumes must skip the sweep entirely: %+v calls=%v", res, calls)
	}
}

// TestPruneInstance_idleSweepFoldedIntoClear pins the idle path: the sweep
// rides in the SAME host round-trip as the _work/_temp clear (one call that
// contains both clear_one and the sweep body), and the returned stdout's
// `ghsr-swept-volumes=` line becomes the action text. KeepVolumes keeps the
// clear but drops the sweep block.
func TestPruneInstance_idleSweepFoldedIntoClear(t *testing.T) {
	t.Parallel()
	var calls []string
	h := diskMockHost("linux", &testutil.MockExecutor{RunFn: func(cmd string) (string, error) {
		calls = append(calls, cmd)
		return "ghsr-swept-volumes=3\n", nil
	}})
	m := newManager("")
	rc := config.RunnerConfig{Name: "ag", Count: 1, Profile: "agentic"}
	res := m.PruneInstance(h, "host1", "ci-1", &rc, false, PruneOptions{})
	if res.Err != nil || res.Skipped {
		t.Fatalf("unexpected result: %+v", res)
	}
	if len(calls) != 1 || !strings.Contains(calls[0], "clear_one") || !strings.Contains(calls[0], "list_dangling") {
		t.Fatalf("sweep must be folded into the single clear round-trip, got %d call(s): %v", len(calls), calls)
	}
	joined := strings.Join(res.Actions, "\n")
	if !strings.Contains(joined, "clear ") || !strings.Contains(joined, "sweep 3 dangling anonymous volume(s)") {
		t.Fatalf("expected clear + sweep actions, got %v", res.Actions)
	}

	calls = nil
	res = m.PruneInstance(h, "host1", "ci-1", &rc, false, PruneOptions{KeepVolumes: true})
	if res.Err != nil || len(calls) != 1 || strings.Contains(calls[0], "list_dangling") {
		t.Fatalf("KeepVolumes must drop the sweep block: %+v calls=%v", res, calls)
	}
}

// TestPruneInstance_dryRunPlansSweepWithoutHostCalls pins DryRun: the sweep
// is announced as a planned action and nothing touches the host.
func TestPruneInstance_dryRunPlansSweepWithoutHostCalls(t *testing.T) {
	t.Parallel()
	mock := &testutil.MockExecutor{}
	h := diskMockHost("linux", mock)
	m := newManager("")
	rc := config.RunnerConfig{Name: "ag", Count: 1, Profile: "agentic"}
	res := m.PruneInstance(h, "host1", "ci-1", &rc, false, PruneOptions{DryRun: true})
	found := false
	for _, a := range res.Actions {
		if a == "sweep dangling anonymous volumes and untagged images in gh-sr-ci-1" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected planned sweep action, got %v", res.Actions)
	}
	if len(mock.Calls) != 0 {
		t.Fatalf("dry-run must not touch the host, got %d call(s)", len(mock.Calls))
	}
}

// TestSweepInnerDockerGarbage_nativeAndErrors pins the exported sweep helper:
// native runners are a no-op (""), a failing host call surfaces its error,
// and a container that could not be started yields the "unavailable" action
// rather than an error (the sweep is hygiene, not a user-requested prune).
func TestSweepInnerDockerGarbage_nativeAndErrors(t *testing.T) {
	t.Parallel()
	m := newManager("")
	native := config.RunnerConfig{Name: "nat", Count: 1}
	mock := &testutil.MockExecutor{}
	h := diskMockHost("linux", mock)
	action, err := m.SweepInnerDockerGarbage(h, &native, "nat-1", PruneOptions{})
	if action != "" || err != nil || len(mock.Calls) != 0 {
		t.Fatalf("native runner must be a no-op: action=%q err=%v calls=%d", action, err, len(mock.Calls))
	}

	sentinel := errors.New("ssh: connection reset")
	h = diskMockHost("linux", &testutil.MockExecutor{RunFn: func(string) (string, error) { return "", sentinel }})
	agentic := config.RunnerConfig{Name: "ag", Count: 1, Profile: "agentic"}
	if action, err := m.SweepInnerDockerGarbage(h, &agentic, "ag-1", PruneOptions{}); !errors.Is(err, sentinel) || action != "" {
		t.Fatalf("host failure must surface: action=%q err=%v", action, err)
	}

	h = diskMockHost("linux", &testutil.MockExecutor{RunFn: func(string) (string, error) { return "", nil }})
	action, err = m.SweepInnerDockerGarbage(h, &agentic, "ag-1", PruneOptions{})
	if err != nil || !strings.Contains(action, "unavailable in gh-sr-ag-1") {
		t.Fatalf("missing marker must read as unavailable, got action=%q err=%v", action, err)
	}
}

// TestDescribeGarbageSweep pins the marker → action-line mapping.
func TestDescribeGarbageSweep(t *testing.T) {
	t.Parallel()
	cases := []struct {
		out, want string
	}{
		{"ghsr-swept-volumes=4936\n", "sweep 4936 dangling anonymous volume(s) and untagged images in gh-sr-x"},
		{"noise\nghsr-swept-volumes=0\n", "sweep untagged images in gh-sr-x (no dangling anonymous volumes)"},
		{"ghsr-sweep-skipped=inner dockerd not responding\n", "dangling-volume sweep skipped in gh-sr-x (inner dockerd not responding)"},
		{"ghsr-swept-volumes=-5\n", "dangling-volume sweep unavailable in gh-sr-x (container not running)"},
		{"", "dangling-volume sweep unavailable in gh-sr-x (container not running)"},
	}
	for _, tc := range cases {
		if got := describeGarbageSweep(tc.out, "gh-sr-x"); got != tc.want {
			t.Errorf("describeGarbageSweep(%q) = %q, want %q", tc.out, got, tc.want)
		}
	}
}

// TestClearWorkTempPOSIX_sweepRunsAfterClearWithRealShell executes the
// generated script under a real `sh` with a fake docker binary that reports
// the container as running: the sweep must reach
// `docker exec gh-sr-ci-1 sh -c '<script>'` after the plain clear, and the
// inner script must carry the anonymous-volume filter (64-hex) and
// `docker image prune -f`, never `docker system prune`.
func TestClearWorkTempPOSIX_sweepRunsAfterClearWithRealShell(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	runnerDir := filepath.Join(home, ".gh-sr", "runners", "ci-1")
	for _, sub := range []string{"_work", "_temp"} {
		if err := os.MkdirAll(filepath.Join(runnerDir, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	binDir := t.TempDir()
	dockerLog := filepath.Join(t.TempDir(), "docker.log")
	dockerScript := `#!/bin/sh
printf '%s\n' "$*" >> "$DOCKER_LOG"
case "$1" in inspect) echo true ;; esac
exit 0
`
	if err := os.WriteFile(filepath.Join(binDir, "docker"), []byte(dockerScript), 0o755); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command("sh", "-c", clearWorkTempPOSIX("ci-1", true, false, true))
	cmd.Env = append(os.Environ(),
		"HOME="+home,
		"PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"DOCKER_LOG="+dockerLog,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("script failed: %v\n%s", err, out)
	}
	log, err := os.ReadFile(dockerLog)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(log), "exec gh-sr-ci-1 sh -c") || !strings.Contains(string(log), "list_dangling") {
		t.Fatalf("expected the sweep script under docker exec, log:\n%s", log)
	}
	if !strings.Contains(string(log), "^[0-9a-f]{64}$") || !strings.Contains(string(log), "docker image prune -f") {
		t.Fatalf("expected anonymous-only filter and image prune in the inner script, log:\n%s", log)
	}
	if strings.Contains(string(log), "docker system prune") {
		t.Fatalf("default prune must not run docker system prune, log:\n%s", log)
	}
}

func TestDanglingVolumeWarnThreshold(t *testing.T) {
	t.Parallel()
	if got := DanglingVolumeWarnThreshold(); got != 100 {
		t.Fatalf("got %d want 100", got)
	}
}
