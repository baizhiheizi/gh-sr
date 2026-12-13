package config

import (
	"fmt"
	"os"
	"regexp"
	"runtime"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

const LocalAddr = "local"

func IsLocalAddr(addr string) bool {
	return strings.EqualFold(strings.TrimSpace(addr), LocalAddr)
}

type Config struct {
	GitHub  GitHubConfig          `yaml:"github"`
	Hosts   map[string]HostConfig `yaml:"hosts"`
	Runners []RunnerConfig        `yaml:"runners"`
	// NPMRegistry, when non-empty, is written to the runner user's ~/.npmrc
	// during setup so npm/npx/pnpm/bun install from an alternative registry
	// — e.g. a China mirror reachable without the WAN proxy
	// (https://registry.npmmirror.com). Empty = npm's default
	// registry.npmjs.org.
	NPMRegistry string `yaml:"npm_registry,omitempty"`
}

// runners[].cpus: a plain (optionally fractional) decimal — exactly the shape
// systemd CPUQuota accepts ("4", "1.5", "0.5"). The strict shape is
// load-bearing: the value is interpolated into a root shell command over SSH,
// so anything docker would reject must be rejected at config load, not on the
// host.
var runnerCPUsPattern = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?$`)

// runners[].memory: go-units RAMInBytes grammar — a decimal mantissa
// with an optional k/m/g/t/p suffix, case-insensitive, with optional i/b
// after it ("12g", "1.5g", "512Mi", "12 GiB", "1073741824" all parse). The
// grammar must match docker in BOTH directions: this value is interpolated
// into the SSH-run `docker create`, so anything docker's parser would reject
// has to be rejected here (failing in `gh sr setup` beats debugging a
// rejected create remotely), and anything docker accepts must not be
// rejected here either.
var runnerMemoryPattern = regexp.MustCompile(`^(?i)([0-9]+(\.[0-9]+)?) ?([kmgtp]?)(i?)(b?)$`)

// runnerMemoryMinBytes is a sanity floor: a positive memory cap below
// 6 MiB can only be a config mistake (every real runner job needs orders of
// magnitude more), so it is rejected at load instead of OOM-killing jobs.
const runnerMemoryMinBytes = 6 * 1024 * 1024

// runnerMemoryFactor maps a memory suffix letter (already lowercased) to its
// multiplier, following RAMInBytes semantics: a bare number is bytes and the
// suffix letter is 1024-based regardless of an optional trailing i/b (docker
// parses "1g", "1gi" and "1gib" identically).
var runnerMemoryFactor = map[byte]float64{
	'b': 1,
	'k': 1 << 10,
	'm': 1 << 20,
	'g': 1 << 30,
	't': 1 << 40,
	'p': 1 << 50,
}

// validateRunnerResourceLimits checks runners[].cpus / runners[].memory (issue
// #640). Both empty = Docker's unlimited default and skips the check entirely.
func validateRunnerResourceLimits(name, cpus, memory string) error {
	if cpus != "" {
		if !runnerCPUsPattern.MatchString(cpus) {
			return fmt.Errorf("runner %q: cpus must be a positive number of cores, e.g. \"4\" or \"1.5\" (got %q)", name, cpus)
		}
		if f, err := strconv.ParseFloat(cpus, 64); err != nil || f <= 0 {
			return fmt.Errorf("runner %q: cpus must be > 0 (got %q)", name, cpus)
		}
	}
	if memory != "" {
		m := runnerMemoryPattern.FindStringSubmatch(memory)
		if m == nil {
			return fmt.Errorf("runner %q: memory must be a docker --memory size, e.g. \"12g\", \"1.5g\" or \"1073741824\" (got %q)", name, memory)
		}
		// Compare numerically, not lexically: "00" / "00g" parse as
		// 0 bytes, which would silently mean "no cap" — accepting those
		// would drop the cap the operator believes is active (the exact
		// misconfiguration #640 root cause A exists to prevent). The 6MiB
		// floor below also subsumes the >0 check.
		qty, err := strconv.ParseFloat(m[1], 64)
		if err != nil {
			return fmt.Errorf("runner %q: memory must be > 0 (got %q)", name, memory)
		}
		factor := 1.0
		if m[3] != "" {
			factor = runnerMemoryFactor[m[3][0]|0x20]
		}
		if bytes := qty * factor; bytes < runnerMemoryMinBytes {
			return fmt.Errorf("runner %q: memory %q is below docker's 6MiB per-container minimum — the daemon would reject the container at create (got %q)", name, memory, memory)
		}
	}
	return nil
}

func validateRunnerName(name string) error {
	if name == "" || !isASCIIAlphaNumeric(name[0]) {
		return fmt.Errorf("runner name %q is invalid; use letters, numbers, dots, underscores, or hyphens, starting with a letter or number", name)
	}
	for i := 1; i < len(name); i++ {
		c := name[i]
		if !isASCIIAlphaNumeric(c) && c != '_' && c != '.' && c != '-' {
			return fmt.Errorf("runner name %q is invalid; use letters, numbers, dots, underscores, or hyphens, starting with a letter or number", name)
		}
	}
	return nil
}

func isASCIIAlphaNumeric(c byte) bool {
	return c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9'
}

func runnerNameNeedsAutostartNormalization(name string) bool {
	for i := 0; i < len(name); i++ {
		switch name[i] {
		case '.', '_':
			return true
		case '-':
			if i == len(name)-1 || (i+1 < len(name) && name[i+1] == '-') {
				return true
			}
		}
	}
	return false
}

func normalizeRunnerInstanceName(name string) string {
	var b strings.Builder
	b.Grow(len(name))
	previousDash := false
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c == '.' || c == '_' {
			c = '-'
		}
		if c == '-' {
			if previousDash {
				continue
			}
			previousDash = true
		} else {
			previousDash = false
		}
		b.WriteByte(c)
	}
	return b.String()
}

type runnerInstanceOwner struct {
	runnerName   string
	instanceName string
}

func runnerInstanceConflictError(host string, current, previous runnerInstanceOwner) error {
	if current.instanceName == previous.instanceName {
		return fmt.Errorf("runner instance %q is defined more than once on host %q (runners %q and %q); runner names must be unique per host", current.instanceName, host, previous.runnerName, current.runnerName)
	}
	return fmt.Errorf("runner instance %q on host %q conflicts with %q after autostart name sanitization; choose a different runner name", current.instanceName, host, previous.instanceName)
}

type GitHubConfig struct {
	PAT string `yaml:"pat"`
}

// HostCapacityConfig is the optional host-wide capacity budget for native
// runner slots. It bounds how many runner instances a host should carry:
// CPUBudgetPercent caps the share of host CPU the fleet may consume (the
// rest stays available to the OS and interactive sessions),
// MemoryReserveBytes-equivalent MemoryReserve is kept free, and MaxSlots
// is an optional hard ceiling on summed runner counts. All fields are
// optional; unset means no explicit budget (doctor still reports posture).
type HostCapacityConfig struct {
	CPUBudgetPercent int    `yaml:"cpu_budget_percent,omitempty"`
	MemoryReserve    string `yaml:"memory_reserve,omitempty"`
	MaxSlots         int    `yaml:"max_slots,omitempty"`
}

type HostConfig struct {
	Capacity  HostCapacityConfig `yaml:"capacity,omitempty"`
	Addr      string             `yaml:"addr"`
	OS        string             `yaml:"os"`
	Arch      string             `yaml:"arch"`
	WindowsPS string             `yaml:"windows_ps"` // powershell (default) or pwsh — which exe runs encoded remote scripts on Windows
}

// RunnerModeNative is the only runner mode: the actions runner process
// runs directly on the host OS (one process per instance).
const RunnerModeNative = "native"

type RunnerConfig struct {
	Name      string   `yaml:"name"`
	Repo      string   `yaml:"repo"`
	Org       string   `yaml:"org"`
	Group     string   `yaml:"group"`
	Host      string   `yaml:"host"`
	Count     int      `yaml:"count"`
	Labels    []string `yaml:"labels"`
	Ephemeral bool     `yaml:"ephemeral"`
	// PrivateLoopback provisions an opt-in, loopback-only command wrapper on Linux.
	PrivateLoopback bool `yaml:"private_loopback,omitempty"`

	// CPUs / Memory optionally cap a runner instance's share of the host
	// (systemd CPUQuota=/MemoryMax= on Linux), so one CPU-saturating or
	// RAM-hoarding job cannot starve interactive sessions on a machine that
	// also serves as the developer's desktop (issue #640: two concurrent
	// Flutter jobs each ran an unconstrained frontend_server + flutter_tester
	// fleet and drove the host into 19.5 GiB of swap). Scope note: these cap
	// CPU bandwidth and RAM (and with it swap pressure) only — Docker has no
	// equivalent flag on `docker create` for block-device I/O, and the
	// dominant measured symptom in #640 was disk I/O (PSI IO full ~26%). A
	// heavy job can therefore still saturate the disk; capping that needs
	// --device-write-iops-class tooling that is out of scope here. Both fields
	// are optional and empty by default = Docker's unlimited default (no
	// behaviour change for existing pools); they are interpolated into the
	// SSH-run `docker create` command, so Validate enforces a strict numeric
	// shape (docker's own parser also rejects anything else, but failing in
	// `gh sr setup` beats debugging a rejected create remotely). Container
	// mode only — native runners would need a systemd slice/cgroup override,
	// which is a different mechanism, and Validate rejects the fields there
	// rather than silently ignoring a cap the operator believes is active.
	// Values take effect at container-create time, so changing them on an
	// existing pool needs `gh sr rebuild <name>`.
	CPUs   string `yaml:"cpus,omitempty"`
	Memory string `yaml:"memory,omitempty"`
}

// Scope returns "repo" or "org" depending on how the runner is registered.
func (rc *RunnerConfig) Scope() string {
	if rc.Org != "" {
		return "org"
	}
	return "repo"
}

// ScopeTarget returns the repo (owner/repo) or org name used for GitHub API calls.
func (rc *RunnerConfig) ScopeTarget() string {
	if rc.Org != "" {
		return rc.Org
	}
	return rc.Repo
}

// GitHubRegistrationURL returns the canonical `https://github.com/` URL the
// runner should register against. Org takes precedence over Repo when both are
// set — matching Scope / ScopeTarget. Both the native config.sh / config.cmd
// path and the container GH_SR_RUNNER_URL path use this, so the two sites
// cannot drift.
func (rc *RunnerConfig) GitHubRegistrationURL() string {
	if rc.Org != "" {
		return "https://github.com/" + rc.Org
	}
	return "https://github.com/" + rc.Repo
}

// DisplayTarget returns the user-facing registration target for status and
// progress output: owner/repo for repo-scoped runners, org:<name> for
// org-scoped runners, with an optional " group=<name>" suffix.
func (rc *RunnerConfig) DisplayTarget() string {
	target := rc.Repo
	if rc.Org != "" {
		target = "org:" + rc.Org
	}
	if rc.Group != "" {
		target += " group=" + rc.Group
	}
	return target
}

// defaultLabels generates standard GitHub Actions labels based on host OS and arch.
func defaultLabels(hostOS, arch string) []string {
	labels := []string{"self-hosted"}

	osLabel := ""
	switch hostOS {
	case "linux":
		osLabel = "Linux"
	case "darwin":
		osLabel = "macOS"
	case "windows":
		osLabel = "Windows"
	}
	if osLabel != "" {
		labels = append(labels, osLabel)
	}

	archLabel := ""
	switch arch {
	case "amd64":
		archLabel = "X64"
	case "arm64":
		archLabel = "ARM64"
	}
	if archLabel != "" {
		labels = append(labels, archLabel)
	}

	return labels
}

func (rc *RunnerConfig) effectiveLabelsCore(hostOS, arch string) []string {
	var labels []string
	if len(rc.Labels) > 0 {
		labels = append([]string(nil), rc.Labels...)
	} else {
		labels = defaultLabels(hostOS, arch)
	}
	return labels
}

// EffectiveLabels returns labels for the first instance (index 0).
func (rc *RunnerConfig) EffectiveLabels(hostOS, arch string) []string {
	return rc.EffectiveLabelsForInstance(hostOS, arch, 0)
}

// EffectiveLabelsForInstance returns the runner's labels for instance instanceIndex (0-based).
//
// Every instance registers the core labels — the configured ones, or
// defaultLabels when unset — so existing
// `runs-on:` selectors keep matching unchanged. When Count > 1 it ALSO
// registers a per-instance alias `<label>-<N>` for every core label (N =
// instanceIndex+1, matching the 1-based InstanceNames numbering): a pool
// labelled `ci` yields `ci-1` on instance 1 and `ci-2` on instance 2, so a
// workflow can pin itself with `runs-on: [self-hosted, ci-2]` and heavy jobs
// can be sharded across instances instead of every instance racing for the
// same queue (issue #640: two identical-label instances each pulled a full
// Flutter test run at the same time and jointly starved the host).
//
// Aliases are only added when Count > 1 — with a single instance the `-1`
// alias carries no information and would just clutter the runner's label set.
// The suffixed form never collides across instances (the suffix differs), and
// appending to the core slice is safe because effectiveLabelsCore always
// returns a freshly-built slice.
//
// The byte-level twin of this function's ", "-joined form is
// AppendJoinedLabelsFromCore; a config_test consistency test pins the two
// equal, so the alias rule cannot drift between them.
func (rc *RunnerConfig) EffectiveLabelsForInstance(hostOS, arch string, instanceIndex int) []string {
	labels := rc.effectiveLabelsCore(hostOS, arch)
	if rc.Count <= 1 {
		return labels
	}
	suffix := strconv.Itoa(instanceIndex + 1)
	aliases := make([]string, 0, len(labels))
	for _, l := range labels {
		aliases = append(aliases, l+"-"+suffix)
	}
	return append(labels, aliases...)
}

// CoreLabels returns the effective core label set: the configured labels, or
// defaultLabels(hostOS, arch) when unset. Every instance registers exactly these (see
// EffectiveLabelsForInstance). Callers that render labels for EVERY instance
// of a pool — Manager.Status on its per-tick refresh — call CoreLabels once
// and then build each row's string with AppendJoinedLabelsFromCore, instead
// of paying EffectiveLabelsForInstance's fresh core slice + alias slice per
// row (that per-row cost regressed the Status allocs/op benchmarks ~3x when
// per-instance labels landed in #640).
func (rc *RunnerConfig) CoreLabels(hostOS, arch string) []string {
	return rc.effectiveLabelsCore(hostOS, arch)
}

// AppendJoinedLabelsFromCore appends the ", "-joined effective label set for
// instance instanceIndex (0-based) to buf and returns the extended slice:
// the core labels, then — when count > 1 — the per-instance `<label>-<N>`
// aliases (N = instanceIndex+1, 1-based, matching InstanceNames).
//
// It is the allocation-lean twin of
//
//	strings.Join(rc.EffectiveLabelsForInstance(hostOS, arch, instanceIndex), ", ")
//
// for callers that already hold the core set (CoreLabels) and a reusable
// buffer: hoist buf across the row loop (reset with buf[:0]) and each row
// costs exactly one allocation, the final string(...) copy. A config_test
// consistency test pins this form equal to the EffectiveLabelsForInstance
// join, so the alias rule cannot drift between the registration path (which
// uses the slice form) and the display path (which uses this one).
func AppendJoinedLabelsFromCore(buf []byte, core []string, count, instanceIndex int) []byte {
	for j, l := range core {
		if j > 0 {
			buf = append(buf, ", "...)
		}
		buf = append(buf, l...)
	}
	if count > 1 {
		n := strconv.Itoa(instanceIndex + 1)
		for _, l := range core {
			buf = append(buf, ", "...)
			buf = append(buf, l...)
			buf = append(buf, '-')
			buf = append(buf, n...)
		}
	}
	return buf
}

func hasLabel(labels []string, target string) bool {
	for _, l := range labels {
		if strings.EqualFold(l, target) {
			return true
		}
	}
	return false
}

// InstanceNames returns the deterministic `name-1..name-Count` instance names for rc.
// If Count < 1 it is treated as 1, matching the rest of the package's instance handling.
//
// Why plain concatenation: the previous fmt.Sprintf("%s-%d", ...) cost 2 allocs per name
// (a []byte from sprintf and the resulting string), totaling 21 allocs/op on Count=10.
// The Go compiler folds short `+` chains into a single alloc per result, so switching to
// `name + "-" + strconv.Itoa(i)` drops this to ~11 allocs/op total (1 for the slice
// header + 1 per name). See BenchmarkInstanceNames — the helper is called 23+ times
// across the codebase (runner lifecycle, doctor, ops, service, disk, container, native),
// so the savings multiply on every CLI invocation that touches multiple instances.
func (rc *RunnerConfig) InstanceNames() []string {
	count := rc.Count
	if count < 1 {
		count = 1
	}
	names := make([]string, count)
	name := rc.Name
	for i := 1; i <= count; i++ {
		names[i-1] = name + "-" + strconv.Itoa(i)
	}
	return names
}

func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading config: %w", err)
	}

	return parseConfig(data)
}

// removedConfigKeys are top-level and per-runner runners.yml keys whose
// container/gh-aw machinery was removed in the native-only refactor. They
// are detected on the raw document (the struct fields no longer exist) so a
// stale config fails with an actionable migration message instead of being
// silently ignored.
var removedTopLevelKeys = map[string]bool{
	"container_runner_image": true,
	"cache":                  true,
	"registry_mirror":        true,
	"shared_caches":          true,
}

var removedRunnerKeys = map[string]bool{
	"profile":               true,
	"runner_mode":           true,
	"awf_service_bridge":    true,
	"agentic_mcp_ports":     true,
	"agentic_mcp_port_base": true,
}

func checkRemovedConfigKeys(data []byte) error {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil // the struct unmarshal below reports the syntax error
	}
	if len(doc.Content) == 0 {
		return nil
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(root.Content); i += 2 {
		key := root.Content[i].Value
		if removedTopLevelKeys[key] {
			return fmt.Errorf("%s: this section was removed (container-mode support was dropped; gh-sr is native-only now) — delete the %q section from runners.yml; local Actions cache / registry mirror / shared cache volumes no longer exist, native runners use the host filesystem and GitHub's cache service directly", key, key)
		}
		if key == "runners" {
			seq := root.Content[i+1]
			for _, item := range seq.Content {
				if item.Kind != yaml.MappingNode {
					continue
				}
				for j := 0; j+1 < len(item.Content); j += 2 {
					rk := item.Content[j].Value
					if removedRunnerKeys[rk] {
						return fmt.Errorf("runners[].%s: this field was removed (container-mode support was dropped; gh-sr is native-only now) — delete %q from the runner entry; every runner runs natively on the host", rk, rk)
					}
				}
			}
		}
	}
	return nil
}

// validateHostCapacities checks the hosts[].capacity budgets: field sanity
// plus the summed slot count per host against an explicit max_slots ceiling
// (the cores/bytes-derived posture is doctor's job — it needs host probes).
func validateHostCapacities(c *Config) error {
	for name, h := range c.Hosts {
		cap := h.Capacity
		if cap.CPUBudgetPercent != 0 && (cap.CPUBudgetPercent < 1 || cap.CPUBudgetPercent > 100) {
			return fmt.Errorf("host %q: capacity.cpu_budget_percent must be between 1 and 100 (got %d)", name, cap.CPUBudgetPercent)
		}
		if cap.MaxSlots < 0 {
			return fmt.Errorf("host %q: capacity.max_slots must not be negative (got %d)", name, cap.MaxSlots)
		}
		if cap.MemoryReserve != "" {
			if err := validateRunnerResourceLimits("capacity", "", cap.MemoryReserve); err != nil {
				return fmt.Errorf("host %q: capacity.memory_reserve: %v", name, err)
			}
		}
		if cap.MaxSlots > 0 {
			total := 0
			for _, r := range c.Runners {
				if r.Host == name {
					cnt := r.Count
					if cnt < 1 {
						cnt = 1
					}
					total += cnt
				}
			}
			if total > cap.MaxSlots {
				return fmt.Errorf("host %q: capacity.max_slots is %d but runners on this host sum to %d slots — reduce count values or raise max_slots", name, cap.MaxSlots, total)
			}
		}
	}
	return nil
}

// parseConfig unmarshals, defaults and validates config bytes. It is the
// validation half of Load, split out so a writer can check a candidate
// document before it replaces the file on disk.
func parseConfig(data []byte) (*Config, error) {
	if err := checkRemovedConfigKeys(data); err != nil {
		return nil, err
	}
	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parsing config: %w", err)
	}

	cfg.resolveEnvRefs()
	cfg.applyDefaults()

	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	return &cfg, nil
}

func (c *Config) resolveEnvRefs() {
	c.GitHub.PAT = resolveEnv(c.GitHub.PAT)
}

func resolveEnv(val string) string {
	if strings.HasPrefix(val, "env:") {
		envVar := strings.TrimPrefix(val, "env:")
		return os.Getenv(envVar)
	}
	return val
}

func (c *Config) applyDefaults() {
	for name, h := range c.Hosts {
		if IsLocalAddr(h.Addr) {
			if h.OS == "" {
				h.OS = runtime.GOOS
			}
			if h.Arch == "" {
				h.Arch = runtime.GOARCH
			}
			c.Hosts[name] = h
		}
	}
	for i := range c.Runners {
		if c.Runners[i].Count < 1 {
			c.Runners[i].Count = 1
		}
	}
}

func (c *Config) Validate() error {
	if c.GitHub.PAT != "" {
		return fmt.Errorf("github.pat is no longer supported; remove it from runners.yml and authenticate with `gh auth login`")
	}

	if len(c.Hosts) == 0 {
		return fmt.Errorf("at least one host must be defined")
	}

	for name, h := range c.Hosts {
		if h.Addr == "" {
			return fmt.Errorf("host %q: addr is required (use \"local\" for the current machine)", name)
		}
		// os and arch may be empty for remote hosts -- they are auto-detected over SSH before operations.
		if h.OS != "" {
			switch h.OS {
			case "linux", "darwin", "windows":
			default:
				return fmt.Errorf("host %q: os must be linux, darwin, or windows (got %q)", name, h.OS)
			}
		}
		if h.Arch != "" {
			switch h.Arch {
			case "amd64", "arm64":
			default:
				return fmt.Errorf("host %q: arch must be amd64 or arm64 (got %q)", name, h.Arch)
			}
		}
		if h.WindowsPS != "" {
			if h.OS != "" && h.OS != "windows" {
				return fmt.Errorf("host %q: windows_ps is only valid when os is windows", name)
			}
			switch strings.ToLower(strings.TrimSpace(h.WindowsPS)) {
			case "powershell", "pwsh":
			default:
				return fmt.Errorf("host %q: windows_ps must be powershell or pwsh (got %q)", name, h.WindowsPS)
			}
		}
	}

	if len(c.Runners) == 0 {
		return fmt.Errorf("at least one runner must be defined")
	}

	needsAutostartNormalization := false
	for _, r := range c.Runners {
		if runnerNameNeedsAutostartNormalization(r.Name) {
			needsAutostartNormalization = true
			break
		}
	}
	instanceOwners := make(map[string]string)
	var autostartOwners map[string]runnerInstanceOwner
	for _, r := range c.Runners {
		if r.Name == "" {
			return fmt.Errorf("runner name is required")
		}
		if err := validateRunnerName(r.Name); err != nil {
			return err
		}
		if r.Repo == "" && r.Org == "" {
			return fmt.Errorf("runner %q: repo or org is required", r.Name)
		}
		if r.Repo != "" && r.Org != "" {
			return fmt.Errorf("runner %q: specify repo or org, not both", r.Name)
		}
		if r.Group != "" && r.Org == "" {
			return fmt.Errorf("runner %q: group requires org (runner groups are organization-level)", r.Name)
		}
		if r.Host == "" {
			return fmt.Errorf("runner %q: host is required", r.Name)
		}
		h, ok := c.Hosts[r.Host]
		if !ok {
			return fmt.Errorf("runner %q: host %q not found in hosts", r.Name, r.Host)
		}
		if r.PrivateLoopback && h.OS != "" && h.OS != "linux" {
			return fmt.Errorf("runner %q: private_loopback requires a Linux host", r.Name)
		}
		if err := validateRunnerResourceLimits(r.Name, r.CPUs, r.Memory); err != nil {
			return err
		}
		// Inline the `name-N` construction instead of calling r.InstanceNames(): the
		// per-call slice+fmt.Sprintf allocs are the dominant cost on large configs.
		// Concatenation chains of 2–3 strings compile to a single alloc each, so this
		// drops the per-instance cost from 5+ allocs to 2 (one for `inst`, one for
		// the `key` with the null separator). See BenchmarkValidate_Large for the
		// before/after measurement (711 → 411 allocs/op on 100-runner configs).
		count := r.Count
		if count < 1 {
			count = 1
		}
		host := r.Host
		name := r.Name
		if !needsAutostartNormalization {
			for j := 1; j <= count; j++ {
				inst := name + "-" + strconv.Itoa(j)
				key := host + "\x00" + inst
				if prev, ok := instanceOwners[key]; ok {
					return fmt.Errorf("runner instance %q is defined more than once on host %q (runners %q and %q); runner names must be unique per host", inst, host, prev, r.Name)
				}
				instanceOwners[key] = r.Name
			}
			continue
		}

		for j := 1; j <= count; j++ {
			inst := name + "-" + strconv.Itoa(j)
			owner := runnerInstanceOwner{runnerName: r.Name, instanceName: inst}
			key := host + "\x00" + inst
			if prev, ok := instanceOwners[key]; ok {
				return fmt.Errorf("runner instance %q is defined more than once on host %q (runners %q and %q); runner names must be unique per host", inst, host, prev, r.Name)
			}
			if autostartOwners != nil {
				if prev, ok := autostartOwners[key]; ok {
					return runnerInstanceConflictError(host, owner, prev)
				}
			}
			instanceOwners[key] = r.Name
			if autostartOwners != nil {
				autostartOwners[key] = owner
			}

			if runnerNameNeedsAutostartNormalization(name) {
				if autostartOwners == nil {
					autostartOwners = make(map[string]runnerInstanceOwner, len(instanceOwners)+1)
					for rawKey, runnerName := range instanceOwners {
						_, previousInstance, _ := strings.Cut(rawKey, "\x00")
						autostartOwners[rawKey] = runnerInstanceOwner{runnerName: runnerName, instanceName: previousInstance}
					}
				}
				normalizedKey := host + "\x00" + normalizeRunnerInstanceName(inst)
				if normalizedKey != key {
					if prev, ok := autostartOwners[normalizedKey]; ok {
						return runnerInstanceConflictError(host, owner, prev)
					}
					autostartOwners[normalizedKey] = owner
				}
			}
		}
	}

	return validateHostCapacities(c)
}

// NeedsDetection reports whether any host is missing os or arch (and is not local).
func (c *Config) NeedsDetection() bool {
	for _, h := range c.Hosts {
		if !IsLocalAddr(h.Addr) && (h.OS == "" || h.Arch == "") {
			return true
		}
	}
	return false
}

func (c *Config) RunnersForHost(hostName string) []RunnerConfig {
	var result []RunnerConfig
	for _, r := range c.Runners {
		if r.Host == hostName {
			result = append(result, r)
		}
	}
	return result
}

// ResolveRunnerInstance maps a CLI argument (base name or instance) to the instance directory name (e.g. myapp-1).
func (rc *RunnerConfig) ResolveRunnerInstance(nameArg string) (string, error) {
	if j, ok := instanceIndex(rc, nameArg); ok {
		return instanceNameAt(rc.Name, j), nil
	}
	if rc.Name == nameArg {
		names := rc.InstanceNames()
		if len(names) != 1 {
			return "", fmt.Errorf("runner %q has %d instances; specify one of: %s", rc.Name, len(names), strings.Join(names, ", "))
		}
		return names[0], nil
	}
	return "", fmt.Errorf("runner %q: %q is not a valid name or instance", rc.Name, nameArg)
}

// instanceIndex returns the1-based index of nameArg among rc's instance names, or (0, false)
// if it does not match. Equivalent to checking membership without allocating InstanceNames.
func instanceIndex(rc *RunnerConfig, nameArg string) (int, bool) {
	count := rc.Count
	if count < 1 {
		count = 1
	}
	for j := 1; j <= count; j++ {
		if instanceNameAt(rc.Name, j) == nameArg {
			return j, true
		}
	}
	return 0, false
}

// matchesRunnerInstanceName reports whether nameArg matches one of rc's instance names
// without allocating the []string returned by InstanceNames.
func matchesRunnerInstanceName(rc *RunnerConfig, nameArg string) bool {
	_, ok := instanceIndex(rc, nameArg)
	return ok
}

// FindRunnerForLogs resolves a runner by base or instance name. If hostFilter is non-empty, only that host's runner block matches.
// Returns an error when nothing matches or when multiple hosts match the same name without a host filter.
func (c *Config) FindRunnerForLogs(nameArg, hostFilter string) (*RunnerConfig, error) {
	var match *RunnerConfig
	var otherHost string
	for i := range c.Runners {
		r := &c.Runners[i]
		if hostFilter != "" && r.Host != hostFilter {
			continue
		}
		if r.Name != nameArg && !matchesRunnerInstanceName(r, nameArg) {
			continue
		}
		if match == nil {
			match = r
			continue
		}
		// Second match: the result is already "ambiguous". Remember the
		// other host for the error message and short-circuit so we don't
		// keep allocating or scanning after the answer is known.
		if otherHost == "" {
			otherHost = r.Host
		}
		break
	}
	if match == nil {
		if hostFilter != "" {
			return nil, fmt.Errorf("runner %q not found for host %q", nameArg, hostFilter)
		}
		return nil, fmt.Errorf("runner %q not found in config", nameArg)
	}
	if otherHost != "" {
		return nil, fmt.Errorf("runner %q matches multiple hosts (%s, %s); specify --host", nameArg, match.Host, otherHost)
	}
	return match, nil
}

// FilterRunners returns runners matching optional host, repo, and/or explicit runner/instance names.
// All active filters are evaluated in a single pass to avoid intermediate allocations.
func FilterRunners(cfg *Config, hostFilter, repoFilter string, nameArgs []string) []RunnerConfig {
	if hostFilter == "" && repoFilter == "" && len(nameArgs) == 0 {
		return cfg.Runners
	}

	var nameSet map[string]bool
	if len(nameArgs) > 0 {
		nameSet = make(map[string]bool, len(nameArgs))
		for _, a := range nameArgs {
			nameSet[a] = true
		}
	}

	filtered := make([]RunnerConfig, 0, len(cfg.Runners))
	for i := range cfg.Runners {
		r := &cfg.Runners[i]
		if hostFilter != "" && r.Host != hostFilter {
			continue
		}
		if repoFilter != "" && r.Repo != repoFilter {
			continue
		}
		if nameSet != nil && !matchesNameFilter(r, nameSet) {
			continue
		}
		filtered = append(filtered, *r)
	}
	return filtered
}

// matchesNameFilter reports whether r's base name or any of its instance names is in nameSet.
// Inline name generation avoids allocating the []string slice returned by InstanceNames on every
// call, which is the dominant allocation cost when nameArgs is the only filter.
func matchesNameFilter(r *RunnerConfig, nameSet map[string]bool) bool {
	if nameSet[r.Name] {
		return true
	}
	count := r.Count
	if count < 1 {
		count = 1
	}
	for j := 1; j <= count; j++ {
		if nameSet[instanceNameAt(r.Name, j)] {
			return true
		}
	}
	return false
}

// instanceNameAt returns the runner instance name for1-based index j: "name-j".
func instanceNameAt(name string, j int) string {
	return name + "-" + strconv.Itoa(j)
}
