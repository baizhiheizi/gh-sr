package runner

import (
	"strings"
	"testing"

	"github.com/an-lee/gh-sr/internal/config"
	"github.com/an-lee/gh-sr/internal/host"
)

// TestWindowsNativeConfigScript_runnerGroupFlag pins the optional
// `--runnergroup <Group>` flag added by windowsNativeConfigScript when
// rc.Group is non-empty. The flag is appended after `--replace` and before
// any subsequent flag, so re-ordering the build steps would scramble the
// flag position and break the contract on Windows.
func TestWindowsNativeConfigScript_runnerGroupFlag(t *testing.T) {
	t.Parallel()
	h := host.NewHost("win", config.HostConfig{Addr: "u@h", OS: "windows", Arch: "amd64"})
	rc := config.RunnerConfig{
		Repo:   "an-lee/gh-sr",
		Labels: []string{"windows", "native"},
		Group:  "ops-runners",
	}

	script := windowsNativeConfigScript(h, rc, "unwx-1", "token-value", 0)

	if !strings.Contains(script, "--runnergroup 'ops-runners'") {
		t.Errorf("expected --runnergroup 'ops-runners' in script, got: %q", script)
	}
	// --runnergroup must come after --replace (config.cmd ordering
	// requirement) and before any ephemeral / further flags.
	replaceIdx := strings.Index(script, "--replace")
	groupIdx := strings.Index(script, "--runnergroup")
	if replaceIdx < 0 || groupIdx < 0 || replaceIdx >= groupIdx {
		t.Errorf("--replace must precede --runnergroup: replaceIdx=%d groupIdx=%d script=%q",
			replaceIdx, groupIdx, script)
	}
}

// TestWindowsNativeConfigScript_ephemeralFlag pins the optional `--ephemeral`
// flag added by windowsNativeConfigScript when rc.Ephemeral is true. Ephemeral
// runners self-deregister after a single job, which is the contract for the
// CI `self-hosted` runner pool.
func TestWindowsNativeConfigScript_ephemeralFlag(t *testing.T) {
	t.Parallel()
	h := host.NewHost("win", config.HostConfig{Addr: "u@h", OS: "windows", Arch: "amd64"})
	rc := config.RunnerConfig{
		Repo:      "an-lee/gh-sr",
		Labels:    []string{"windows", "native"},
		Ephemeral: true,
	}

	script := windowsNativeConfigScript(h, rc, "unwx-1", "token-value", 0)

	if !strings.Contains(script, "--ephemeral") {
		t.Errorf("expected --ephemeral in script, got: %q", script)
	}
	// Sanity: the Group is empty, so --runnergroup must not appear.
	if strings.Contains(script, "--runnergroup") {
		t.Errorf("did not expect --runnergroup when Group is empty: %q", script)
	}
}

// TestWindowsNativeConfigScript_groupAndEphemeralCombined pins both optional
// flags together. config.cmd accepts --ephemeral after --runnergroup, so both
// must appear when both opts are set.
func TestWindowsNativeConfigScript_groupAndEphemeralCombined(t *testing.T) {
	t.Parallel()
	h := host.NewHost("win", config.HostConfig{Addr: "u@h", OS: "windows", Arch: "amd64"})
	rc := config.RunnerConfig{
		Repo:      "an-lee/gh-sr",
		Labels:    []string{"windows", "native"},
		Group:     "ci-runners",
		Ephemeral: true,
	}

	script := windowsNativeConfigScript(h, rc, "unwx-1", "token-value", 0)

	if !strings.Contains(script, "--runnergroup 'ci-runners'") {
		t.Errorf("expected --runnergroup, got: %q", script)
	}
	if !strings.Contains(script, "--ephemeral") {
		t.Errorf("expected --ephemeral, got: %q", script)
	}
}

// TestWindowsNativeConfigScript_noOptionalFlags pins the default path: when
// Group is empty and Ephemeral is false, neither flag appears. This guards
// against both being appended unconditionally (which would break
// non-ephemeral, no-group Windows runners).
func TestWindowsNativeConfigScript_noOptionalFlags(t *testing.T) {
	t.Parallel()
	h := host.NewHost("win", config.HostConfig{Addr: "u@h", OS: "windows", Arch: "amd64"})
	rc := config.RunnerConfig{
		Repo:   "an-lee/gh-sr",
		Labels: []string{"windows", "native"},
	}

	script := windowsNativeConfigScript(h, rc, "unwx-1", "token-value", 0)

	if strings.Contains(script, "--runnergroup") {
		t.Errorf("did not expect --runnergroup when Group is empty: %q", script)
	}
	if strings.Contains(script, "--ephemeral") {
		t.Errorf("did not expect --ephemeral when Ephemeral is false: %q", script)
	}
}
