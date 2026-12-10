package runner

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/an-lee/gh-sr/internal/config"
	"github.com/an-lee/gh-sr/internal/host"
	"github.com/an-lee/gh-sr/internal/testutil"
)

func TestRemoveNativeCleansServicesAndDirectory(t *testing.T) {
	t.Parallel()

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/o/r/actions/runners/remove-token" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(tokenResponse{Token: "rem"})
	}))
	defer ts.Close()

	var sawAutostartUninstall, sawRemoveDir bool
	mock := &testutil.MockExecutor{
		RunFn: func(cmd string) (string, error) {
			switch {
			case strings.Contains(cmd, "printf %s") && strings.Contains(cmd, "$HOME"):
				return "/home/test", nil
			// Combined linuxSvcAndAutostartProbe (1 SSH round-trip) — must be
			// matched before the older standalone probe patterns so the mock
			// sees the new probe shape, not the legacy one.
			case strings.Contains(cmd, "svc.sh") && strings.Contains(cmd, ".config/systemd/user/") && strings.Contains(cmd, "/etc/systemd/system/"):
				return "U\n", nil
			// Standalone autostart.Detect (called internally by Uninstall).
			case strings.Contains(cmd, ".config/systemd/user/") && strings.Contains(cmd, "/etc/systemd/system/"):
				return "user\n", nil
			case strings.Contains(cmd, "systemctl --user disable"):
				sawAutostartUninstall = true
				return "", nil
			case strings.Contains(cmd, ".runner_pid"):
				return "not running\n", nil
			case strings.Contains(cmd, "rm -rf"):
				sawRemoveDir = true
				return "", nil
			case strings.Contains(cmd, "config.sh remove"):
				return "", nil
			default:
				return "", nil
			}
		},
	}

	h := host.NewHost("linux", config.HostConfig{OS: "linux", Addr: "local"})
	h.SetConn(mock)

	var buf bytes.Buffer
	m := newManager("")
	m.Out = &buf
	m.GitHub = NewGitHubClientWithHTTP("pat", ts.Client(), ts.URL)

	rc := config.RunnerConfig{Name: "ci", Host: "linux", Repo: "o/r", Count: 1}
	if err := m.removeNative(h, rc, "ci-1"); err != nil {
		t.Fatal(err)
	}
	if !sawAutostartUninstall {
		t.Fatal("expected autostart uninstall")
	}
	if !sawRemoveDir {
		t.Fatal("expected runner directory removal")
	}
	out := buf.String()
	if !strings.Contains(out, "autostart removed") {
		t.Fatalf("expected autostart removed message, got:\n%s", out)
	}
	if !strings.Contains(out, "runner directory removed") {
		t.Fatalf("expected runner directory removed message, got:\n%s", out)
	}
}

func TestRemoveNativeDirectoryError(t *testing.T) {
	t.Parallel()

	mock := &testutil.MockExecutor{
		RunFn: func(cmd string) (string, error) {
			if strings.Contains(cmd, "printf %s") && strings.Contains(cmd, "$HOME") {
				return "/home/test", nil
			}
			if strings.Contains(cmd, "rm -rf") {
				return "", errors.New("permission denied")
			}
			return "", nil
		},
	}
	h := host.NewHost("linux", config.HostConfig{OS: "linux", Addr: "local"})
	h.SetConn(mock)

	m := newManager("")

	err := m.removeNativeDirectory(h, "ci-1")
	if err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("expected directory removal error, got %v", err)
	}
}

// TestRemoveNativeDirectory_posixUsesAbsolutePath pins the issue #727 fix:
// the POSIX branch must resolve $HOME to an absolute path and single-quote
// that — never single-quote the literal "$HOME/..." RunnerDir, which froze
// $HOME and made rm -rf a silent no-op.
func TestRemoveNativeDirectory_posixUsesAbsolutePath(t *testing.T) {
	t.Parallel()

	var calls []string
	mock := &testutil.MockExecutor{
		RunFn: func(cmd string) (string, error) {
			calls = append(calls, cmd)
			switch {
			case strings.Contains(cmd, "printf %s") && strings.Contains(cmd, "$HOME"):
				return "/home/runner-test", nil
			case strings.Contains(cmd, "test -e"):
				return "no", nil
			default:
				return "", nil
			}
		},
	}
	h := host.NewHost("linux", config.HostConfig{OS: "linux", Addr: "local"})
	h.SetConn(mock)

	if err := newManager("").removeNativeDirectory(h, "ci-1"); err != nil {
		t.Fatalf("removeNativeDirectory: %v", err)
	}

	var sawRM, sawVerify bool
	for _, c := range calls {
		if strings.Contains(c, "'$HOME") {
			t.Errorf("command must never single-quote a literal $HOME; got %q", c)
		}
		if strings.Contains(c, "rm -rf") {
			sawRM = true
			if want := "rm -rf '/home/runner-test/.gh-sr/runners/ci-1'"; !strings.Contains(c, want) {
				t.Errorf("rm -rf must target the expanded absolute path %q; got %q", want, c)
			}
		}
		if strings.Contains(c, "test -e") {
			sawVerify = true
			if want := "test -e '/home/runner-test/.gh-sr/runners/ci-1'"; !strings.Contains(c, want) {
				t.Errorf("post-remove verification must probe the absolute path %q; got %q", want, c)
			}
		}
	}
	if !sawRM {
		t.Errorf("expected an rm -rf call; calls=%v", calls)
	}
	if !sawVerify {
		t.Errorf("expected a post-remove test -e verification; calls=%v", calls)
	}
}

// TestRemoveNativeDirectory_posixStillExistsFails: if the directory survives
// rm -rf, removal must report failure instead of claiming success.
func TestRemoveNativeDirectory_posixStillExistsFails(t *testing.T) {
	t.Parallel()

	mock := &testutil.MockExecutor{
		RunFn: func(cmd string) (string, error) {
			switch {
			case strings.Contains(cmd, "printf %s") && strings.Contains(cmd, "$HOME"):
				return "/home/runner-test", nil
			case strings.Contains(cmd, "test -e"):
				return "yes", nil
			default:
				return "", nil
			}
		},
	}
	h := host.NewHost("linux", config.HostConfig{OS: "linux", Addr: "local"})
	h.SetConn(mock)

	err := newManager("").removeNativeDirectory(h, "ci-1")
	if err == nil || !strings.Contains(err.Error(), "still exists after rm -rf") {
		t.Fatalf("expected still-exists error, got %v", err)
	}
}

// TestRemoveNativeDirectory_posixEmptyHomeFailsClosed: when $HOME cannot be
// resolved the removal must fail before issuing any rm — falling back to a
// quoted literal $HOME path was the silent no-op.
func TestRemoveNativeDirectory_posixEmptyHomeFailsClosed(t *testing.T) {
	t.Parallel()

	var sawRM bool
	mock := &testutil.MockExecutor{
		RunFn: func(cmd string) (string, error) {
			if strings.Contains(cmd, "rm -rf") {
				sawRM = true
			}
			return "", nil // printf $HOME answers empty
		},
	}
	h := host.NewHost("linux", config.HostConfig{OS: "linux", Addr: "local"})
	h.SetConn(mock)

	err := newManager("").removeNativeDirectory(h, "ci-1")
	if err == nil || !strings.Contains(err.Error(), "empty $HOME") {
		t.Fatalf("expected empty $HOME error, got %v", err)
	}
	if sawRM {
		t.Errorf("rm -rf must not run when $HOME is unresolvable; calls=%v", mock.Calls)
	}
}

// TestRemoveNative_configRemoveFailureWarnsWithoutClaimingDeregistered pins
// that a failing config.sh remove is reported as a warning and never logged
// as "deregistered"; directory removal still proceeds (best-effort
// deregistration, honest message).
func TestRemoveNative_configRemoveFailureWarnsWithoutClaimingDeregistered(t *testing.T) {
	t.Parallel()

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/o/r/actions/runners/remove-token" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(tokenResponse{Token: "rem"})
	}))
	defer ts.Close()

	mock := &testutil.MockExecutor{
		RunFn: func(cmd string) (string, error) {
			switch {
			case strings.Contains(cmd, "printf %s") && strings.Contains(cmd, "$HOME"):
				return "/home/test", nil
			case strings.Contains(cmd, "svc.sh") && strings.Contains(cmd, ".config/systemd/user/") && strings.Contains(cmd, "/etc/systemd/system/"):
				return "U\n", nil
			case strings.Contains(cmd, ".config/systemd/user/") && strings.Contains(cmd, "/etc/systemd/system/"):
				return "user\n", nil
			case strings.Contains(cmd, ".runner_pid"):
				return "not running\n", nil
			case strings.Contains(cmd, "config.sh remove"):
				return "", errors.New("boom")
			default:
				return "", nil
			}
		},
	}
	h := host.NewHost("linux", config.HostConfig{OS: "linux", Addr: "local"})
	h.SetConn(mock)

	var buf bytes.Buffer
	m := newManager("")
	m.Out = &buf
	m.GitHub = NewGitHubClientWithHTTP("pat", ts.Client(), ts.URL)

	rc := config.RunnerConfig{Name: "ci", Host: "linux", Repo: "o/r", Count: 1}
	if err := m.removeNative(h, rc, "ci-1"); err != nil {
		t.Fatalf("config remove failure must not abort removal; got %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "warning: config remove failed") {
		t.Errorf("expected config-remove warning; got:\n%s", out)
	}
	if strings.Contains(out, "deregistered") {
		t.Errorf("must NOT claim deregistered when config remove failed; got:\n%s", out)
	}
	if !strings.Contains(out, "runner directory removed") {
		t.Errorf("directory removal must still run; got:\n%s", out)
	}
}

// TestRemoveNative_thenConfigPresentIsFalse is the postcondition behind
// issue #727's "setup skips everything": after a successful Remove in the
// same run, the installed-probe must report the runner gone, so the
// following Setup reinstalls instead of printing "already installed,
// skipping" over the old binaries.
func TestRemoveNative_thenConfigPresentIsFalse(t *testing.T) {
	t.Parallel()

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/o/r/actions/runners/remove-token" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(tokenResponse{Token: "rem"})
	}))
	defer ts.Close()

	removed := false
	mock := &testutil.MockExecutor{
		RunFn: func(cmd string) (string, error) {
			switch {
			case strings.Contains(cmd, "printf %s") && strings.Contains(cmd, "$HOME"):
				return "/home/test", nil
			case strings.Contains(cmd, "svc.sh") && strings.Contains(cmd, ".config/systemd/user/") && strings.Contains(cmd, "/etc/systemd/system/"):
				return "U\n", nil
			case strings.Contains(cmd, ".config/systemd/user/") && strings.Contains(cmd, "/etc/systemd/system/"):
				return "user\n", nil
			case strings.Contains(cmd, ".runner_pid"):
				return "not running\n", nil
			case strings.Contains(cmd, "rm -rf"):
				removed = true
				return "", nil
			case strings.Contains(cmd, "test -e"):
				if removed {
					return "no", nil
				}
				return "yes", nil
			case strings.Contains(cmd, "test -d") && strings.Contains(cmd, "run.sh"):
				if removed {
					return "no\n", nil
				}
				return "yes\n", nil
			default:
				return "", nil
			}
		},
	}
	h := host.NewHost("linux", config.HostConfig{OS: "linux", Addr: "local"})
	h.SetConn(mock)

	m := newManager("")
	m.Out = &bytes.Buffer{}
	m.GitHub = NewGitHubClientWithHTTP("pat", ts.Client(), ts.URL)

	present, err := NativeRunnerConfigPresent(h, "ci-1")
	if err != nil || !present {
		t.Fatalf("precondition: runner must look installed before removal; present=%v err=%v", present, err)
	}

	rc := config.RunnerConfig{Name: "ci", Host: "linux", Repo: "o/r", Count: 1}
	if err := m.removeNative(h, rc, "ci-1"); err != nil {
		t.Fatalf("removeNative: %v", err)
	}

	present, err = NativeRunnerConfigPresent(h, "ci-1")
	if err != nil {
		t.Fatalf("NativeRunnerConfigPresent after removal: %v", err)
	}
	if present {
		t.Errorf("runner must probe as not-installed after successful removal (setup would skip it otherwise)")
	}
}
