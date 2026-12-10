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

// removalTokenStubServer returns an httptest server that issues the same
// removal token regardless of request shape; tests can wrap a single line
// around the body of a Manager-level test that needs GitHub to succeed
// (so the deregister step inside removeNative/removeContainer is exercised)
// or fails (so the best-effort deregister is skipped).
func removalTokenStubServer(t *testing.T, status int, token string) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if status != http.StatusOK {
			http.Error(w, "stub", status)
			return
		}
		_ = json.NewEncoder(w).Encode(tokenResponse{Token: token})
	}))
	t.Cleanup(ts.Close)
	return ts
}

// TestManagerRemove_dispatchesToRemoveNativeForEachInstance pins the native
// path of Manager.Remove: every InstanceNames() entry must reach removeNative
// in order, with the configured RunnerConfig, and Manager.Remove must wrap
// any per-instance error with "removing <name>: %w". We force
// removeNative to fail on the second instance so we cover the early-exit
// branch (subsequent instances must not be touched).
func TestManagerRemove_dispatchesToRemoveNativeForEachInstance(t *testing.T) {
	t.Parallel()

	// Stub the removal token so removeNative reaches its `config.sh remove`
	// deregister call; the test only cares that the orchestrator loop visits
	// every instance, not the deregister result.
	ts := removalTokenStubServer(t, http.StatusOK, "rem")

	var visited []string
	sentinel := errors.New("rm -rf permission denied")
	mock := &testutil.MockExecutor{
		RunFn: func(cmd string) (string, error) {
			if strings.Contains(cmd, "printf %s") && strings.Contains(cmd, "$HOME") {
				return "/home/test", nil
			}
			// Match the per-instance dispatch by the runner dir, not by the
			// whole chain (the chained call also includes svc.sh, autostart,
			// pid-file, deregister, and finally rm -rf).
			if strings.Contains(cmd, "rm -rf") {
				// Capture the instance name embedded in the dir to assert
				// the dispatch order.
				if i := strings.Index(cmd, "runners/"); i >= 0 {
					rest := cmd[i+len("runners/"):]
					if j := strings.IndexAny(rest, " \t'\""); j > 0 {
						visited = append(visited, rest[:j])
					}
				}
				// Fail only the second visit to cover the early-exit branch.
				if len(visited) == 2 {
					return "", sentinel
				}
			}
			return "", nil
		},
	}
	h := host.NewHost("h", config.HostConfig{OS: "linux", Addr: "local", Arch: "amd64"})
	h.SetConn(mock)

	m := newManager("")
	m.GitHub = NewGitHubClientWithHTTP("pat", ts.Client(), ts.URL)

	rc := config.RunnerConfig{Name: "ci", Repo: "o/r", Host: "h", Count: 3}
	err := m.Remove(h, rc)
	if !errors.Is(err, sentinel) {
		t.Fatalf("Remove error = %v, want sentinel %v", err, sentinel)
	}
	if !strings.Contains(err.Error(), "removing ci-") {
		t.Errorf("Remove error must wrap with 'removing <name>: %%w', got: %v", err)
	}
	// Early exit: only the first two instances must have been visited.
	if len(visited) != 2 {
		t.Fatalf("visited instances = %v, want [ci-1 ci-2] (early-exit after first error)", visited)
	}
	if visited[0] != "ci-1" || visited[1] != "ci-2" {
		t.Errorf("dispatch order = %v, want [ci-1 ci-2]", visited)
	}
}

// TestManagerStatus_nativeIteratesAllInstances covers Manager.Status for
// the native dispatch path: one RunnerStatus per InstanceNames() entry,
// each with Local populated via statusNativeAndVersion. We pin the
// hoist-invariant behaviour (Host/Repo/Mode match EffectiveRunnerMode /
// DisplayTarget / Host) — Labels is deliberately NOT hoist-invariant: since
// #640 Status renders labels per instance (`<label>-<N>` aliases when
// count > 1), asserted at the bottom of this test so a future re-hoist of
// the join cannot silently flatten every row to the same label set.
func TestManagerStatus_nativeIteratesAllInstances(t *testing.T) {
	t.Parallel()

	mock := &testutil.MockExecutor{
		RunFn: func(cmd string) (string, error) {
			// linuxInstanceProbe combined probe (svc.sh + autostart + version).
			if strings.Contains(cmd, "svc.sh") && strings.Contains(cmd, ".config/systemd/user/") {
				return "U\n1.2.3\n", nil
			}
			return "", nil
		},
	}
	h := host.NewHost("h", config.HostConfig{OS: "linux", Arch: "amd64", Addr: "local"})
	h.SetConn(mock)

	m := newManager("")
	rc := config.RunnerConfig{Name: "ci", Repo: "o/r", Host: "h", Count: 2}

	statuses, err := m.Status(h, rc)
	if err != nil {
		t.Fatalf("Status error: %v", err)
	}
	if len(statuses) != 2 {
		t.Fatalf("statuses = %d, want 2 (one per instance)", len(statuses))
	}
	for i, s := range statuses {
		want := "ci-" + itoa(i+1)
		if s.Instance != want {
			t.Errorf("statuses[%d].Instance = %q, want %q", i, s.Instance, want)
		}
		if s.Host != "h" {
			t.Errorf("statuses[%d].Host = %q, want %q", i, s.Host, "h")
		}
		if s.Repo != "o/r" {
			t.Errorf("statuses[%d].Repo = %q, want %q", i, s.Repo, "o/r")
		}
		if s.Mode != "native" {
			t.Errorf("statuses[%d].Mode = %q, want native", i, s.Mode)
		}
	}

	// Per-instance label rendering (#640): Count=2 with default labels means
	// each row carries the core set (self-hosted, Linux, X64) plus its own
	// -N aliases. If the join ever gets re-hoisted out of the row loop (the
	// exact optimization this deliberately gave up) or handed a wrong index,
	// every row flattens to the same string and per-instance pinning
	// (`runs-on: [self-hosted, ci-2]`) loses its display counterpart — keep
	// that regression loud.
	wantAliases := []string{"self-hosted-1", "self-hosted-2"}
	sawDistinct := statuses[0].Labels != statuses[1].Labels
	for i, want := range wantAliases {
		if !strings.Contains(statuses[i].Labels, want) {
			t.Errorf("statuses[%d].Labels = %q, want it to carry the per-instance alias %q", i, statuses[i].Labels, want)
		}
	}
	if !sawDistinct {
		t.Errorf("statuses[0].Labels and statuses[1].Labels must differ per instance, got %q twice", statuses[0].Labels)
	}
}

// TestManagerLogs_dispatchesToLogsNative covers Manager.Logs native dispatch.
// We assert that the underlying tail -50 <dir>/runner.log command is issued
// and its stdout is returned verbatim.
func TestManagerLogs_dispatchesToLogsNative(t *testing.T) {
	t.Parallel()

	const want = "2026-07-18 [INFO] test log line\n"
	mock := &testutil.MockExecutor{
		RunFn: func(cmd string) (string, error) {
			if strings.Contains(cmd, "tail -50") && strings.Contains(cmd, "runner.log") {
				return want, nil
			}
			return "", nil
		},
	}
	h := host.NewHost("h", config.HostConfig{OS: "linux", Arch: "amd64", Addr: "local"})
	h.SetConn(mock)

	m := newManager("")
	rc := config.RunnerConfig{Name: "ci", Repo: "o/r", Host: "h", Count: 1}

	got, err := m.Logs(h, rc, "ci-1")
	if err != nil {
		t.Fatalf("Logs error: %v", err)
	}
	if got != want {
		t.Errorf("Logs = %q, want %q", got, want)
	}
}

// itoa avoids pulling strconv into this test file for a single use.
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

// shortHead mirrors formatVersion's 8-char prefix.
func shortHead(s string) string {
	if len(s) <= 8 {
		return s
	}
	return s[:8]
}

// Compile-time guard: ensure Manager.Out wiring still works when the
// orchestrator writes through it. Not strictly an orchestrator test, but
// it pins the io.Writer fallback used by Remove/Status/Logs when callers
// leave Manager.Out nil.
func TestManagerOut_nilDefaultsToStdout(t *testing.T) {
	t.Parallel()
	m := &Manager{}
	if m.out() == nil {
		t.Fatalf("Manager{}.out() = nil, want non-nil (os.Stdout fallback)")
	}
	var buf bytes.Buffer
	m.Out = &buf
	if m.out() != &buf {
		t.Fatalf("Manager{Out: &buf}.out() did not return &buf")
	}
	// nil receiver still returns os.Stdout (m != nil guard in out()).
	if (*Manager)(nil).out() == nil {
		t.Fatalf("(*Manager)(nil).out() = nil, want os.Stdout fallback")
	}
}
