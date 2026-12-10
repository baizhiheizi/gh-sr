package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRunnerConfig_InstanceNames(t *testing.T) {
	t.Parallel()
	rc := RunnerConfig{Name: "ci", Count: 0}
	names := rc.InstanceNames()
	if len(names) != 1 || names[0] != "ci-1" {
		t.Fatalf("count<1: got %v", names)
	}
	rc.Count = 3
	names = rc.InstanceNames()
	want := []string{"ci-1", "ci-2", "ci-3"}
	if len(names) != len(want) {
		t.Fatalf("got %v want %v", names, want)
	}
	for i := range want {
		if names[i] != want[i] {
			t.Errorf("[%d]: got %q want %q", i, names[i], want[i])
		}
	}
}

func TestLoad_rejectsGitHubPat(t *testing.T) {
	t.Setenv("GH_SR_TEST_PAT", "secret-from-env")
	dir := t.TempDir()
	path := filepath.Join(dir, "runners.yml")
	content := `
github:
  pat: env:GH_SR_TEST_PAT
hosts:
  h1:
    addr: a@b
    os: linux
    arch: amd64
runners:
  - name: r1
    repo: o/r
    host: h1
`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := Load(path)
	if err == nil {
		t.Fatal("expected error for legacy github.pat")
	}
	if !strings.Contains(err.Error(), "github.pat") {
		t.Errorf("error should mention github.pat: %v", err)
	}
}

func TestLoad_applyDefaults(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "runners.yml")
	content := `
hosts:
  h1:
    addr: a@b
    os: linux
    arch: amd64
runners:
  - name: r1
    repo: o/r
    host: h1
    count: 0
`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Runners[0].Count != 1 {
		t.Errorf("count default: got %d", cfg.Runners[0].Count)
	}
}

func TestValidate_errors(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		cfg  Config
		frag string
	}{
		{
			name: "github_pat_legacy",
			cfg: Config{
				GitHub:  GitHubConfig{PAT: "ghp_removed"},
				Hosts:   map[string]HostConfig{"h": {Addr: "a@b", OS: "linux", Arch: "amd64"}},
				Runners: []RunnerConfig{{Name: "r", Repo: "o/r", Host: "h"}},
			},
			frag: "github.pat",
		},
		{
			name: "no_hosts",
			cfg: Config{
				GitHub:  GitHubConfig{},
				Hosts:   map[string]HostConfig{},
				Runners: []RunnerConfig{{Name: "r", Repo: "o/r", Host: "h"}},
			},
			frag: "at least one host",
		},
		{
			name: "host_addr",
			cfg: Config{
				GitHub:  GitHubConfig{},
				Hosts:   map[string]HostConfig{"h": {Addr: "", OS: "linux", Arch: "amd64"}},
				Runners: []RunnerConfig{{Name: "r", Repo: "o/r", Host: "h"}},
			},
			frag: `host "h"`,
		},
		{
			name: "host_os_invalid",
			cfg: Config{
				GitHub:  GitHubConfig{},
				Hosts:   map[string]HostConfig{"h": {Addr: "a@b", OS: "freebsd", Arch: "amd64"}},
				Runners: []RunnerConfig{{Name: "r", Repo: "o/r", Host: "h"}},
			},
			frag: "os must be linux",
		},
		{
			name: "host_arch_invalid",
			cfg: Config{
				GitHub:  GitHubConfig{},
				Hosts:   map[string]HostConfig{"h": {Addr: "a@b", OS: "linux", Arch: "riscv64"}},
				Runners: []RunnerConfig{{Name: "r", Repo: "o/r", Host: "h"}},
			},
			frag: "arch must be amd64",
		},
		{
			name: "no_runners",
			cfg: Config{
				GitHub:  GitHubConfig{},
				Hosts:   map[string]HostConfig{"h": {Addr: "a@b", OS: "linux", Arch: "amd64"}},
				Runners: nil,
			},
			frag: "at least one runner",
		},
		{
			name: "runner_name",
			cfg: Config{
				GitHub:  GitHubConfig{},
				Hosts:   map[string]HostConfig{"h": {Addr: "a@b", OS: "linux", Arch: "amd64"}},
				Runners: []RunnerConfig{{Name: "", Repo: "o/r", Host: "h"}},
			},
			frag: "runner name is required",
		},
		{
			name: "runner_repo_or_org",
			cfg: Config{
				GitHub:  GitHubConfig{},
				Hosts:   map[string]HostConfig{"h": {Addr: "a@b", OS: "linux", Arch: "amd64"}},
				Runners: []RunnerConfig{{Name: "r", Repo: "", Host: "h"}},
			},
			frag: "repo or org is required",
		},
		{
			name: "runner_host_missing",
			cfg: Config{
				GitHub:  GitHubConfig{},
				Hosts:   map[string]HostConfig{"h": {Addr: "a@b", OS: "linux", Arch: "amd64"}},
				Runners: []RunnerConfig{{Name: "r", Repo: "o/r", Host: "unknown"}},
			},
			frag: "not found in hosts",
		},
		{
			name: "windows_ps_on_linux",
			cfg: Config{
				GitHub: GitHubConfig{},
				Hosts: map[string]HostConfig{
					"h": {Addr: "a@b", OS: "linux", Arch: "amd64", WindowsPS: "pwsh"},
				},
				Runners: []RunnerConfig{{Name: "r", Repo: "o/r", Host: "h"}},
			},
			frag: "windows_ps is only valid",
		},
		{
			name: "windows_ps_invalid_value",
			cfg: Config{
				GitHub: GitHubConfig{},
				Hosts: map[string]HostConfig{
					"w": {Addr: "a@b", OS: "windows", Arch: "amd64", WindowsPS: "bash"},
				},
				Runners: []RunnerConfig{{Name: "r", Repo: "o/r", Host: "w"}},
			},
			frag: "windows_ps must be powershell or pwsh",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := tc.cfg.Validate()
			if err == nil {
				t.Fatal("expected error")
			}
			if !strings.Contains(err.Error(), tc.frag) {
				t.Errorf("error %q should contain %q", err.Error(), tc.frag)
			}
		})
	}
}

func TestDefaultLabels(t *testing.T) {
	t.Parallel()
	cases := []struct {
		os, arch string
		want     []string
	}{
		{"linux", "amd64", []string{"self-hosted", "Linux", "X64"}},
		{"linux", "arm64", []string{"self-hosted", "Linux", "ARM64"}},
		{"darwin", "amd64", []string{"self-hosted", "macOS", "X64"}},
		{"darwin", "arm64", []string{"self-hosted", "macOS", "ARM64"}},
		{"windows", "amd64", []string{"self-hosted", "Windows", "X64"}},
	}
	for _, tc := range cases {
		got := defaultLabels(tc.os, tc.arch)
		if len(got) != len(tc.want) {
			t.Errorf("defaultLabels(%s,%s): got %v want %v", tc.os, tc.arch, got, tc.want)
			continue
		}
		for i := range tc.want {
			if got[i] != tc.want[i] {
				t.Errorf("defaultLabels(%s,%s)[%d]: got %q want %q", tc.os, tc.arch, i, got[i], tc.want[i])
			}
		}
	}
}

func TestEffectiveLabels(t *testing.T) {
	t.Parallel()
	rc := RunnerConfig{Name: "r", Labels: []string{"custom"}}
	if got := rc.EffectiveLabels("linux", "amd64"); len(got) != 1 || got[0] != "custom" {
		t.Errorf("explicit labels should be used: got %v", got)
	}
	rc2 := RunnerConfig{Name: "r"}
	got := rc2.EffectiveLabels("linux", "amd64")
	if len(got) != 3 || got[0] != "self-hosted" || got[1] != "Linux" || got[2] != "X64" {
		t.Errorf("empty labels should be auto-generated: got %v", got)
	}
}

// TestEffectiveLabelsForInstance pins the issue #640 per-instance aliasing:
// with Count > 1 every core label gets an additional `<label>-<N>` alias
// (1-based, matching InstanceNames), so workflows can pin or shard onto one
// instance via `runs-on: [self-hosted, ci-2]`. With Count <= 1 the alias would
// carry no information, so the labels stay exactly the core set.
func TestEffectiveLabelsForInstance(t *testing.T) {
	t.Parallel()

	// Count > 1: core labels first, aliases after, differing per instance.
	rc := RunnerConfig{Name: "r", Count: 2, Labels: []string{"ci"}}
	if got := rc.EffectiveLabelsForInstance("linux", "amd64", 0); !equalStrings(got, []string{"ci", "ci-1"}) {
		t.Errorf("instance 0 labels: got %v", got)
	}
	if got := rc.EffectiveLabelsForInstance("linux", "amd64", 1); !equalStrings(got, []string{"ci", "ci-2"}) {
		t.Errorf("instance 1 labels: got %v", got)
	}

	// The aliasing also covers the auto-generated defaults — every
	// registered label is addressable per instance.
	ra := RunnerConfig{Name: "r", Count: 3, Labels: []string{"self-hosted", "Linux", "X64", "agentic"}}
	got := ra.EffectiveLabelsForInstance("linux", "amd64", 2)
	want := []string{"self-hosted", "Linux", "X64", "agentic", "self-hosted-3", "Linux-3", "X64-3", "agentic-3"}
	if !equalStrings(got, want) {
		t.Errorf("instance 2 labels: got %v want %v", got, want)
	}

	// Count <= 1: no aliases — byte-for-byte the historical core set.
	rc1 := RunnerConfig{Name: "r", Labels: []string{"custom"}}
	if got := rc1.EffectiveLabelsForInstance("linux", "amd64", 0); !equalStrings(got, []string{"custom"}) {
		t.Errorf("Count=1 must not alias: got %v", got)
	}
	rc0 := RunnerConfig{Name: "r", Count: 0, Labels: []string{"custom"}}
	if got := rc0.EffectiveLabelsForInstance("linux", "amd64", 0); !equalStrings(got, []string{"custom"}) {
		t.Errorf("Count unset (=1) must not alias: got %v", got)
	}

	// Repeated calls must not leak aliases into each other (the returned slice
	// wraps the fresh core slice effectiveLabelsCore builds per call).
	a := rc.EffectiveLabelsForInstance("linux", "amd64", 0)
	b := rc.EffectiveLabelsForInstance("linux", "amd64", 1)
	if !equalStrings(a, []string{"ci", "ci-1"}) || !equalStrings(b, []string{"ci", "ci-2"}) {
		t.Errorf("repeated calls must be independent: a=%v b=%v", a, b)
	}
}

func equalStrings(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range want {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

func TestValidate_emptyOSArchRemoteHost(t *testing.T) {
	t.Parallel()
	cfg := Config{
		GitHub:  GitHubConfig{},
		Hosts:   map[string]HostConfig{"h": {Addr: "user@host"}},
		Runners: []RunnerConfig{{Name: "r", Repo: "o/r", Host: "h"}},
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("empty os/arch on remote host should be valid (auto-detected at runtime): %v", err)
	}
}

func TestNeedsDetection(t *testing.T) {
	t.Parallel()
	cfg := &Config{
		Hosts: map[string]HostConfig{
			"h1": {Addr: "a@b", OS: "linux", Arch: "amd64"},
		},
	}
	if cfg.NeedsDetection() {
		t.Error("all hosts have os/arch, should not need detection")
	}
	cfg.Hosts["h2"] = HostConfig{Addr: "c@d"}
	if !cfg.NeedsDetection() {
		t.Error("h2 has no os/arch, should need detection")
	}
	cfg.Hosts["local"] = HostConfig{Addr: "local"}
	if !cfg.NeedsDetection() {
		t.Error("local host should be skipped, h2 still needs detection")
	}
}

func TestValidate_windows_ps_pwsh(t *testing.T) {
	t.Parallel()
	cfg := Config{
		GitHub: GitHubConfig{},
		Hosts: map[string]HostConfig{
			"w": {Addr: "a@b", OS: "windows", Arch: "amd64", WindowsPS: "pwsh"},
		},
		Runners: []RunnerConfig{{Name: "r", Repo: "o/r", Host: "w"}},
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("windows_ps: pwsh should be valid, got: %v", err)
	}
}

func TestIsLocalAddr(t *testing.T) {
	t.Parallel()
	if !IsLocalAddr("local") {
		t.Error("\"local\" should be local")
	}
	if !IsLocalAddr("Local") {
		t.Error("\"Local\" should be local (case-insensitive)")
	}
	if IsLocalAddr("user@host") {
		t.Error("\"user@host\" should not be local")
	}
	if IsLocalAddr("") {
		t.Error("empty string should not be local")
	}
}

func TestValidate_localHost(t *testing.T) {
	t.Parallel()
	cfg := Config{
		GitHub: GitHubConfig{},
		Hosts:  map[string]HostConfig{"laptop": {Addr: "local", OS: "linux", Arch: "amd64"}},
		Runners: []RunnerConfig{
			{Name: "r", Repo: "o/r", Host: "laptop"},
		},
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("local host should be valid: %v", err)
	}
}

func TestApplyDefaults_localHostAutoDetect(t *testing.T) {
	t.Parallel()
	cfg := Config{
		GitHub: GitHubConfig{},
		Hosts:  map[string]HostConfig{"laptop": {Addr: "local"}},
		Runners: []RunnerConfig{
			{Name: "r", Repo: "o/r", Host: "laptop"},
		},
	}
	cfg.applyDefaults()

	h := cfg.Hosts["laptop"]
	if h.OS == "" {
		t.Error("OS should be auto-detected for local host")
	}
	if h.Arch == "" {
		t.Error("Arch should be auto-detected for local host")
	}
}

func TestLoad_localHost(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "runners.yml")
	content := `
hosts:
  laptop:
    addr: local
runners:
  - name: r1
    repo: o/r
    host: laptop
`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	h := cfg.Hosts["laptop"]
	if h.OS == "" {
		t.Error("OS should be auto-detected")
	}
	if h.Arch == "" {
		t.Error("Arch should be auto-detected")
	}
}

func TestConfig_queries(t *testing.T) {
	cfg := &Config{
		GitHub: GitHubConfig{},
		Hosts: map[string]HostConfig{
			"h1": {Addr: "a@b", OS: "linux", Arch: "amd64"},
			"h2": {Addr: "c@d", OS: "darwin", Arch: "arm64"},
		},
		Runners: []RunnerConfig{
			{Name: "alpha", Repo: "o/a", Host: "h1", Count: 2},
			{Name: "beta", Repo: "o/b", Host: "h2", Count: 1},
			{Name: "gamma", Repo: "o/a", Host: "h1", Count: 1},
		},
	}

	h1 := cfg.RunnersForHost("h1")
	if len(h1) != 2 {
		t.Fatalf("RunnersForHost h1: got %d", len(h1))
	}
}

func TestFindRunnerForLogs_and_ResolveRunnerInstance(t *testing.T) {
	cfg := &Config{
		GitHub: GitHubConfig{},
		Hosts: map[string]HostConfig{
			"h1": {Addr: "a@b", OS: "linux", Arch: "amd64"},
			"h2": {Addr: "c@d", OS: "windows", Arch: "amd64"},
		},
		Runners: []RunnerConfig{
			{Name: "dup", Repo: "o/r", Host: "h1", Count: 1},
			{Name: "dup", Repo: "o/r", Host: "h2", Count: 1},
		},
	}

	_, err := cfg.FindRunnerForLogs("dup-1", "")
	if err == nil {
		t.Fatal("expected ambiguous without --host")
	}

	rc, err := cfg.FindRunnerForLogs("dup-1", "h2")
	if err != nil || rc.Host != "h2" {
		t.Fatalf("FindRunnerForLogs with host: err=%v host=%v", err, rc)
	}

	inst, err := rc.ResolveRunnerInstance("dup-1")
	if err != nil || inst != "dup-1" {
		t.Fatalf("ResolveRunnerInstance dup-1: %v %q", err, inst)
	}
	inst, err = rc.ResolveRunnerInstance("dup")
	if err != nil || inst != "dup-1" {
		t.Fatalf("ResolveRunnerInstance dup: %v %q", err, inst)
	}

	solo := &Config{
		GitHub:  GitHubConfig{},
		Hosts:   map[string]HostConfig{"h1": {Addr: "a@b", OS: "linux", Arch: "amd64"}},
		Runners: []RunnerConfig{{Name: "solo", Repo: "o/r", Host: "h1", Count: 2}},
	}
	_, err = solo.FindRunnerForLogs("solo", "")
	if err != nil {
		t.Fatal(err)
	}
	soloRC := &solo.Runners[0]
	_, err = soloRC.ResolveRunnerInstance("solo")
	if err == nil {
		t.Fatal("expected error for multi-instance base name")
	}
}

func TestRunnerConfig_Scope(t *testing.T) {
	t.Parallel()
	rc := RunnerConfig{Repo: "o/r"}
	if rc.Scope() != "repo" {
		t.Errorf("repo scope: got %q", rc.Scope())
	}
	if rc.ScopeTarget() != "o/r" {
		t.Errorf("repo target: got %q", rc.ScopeTarget())
	}
	rcOrg := RunnerConfig{Org: "my-org"}
	if rcOrg.Scope() != "org" {
		t.Errorf("org scope: got %q", rcOrg.Scope())
	}
	if rcOrg.ScopeTarget() != "my-org" {
		t.Errorf("org target: got %q", rcOrg.ScopeTarget())
	}
}

func TestValidate_orgRunner(t *testing.T) {
	t.Parallel()
	cfg := Config{
		GitHub: GitHubConfig{},
		Hosts:  map[string]HostConfig{"h": {Addr: "a@b", OS: "linux", Arch: "amd64"}},
		Runners: []RunnerConfig{{
			Name: "r", Org: "my-org", Host: "h",
		}},
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("org runner should be valid: %v", err)
	}
}

func TestValidate_orgAndRepoBothSet(t *testing.T) {
	t.Parallel()
	cfg := Config{
		GitHub: GitHubConfig{},
		Hosts:  map[string]HostConfig{"h": {Addr: "a@b", OS: "linux", Arch: "amd64"}},
		Runners: []RunnerConfig{{
			Name: "r", Repo: "o/r", Org: "my-org", Host: "h",
		}},
	}
	err := cfg.Validate()
	if err == nil || !strings.Contains(err.Error(), "not both") {
		t.Fatalf("expected error about both: %v", err)
	}
}

func TestValidate_groupRequiresOrg(t *testing.T) {
	t.Parallel()
	cfg := Config{
		GitHub: GitHubConfig{},
		Hosts:  map[string]HostConfig{"h": {Addr: "a@b", OS: "linux", Arch: "amd64"}},
		Runners: []RunnerConfig{{
			Name: "r", Repo: "o/r", Host: "h", Group: "grp",
		}},
	}
	err := cfg.Validate()
	if err == nil || !strings.Contains(err.Error(), "group requires org") {
		t.Fatalf("expected error about group: %v", err)
	}
}

func TestValidate_ephemeralRunner(t *testing.T) {
	t.Parallel()
	cfg := Config{
		GitHub: GitHubConfig{},
		Hosts:  map[string]HostConfig{"h": {Addr: "a@b", OS: "linux", Arch: "amd64"}},
		Runners: []RunnerConfig{{
			Name: "r", Repo: "o/r", Host: "h", Ephemeral: true,
		}},
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("ephemeral runner should be valid: %v", err)
	}
}

func TestApplyEnvFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "env")
	content := `
# comment
export FOO=bar
EMPTY=
SKIP
BAZ="quoted"
`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FOO", "")
	t.Setenv("BAZ", "")
	if err := applyEnvFile(path); err != nil {
		t.Fatal(err)
	}
	if os.Getenv("FOO") != "bar" {
		t.Errorf("FOO: got %q", os.Getenv("FOO"))
	}
	if os.Getenv("BAZ") != "quoted" {
		t.Errorf("BAZ: got %q", os.Getenv("BAZ"))
	}
}

func TestApplyEnvFile_missing(t *testing.T) {
	t.Parallel()
	if err := applyEnvFile(filepath.Join(t.TempDir(), "nope")); err != nil {
		t.Fatal(err)
	}
}

func TestResolveConfigPath_wmConfig(t *testing.T) {
	dir := t.TempDir()
	other := filepath.Join(dir, "other.yml")
	if err := os.WriteFile(other, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	t.Setenv(EnvVarConfigPath, other)

	got, err := ResolveConfigPath("")
	if err != nil {
		t.Fatal(err)
	}
	if got != other {
		t.Errorf("GH_SR_CONFIG: want %q got %q", other, got)
	}
}

func TestResolveConfigPath_ignoresCwdLocal(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := t.TempDir()
	local := filepath.Join(dir, "config", "runners.yml")
	if err := os.MkdirAll(filepath.Dir(local), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(local, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	t.Setenv(EnvVarConfigPath, "")

	got, err := ResolveConfigPath("")
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(home, ".gh-sr", "runners.yml")
	if got != want {
		t.Errorf("cwd config/runners.yml must not be auto-used: want %q got %q", want, got)
	}
}

func TestResolveConfigPath_explicit(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "custom.yml")
	if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	t.Setenv(EnvVarConfigPath, filepath.Join(dir, "ignored.yml"))
	if err := os.WriteFile(filepath.Join(dir, "ignored.yml"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := ResolveConfigPath("custom.yml")
	if err != nil {
		t.Fatal(err)
	}
	if got != p {
		t.Errorf("explicit flag wins: got %q want %q", got, p)
	}
}

func TestFilterRunners(t *testing.T) {
	cfg := &Config{
		Runners: []RunnerConfig{
			{Name: "a", Repo: "o/1", Host: "h1", Count: 2},
			{Name: "b", Repo: "o/2", Host: "h2", Count: 1},
			{Name: "c", Repo: "o/1", Host: "h1", Count: 1},
		},
	}

	all := FilterRunners(cfg, "", "", nil)
	if len(all) != 3 {
		t.Fatalf("no filter: got %d", len(all))
	}

	byHost := FilterRunners(cfg, "h1", "", nil)
	if len(byHost) != 2 {
		t.Fatalf("host h1: got %d", len(byHost))
	}

	byRepo := FilterRunners(cfg, "", "o/1", nil)
	if len(byRepo) != 2 {
		t.Fatalf("repo o/1: got %d", len(byRepo))
	}

	combo := FilterRunners(cfg, "h1", "o/1", nil)
	if len(combo) != 2 {
		t.Fatalf("host+repo: got %d", len(combo))
	}

	byName := FilterRunners(cfg, "", "", []string{"b"})
	if len(byName) != 1 || byName[0].Name != "b" {
		t.Fatalf("name b: got %v", byName)
	}

	byInst := FilterRunners(cfg, "", "", []string{"a-2"})
	if len(byInst) != 1 || byInst[0].Name != "a" {
		t.Fatalf("instance a-2: got %v", byInst)
	}

	stack := FilterRunners(cfg, "h1", "o/1", []string{"c"})
	if len(stack) != 1 || stack[0].Name != "c" {
		t.Fatalf("stacked filters: got %v", stack)
	}
}

// TestValidate_resourceLimits pins the runners[].cpus / runners[].memory
// validation (issue #640): docker-accepted numeric shapes pass on container
// runners; anything else — including shell metacharacters and zero-valued
// spellings docker would parse as "unlimited" ("00", "00g") — is rejected at
// load, before the value is ever interpolated into the SSH-run `docker create`
// command. Empty values (the default) mean Docker's unlimited default and skip
// validation. Native runners reject the fields outright: the caps are
// docker-create flags and would be silently ignored there (PR #641 review).
func TestValidate_resourceLimits(t *testing.T) {
	t.Parallel()

	valid := func(cfg Config) error {
		t.Helper()
		return cfg.Validate()
	}
	base := func(runner RunnerConfig) Config {
		return Config{
			Hosts:   map[string]HostConfig{"h": {Addr: "local", OS: "linux", Arch: "amd64"}},
			Runners: []RunnerConfig{runner},
		}
	}
	container := func(extra ...func(*RunnerConfig)) RunnerConfig {
		rc := RunnerConfig{Name: "r", Repo: "o/r", Host: "h"}
		for _, f := range extra {
			f(&rc)
		}
		return rc
	}

	for _, cpus := range []string{"4", "1.5", "0.5"} {
		if err := valid(base(container(func(rc *RunnerConfig) { rc.CPUs = cpus }))); err != nil {
			t.Errorf("cpus %q should validate: %v", cpus, err)
		}
	}
	// The accept set mirrors docker's RAMInBytes grammar exactly (decimal
	// mantissa, k/m/g/t/p suffix case-insensitive, optional i/b, optional
	// space) at or above docker's 6MiB per-container floor.
	for _, memory := range []string{"12g", "512m", "1073741824", "1G", "1.5g", "1t", "12 g", "512Mi", "6m"} {
		if err := valid(base(container(func(rc *RunnerConfig) { rc.Memory = memory }))); err != nil {
			t.Errorf("memory %q should validate: %v", memory, err)
		}
	}
	// Both set together is the common case from the issue.
	if err := valid(base(container(func(rc *RunnerConfig) { rc.CPUs = "8"; rc.Memory = "12g" }))); err != nil {
		t.Errorf("cpus+memory should validate: %v", err)
	}

	for _, cpus := range []string{"0", "abc", "8; rm -rf /", "4 cores", "-2", "8 "} {
		err := valid(base(container(func(rc *RunnerConfig) { rc.CPUs = cpus })))
		if err == nil || !strings.Contains(err.Error(), "cpus") {
			t.Errorf("cpus %q should be rejected with a cpus message, got %v", cpus, err)
		}
	}
	// Zero must be rejected in every spelling — docker parses "00"/"00g" as
	// 0 bytes and --memory 0 means unlimited, i.e. the cap silently vanishes.
	// Anything below 6MiB is likewise rejected: docker's daemon refuses such
	// containers at create ("Minimum memory limit allowed is 6MB"), so
	// accepting "4m"/"1b" here would just move the failure to `gh sr setup`
	// on the remote host. Non-sizes (docker would reject) round out the set.
	for _, memory := range []string{"0", "00", "000", "0g", "00g", "4m", "1b", "500k", "12x", "1.5x", "rm -rf /", "-4g"} {
		err := valid(base(container(func(rc *RunnerConfig) { rc.Memory = memory })))
		if err == nil || !strings.Contains(err.Error(), "memory") {
			t.Errorf("memory %q should be rejected with a memory message, got %v", memory, err)
		}
	}

	// Native runners accept the fields: they map to systemd
	// CPUQuota/MemoryMax on the instance unit.
	if err := valid(base(RunnerConfig{Name: "r", Repo: "o/r", Host: "h", CPUs: "8", Memory: "12g"})); err != nil {
		t.Errorf("cpus/memory on a native runner should validate, got %v", err)
	}
	// Runner with no caps still validates (the common existing pool).
	if err := valid(base(container())); err != nil {
		t.Errorf("runner without caps should validate: %v", err)
	}
}

// TestAppendJoinedLabelsFromCoreMatchesEffectiveLabelsForInstance pins the
// byte-level label renderer to the slice-level registration API: for every
// profile/count/index combination the ", "-joined forms must be identical, so
// the `<label>-<N>` alias rule cannot drift between what gets REGISTERED on
// GitHub (EffectiveLabelsForInstance) and what Status() DISPLAYS
// (AppendJoinedLabelsFromCore, the allocation-lean form used on the per-tick
// hot path).
func TestAppendJoinedLabelsFromCoreMatchesEffectiveLabelsForInstance(t *testing.T) {
	t.Parallel()
	cases := []RunnerConfig{
		{Name: "r"},           // defaults, count unset (=1)
		{Name: "r", Count: 1}, // explicit count 1
		{Name: "r", Count: 2}, // defaults + aliases
		{Name: "r", Count: 3, Labels: []string{"ci", "gpu"}}, // explicit labels + aliases
		{Name: "r", Count: 2, Labels: []string{"agentic"}},   // explicit label + aliases
		{Name: "r", Count: 16},                               // two-digit suffix
	}
	for i, rc := range cases {
		core := rc.CoreLabels("linux", "amd64")
		for _, idx := range []int{0, 1, 2, 15} {
			want := strings.Join(rc.EffectiveLabelsForInstance("linux", "amd64", idx), ", ")
			got := string(AppendJoinedLabelsFromCore(nil, core, rc.Count, idx))
			if got != want {
				t.Errorf("case %d idx %d: AppendJoinedLabelsFromCore = %q, want EffectiveLabelsForInstance join %q", i, idx, got, want)
			}
		}
	}
}

func TestValidate_runnerNameTokens(t *testing.T) {
	t.Parallel()

	t.Run("valid slug characters", func(t *testing.T) {
		t.Parallel()
		cfg := Config{
			Hosts:   map[string]HostConfig{"h": {Addr: "local", OS: "linux", Arch: "amd64"}},
			Runners: []RunnerConfig{{Name: "ci_runner.1-prod", Repo: "o/r", Host: "h"}},
		}
		if err := cfg.Validate(); err != nil {
			t.Fatalf("unexpected error for valid runner name: %v", err)
		}
	})

	invalid := []string{
		"ci runner",
		"../ci",
		"ci;rm",
		"ci$(touch-pwned)",
		"ci`touch-pwned`",
	}
	for _, name := range invalid {
		name := name
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfg := Config{
				Hosts:   map[string]HostConfig{"h": {Addr: "local", OS: "linux", Arch: "amd64"}},
				Runners: []RunnerConfig{{Name: name, Repo: "o/r", Host: "h"}},
			}
			err := cfg.Validate()
			if err == nil {
				t.Fatal("expected error for unsafe runner name")
			}
			if !strings.Contains(err.Error(), "runner name") {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestValidate_runnerNameAutostartCollisions(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		first  string
		second string
	}{
		{first: "ci.foo", second: "ci-foo"},
		{first: "ci_runner", second: "ci-runner"},
		{first: "ci--runner", second: "ci-runner"},
		{first: "ci-", second: "ci"},
	} {
		t.Run(tc.first+"_"+tc.second, func(t *testing.T) {
			t.Parallel()
			cfg := Config{
				Hosts: map[string]HostConfig{"h": {Addr: "local", OS: "linux", Arch: "amd64"}},
				Runners: []RunnerConfig{
					{Name: tc.first, Repo: "o/one", Host: "h"},
					{Name: tc.second, Repo: "o/two", Host: "h"},
				},
			}
			err := cfg.Validate()
			if err == nil || !strings.Contains(err.Error(), "autostart name sanitization") {
				t.Fatalf("expected autostart collision error, got %v", err)
			}
		})
	}
}

func TestValidate_duplicateRunnerInstanceNames(t *testing.T) {
	t.Parallel()
	cfg := Config{
		Hosts: map[string]HostConfig{"h": {Addr: "local", OS: "linux", Arch: "amd64"}},
		Runners: []RunnerConfig{
			{Name: "agentic", Repo: "o/one", Host: "h"},
			{Name: "agentic", Repo: "o/two", Host: "h"},
		},
	}

	err := cfg.Validate()
	if err == nil {
		t.Fatal("expected duplicate instance name error")
	}
	if !strings.Contains(err.Error(), `runner instance "agentic-1" is defined more than once`) {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestRunnerConfig_GitHubRegistrationURL(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		rc   RunnerConfig
		want string
	}{
		{
			name: "repo only",
			rc:   RunnerConfig{Repo: "owner/repo"},
			want: "https://github.com/owner/repo",
		},
		{
			name: "org only",
			rc:   RunnerConfig{Org: "my-org"},
			want: "https://github.com/my-org",
		},
		{
			// Precedence must match Scope / ScopeTarget: Org wins when both
			// are set, so a user with a misconfigured dual-set RunnerConfig
			// still registers against the org the rest of the package uses
			// for API calls.
			name: "both set: org takes precedence",
			rc:   RunnerConfig{Repo: "owner/repo", Org: "my-org"},
			want: "https://github.com/my-org",
		},
		{
			// Empty / unset RunnerConfig returns the empty-prefix URL. The
			// runner config flow is expected to short-circuit before this
			// ever reaches the network, but the helper should not panic.
			name: "both empty",
			rc:   RunnerConfig{},
			want: "https://github.com/",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := tc.rc.GitHubRegistrationURL(); got != tc.want {
				t.Errorf("GitHubRegistrationURL(%+v): got %q, want %q", tc.rc, got, tc.want)
			}
		})
	}
}

func TestRunnerConfig_DisplayTarget(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		rc   RunnerConfig
		want string
	}{
		{name: "repo", rc: RunnerConfig{Repo: "o/r"}, want: "o/r"},
		{name: "org", rc: RunnerConfig{Org: "my-org"}, want: "org:my-org"},
		{name: "org with group", rc: RunnerConfig{Org: "my-org", Group: "ci-pool"}, want: "org:my-org group=ci-pool"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := tc.rc.DisplayTarget(); got != tc.want {
				t.Errorf("DisplayTarget(): got %q, want %q", got, tc.want)
			}
		})
	}
}

func boolPtr(b bool) *bool { return &b }
