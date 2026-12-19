package agent

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/an-lee/gh-sr/internal/config"
)

const (
	// EnvVarAgentConfig overrides the default ~/.gh-sr/agent.yml path when
	// --config is not provided.
	EnvVarAgentConfig = "GH_SR_AGENT_CONFIG"

	// EnvVarAgentToken supplies the Railyard node Bearer token via environment
	// variable instead of token_file.
	EnvVarAgentToken = "GH_SR_AGENT_TOKEN"

	// DefaultPollIntervalSeconds is used when neither agent.yml nor the
	// control plane heartbeat response specifies a positive poll interval.
	DefaultPollIntervalSeconds = 5

	// DefaultLinuxSlice is the default systemd slice grouping CI runner jobs
	// on Linux hosts so builds cannot starve host services.
	DefaultLinuxSlice = "ghsr.slice"

	// DefaultVerifyMaxOutputBytes caps verification output_tail to the last
	// 64 KiB of valid UTF-8.
	DefaultVerifyMaxOutputBytes = 65536

	// DefaultVerifyWindowsWorkDir is a short root path used on Windows to avoid
	// MAX_PATH (260-char) build failures with Cargo/Flutter/Gradle checkouts.
	DefaultVerifyWindowsWorkDir = `C:\ry-verify\agent`

	// DefaultVerifyTimeoutSeconds is used when a verification lease does not
	// specify a positive timeout_seconds value.
	DefaultVerifyTimeoutSeconds = 300

	// MaxVerifyTimeoutSeconds bounds verification lease timeouts locally so a
	// misconfigured or hostile control plane cannot pin a slot indefinitely.
	MaxVerifyTimeoutSeconds = 24 * 60 * 60
)

var validPresetNameRe = regexp.MustCompile(`^[a-z0-9_-]+$`)

// VerifyConfig holds opt-in local verification runner settings under `verify:`
// in ~/.gh-sr/agent.yml. Commands are strictly allowlisted locally; remote
// requests can only select a preset name from Presets.
type VerifyConfig struct {
	Enabled        bool                `yaml:"enabled,omitempty"`
	WorkDir        string              `yaml:"work_dir,omitempty"`
	MaxOutputBytes int                 `yaml:"max_output_bytes,omitempty"`
	Presets        map[string][]string `yaml:"presets,omitempty"`

	// defaultPresets tracks whether Presets were auto-populated by ApplyDefaults
	// (enabling safe Cargo.toml fallback when ./bin/ci is absent) rather than
	// explicitly configured in agent.yml.
	defaultPresets bool `yaml:"-"`
}

// SupportedPresets returns the allowlisted verification preset names in a
// deterministic order (check, build, test first, then any remaining sorted).
func (v *VerifyConfig) SupportedPresets() []string {
	if v == nil || len(v.Presets) == 0 {
		return nil
	}
	standard := []string{"check", "build", "test"}
	seen := make(map[string]bool, len(v.Presets))
	out := make([]string, 0, len(v.Presets))
	for _, name := range standard {
		if len(v.Presets[name]) > 0 {
			out = append(out, name)
			seen[name] = true
		}
	}
	var extra []string
	for name, argv := range v.Presets {
		if !seen[name] && len(argv) > 0 {
			extra = append(extra, name)
		}
	}
	sort.Strings(extra)
	return append(out, extra...)
}

// DefaultVerifyPresets returns the safe default local verification presets for
// the given GOOS (invoking the repository's ./bin/ci on Unix or bin\ci.ps1 on
// Windows).
func DefaultVerifyPresets(goOS string) map[string][]string {
	if strings.EqualFold(goOS, "windows") {
		return map[string][]string{
			"check": {"powershell.exe", "-NoProfile", "-ExecutionPolicy", "Bypass", "-File", `bin\ci.ps1`},
			"build": {"powershell.exe", "-NoProfile", "-ExecutionPolicy", "Bypass", "-File", `bin\ci.ps1`},
			"test":  {"powershell.exe", "-NoProfile", "-ExecutionPolicy", "Bypass", "-File", `bin\ci.ps1`},
		}
	}
	return map[string][]string{
		"check": {"./bin/ci"},
		"build": {"./bin/ci"},
		"test":  {"./bin/ci"},
	}
}

// Config holds the local Railyard node agent configuration loaded from
// ~/.gh-sr/agent.yml (or --config / GH_SR_AGENT_CONFIG).
type Config struct {
	ControlPlaneURL     string            `yaml:"control_plane_url"`
	TokenFile           string            `yaml:"token_file,omitempty"`
	Token               string            `yaml:"token,omitempty"` // rejected by Validate — never store secrets in YAML
	NodeName            string            `yaml:"node_name,omitempty"`
	Labels              []string          `yaml:"labels,omitempty"`
	MaxSlots            int               `yaml:"max_slots,omitempty"`
	PollIntervalSeconds int               `yaml:"poll_interval_seconds,omitempty"`
	RunnerVersion       string            `yaml:"runner_version,omitempty"`
	WorkRoot            string            `yaml:"work_root,omitempty"`
	RunnerCacheDir      string            `yaml:"runner_cache_dir,omitempty"`
	ToolCacheDir        string            `yaml:"tool_cache_dir,omitempty"`
	Env                 map[string]string `yaml:"env,omitempty"`
	Verify              VerifyConfig      `yaml:"verify,omitempty"`

	// Linux systemd supervisor options (used by `gh sr agent install`).
	CPUs       string `yaml:"cpus,omitempty"`
	Memory     string `yaml:"memory,omitempty"`
	MemoryHigh string `yaml:"memory_high,omitempty"`
	IOWeight   int    `yaml:"io_weight,omitempty"`
	Slice      string `yaml:"slice,omitempty"`

	// Runtime overrides (not persisted in YAML; useful for testing).
	OS   string `yaml:"-"`
	Arch string `yaml:"-"`
}

// DefaultConfigPath resolves the agent config file path in priority order:
// explicit flag -> GH_SR_AGENT_CONFIG -> ~/.gh-sr/agent.yml.
func DefaultConfigPath(flagPath string) (string, error) {
	if strings.TrimSpace(flagPath) != "" {
		return filepath.Abs(expandHome(strings.TrimSpace(flagPath)))
	}
	if envPath := strings.TrimSpace(os.Getenv(EnvVarAgentConfig)); envPath != "" {
		return filepath.Abs(expandHome(envPath))
	}
	srDir, err := config.SrDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(srDir, "agent.yml"), nil
}

// LoadConfig reads, defaults, and validates an agent YAML configuration file.
func LoadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading agent config %s: %w", path, err)
	}
	return ParseConfig(data)
}

// ParseConfig parses YAML bytes into a validated Config with defaults applied.
func ParseConfig(data []byte) (*Config, error) {
	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parsing agent config YAML: %w", err)
	}
	if err := cfg.ApplyDefaults(); err != nil {
		return nil, err
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// ApplyDefaults populates derived defaults for unset optional fields.
func (c *Config) ApplyDefaults() error {
	if c.OS == "" {
		c.OS = runtime.GOOS
	}
	if c.Arch == "" {
		c.Arch = runtime.GOARCH
	}
	c.ControlPlaneURL = strings.TrimRight(strings.TrimSpace(c.ControlPlaneURL), "/")
	c.TokenFile = expandHome(strings.TrimSpace(c.TokenFile))
	c.WorkRoot = expandHome(strings.TrimSpace(c.WorkRoot))
	c.RunnerCacheDir = expandHome(strings.TrimSpace(c.RunnerCacheDir))
	c.ToolCacheDir = expandHome(strings.TrimSpace(c.ToolCacheDir))
	c.Verify.WorkDir = expandHome(strings.TrimSpace(c.Verify.WorkDir))

	if c.NodeName == "" {
		if hn, err := os.Hostname(); err == nil {
			c.NodeName = hn
		}
	}
	if c.MaxSlots == 0 {
		c.MaxSlots = 1
	}
	if c.PollIntervalSeconds == 0 {
		c.PollIntervalSeconds = DefaultPollIntervalSeconds
	}
	if len(c.Labels) == 0 {
		c.Labels = DefaultLabels(c.OS, c.Arch)
	}
	if c.Slice == "" {
		c.Slice = DefaultLinuxSlice
	}

	srDir, err := config.SrDir()
	if err == nil {
		if c.WorkRoot == "" {
			c.WorkRoot = filepath.Join(srDir, "agent")
		}
		if c.RunnerCacheDir == "" {
			c.RunnerCacheDir = filepath.Join(srDir, "runner-cache")
		}
		if c.ToolCacheDir == "" {
			c.ToolCacheDir = filepath.Join(srDir, "toolcache")
		}
	}

	if c.Verify.WorkDir == "" {
		if strings.EqualFold(c.OS, "windows") {
			c.Verify.WorkDir = DefaultVerifyWindowsWorkDir
		} else if c.WorkRoot != "" {
			c.Verify.WorkDir = filepath.Join(c.WorkRoot, "verify")
		} else if err == nil {
			c.Verify.WorkDir = filepath.Join(srDir, "agent", "verify")
		}
	}
	if c.Verify.MaxOutputBytes == 0 {
		c.Verify.MaxOutputBytes = DefaultVerifyMaxOutputBytes
	}
	if len(c.Verify.Presets) == 0 {
		c.Verify.Presets = DefaultVerifyPresets(c.OS)
		c.Verify.defaultPresets = true
	}
	return nil
}

// Validate enforces structural and security invariants on the agent config.
func (c *Config) Validate() error {
	// Security invariant: never allow plaintext tokens in YAML config.
	if c.Token != "" {
		return fmt.Errorf("plaintext token in agent config is not allowed; store the token in a 0600 token_file or set %s", EnvVarAgentToken)
	}
	if c.ControlPlaneURL == "" {
		return fmt.Errorf("control_plane_url is required")
	}
	u, err := url.Parse(c.ControlPlaneURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("control_plane_url must be a valid http:// or https:// URL (got %q)", c.ControlPlaneURL)
	}
	if c.MaxSlots < 1 {
		return fmt.Errorf("max_slots must be >= 1 (got %d)", c.MaxSlots)
	}
	if c.PollIntervalSeconds < 1 {
		return fmt.Errorf("poll_interval_seconds must be >= 1 (got %d)", c.PollIntervalSeconds)
	}
	if c.IOWeight < 0 || c.IOWeight > 10000 {
		return fmt.Errorf("io_weight must be between 0 and 10000 (got %d)", c.IOWeight)
	}
	if c.TokenFile == "" && strings.TrimSpace(os.Getenv(EnvVarAgentToken)) == "" {
		return fmt.Errorf("either token_file or %s must be configured", EnvVarAgentToken)
	}
	if err := c.validateVerify(); err != nil {
		return err
	}
	return nil
}

func (c *Config) validateVerify() error {
	if c.Verify.MaxOutputBytes < 0 || c.Verify.MaxOutputBytes > DefaultVerifyMaxOutputBytes {
		return fmt.Errorf("verify.max_output_bytes must be between 1 and %d (got %d)", DefaultVerifyMaxOutputBytes, c.Verify.MaxOutputBytes)
	}
	for name, argv := range c.Verify.Presets {
		if !validPresetNameRe.MatchString(name) {
			return fmt.Errorf("verify.presets contains invalid preset name %q (must match ^[a-z0-9_-]+$)", name)
		}
		if len(argv) == 0 || strings.TrimSpace(argv[0]) == "" {
			return fmt.Errorf("verify.presets.%s must specify a non-empty command argv", name)
		}
		if containsDotDotSegment(argv[0]) {
			return fmt.Errorf("verify.presets.%s command %q must not contain path traversal segments", name, argv[0])
		}
	}
	if c.Verify.Enabled {
		if strings.TrimSpace(c.Verify.WorkDir) == "" {
			return fmt.Errorf("verify.work_dir is required when verify.enabled is true")
		}
		if len(c.Verify.Presets) == 0 {
			return fmt.Errorf("verify.presets must define at least one allowlisted preset when verify.enabled is true")
		}
	}
	return nil
}

func containsDotDotSegment(p string) bool {
	normalized := strings.ReplaceAll(p, `\`, "/")
	for _, seg := range strings.Split(normalized, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

// ResolveToken loads the Railyard Bearer token from GH_SR_AGENT_TOKEN or
// cfg.TokenFile. On Unix systems, token_file permissions are strictly checked
// to reject group- or world-accessible files (must be 0600 or stricter).
func (c *Config) ResolveToken() (string, error) {
	if c.Token != "" {
		return "", fmt.Errorf("plaintext token in agent config is not allowed; use token_file or %s", EnvVarAgentToken)
	}
	if envTok := strings.TrimSpace(os.Getenv(EnvVarAgentToken)); envTok != "" {
		return envTok, nil
	}
	if c.TokenFile == "" {
		return "", fmt.Errorf("no agent token configured: set token_file in agent.yml or export %s", EnvVarAgentToken)
	}
	return readTokenFile(c.TokenFile, c.OS)
}

func readTokenFile(path, goOS string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("stat token_file %s: %w", path, err)
	}
	if info.IsDir() {
		return "", fmt.Errorf("token_file %s is a directory", path)
	}
	if goOS != "windows" {
		perm := info.Mode().Perm()
		if perm&0o077 != 0 {
			return "", fmt.Errorf("token_file %s has overly permissive mode %04o (must be 0600 or stricter; run: chmod 600 %s)", path, perm, path)
		}
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("reading token_file %s: %w", path, err)
	}
	tok := strings.TrimSpace(string(raw))
	if tok == "" {
		return "", fmt.Errorf("token_file %s is empty", path)
	}
	return tok, nil
}

// WireOS maps Go's GOOS to the Railyard `/nodes/api/v1/*` wire value
// ("linux" | "macos" | "windows").
func WireOS(goOS string) string {
	switch strings.ToLower(goOS) {
	case "darwin", "macos", "osx":
		return "macos"
	case "windows":
		return "windows"
	default:
		return "linux"
	}
}

// WireArch maps Go's GOARCH to the Railyard `/nodes/api/v1/*` wire value
// ("x64" | "arm64").
func WireArch(goArch string) string {
	switch strings.ToLower(goArch) {
	case "amd64", "x64", "x86_64":
		return "x64"
	case "arm64", "aarch64":
		return "arm64"
	default:
		return goArch
	}
}

// DefaultLabels returns the default GitHub Actions label set for a host OS/arch.
func DefaultLabels(goOS, goArch string) []string {
	osLabel := "Linux"
	switch strings.ToLower(goOS) {
	case "darwin", "macos":
		osLabel = "macOS"
	case "windows":
		osLabel = "Windows"
	}
	archLabel := "X64"
	switch strings.ToLower(goArch) {
	case "arm64", "aarch64":
		archLabel = "ARM64"
	case "386":
		archLabel = "X86"
	}
	return []string{"self-hosted", osLabel, archLabel}
}

func expandHome(p string) string {
	if p == "" {
		return ""
	}
	if p == "~" {
		if h, err := os.UserHomeDir(); err == nil {
			return h
		}
		return p
	}
	if strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		if h, err := os.UserHomeDir(); err == nil {
			return filepath.Join(h, p[2:])
		}
	}
	return p
}
