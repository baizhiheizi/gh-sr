package doctor

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/an-lee/gh-sr/internal/config"
	"github.com/an-lee/gh-sr/internal/host"
	"github.com/an-lee/gh-sr/internal/runner"
	"github.com/an-lee/gh-sr/internal/testutil"
)

func TestExitCode(t *testing.T) {
	t.Parallel()
	if got := ExitCode(Result{Fail: 0, Warn: 0}, false); got != 0 {
		t.Fatalf("expected 0, got %d", got)
	}
	if got := ExitCode(Result{Fail: 1, Warn: 0}, false); got != 1 {
		t.Fatalf("expected 1, got %d", got)
	}
	if got := ExitCode(Result{Fail: 0, Warn: 1}, false); got != 0 {
		t.Fatalf("strict=false: expected 0, got %d", got)
	}
	if got := ExitCode(Result{Fail: 0, Warn: 1}, true); got != 1 {
		t.Fatalf("strict=true: expected 1, got %d", got)
	}
}

func TestUniqueStringsBy(t *testing.T) {
	t.Parallel()
	t.Run("ReposKeyed", func(t *testing.T) {
		t.Parallel()
		runners := []config.RunnerConfig{
			{Repo: "z/z", Host: "a"},
			{Repo: "a/b", Host: "a"},
			{Repo: "a/b", Host: "b"},
		}
		got := uniqueStringsBy(runners, func(rc config.RunnerConfig) string { return rc.Repo })
		want := []string{"a/b", "z/z"}
		if len(got) != len(want) {
			t.Fatalf("len %d, want %d", len(got), len(want))
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("got %v, want %v", got, want)
			}
		}
	})
	t.Run("HostNamesKeyedSorted", func(t *testing.T) {
		t.Parallel()
		runners := []config.RunnerConfig{
			{Host: "beta", Repo: "o/r"},
			{Host: "alpha", Repo: "o/r"},
			{Host: "beta", Repo: "o/r2"},
		}
		got := uniqueStringsBy(runners, func(rc config.RunnerConfig) string { return rc.Host })
		want := []string{"alpha", "beta"}
		if len(got) != len(want) {
			t.Fatalf("got %v", got)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("got %v, want %v", got, want)
			}
		}
	})
	t.Run("SkipsEmptyKey", func(t *testing.T) {
		t.Parallel()
		// Verify the asymmetry fix: empty host names (and empty repos/orgs)
		// are now skipped uniformly across all three call sites.
		runners := []config.RunnerConfig{
			{Host: "alpha", Repo: "o/r"},
			{Host: "", Repo: "o/r"},
			{Host: "alpha", Repo: ""},
		}
		got := uniqueStringsBy(runners, func(rc config.RunnerConfig) string { return rc.Host })
		want := []string{"alpha"}
		if len(got) != len(want) || got[0] != want[0] {
			t.Fatalf("got %v, want %v", got, want)
		}
		gotRepos := uniqueStringsBy(runners, func(rc config.RunnerConfig) string { return rc.Repo })
		if len(gotRepos) != 1 || gotRepos[0] != "o/r" {
			t.Fatalf("repos: got %v, want [o/r]", gotRepos)
		}
	})
}

func TestEnsureDoctorHostOS_LocalFillsRuntimeGOOS(t *testing.T) {
	t.Parallel()
	h := host.NewHost("local", config.HostConfig{Addr: config.LocalAddr})
	if err := ensureDoctorHostOS(h, config.LocalAddr); err != nil {
		t.Fatal(err)
	}
	if h.OS != runtime.GOOS {
		t.Fatalf("got %q want %q", h.OS, runtime.GOOS)
	}
}

func TestRunnersForHost(t *testing.T) {
	t.Parallel()
	runners := []config.RunnerConfig{
		{Name: "a", Host: "h1", Repo: "o/one"},
		{Name: "b", Host: "h1", Repo: "o/two"},
		{Name: "c", Host: "h2", Repo: "o/one"},
	}
	got := runnersForHost(runners, "h1")
	if len(got) != 2 {
		t.Fatalf("len %d want 2: %#v", len(got), got)
	}
	if got[0].Name != "a" || got[1].Name != "b" {
		t.Fatalf("got %#v", got)
	}
	if len(runnersForHost(runners, "missing")) != 0 {
		t.Fatal("expected no runners for unknown host")
	}
}

type failIfRunExec struct {
	t *testing.T
}

func (f failIfRunExec) Run(cmd string) (string, error) {
	// The dirSizesPOSIX script now uses `du --max-depth=1` (or `du -d 1`
	// on BSD) and a `while read` parser. Match the new shape; the old
	// `du -sk` form is no longer used.
	if strings.Contains(cmd, "du --max-depth=1") || strings.Contains(cmd, "du -d 1") ||
		strings.Contains(cmd, `dir="$HOME/.gh-sr/runners/`) {
		return "0 0 0 0\n", nil
	}
	if strings.Contains(cmd, `ls -1 "$HOME/.gh-sr/runners"`) {
		return "", nil
	}
	if strings.Contains(cmd, `ls -1 "$HOME/.gh-sr/runners"`) {
		return "", nil
	}
	if strings.Contains(cmd, "com.github.ghsr.runner.") {
		return "", nil
	}
	f.t.Fatalf("unexpected remote command: %s", cmd)
	return "", nil
}

func (f failIfRunExec) Upload(string, string) error { return nil }
func (f failIfRunExec) Close() error                { return nil }

func TestRun_ConfigErrorSkipsGitHub(t *testing.T) {
	t.Parallel()
	var buf strings.Builder
	cfgPath := t.TempDir() + "/missing.yml"
	envPath := t.TempDir() + "/env"
	res := Run(&buf, RunInput{ConfigPath: cfgPath, EnvPath: envPath, ConfigErr: assertError(t, "no config")})
	if res.Fail < 1 {
		t.Fatalf("expected at least one FAIL, got %+v", res)
	}
	out := buf.String()
	if strings.Contains(out, "=== GitHub API ===") {
		t.Fatalf("should not reach GitHub section:\n%s", out)
	}
}

func assertError(t *testing.T, msg string) error {
	t.Helper()
	return &testErr{msg}
}

type testErr struct{ s string }

func (e *testErr) Error() string { return e.s }

func TestRun_GitHubListRunnersUsesAPI(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method", http.StatusMethodNotAllowed)
			return
		}
		if !strings.HasSuffix(r.URL.Path, "/repos/o/r/actions/runners") {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"total_count": 0,
			"runners":     []any{},
		})
	}))
	t.Cleanup(srv.Close)

	cfg := &config.Config{
		GitHub: config.GitHubConfig{},
		Hosts: map[string]config.HostConfig{
			"localh": {Addr: config.LocalAddr, OS: "linux", Arch: "amd64"},
		},
		Runners: []config.RunnerConfig{
			{Name: "only-gh", Repo: "o/r", Host: "localh", Labels: []string{"x"}},
		},
	}
	gh := runner.NewGitHubClientWithHTTP("test-token", srv.Client(), srv.URL)

	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "runners.yml")
	if err := os.WriteFile(cfgPath, []byte("#"), 0o600); err != nil {
		t.Fatal(err)
	}
	envPath := filepath.Join(tmp, "env")
	if err := os.WriteFile(envPath, []byte("#"), 0o600); err != nil {
		t.Fatal(err)
	}

	var buf strings.Builder
	res := Run(&buf, RunInput{ConfigPath: cfgPath, EnvPath: envPath, Config: cfg, GitHub: gh})

	out := buf.String()
	if !strings.Contains(out, "list runners OK (0 registered)") {
		t.Fatalf("expected GitHub OK line, got:\n%s", out)
	}
	// Local host probes may FAIL in CI without curl/tar; only assert GitHub section ran.
	if !strings.Contains(out, "=== GitHub API ===") {
		t.Fatalf("missing GitHub section:\n%s", out)
	}
	_ = res
}

func TestFormatOrgAPIError_permissionHint(t *testing.T) {
	t.Parallel()
	err403 := fmt.Errorf("listing runners for my-org: HTTP 403: forbidden")
	got := formatOrgAPIError("my-org", err403)
	if !strings.Contains(got, "admin:org") {
		t.Fatalf("expected admin:org hint, got: %s", got)
	}
	if !strings.Contains(got, "org my-org:") {
		t.Fatalf("expected org prefix, got: %s", got)
	}

	plain := formatOrgAPIError("my-org", fmt.Errorf("connection reset"))
	if strings.Contains(plain, "admin:org") {
		t.Fatalf("non-permission error should not get hint: %s", plain)
	}
}

func TestRun_GitHubOrgListRunnersUsesAPI(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method", http.StatusMethodNotAllowed)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/orgs/my-org/actions/runners") {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"total_count": 2,
				"runners":     []any{},
			})
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)

	cfg := &config.Config{
		GitHub: config.GitHubConfig{},
		Hosts: map[string]config.HostConfig{
			"localh": {Addr: config.LocalAddr, OS: "linux", Arch: "amd64"},
		},
		Runners: []config.RunnerConfig{
			{Name: "org-ci", Org: "my-org", Host: "localh", Labels: []string{"x"}},
		},
	}
	gh := runner.NewGitHubClientWithHTTP("test-token", srv.Client(), srv.URL)

	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "runners.yml")
	if err := os.WriteFile(cfgPath, []byte("#"), 0o600); err != nil {
		t.Fatal(err)
	}
	envPath := filepath.Join(tmp, "env")
	if err := os.WriteFile(envPath, []byte("#"), 0o600); err != nil {
		t.Fatal(err)
	}

	var buf strings.Builder
	res := Run(&buf, RunInput{ConfigPath: cfgPath, EnvPath: envPath, Config: cfg, GitHub: gh})

	out := buf.String()
	if !strings.Contains(out, "org my-org: list runners OK (0 registered)") {
		t.Fatalf("expected org GitHub OK line, got:\n%s", out)
	}
	_ = res
}

func TestRun_GitHubOrgListRunners403ShowsHint(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/orgs/my-org/actions/runners") {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)

	cfg := &config.Config{
		GitHub: config.GitHubConfig{},
		Hosts: map[string]config.HostConfig{
			"localh": {Addr: config.LocalAddr, OS: "linux", Arch: "amd64"},
		},
		Runners: []config.RunnerConfig{
			{Name: "org-ci", Org: "my-org", Host: "localh"},
		},
	}
	gh := runner.NewGitHubClientWithHTTP("test-token", srv.Client(), srv.URL)

	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "runners.yml")
	if err := os.WriteFile(cfgPath, []byte("#"), 0o600); err != nil {
		t.Fatal(err)
	}
	envPath := filepath.Join(tmp, "env")
	if err := os.WriteFile(envPath, []byte("#"), 0o600); err != nil {
		t.Fatal(err)
	}

	var buf strings.Builder
	res := Run(&buf, RunInput{ConfigPath: cfgPath, EnvPath: envPath, Config: cfg, GitHub: gh})

	out := buf.String()
	if !strings.Contains(out, "admin:org") {
		t.Fatalf("expected org permission hint, got:\n%s", out)
	}
	if res.Fail < 1 {
		t.Fatalf("expected FAIL for org 403, got %+v", res)
	}
}

func TestCheckRunnerDiskUsage_warnsOrphanOverThreshold(t *testing.T) {
	t.Parallel()
	h := host.NewHost("linux", config.HostConfig{OS: "linux", Addr: "local"})
	h.SetConn(&testutil.MockExecutor{
		RunFn: func(cmd string) (string, error) {
			if strings.Contains(cmd, `ls -1 "$HOME/.gh-sr/runners"`) {
				return "orphan-1\n", nil
			}
			if strings.Contains(cmd, "for inst in") {
				// Batch disk-usage script (MeasureDiskUsageBatch → dirSizesBatchPOSIX).
				// Emits one tab-separated line per instance; only "orphan-1"
				// is over the threshold, so we surface the full size for it.
				return fmt.Sprintf("orphan-1\t%d\t0\t0\t-1\n", runner.DiskWarnThresholdBytes()+1), nil
			}
			if strings.Contains(cmd, "du --max-depth=1") || strings.Contains(cmd, "du -d 1") {
				return fmt.Sprintf("%d 0 0 0\n", runner.DiskWarnThresholdBytes()+1), nil
			}
			return "0 0 0 0\n", nil
		},
	})
	var buf strings.Builder
	var r Result
	checkRunnerDiskUsage(&buf, "linux", h, nil, &r)
	out := buf.String()
	if !strings.Contains(out, "orphan-1 (orphan)") {
		t.Fatalf("expected orphan warning, got:\n%s", out)
	}
	if r.Warn != 1 {
		t.Fatalf("expected 1 warn, got %+v", r)
	}
}

// TestCheckRunnerDiskUsage_warnsMissingNoDataCow pins the btrfs nodatacow
// warning: the batch script's fifth field is 0 when the instance dir lacks
// `chattr +C`, which keeps fsync-heavy writes on the COW path; 1 (set) and
// -1 (not btrfs / unknown) must stay silent.
func TestCheckRunnerDiskUsage_warnsMissingNoDataCow(t *testing.T) {
	t.Parallel()
	run := func(nocow string) (string, Result) {
		h := host.NewHost("linux", config.HostConfig{OS: "linux", Addr: "local"})
		h.SetConn(&testutil.MockExecutor{
			RunFn: func(cmd string) (string, error) {
				if strings.Contains(cmd, `ls -1 "$HOME/.gh-sr/runners"`) {
					return "ci-1\n", nil
				}
				if strings.Contains(cmd, "for inst in") {
					return "ci-1\t4096\t1024\t0\t" + nocow + "\n", nil
				}
				return "", nil
			},
		})
		var buf strings.Builder
		var r Result
		checkRunnerDiskUsage(&buf, "linux", h, nil, &r)
		return buf.String(), r
	}
	out, r := run("0")
	if !strings.Contains(out, "without nodatacow") || !strings.Contains(out, "chattr +C") {
		t.Fatalf("expected nodatacow warning, got:\n%s", out)
	}
	if r.Warn != 1 {
		t.Fatalf("expected 1 warn, got %+v", r)
	}
	for _, silent := range []string{"1", "-1"} {
		out, r := run(silent)
		if strings.Contains(out, "nodatacow") || r.Warn != 0 {
			t.Fatalf("nocow=%s must stay silent, got warn=%d:\n%s", silent, r.Warn, out)
		}
	}
}

func TestCheckShellOK_OkBranch(t *testing.T) {
	t.Parallel()
	h := host.NewHost("h1", config.HostConfig{OS: "linux", Addr: "local"})
	h.SetConn(&testutil.MockExecutor{
		RunFn: func(cmd string) (string, error) { return "ok\n", nil },
	})
	var buf bytes.Buffer
	r := Result{}
	if !checkShellOK(&buf, "h1", h, &r, "true", "ok", "ready", "not ready") {
		t.Fatal("checkShellOK should return true on matching stdout")
	}
	if r.Fail != 0 {
		t.Fatalf("r.Fail should stay 0 on OK, got %d", r.Fail)
	}
	if !strings.Contains(buf.String(), "ready") || strings.Contains(buf.String(), "not ready") {
		t.Fatalf("OK output should contain okMsg and not failMsg, got: %q", buf.String())
	}
}

// TestCheckShellOK_Mismatch verifies checkShellOK returns false, prints the
// FAIL line with err suffix, and increments r.Fail when trimmed stdout != want.
func TestCheckShellOK_Mismatch(t *testing.T) {
	t.Parallel()
	h := host.NewHost("h1", config.HostConfig{OS: "linux", Addr: "local"})
	h.SetConn(&testutil.MockExecutor{
		RunFn: func(cmd string) (string, error) { return "missing\n", nil },
	})
	var buf bytes.Buffer
	r := Result{}
	if checkShellOK(&buf, "h1", h, &r, "true", "ok", "ready", "not ready") {
		t.Fatal("checkShellOK should return false on non-matching stdout")
	}
	if r.Fail != 1 {
		t.Fatalf("r.Fail should increment to 1, got %d", r.Fail)
	}
	if !strings.Contains(buf.String(), "not ready") {
		t.Fatalf("FAIL output should contain failMsg, got: %q", buf.String())
	}
}

// TestCheckShellOK_RunError verifies checkShellOK treats a non-nil err from
// h.Run as a failure even when stdout happens to match want (defensive: err
// is a stronger signal than stdout in some failure modes, e.g. SSH closed).
func TestCheckShellOK_RunError(t *testing.T) {
	t.Parallel()
	h := host.NewHost("h1", config.HostConfig{OS: "linux", Addr: "local"})
	h.SetConn(&testutil.MockExecutor{
		RunFn:  func(cmd string) (string, error) { return "ok", errors.New("ssh: handshake timeout") },
		RunErr: nil,
	})
	var buf bytes.Buffer
	r := Result{}
	if checkShellOK(&buf, "h1", h, &r, "true", "ok", "ready", "not ready") {
		t.Fatal("checkShellOK should return false when h.Run returns an error")
	}
	if r.Fail != 1 {
		t.Fatalf("r.Fail should increment to 1, got %d", r.Fail)
	}
	if !strings.Contains(buf.String(), "ssh: handshake timeout") {
		t.Fatalf("FAIL output should include underlying err, got: %q", buf.String())
	}
}

// TestCheckShellOK_TrimsWhitespace verifies checkShellOK trims trailing
// newlines from h.Run output before comparing to want, matching the previous
// inline behavior at the linux/darwin call sites in checkNative.
func TestCheckShellOK_TrimsWhitespace(t *testing.T) {
	t.Parallel()
	h := host.NewHost("h1", config.HostConfig{OS: "linux", Addr: "local"})
	h.SetConn(&testutil.MockExecutor{
		RunFn: func(cmd string) (string, error) { return "  ok  \n", nil },
	})
	var buf bytes.Buffer
	r := Result{}
	if !checkShellOK(&buf, "h1", h, &r, "true", "ok", "ready", "not ready") {
		t.Fatal("checkShellOK should tolerate leading/trailing whitespace")
	}
	if r.Fail != 0 {
		t.Fatalf("r.Fail should stay 0 after trim, got %d", r.Fail)
	}
}

// TestCheckNative_LinuxOk covers the linux branch of checkNative when both
// curl and tar are present. The mock returns "ok", which the conditional
// echoes from the embedded command. Asserts r.Fail stays 0 and the OK line
// names the expected dependency set.
func TestCheckNative_LinuxOk(t *testing.T) {
	t.Parallel()
	h := host.NewHost("h1", config.HostConfig{OS: "linux", Addr: "local"})
	h.SetConn(&testutil.MockExecutor{
		RunFn: func(cmd string) (string, error) { return "ok\n", nil },
	})
	var buf bytes.Buffer
	r := Result{}
	checkNative(&buf, "h1", h, &r)
	if r.Fail != 0 {
		t.Fatalf("linux/ok: r.Fail should stay 0, got %d", r.Fail)
	}
	if !strings.Contains(buf.String(), "curl and tar present") {
		t.Fatalf("linux/ok: expected OK line for curl+tar, got: %q", buf.String())
	}
}

// TestCheckNative_LinuxMissing covers the linux branch when curl or tar is
// absent (mock returns "missing"). The FAIL line must mention the missing
// dependency class so the operator knows what to install.
func TestCheckNative_LinuxMissing(t *testing.T) {
	t.Parallel()
	h := host.NewHost("h1", config.HostConfig{OS: "linux", Addr: "local"})
	h.SetConn(&testutil.MockExecutor{
		RunFn: func(cmd string) (string, error) { return "missing\n", nil },
	})
	var buf bytes.Buffer
	r := Result{}
	checkNative(&buf, "h1", h, &r)
	if r.Fail != 1 {
		t.Fatalf("linux/missing: r.Fail should be 1, got %d", r.Fail)
	}
	if !strings.Contains(buf.String(), "curl and tar on PATH") {
		t.Fatalf("linux/missing: expected FAIL line naming the missing deps, got: %q", buf.String())
	}
}

// TestCheckNative_DarwinOk covers the darwin branch when curl is present.
// The darwin branch uses a simpler single-binary check than linux; the mock
// only has to echo "ok".
func TestCheckNative_DarwinOk(t *testing.T) {
	t.Parallel()
	h := host.NewHost("h1", config.HostConfig{OS: "darwin", Addr: "local"})
	h.SetConn(&testutil.MockExecutor{
		RunFn: func(cmd string) (string, error) { return "ok\n", nil },
	})
	var buf bytes.Buffer
	r := Result{}
	checkNative(&buf, "h1", h, &r)
	if r.Fail != 0 {
		t.Fatalf("darwin/ok: r.Fail should stay 0, got %d", r.Fail)
	}
	if !strings.Contains(buf.String(), "curl present") {
		t.Fatalf("darwin/ok: expected OK line for curl, got: %q", buf.String())
	}
}

// TestCheckNative_DarwinMissing covers the darwin branch when curl is absent.
// Mirrors TestCheckNative_LinuxMissing but asserts against the darwin
// failMsg wording.
func TestCheckNative_DarwinMissing(t *testing.T) {
	t.Parallel()
	h := host.NewHost("h1", config.HostConfig{OS: "darwin", Addr: "local"})
	h.SetConn(&testutil.MockExecutor{
		RunFn: func(cmd string) (string, error) { return "missing\n", nil },
	})
	var buf bytes.Buffer
	r := Result{}
	checkNative(&buf, "h1", h, &r)
	if r.Fail != 1 {
		t.Fatalf("darwin/missing: r.Fail should be 1, got %d", r.Fail)
	}
	if !strings.Contains(buf.String(), "need curl") {
		t.Fatalf("darwin/missing: expected FAIL line naming the missing dep, got: %q", buf.String())
	}
}

// TestCheckNative_WindowsOk covers the windows branch when the PowerShell
// version probe returns a version string. RunShell on a local windows host
// passes through wrapCommand unchanged, so the mock receives the original
// $PSVersionTable query verbatim.
func TestCheckNative_WindowsOk(t *testing.T) {
	t.Parallel()
	h := host.NewHost("h1", config.HostConfig{OS: "windows", Addr: "local"})
	h.SetConn(&testutil.MockExecutor{
		RunFn: func(cmd string) (string, error) { return "7.4.1\n", nil },
	})
	var buf bytes.Buffer
	r := Result{}
	checkNative(&buf, "h1", h, &r)
	if r.Fail != 0 {
		t.Fatalf("windows/ok: r.Fail should stay 0, got %d", r.Fail)
	}
	if !strings.Contains(buf.String(), "PowerShell 7.4.1") {
		t.Fatalf("windows/ok: expected OK line naming the version, got: %q", buf.String())
	}
}

// TestCheckNative_WindowsEmpty covers the windows branch when the PowerShell
// version probe returns empty output (e.g. fresh container with no profile).
// Even with a nil error, an empty trimmed version string must be treated as
// failure so the operator doesn't silently proceed with a broken runner host.
func TestCheckNative_WindowsEmpty(t *testing.T) {
	t.Parallel()
	h := host.NewHost("h1", config.HostConfig{OS: "windows", Addr: "local"})
	h.SetConn(&testutil.MockExecutor{
		RunFn: func(cmd string) (string, error) { return "  \n", nil },
	})
	var buf bytes.Buffer
	r := Result{}
	checkNative(&buf, "h1", h, &r)
	if r.Fail != 1 {
		t.Fatalf("windows/empty: r.Fail should be 1, got %d", r.Fail)
	}
	if !strings.Contains(buf.String(), "PowerShell check failed") {
		t.Fatalf("windows/empty: expected FAIL line, got: %q", buf.String())
	}
}

// TestCheckNative_WindowsError covers the windows branch when the PowerShell
// invocation itself errors (e.g. PowerShell not on PATH on the runner host).
// Mirrors the empty-output case but exercises the err != nil branch.
func TestCheckNative_WindowsError(t *testing.T) {
	t.Parallel()
	h := host.NewHost("h1", config.HostConfig{OS: "windows", Addr: "local"})
	h.SetConn(&testutil.MockExecutor{
		RunFn: func(cmd string) (string, error) { return "", errors.New("pwsh: not found") },
	})
	var buf bytes.Buffer
	r := Result{}
	checkNative(&buf, "h1", h, &r)
	if r.Fail != 1 {
		t.Fatalf("windows/error: r.Fail should be 1, got %d", r.Fail)
	}
	if !strings.Contains(buf.String(), "pwsh: not found") {
		t.Fatalf("windows/error: expected FAIL line to include the underlying err, got: %q", buf.String())
	}
}

// TestCheckNative_UnknownOS covers the default branch when h.OS is set to a
// value not in {linux, darwin, windows}. The check must WARN (not FAIL)
// because an unknown OS is a soft signal — the doctor surfaces it but does
// not abort the rest of the run.
func TestCheckNative_UnknownOS(t *testing.T) {
	t.Parallel()
	h := host.NewHost("h1", config.HostConfig{OS: "freebsd", Addr: "local"})
	h.SetConn(&testutil.MockExecutor{
		RunFn: func(cmd string) (string, error) { return "", nil },
	})
	var buf bytes.Buffer
	r := Result{}
	checkNative(&buf, "h1", h, &r)
	if r.Fail != 0 {
		t.Fatalf("unknown-os: r.Fail should stay 0 (it's a WARN, not a FAIL), got %d", r.Fail)
	}
	if r.Warn != 1 {
		t.Fatalf("unknown-os: r.Warn should be 1, got %d", r.Warn)
	}
	if !strings.Contains(buf.String(), "unknown os") {
		t.Fatalf("unknown-os: expected WARN line, got: %q", buf.String())
	}
}

// TestCheckLinuxSudo_Root covers the early-return path when the host user is
// root (the one-shot echoes "root"). No warning is emitted and the function
// returns silently.
func TestCheckLinuxSudo_Root(t *testing.T) {
	t.Parallel()
	h := host.NewHost("h1", config.HostConfig{OS: "linux", Addr: "local"})
	calls := 0
	h.SetConn(&testutil.MockExecutor{
		RunFn: func(cmd string) (string, error) {
			calls++
			return "root\n", nil
		},
	})
	var buf bytes.Buffer
	r := Result{}
	checkLinuxSudo(&buf, "h1", h, &r)
	// The uid gate and sudo probe share one round trip.
	if calls != 1 {
		t.Fatalf("root: expected exactly 1 SSH call, got %d", calls)
	}
	if r.Fail != 0 || r.Warn != 0 {
		t.Fatalf("root: expected no FAIL or WARN, got Fail=%d Warn=%d", r.Fail, r.Warn)
	}
	if buf.Len() != 0 {
		t.Fatalf("root: expected no output for the silent root path, got: %q", buf.String())
	}
}

// TestCheckLinuxSudo_Passwordless covers the happy path where the non-root
// user has passwordless sudo configured. The OK line must name the
// non-root user so an operator can confirm the probe matched the right
// account.
func TestCheckLinuxSudo_Passwordless(t *testing.T) {
	t.Parallel()
	h := host.NewHost("h1", config.HostConfig{OS: "linux", Addr: "local"})
	calls := 0
	h.SetConn(&testutil.MockExecutor{
		RunFn: func(cmd string) (string, error) {
			calls++
			return "ok\n", nil // non-root + sudo -n true → ok
		},
	})
	var buf bytes.Buffer
	r := Result{}
	checkLinuxSudo(&buf, "h1", h, &r)
	if r.Fail != 0 || r.Warn != 0 {
		t.Fatalf("passwordless: expected no FAIL or WARN, got Fail=%d Warn=%d", r.Fail, r.Warn)
	}
	if !strings.Contains(buf.String(), "passwordless sudo") {
		t.Fatalf("passwordless: expected OK line, got: %q", buf.String())
	}
	if calls != 1 {
		t.Fatalf("passwordless: expected exactly 1 SSH call (folded uid+sudo probe), got %d", calls)
	}
}

// TestCheckLinuxSudo_Missing covers the failure path where the non-root user
// does not have passwordless sudo (sudo -n true echoes "no"). A WARN must be
// emitted, the FAIL counter must stay 0 (sudo is a setup-time requirement,
// not a doctor-time blocker), and the remediation hint must point at
// gh sr setup/update.
func TestCheckLinuxSudo_Missing(t *testing.T) {
	t.Parallel()
	h := host.NewHost("h1", config.HostConfig{OS: "linux", Addr: "local"})
	calls := 0
	h.SetConn(&testutil.MockExecutor{
		RunFn: func(cmd string) (string, error) {
			calls++
			return "no\n", nil // non-root + sudo -n true → no
		},
	})
	var buf bytes.Buffer
	r := Result{}
	checkLinuxSudo(&buf, "h1", h, &r)
	if r.Warn != 1 {
		t.Fatalf("missing: r.Warn should be 1, got %d", r.Warn)
	}
	if r.Fail != 0 {
		t.Fatalf("missing: r.Fail should stay 0 (this is a WARN, not a FAIL), got %d", r.Fail)
	}
	if !strings.Contains(buf.String(), "passwordless sudo not available") {
		t.Fatalf("missing: expected WARN line, got: %q", buf.String())
	}
	if !strings.Contains(buf.String(), "gh sr setup/update") {
		t.Fatalf("missing: expected WARN line to include remediation hint, got: %q", buf.String())
	}
}

// TestCheckLinuxSudo_OneShotScript_RealShell runs the folded uid+sudo script
// under a real /bin/sh with shimmed id/sudo on PATH, covering the outcomes
// the mock-based tests above can only approximate: root short circuit, sudo
// available, sudo unavailable, an id that succeeds with empty output, and an
// id that fails with a non-zero exit code and its own stderr.
//
// It runs the production script (linuxSudoProbeScript), not a copy of it:
// the shell semantics — the &&/|| chains, the brace grouping, the command
// substitution and the `|| { … }` failure branch — are exactly what the
// remote host executes, so a parse error or precedence mistake here would
// silently flip verdicts on real hosts while every mock test stays green.
//
// stdout and stderr are captured separately because production does: the
// folded script carries id's stderr inside the uiderr token on stdout, and a
// combined capture would let a stray stderr line masquerade as a verdict.
func TestCheckLinuxSudo_OneShotScript_RealShell(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("real-sh verification only applies to the linux target")
	}
	dir := t.TempDir()
	writeShim := func(name, body string) {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// The id shim: with SHIM_ID_RC=0 it prints SHIM_UID_FILE and exits 0; any
	// other code makes it write SHIM_ID_ERR to stderr and exit that code —
	// what `id -u` looks like when the SSH account has no passwd entry.
	writeShim("id", `#!/bin/sh
if [ "${SHIM_ID_RC:-0}" != "0" ]; then
  printf '%s\n' "${SHIM_ID_ERR:-id: no such user}" >&2
  exit "${SHIM_ID_RC}"
fi
cat "$SHIM_UID_FILE"
`)
	writeShim("sudo", "#!/bin/sh\nexit $SHIM_SUDO_RC\n")

	run := func(uidLine string, sudoRC, idRC int) (string, string) {
		t.Helper()
		uidFile := filepath.Join(dir, "uid")
		if err := os.WriteFile(uidFile, []byte(uidLine), 0o644); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("/bin/sh", "-c", linuxSudoProbeScript)
		cmd.Env = append(os.Environ(),
			"PATH="+dir+":"+os.Getenv("PATH"),
			"SHIM_UID_FILE="+uidFile,
			"SHIM_SUDO_RC="+strconv.Itoa(sudoRC),
			"SHIM_ID_RC="+strconv.Itoa(idRC),
			"SHIM_ID_ERR=id: 'runner': no such user")
		var outBuf, errBuf bytes.Buffer
		cmd.Stdout = &outBuf
		cmd.Stderr = &errBuf
		if err := cmd.Run(); err != nil {
			t.Fatalf("script %q failed: %v (stderr: %s)", linuxSudoProbeScript, err, errBuf.String())
		}
		return strings.TrimSpace(outBuf.String()), errBuf.String()
	}

	for _, tc := range []struct {
		name   string
		uid    string
		sudoRC int
		idRC   int
		want   string
	}{
		{"rootSkipsSudo", "0\n", 1, 0, "root"},
		{"nonRootPasswordless", "1000\n", 0, 0, "ok"},
		{"nonRootNoSudo", "1000\n", 1, 0, "no"},
		// id succeeds but prints nothing: the uid is undecidable, and the
		// sudo probe still decides the verdict.
		{"idSucceedsWithEmptyOutput", "\n", 0, 0, "ok"},
		// id fails with a non-zero exit and its own stderr: the script must
		// surface the uiderr token instead of falling through to a sudo
		// verdict.
		{"idFailsNonZeroExit", "", 0, 1, "uiderr id: 'runner': no such user"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, stderr := run(tc.uid, tc.sudoRC, tc.idRC)
			if got != tc.want {
				t.Fatalf("uid=%q sudoRC=%d idRC=%d: got %q, want %q", tc.uid, tc.sudoRC, tc.idRC, got, tc.want)
			}
			// The script captures id's stderr into the token, so nothing
			// leaks onto the caller's stderr.
			if stderr != "" {
				t.Errorf("expected empty stderr, got %q", stderr)
			}
		})
	}
}

// TestCheckLinuxSudo_UidProbeFailure covers the folded probe's uiderr
// token: a remote `id -u` that fails must still report the uid-check
// failure — with id's own stderr — and must not be reported as a missing
// passwordless sudo. Before the fold, the failing `id -u` produced exactly
// this warning; the token is what keeps that diagnostic alive.
func TestCheckLinuxSudo_UidProbeFailure(t *testing.T) {
	t.Parallel()
	h := host.NewHost("h1", config.HostConfig{OS: "linux", Addr: "local"})
	h.SetConn(&testutil.MockExecutor{
		RunFn: func(cmd string) (string, error) {
			return "uiderr id: 'runner': no such user\n", nil
		},
	})
	var buf bytes.Buffer
	r := Result{}
	checkLinuxSudo(&buf, "h1", h, &r)
	out := buf.String()
	if !strings.Contains(out, "could not check uid") {
		t.Fatalf("expected the uid-check warning, got: %q", out)
	}
	if !strings.Contains(out, "no such user") {
		t.Fatalf("expected id's own stderr in the warning, got: %q", out)
	}
	if strings.Contains(out, "passwordless sudo") {
		t.Fatalf("must not report a missing sudo for an unresolvable uid, got: %q", out)
	}
	if r.Warn != 1 || r.Fail != 0 {
		t.Fatalf("expected exactly one WARN, got %+v", r)
	}
}

// TestCheckLinuxSudo_ProbeCommandIsShared pins that the command sent to the
// host is the shared script constant the real-shell test runs. Without it,
// the probe could drift away from the script the test verifies and the
// test would keep passing against a copy that is no longer shipped.
func TestCheckLinuxSudo_ProbeCommandIsShared(t *testing.T) {
	t.Parallel()
	h := host.NewHost("h1", config.HostConfig{OS: "linux", Addr: "local"})
	var got string
	h.SetConn(&testutil.MockExecutor{
		RunFn: func(cmd string) (string, error) {
			got = cmd
			return "ok\n", nil
		},
	})
	var buf bytes.Buffer
	r := Result{}
	checkLinuxSudo(&buf, "h1", h, &r)
	if got != linuxSudoProbeScript {
		t.Fatalf("probe command drifted from linuxSudoProbeScript:\n got: %s\nwant: %s", got, linuxSudoProbeScript)
	}
}

// TestCheckLinuxSudo_UidError covers the transport-error path (e.g. SSH
// handshake failed before the host shell could respond). A WARN must be
// emitted naming the connectivity error — the operator must not see a
// misleading "passwordless sudo not available" for what is a connection
// failure.
func TestCheckLinuxSudo_UidError(t *testing.T) {
	t.Parallel()
	h := host.NewHost("h1", config.HostConfig{OS: "linux", Addr: "local"})
	calls := 0
	h.SetConn(&testutil.MockExecutor{
		RunFn: func(cmd string) (string, error) {
			calls++
			return "", errors.New("ssh: handshake failed")
		},
	})
	var buf bytes.Buffer
	r := Result{}
	checkLinuxSudo(&buf, "h1", h, &r)
	if calls != 1 {
		t.Fatalf("uid-error: expected only the folded probe, got %d calls", calls)
	}
	if r.Warn != 1 {
		t.Fatalf("uid-error: r.Warn should be 1, got %d", r.Warn)
	}
	if !strings.Contains(buf.String(), "could not check uid") {
		t.Fatalf("uid-error: expected WARN line naming the underlying err class, got: %q", buf.String())
	}
	if !strings.Contains(buf.String(), "ssh: handshake failed") {
		t.Fatalf("uid-error: expected WARN line to include the underlying err, got: %q", buf.String())
	}
}

// TestEnsureDoctorHostOS_PreSetReturns covers the early-return path: when
// h.OS is non-empty the function must NOT issue a DetectOS probe and must
// leave h.OS untouched. This pins the contract that pre-populating OS
// (e.g. from a config file) skips the round-trip.
func TestEnsureDoctorHostOS_PreSetReturns(t *testing.T) {
	t.Parallel()
	h := host.NewHost("h1", config.HostConfig{OS: "linux", Addr: "user@host"})
	called := false
	h.SetConn(&testutil.MockExecutor{
		RunFn: func(cmd string) (string, error) {
			called = true
			return "darwin\n", nil
		},
	})
	if err := ensureDoctorHostOS(h, "user@host"); err != nil {
		t.Fatalf("ensureDoctorHostOS should not error when OS is pre-set, got %v", err)
	}
	if called {
		t.Fatal("ensureDoctorHostOS must not issue a probe when h.OS is pre-set")
	}
	if h.OS != "linux" {
		t.Fatalf("h.OS should remain unchanged, got %q", h.OS)
	}
}

// TestEnsureDoctorHostOS_RemoteSuccess covers the remote-addr detection
// path. When addr is non-local and OS is empty, the function must call
// host.DetectOS and assign the returned value to h.OS.
func TestEnsureDoctorHostOS_RemoteSuccess(t *testing.T) {
	t.Parallel()
	h := host.NewHost("h1", config.HostConfig{Addr: "user@host"})
	h.SetConn(&testutil.MockExecutor{
		RunFn: func(cmd string) (string, error) { return "linux\n", nil },
	})
	if err := ensureDoctorHostOS(h, "user@host"); err != nil {
		t.Fatalf("ensureDoctorHostOS should not error on successful DetectOS, got %v", err)
	}
	if h.OS != "linux" {
		t.Fatalf("h.OS should be 'linux' after DetectOS, got %q", h.OS)
	}
}

// TestEnsureDoctorHostOS_RemoteError covers the remote-addr detection
// failure path. When DetectOS returns an error, the function must
// propagate it without mutating h.OS — leaving the field empty lets the
// caller distinguish "detection failed" from "detected as X".
func TestEnsureDoctorHostOS_RemoteError(t *testing.T) {
	t.Parallel()
	h := host.NewHost("h1", config.HostConfig{Addr: "user@host"})
	h.SetConn(&testutil.MockExecutor{
		RunFn: func(cmd string) (string, error) {
			return "", errors.New("ssh: could not resolve hostname")
		},
	})
	err := ensureDoctorHostOS(h, "user@host")
	if err == nil {
		t.Fatal("ensureDoctorHostOS should propagate DetectOS errors")
	}
	if !strings.Contains(err.Error(), "could not resolve hostname") {
		t.Fatalf("err should include underlying cause, got %v", err)
	}
	if h.OS != "" {
		t.Fatalf("h.OS must remain empty on DetectOS failure, got %q", h.OS)
	}
}

// TestCheckNativeRunnerInstall_Empty covers the no-targets path: when no
// runners on hostName satisfy the native predicate (or the runners slice is
// empty), checkNativeRunnerInstall must return silently without touching
// r.Fail / r.Warn or emitting output. Pins that callers don't accidentally
// crash on an empty list.
func TestCheckNativeRunnerInstall_Empty(t *testing.T) {
	t.Parallel()
	h := host.NewHost("h1", config.HostConfig{OS: "linux", Addr: "local"})
	called := false
	h.SetConn(&testutil.MockExecutor{
		RunFn: func(cmd string) (string, error) {
			called = true
			return "yes\n", nil
		},
	})
	var buf bytes.Buffer
	r := Result{}
	checkNativeRunnerInstall(&buf, "h1", h, nil, &r)
	if called {
		t.Fatal("checkNativeRunnerInstall must not issue any probes when there are no targets")
	}
	if r.Fail != 0 || r.Warn != 0 {
		t.Fatalf("empty: counters should stay zero, got %+v", r)
	}
	if buf.Len() != 0 {
		t.Fatalf("empty: expected no output, got %q", buf.String())
	}
}

// TestCheckNativeRunnerInstall_Installed covers the OK path: when the
// instance directory has the .runner + run.sh sentinel files (mock echoes
// 'yes'), the function must emit the OK line and leave r.Fail untouched.
func TestCheckNativeRunnerInstall_Installed(t *testing.T) {
	t.Parallel()
	h := host.NewHost("h1", config.HostConfig{OS: "linux", Addr: "local"})
	h.SetConn(&testutil.MockExecutor{
		RunFn: func(cmd string) (string, error) { return "yes\n", nil },
	})
	runners := []config.RunnerConfig{
		{Name: "r", Host: "h1", Repo: "o/r", Count: 1},
	}
	var buf bytes.Buffer
	r := Result{}
	checkNativeRunnerInstall(&buf, "h1", h, runners, &r)
	if r.Fail != 0 {
		t.Fatalf("installed: r.Fail should stay 0, got %d", r.Fail)
	}
	if !strings.Contains(buf.String(), "r-1 installed") {
		t.Fatalf("installed: expected OK line, got: %q", buf.String())
	}
}

// TestCheckNativeRunnerInstall_Missing covers the FAIL path: when the
// instance directory is incomplete (mock echoes 'no'), the function must
// emit the FAIL line with the setup remediation and increment r.Fail.
func TestCheckNativeRunnerInstall_Missing(t *testing.T) {
	t.Parallel()
	h := host.NewHost("h1", config.HostConfig{OS: "linux", Addr: "local"})
	h.SetConn(&testutil.MockExecutor{
		RunFn: func(cmd string) (string, error) { return "no\n", nil },
	})
	runners := []config.RunnerConfig{
		{Name: "r", Host: "h1", Repo: "o/r", Count: 1},
	}
	var buf bytes.Buffer
	r := Result{}
	checkNativeRunnerInstall(&buf, "h1", h, runners, &r)
	if r.Fail != 1 {
		t.Fatalf("missing: r.Fail should be 1, got %d", r.Fail)
	}
	if !strings.Contains(buf.String(), "not installed") {
		t.Fatalf("missing: expected FAIL line, got: %q", buf.String())
	}
	if !strings.Contains(buf.String(), "gh sr setup r") {
		t.Fatalf("missing: expected remediation hint, got: %q", buf.String())
	}
}

// TestCheckNativeRunnerInstall_ProbeError covers the probe-error path: when
// NativeRunnerConfigPresent returns a non-nil err (e.g. SSH handshake
// failed), the function must emit the FAIL line with the underlying error
// and increment r.Fail, instead of continuing the loop and reporting
// confusingly different state per instance.
func TestCheckNativeRunnerInstall_ProbeError(t *testing.T) {
	t.Parallel()
	h := host.NewHost("h1", config.HostConfig{OS: "linux", Addr: "local"})
	h.SetConn(&testutil.MockExecutor{
		RunFn: func(cmd string) (string, error) {
			return "", errors.New("ssh: connection refused")
		},
	})
	runners := []config.RunnerConfig{
		{Name: "r", Host: "h1", Repo: "o/r", Count: 1},
	}
	var buf bytes.Buffer
	r := Result{}
	checkNativeRunnerInstall(&buf, "h1", h, runners, &r)
	if r.Fail != 1 {
		t.Fatalf("probe-error: r.Fail should be 1, got %d", r.Fail)
	}
	if !strings.Contains(buf.String(), "ssh: connection refused") {
		t.Fatalf("probe-error: expected FAIL line to include underlying err, got: %q", buf.String())
	}
}

// TestCheckNativeRunnerInstall_SkipsOtherHosts covers the host-filter path:
// runners on a different host must be ignored even when they appear in the
// input slice. Pins the per-host scoping that the rest of the doctor's
// host-loop relies on.
func TestCheckNativeRunnerInstall_SkipsOtherHosts(t *testing.T) {
	t.Parallel()
	h := host.NewHost("h1", config.HostConfig{OS: "linux", Addr: "local"})
	called := false
	h.SetConn(&testutil.MockExecutor{
		RunFn: func(cmd string) (string, error) {
			called = true
			return "yes\n", nil
		},
	})
	runners := []config.RunnerConfig{
		{Name: "other", Host: "h2", Repo: "o/r", Count: 2},
	}
	var buf bytes.Buffer
	r := Result{}
	checkNativeRunnerInstall(&buf, "h1", h, runners, &r)
	if called {
		t.Fatal("checkNativeRunnerInstall must not probe runners on other hosts")
	}
	if r.Fail != 0 || r.Warn != 0 {
		t.Fatalf("skipped: counters should stay zero, got %+v", r)
	}
}

// TestInstallTargetsForHost pins the per-host instance enumeration the
// native install check consumes: every instance of every runner on the
// host, in config order, paired with its runner name for remediation text.
func TestInstallTargetsForHost(t *testing.T) {
	t.Parallel()
	always := func(rc *config.RunnerConfig) bool { return true }
	runners := []config.RunnerConfig{
		{Name: "a", Host: "h1", Repo: "o/r", Count: 2},
		{Name: "b", Host: "h2", Repo: "o/r", Count: 1},
	}
	got := installTargetsForHost(runners, "h1", always)
	want := [][2]string{{"a-1", "a"}, {"a-2", "a"}}
	if len(got) != len(want) {
		t.Fatalf("len %d, want %d: %#v", len(got), len(want), got)
	}
	for i := range want {
		if got[i][0] != want[i][0] || got[i][1] != want[i][1] {
			t.Fatalf("idx %d: got %#v want %#v", i, got[i], want[i])
		}
	}
	if len(installTargetsForHost(runners, "h2", always)) != 1 {
		t.Fatal("h2 should have one target")
	}
}
