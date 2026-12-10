package runner

import (
	"errors"
	"strings"
	"testing"

	"github.com/an-lee/gh-sr/internal/config"
	"github.com/an-lee/gh-sr/internal/host"
	"github.com/an-lee/gh-sr/internal/testutil"
)

// The Linux per-instance tests mock the one-shot wire shape: one SSH round
// trip whose output is the same probe-tagged line the Status batch emits, so
// the per-instance path and the batch path are provably the same state
// machine (nativeStatusProbeBody) with two emit shapes.

func TestStatusNativeServiceError(t *testing.T) {
	t.Parallel()
	calls := 0
	mock := &testutil.MockExecutor{
		RunFn: func(cmd string) (string, error) {
			calls++
			if strings.Contains(cmd, nativeStatusBatchTag) {
				return nativeStatusBatchTag + "1|service error|\n", nil
			}
			return "", nil
		},
	}
	h := host.NewHost("linux", config.HostConfig{OS: "linux"})
	h.SetConn(mock)
	got, _, _ := statusNativeAndVersionAndJob(h, "ci-1")
	if got != "service error" {
		t.Fatalf("got %q, want service error", got)
	}
	// The one-shot answers state AND version in a single SSH round trip
	// (was 2 before the fragment unification, 3 before the fold).
	if calls != 1 {
		t.Fatalf("SSH round-trips: got %d want 1", calls)
	}
}

func TestStatusNativeAutostartActive(t *testing.T) {
	t.Parallel()
	calls := 0
	mock := &testutil.MockExecutor{
		RunFn: func(cmd string) (string, error) {
			calls++
			if strings.Contains(cmd, nativeStatusBatchTag) {
				return nativeStatusBatchTag + "1|running|\n", nil
			}
			return "", nil
		},
	}
	h := host.NewHost("linux", config.HostConfig{OS: "linux"})
	h.SetConn(mock)
	got, _, _ := statusNativeAndVersionAndJob(h, "ci-1")
	if got != "running" {
		t.Fatalf("got %q, want running", got)
	}
	if calls != 1 {
		t.Fatalf("SSH round-trips: got %d want 1", calls)
	}
}

// TestStatusNative_LinuxSshRoundTripPins pins the post-fragment contract: the
// per-instance Linux status is ONE SSH round trip running the same shell
// fragment the batch script embeds. A future refactor that re-introduces the
// Go-orchestrated per-branch probes must update this test and surface the
// regression via the TUI's per-tick metrics.
func TestStatusNative_LinuxSshRoundTripPins(t *testing.T) {
	t.Parallel()
	calls := 0
	mock := &testutil.MockExecutor{
		RunFn: func(cmd string) (string, error) {
			calls++
			if strings.Contains(cmd, nativeStatusBatchTag) {
				return nativeStatusBatchTag + "1|running|\n", nil
			}
			return "", nil
		},
	}
	h := host.NewHost("linux", config.HostConfig{OS: "linux"})
	h.SetConn(mock)
	if got, _, _ := statusNativeAndVersionAndJob(h, "ci-1"); got != "running" {
		t.Fatalf("got %q want running", got)
	}
	if calls != 1 {
		t.Fatalf("SSH round-trips: got %d want 1 (per-instance path must run the batch fragment one-shot)", calls)
	}
}

// TestStatusNative_OneShotErrorFallsBack preserves the transient-failure
// contract: a one-shot SSH error falls through to the Go-orchestrated
// combined-probe path instead of blanking the Status row.
func TestStatusNative_OneShotErrorFallsBack(t *testing.T) {
	t.Parallel()
	calls := 0
	mock := &testutil.MockExecutor{
		RunFn: func(cmd string) (string, error) {
			calls++
			if strings.Contains(cmd, nativeStatusBatchTag) {
				return "", errors.New("transient SSH failure")
			}
			switch {
			case strings.Contains(cmd, ".config/systemd/user/") && strings.Contains(cmd, "/etc/systemd/system/"):
				return "U\n", nil
			case strings.Contains(cmd, "is-active"):
				return "active\n", nil
			default:
				return "", nil
			}
		},
	}
	h := host.NewHost("linux", config.HostConfig{OS: "linux"})
	h.SetConn(mock)
	got, _, _ := statusNativeAndVersionAndJob(h, "ci-1")
	if got != "running" {
		t.Fatalf("got %q, want running from the fallback path", got)
	}
	// 1 failed one-shot + 1 combined probe + 1 is-active + 1 version probe.
	if calls != 4 {
		t.Fatalf("SSH round-trips: got %d want 4", calls)
	}
}

// TestStatusNativeAndVersion_LinuxVersionFold pins the version-fold contract:
// the one-shot answers BOTH local state and runner version in the same SSH
// round trip (pre-fold the call had to invoke nativeRunnerVersion separately,
// a second SSH per instance). The current-job marker rides the same marker
// as a third field, also at no extra round trip.
func TestStatusNativeAndVersion_LinuxVersionFold(t *testing.T) {
	t.Parallel()
	calls := 0
	mock := &testutil.MockExecutor{
		RunFn: func(cmd string) (string, error) {
			calls++
			if strings.Contains(cmd, nativeStatusBatchTag) {
				return nativeStatusBatchTag + "1|running|1.0.0|owner/repo · CI\n", nil
			}
			return "", nil
		},
	}
	h := host.NewHost("linux", config.HostConfig{OS: "linux"})
	h.SetConn(mock)

	local, version, job := statusNativeAndVersionAndJob(h, "ci-1")
	if local != "running" {
		t.Fatalf("local: got %q want running", local)
	}
	if version != "1.0.0" {
		t.Fatalf("version: got %q want 1.0.0", version)
	}
	if job != "owner/repo · CI" {
		t.Fatalf("job: got %q want %q", job, "owner/repo · CI")
	}
	if calls != 1 {
		t.Fatalf("SSH round-trips: got %d want 1 (version folded into the one-shot)", calls)
	}
}

// TestNativeVersionAndJob_fallbackProbe pins the non-Linux / one-shot-error
// fallback shape: ONE SSH probe returns "<version>\n<sep>\n<job>", and a
// separator-less response (older probe shape) degrades to version-only.
func TestNativeVersionAndJob_fallbackProbe(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		out     string
		version string
		job     string
	}{
		{"version and job", "2.320.0\n" + currentJobSep + "\nowner/repo · CI\n", "2.320.0", "owner/repo · CI"},
		{"version only, no marker", "2.320.0\n" + currentJobSep + "\n", "2.320.0", ""},
		{"missing version file", "\n" + currentJobSep + "\nowner/repo · CI\n", "-", "owner/repo · CI"},
		// The host executor returns TrimSpace'd stdout, so empty edge
		// lines vanish: these are the shapes a real probe produces when
		// the version file and/or the marker is missing (the separator
		// ends up first/last/only). Reproduced live on a darwin host
		// whose instance had no .runner-version.
		{"trimmed: version only", "2.320.0\n" + currentJobSep, "2.320.0", ""},
		{"trimmed: job only", currentJobSep + "\nowner/repo · CI", "-", "owner/repo · CI"},
		{"trimmed: neither", currentJobSep, "-", ""},
		{"no separator (legacy shape)", "2.320.0\n", "2.320.0", ""},
		{"job sanitized", "2.320.0\n" + currentJobSep + "\nowner/repo|  nightly\nextra line\n", "2.320.0", "owner/repo nightly"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			calls := 0
			mock := &testutil.MockExecutor{
				RunFn: func(cmd string) (string, error) {
					calls++
					if !strings.Contains(cmd, currentJobSep) || !strings.Contains(cmd, "current-job") {
						t.Errorf("probe does not fold the current-job read: %q", cmd[:min(len(cmd), 80)])
					}
					return tc.out, nil
				},
			}
			h := host.NewHost("darwin", config.HostConfig{OS: "darwin"})
			h.SetConn(mock)
			version, job := nativeVersionAndJob(h, "ci-1")
			if version != tc.version || job != tc.job {
				t.Errorf("got (%q, %q), want (%q, %q)", version, job, tc.version, tc.job)
			}
			if calls != 1 {
				t.Errorf("SSH round-trips: got %d want 1 (version+job folded)", calls)
			}
		})
	}
}

// TestStatusNativeAndVersion_LinuxVersionMissing pins the contract that an
// absent .runner-version file surfaces as "-" (the prior nativeRunnerVersion
// default), keeping the TUI BUILD-cell render identical.
func TestStatusNativeAndVersion_LinuxVersionMissing(t *testing.T) {
	t.Parallel()
	mock := &testutil.MockExecutor{
		RunFn: func(cmd string) (string, error) {
			if strings.Contains(cmd, nativeStatusBatchTag) {
				return nativeStatusBatchTag + "1|stopped|\n", nil
			}
			return "", nil
		},
	}
	h := host.NewHost("linux", config.HostConfig{OS: "linux"})
	h.SetConn(mock)

	local, version, _ := statusNativeAndVersionAndJob(h, "ci-1")
	if local != "stopped" {
		t.Fatalf("local: got %q want stopped", local)
	}
	if version != "-" {
		t.Fatalf("version: got %q want -", version)
	}
}

// TestStatusNative_DarwinSingleProbe pins the non-Linux path: the helper
// delegates to autostart.Detect (1 SSH round-trip); svcSh is always false on
// darwin so the svc.sh branch is skipped. Pre-existing launchd double-check
// (ServiceActiveState + IsServiceActive) is left for a separate PR.
// Status() on the non-Linux path additionally issues one version probe
// (.runner-version), so the total is 1 Detect + 1 launchctl print + 1
// version = 3 SSH round-trips.
func TestStatusNative_DarwinSingleProbe(t *testing.T) {
	t.Parallel()
	calls := 0
	mock := &testutil.MockExecutor{
		RunFn: func(cmd string) (string, error) {
			calls++
			switch {
			case strings.Contains(cmd, "LaunchAgents"):
				return "yes\n", nil
			case strings.Contains(cmd, "launchctl print"):
				return "... state = running\n", nil
			case strings.Contains(cmd, ".runner-version"):
				return "1.0.0\n", nil
			default:
				return "", nil
			}
		},
	}
	h := host.NewHost("darwin", config.HostConfig{OS: "darwin"})
	h.SetConn(mock)
	if got, _, _ := statusNativeAndVersionAndJob(h, "ci-1"); got != "running" {
		t.Fatalf("got %q want running", got)
	}
	if calls < 2 {
		t.Fatalf("SSH round-trips: got %d want at least 2 (1 Detect + 1 launchctl print)", calls)
	}
}
