package tui

import (
	"strings"
	"testing"

	"github.com/an-lee/gh-sr/internal/config"
	"github.com/an-lee/gh-sr/internal/runner"
)

func Test_formatGitHubStatus(t *testing.T) {
	t.Parallel()
	if got := formatGitHubStatus(runner.RunnerStatus{}); got != "-" {
		t.Errorf("empty remote: got %q", got)
	}
	if got := formatGitHubStatus(runner.RunnerStatus{Remote: "online", Busy: false}); got != "online" {
		t.Errorf("online: got %q", got)
	}
	if got := formatGitHubStatus(runner.RunnerStatus{Remote: "online", Busy: true}); got != "busy" {
		t.Errorf("busy: got %q", got)
	}
}

// TestCurrentJobCell pins the JOB-column gate: the hook-recorded label
// shows only while GitHub reports the runner busy (or its state is
// unknown), so a stale marker left by a killed runner stays hidden once
// GitHub positively reports the runner idle.
func TestCurrentJobCell(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		s    runner.RunnerStatus
		want string
	}{
		{"busy shows label", runner.RunnerStatus{Remote: "online", Busy: true, CurrentJob: "owner/repo · CI"}, "owner/repo · CI"},
		{"idle hides stale label", runner.RunnerStatus{Remote: "online", Busy: false, CurrentJob: "owner/repo · CI"}, "-"},
		{"offline hides stale label", runner.RunnerStatus{Remote: "offline", CurrentJob: "owner/repo · CI"}, "-"},
		{"unknown remote shows label", runner.RunnerStatus{CurrentJob: "owner/repo · CI"}, "owner/repo · CI"},
		{"no label is dash", runner.RunnerStatus{Remote: "online", Busy: true}, "-"},
		{"empty status is dash", runner.RunnerStatus{}, "-"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := currentJobCell(tc.s); got != tc.want {
				t.Errorf("currentJobCell(%+v) = %q, want %q", tc.s, got, tc.want)
			}
		})
	}
}

// TestColorizeLocalStatus_branches covers every documented status string plus
// the unknown default (which renders through statusUnknown to keep the cell
// non-empty — never blank — in the dashboard view).
func TestColorizeLocalStatus_branches(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		in       string
		contains string
	}{
		{"running", "running", "running"},
		{"stopped", "stopped", "stopped"},
		{"failed", "failed", "failed"},
		{"restarting", "restarting", "restarting"},
		{"service error", "service error", "service error"},
		{"not installed", "not installed", "not installed"},
		{"unreachable", "unreachable", "unreachable"},
		{"unknown falls through", "garbage", "garbage"},
		{"empty falls through", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := colorizeLocalStatus(tc.in)
			if !strings.Contains(got, tc.contains) {
				t.Errorf("colorizeLocalStatus(%q) should contain %q, got %q", tc.in, tc.contains, got)
			}
		})
	}
}

// TestColorizeGitHubStatus_branches covers the three known GitHub runner
// statuses (online / offline / busy) plus the default unknown branch.
func TestColorizeGitHubStatus_branches(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		in       string
		contains string
	}{
		{"online", "online", "online"},
		{"offline", "offline", "offline"},
		{"busy", "busy", "busy"},
		{"unknown falls through", "weird", "weird"},
		{"empty falls through", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := colorizeGitHubStatus(tc.in)
			if !strings.Contains(got, tc.contains) {
				t.Errorf("colorizeGitHubStatus(%q) should contain %q, got %q", tc.in, tc.contains, got)
			}
		})
	}
}

func TestFormatConfig_containsHostsAndRunners(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{
		GitHub: config.GitHubConfig{},
		Hosts: map[string]config.HostConfig{
			"h1": {Addr: "local", OS: "linux", Arch: "amd64"},
		},
		Runners: []config.RunnerConfig{
			{Name: "r1", Repo: "o/r", Host: "h1", Count: 1, Labels: []string{"self-hosted"}},
		},
	}
	out := formatConfig(cfg)
	if !strings.Contains(out, "h1") || !strings.Contains(out, "r1") || !strings.Contains(out, "target=o/r") {
		t.Fatalf("unexpected formatConfig output:\n%s", out)
	}
	if strings.Contains(out, "github_pat_") {
		t.Fatal("formatConfig should not echo raw tokens")
	}
	if !strings.Contains(out, "Token:") || (!strings.Contains(out, "(from gh CLI)") && !strings.Contains(out, "(none)")) {
		t.Fatalf("expected Token line with gh or none, got:\n%s", out)
	}
}

func TestFormatConfigShowsRunnerMode(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{
		Hosts: map[string]config.HostConfig{
			"h1": {Addr: "local", OS: "linux", Arch: "amd64"},
		},
		Runners: []config.RunnerConfig{
			{Name: "native", Repo: "o/native", Host: "h1"},
			{Name: "second", Repo: "o/second", Host: "h1"},
		},
	}

	out := formatConfig(cfg)
	if !strings.Contains(out, "native  target=o/native  host=h1  count=0  mode=native") {
		t.Fatalf("expected native runner to show native mode, got:\n%s", out)
	}
	if !strings.Contains(out, "second  target=o/second  host=h1  count=0  mode=native") {
		t.Fatalf("expected second runner to show native mode, got:\n%s", out)
	}
}

func TestFormatConfig_orgRunnerDisplayTarget(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{
		Hosts: map[string]config.HostConfig{
			"h1": {Addr: "local", OS: "linux", Arch: "amd64"},
		},
		Runners: []config.RunnerConfig{
			{Name: "org-ci", Org: "my-org", Group: "ci-pool", Host: "h1", Count: 2},
		},
	}
	out := formatConfig(cfg)
	if !strings.Contains(out, "target=org:my-org group=ci-pool") {
		t.Fatalf("expected org display target with group, got:\n%s", out)
	}
}

func TestClampCursor(t *testing.T) {
	t.Parallel()
	if got := clampCursor(3, 2); got != 1 {
		t.Fatalf("clamp 3 with n=2: got %d", got)
	}
	if got := clampCursor(0, 0); got != 0 {
		t.Fatalf("empty: got %d", got)
	}
}

func TestNonTTYHint_nonempty(t *testing.T) {
	t.Parallel()
	if NonTTYHint == "" {
		t.Fatal("NonTTYHint empty")
	}
}

// TestPrintConfig_writesToStdout verifies the fmt.Print wrapper around
// formatConfig actually emits the same content formatConfig produces.
// Without this, a future change could route PrintConfig to a different
// writer (or no-op) without any signal at the call site.
func TestPrintConfig_writesToStdout(t *testing.T) {
	// No t.Parallel(): captureStdout mutates package-global os.Stdout.
	cfg := &config.Config{
		Hosts: map[string]config.HostConfig{
			"h1": {Addr: "local", OS: "linux", Arch: "amd64"},
		},
		Runners: []config.RunnerConfig{
			{Name: "r1", Repo: "o/r", Host: "h1", Count: 1},
		},
	}
	got := captureStdout(t, func() { PrintConfig(cfg) })
	want := formatConfig(cfg)
	if got != want {
		t.Errorf("PrintConfig output does not match formatConfig:\n---PrintConfig---\n%s\n---formatConfig---\n%s", got, want)
	}
	if !strings.Contains(got, "r1") {
		t.Errorf("PrintConfig output missing runner name: %q", got)
	}
}

// TestPrintStatusTable_rendersHeaderAndRows verifies the os.Stdout-bound
// wrapper around the runner-status printTable call. The entry-point
// directly writes to stdout, so we capture it and assert the same
// header/row material printTable would emit. Empty-input path is
// covered separately so a regression there is flagged distinctly.
func TestPrintStatusTable_rendersHeaderAndRows(t *testing.T) {
	// No t.Parallel(): captureStdout mutates package-global os.Stdout.
	statuses := []runner.RunnerStatus{
		{Instance: "r1", Host: "h1", Repo: "o/r", Local: "running", Remote: "online", Version: "2.320.0", Labels: "self-hosted,linux"},
		{Instance: "r2", Host: "h2", Repo: "o/r", Local: "stopped", Remote: "offline"},
	}
	out := captureStdout(t, func() { PrintStatusTable(statuses) })
	for _, want := range []string{"Runner Status", "r1", "r2", "h1", "h2"} {
		if !strings.Contains(out, want) {
			t.Errorf("PrintStatusTable output missing %q. Full output:\n%s", want, out)
		}
	}
}

// TestPrintStatusTable_emptyInput verifies the empty branch of the
// status-table helper emits the configured EmptyMsg rather than an empty
// stdout. The printTable empty path is called identically — this just
// guards against a regression that mangles the EmptyMsg translation in
// the entry-point wrapper.
func TestPrintStatusTable_emptyInput(t *testing.T) {
	// No t.Parallel(): captureStdout mutates package-global os.Stdout.
	out := captureStdout(t, func() { PrintStatusTable(nil) })
	if !strings.Contains(out, "No runners found.") {
		t.Errorf("PrintStatusTable(nil) should print EmptyMsg, got %q", out)
	}
}

// TestRunnerStatusColorize_dispatchesByColumn verifies that
// runnerStatusColorize only styles the LOCAL/GITHUB columns (5/6 in the
// 9-column layout) and passes every other column through unchanged.
func TestRunnerStatusColorize_dispatchesByColumn(t *testing.T) {
	t.Parallel()
	for col := 0; col < 9; col++ {
		if col == 5 || col == 6 {
			continue
		}
		if got := runnerStatusColorize(col, "payload"); got != "payload" {
			t.Errorf("col %d should pass through unchanged, got %q", col, got)
		}
	}
	if got := runnerStatusColorize(5, "running"); !strings.Contains(got, "running") {
		t.Errorf("col=5 (LOCAL) should style via colorizeLocalStatus, got %q", got)
	}
	if got := runnerStatusColorize(6, "online"); !strings.Contains(got, "online") {
		t.Errorf("col=6 (GITHUB) should style via colorizeGitHubStatus, got %q", got)
	}
}

// TestRunnerStatusCells_defaultFillers pins the "-" fallback for the
// version field so an unknown runner version renders as "-" in the
// dashboard (not a blank cell).
func TestRunnerStatusCells_defaultFillers(t *testing.T) {
	t.Parallel()
	s := runner.RunnerStatus{
		Instance: "i1", Host: "h1", Repo: "o/r", Mode: "native",
		Local: "running", Remote: "online", Labels: "self-hosted",
	}
	cells := runnerStatusCells(s)
	if len(cells) != len(runnerStatusHeaders) {
		t.Fatalf("cells length %d != headers length %d", len(cells), len(runnerStatusHeaders))
	}
	want := []string{"i1", "h1", "o/r", "native", "-", "running", "online", "-", "self-hosted"}
	for i, w := range want {
		if cells[i] != w {
			t.Errorf("cells[%d] = %q, want %q", i, cells[i], w)
		}
	}
	s.Version = "2.320.0"
	cells = runnerStatusCells(s)
	if cells[4] != "2.320.0" {
		t.Errorf("version should pass through, got %q", cells[4])
	}
}
