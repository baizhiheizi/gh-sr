package runner

import (
	"fmt"
	"io"
	"os"
	"strings"
	"sync"

	"github.com/an-lee/gh-sr/internal/autostart"
	"github.com/an-lee/gh-sr/internal/config"
	"github.com/an-lee/gh-sr/internal/fanout"
	"github.com/an-lee/gh-sr/internal/host"
)

type Manager struct {
	GitHub *GitHubClient
	// Out receives progress messages from runner operations. If nil, os.Stdout is used.
	Out io.Writer
	// NPMRegistry, when non-empty, is written to the runner user's ~/.npmrc
	// during setup so npm/npx/pnpm/bun install from an alternative registry
	// (runners.yml npm_registry; e.g. a mirror reachable without the WAN
	// proxy). Empty = npm's default registry.
	NPMRegistry string
}

func (m *Manager) out() io.Writer {
	if m != nil && m.Out != nil {
		return m.Out
	}
	return os.Stdout
}

func newManager(pat string) *Manager {
	return &Manager{
		GitHub: NewGitHubClient(pat),
	}
}

type RunnerStatus struct {
	Instance string
	Host     string
	Repo     string // DisplayTarget: owner/repo or org:<name> [group=<name>]
	Labels   string
	Mode     string
	// Version is the installed actions-runner version ("-" when unknown).
	Version string
	Local   string // "running", "stopped", "not installed", "service error", "restarting", "failed"
	Remote  string // from GitHub API: "online", "offline", ""
	Busy    bool
	// CurrentJob is the display label "<owner>/<repo> · <workflow>" of
	// the job this instance is executing, read from the current-job
	// marker the job-started hook records on the host (removed by the
	// job-completed hook). Empty when no marker exists (idle runner,
	// runner predating the marker, Windows). The marker can go stale
	// if the runner is killed mid-job, so display code must only show
	// it while GitHub reports Busy (or the GitHub state is unknown);
	// see currentJobCell in internal/tui.
	CurrentJob string
}

func (m *Manager) Setup(h *host.Host, rc config.RunnerConfig) error {
	return m.setupNative(h, rc)
}

// SetupInstances is Setup restricted to names (nil/empty = every instance).
// Used by instance-scoped update so naming one instance does not reinstall
// its siblings (issue #727).
func (m *Manager) SetupInstances(h *host.Host, rc config.RunnerConfig, names []string) error {
	return m.setupNativeInstances(h, rc, names)
}

// filteredInstanceNames returns rc's instance names intersected with wanted,
// in config order. Nil/empty wanted means every instance; unknown wanted
// names are ignored (callers derive wanted from rc.InstanceNames()).
func filteredInstanceNames(rc config.RunnerConfig, wanted []string) []string {
	all := rc.InstanceNames()
	if len(wanted) == 0 {
		return all
	}
	set := make(map[string]bool, len(wanted))
	for _, n := range wanted {
		set[n] = true
	}
	out := make([]string, 0, len(wanted))
	for _, n := range all {
		if set[n] {
			out = append(out, n)
		}
	}
	return out
}

// BusyInstances returns the subset of names (nil/empty = every instance of
// rc) that GitHub currently reports as busy (running a job), in config
// order. Callers performing destructive maintenance (update) refuse to tear
// down a busy instance — stopping its listener kills the in-flight job.
func (m *Manager) BusyInstances(rc config.RunnerConfig, names []string) ([]string, error) {
	if m == nil || m.GitHub == nil {
		return nil, fmt.Errorf("no GitHub client configured")
	}
	runners, err := m.GitHub.ListRunnersScoped(rc.Scope(), rc.ScopeTarget())
	if err != nil {
		return nil, err
	}
	byName := make(map[string]bool, len(runners))
	for _, gr := range runners {
		if gr.Busy {
			byName[gr.Name] = true
		}
	}
	var busy []string
	for _, name := range filteredInstanceNames(rc, names) {
		if byName[name] {
			busy = append(busy, name)
		}
	}
	return busy, nil
}

// NeedsSetup checks whether a runner requires setup before it can start:
// true when any instance is missing its runner directory or .runner config.
func (m *Manager) NeedsSetup(h *host.Host, rc config.RunnerConfig) bool {
	for _, name := range rc.InstanceNames() {
		ok, _ := NativeRunnerConfigPresent(h, name)
		if !ok {
			return true
		}
	}
	return false
}

// EnsureSetup runs setup only if the runner is not already installed.
func (m *Manager) EnsureSetup(h *host.Host, rc config.RunnerConfig) error {
	if !m.NeedsSetup(h, rc) {
		return nil
	}
	fmt.Fprintf(m.out(), "  %s: not yet set up, running setup...\n", rc.Name)
	return m.Setup(h, rc)
}

func (m *Manager) startAutostartWithDarwinFallback(h *host.Host, rc config.RunnerConfig, name string) error {
	err := autostart.Start(h, name)
	if err != nil && h.OS == "darwin" {
		fmt.Fprintf(m.out(), "  %s: warning: launchd start failed (%v); falling back to direct start (log in at the Mac GUI for launchd autostart on boot)\n", name, err)
		return m.startNative(h, rc, name)
	}
	return err
}

func (m *Manager) Start(h *host.Host, rc config.RunnerConfig) error {
	return m.StartInstances(h, rc, rc.InstanceNames())
}

// StartInstances is Start restricted to names (nil/empty = every instance).
func (m *Manager) StartInstances(h *host.Host, rc config.RunnerConfig, wanted []string) error {
	// Instances start concurrently (bounded): each start is one probe plus
	// one service invocation, so serial startup cost grows linearly with
	// fleet size for no reason. Per-instance logs are collected and printed
	// in instance order after all finish, keeping output deterministic; the
	// first error in instance order is returned.
	names := filteredInstanceNames(rc, wanted)
	logs := make([]string, len(names))
	errs := make([]error, len(names))
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for idx, name := range names {
		wg.Add(1)
		go func(idx int, name string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			var sb strings.Builder
			logs[idx] = func() string {
				err := m.startOne(h, rc, name, &sb)
				errs[idx] = err
				return sb.String()
			}()
		}(idx, name)
	}
	wg.Wait()
	for _, l := range logs {
		fmt.Fprint(m.out(), l)
	}
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// startOne starts a single instance, writing progress lines to sb.
func (m *Manager) startOne(h *host.Host, rc config.RunnerConfig, name string, sb *strings.Builder) error {
	// One SSH round-trip per instance that answers both "is svc.sh deployed?"
	// and "which autostart kind is installed?".
	hasSvc, kind, derr := linuxSvcAndAutostartProbe(h, name)
	if derr != nil {
		return fmt.Errorf("starting %s: %w", name, derr)
	}

	// Prefer svc.sh for Linux if it's deployed. When it cannot run (the
	// common case on a single-user local host without passwordless sudo:
	// svc.sh install/start need root), fall back to the autostart/direct
	// path below instead of failing the whole start.
	if hasSvc {
		dir := h.RunnerDir(name)
		cmd := fmt.Sprintf("cd %s && %s\nif [ ! -f .service ]; then $SUDO ./svc.sh install; fi\n$SUDO ./svc.sh start", dir, strings.TrimSpace(sudoPrelude()))
		out, err := h.Run(cmd)
		if err != nil {
			fmt.Fprintf(sb, "  %s: warning: svc.sh start failed (%v); falling back to autostart/direct start\n", name, err)
		} else {
			fmt.Fprintf(sb, "  %s: %s\n", name, strings.TrimSpace(out))
			return nil
		}
	}

	var err error
	if kind != autostart.KindNone {
		err = m.startAutostartWithDarwinFallback(h, rc, name)
	} else {
		// Auto-install autostart for non-ephemeral runners so the runner
		// auto-restarts on crash and starts on boot.
		if !rc.Ephemeral {
			fmt.Fprintf(sb, "  %s: installing autostart for always-on...\n", name)
			if ierr := autostart.Install(h, name, autostart.InstallOpts{CPUs: rc.CPUs, Memory: rc.Memory}); ierr != nil {
				fmt.Fprintf(sb, "  %s: warning: failed to install autostart: %v\n", name, ierr)
			}
			hasSvc, kind, _ = linuxSvcAndAutostartProbe(h, name)
		}
		if kind != autostart.KindNone {
			err = m.startAutostartWithDarwinFallback(h, rc, name)
		} else {
			err = m.startNative(h, rc, name)
		}
	}
	if err != nil {
		return fmt.Errorf("starting %s: %w", name, err)
	}
	return nil
}

func (m *Manager) Stop(h *host.Host, rc config.RunnerConfig) error {

	for _, name := range rc.InstanceNames() {
		// One SSH round-trip per instance that answers both "is svc.sh deployed?"
		// and "which autostart kind is installed?". Replaces the previous
		// svc.sh probe + autostart.Detect pair (2 SSH per instance).
		hasSvc, kind, derr := linuxSvcAndAutostartProbe(h, name)
		if derr != nil {
			return fmt.Errorf("stopping %s: %w", name, derr)
		}

		// Prefer svc.sh for Linux if it's deployed
		if hasSvc {
			dir := h.RunnerDir(name)
			cmd := fmt.Sprintf("cd %s && %s\n$SUDO ./svc.sh stop", dir, strings.TrimSpace(sudoPrelude()))
			out, err := h.Run(cmd)
			if err != nil {
				return fmt.Errorf("stopping %s via svc.sh: %w", name, err)
			}
			fmt.Fprintf(m.out(), "  %s: %s\n", name, strings.TrimSpace(out))
			continue
		}

		var err error
		if kind != autostart.KindNone {
			err = autostart.Stop(h, name)
			// LaunchAgent may be installed but the runner was started directly
			// (e.g. macOS SSH with no GUI login). Stop that process too.
			if h.OS == "darwin" {
				if nerr := m.stopNative(h, name); nerr != nil && err == nil {
					err = nerr
				}
			}
		} else {
			err = m.stopNative(h, name)
		}
		if err != nil {
			return fmt.Errorf("stopping %s: %w", name, err)
		}
	}
	return nil
}

func (m *Manager) Remove(h *host.Host, rc config.RunnerConfig) error {
	return m.RemoveInstances(h, rc, rc.InstanceNames())
}

// RemoveInstances is Remove restricted to names (nil/empty = every
// instance). Only the named instances are stopped, deregistered, and
// deleted; siblings are not touched.
func (m *Manager) RemoveInstances(h *host.Host, rc config.RunnerConfig, wanted []string) error {
	for _, name := range filteredInstanceNames(rc, wanted) {
		if err := m.removeNative(h, rc, name); err != nil {
			return fmt.Errorf("removing %s: %w", name, err)
		}
	}
	return nil
}

func (m *Manager) Status(h *host.Host, rc config.RunnerConfig) ([]RunnerStatus, error) {
	mode := config.RunnerModeNative
	repo := rc.DisplayTarget()
	host := rc.Host

	core := rc.CoreLabels(h.OS, h.Arch)
	labelsIdentical := rc.Count <= 1
	baseLabels := ""
	var lblBuf []byte
	if labelsIdentical {
		baseLabels = strings.Join(core, ", ")
	} else {
		lblBuf = make([]byte, 0, 256)
	}
	// The batch and fallback loops build each row through statusRow below
	// (a plain function taking the hoisted values explicitly, not a closure
	// capturing them — a func literal would heap-allocate the captured set,
	// a measurable alloc/op on the Status benchmarks). Sharing that one
	// constructor makes the fallback-preserves-pre-batch-behaviour promise
	// structural instead of enforced by keeping two copies in sync.

	names := rc.InstanceNames()
	statuses := make([]RunnerStatus, 0, len(names))

	// Batch path: one SSH round trip answers every instance on the host
	// (native Linux and container modes). On batch failure — SSH error,
	// truncated output, unsanitizable name — fall through to the per-instance
	// probes below, which preserve the pre-batch behaviour on transient
	// failures. Non-Linux hosts keep the per-instance path (the batch scripts
	// are POSIX/systemd-shape only).
	var batch []statusBatchResult
	batchOK := false
	if len(names) > 0 && h.OS == "linux" {
		batch, batchOK = statusNativeBatch(h, names)
	}

	if batchOK {
		for i, name := range names {
			var s RunnerStatus
			s, lblBuf = statusRow(i, name, host, repo, mode, baseLabels, labelsIdentical, core, rc.Count, lblBuf)
			s.Local = batch[i].local
			// Version "-" mirrors statusNativeAndVersionAndJob's missing
			// .runner-version contract so the version cell renders the
			// same dash.
			if batch[i].version == "" {
				batch[i].version = "-"
			}
			s.Version = batch[i].version
			s.CurrentJob = batch[i].job
			statuses = append(statuses, s)
		}
		return statuses, nil
	}

	for i, name := range names {
		var s RunnerStatus
		s, lblBuf = statusRow(i, name, host, repo, mode, baseLabels, labelsIdentical, core, rc.Count, lblBuf)

		{
			// statusNativeAndVersionAndJob folds the .runner-version
			// read (and the current-job marker read) into the same Linux
			// combined probe (V marker), so the per-tick native path
			// saves one SSH round-trip per instance vs the previous
			// separate statusNative + nativeRunnerVersion pair.
			s.Local, s.Version, s.CurrentJob = statusNativeAndVersionAndJob(h, name)
		}
		statuses = append(statuses, s)
	}

	return statuses, nil
}

// statusRow builds the per-instance RunnerStatus prefix shared by the
// batch and per-instance fallback loops in Status: the joined label string
// for instance i (the hoisted baseLabels when every row is identical, else
// one string copy out of the reusable lblBuf scratch) plus the identity
// fields. It returns the scratch buffer to thread into the next call; the
// caller populates Local / Version afterwards, path-specifically
// (including the batch/native "-" version mapping, which deliberately
// stays out of this shared constructor). A plain function with explicit
// parameters — not a closure over Status's locals — so the extraction
// costs no heap allocation beyond the label string copy the inline loops
// already paid.
func statusRow(i int, name, host, repo, mode, baseLabels string, labelsIdentical bool, core []string, count int, lblBuf []byte) (RunnerStatus, []byte) {
	labels := baseLabels
	if !labelsIdentical {
		lblBuf = config.AppendJoinedLabelsFromCore(lblBuf[:0], core, count, i)
		labels = string(lblBuf)
	}
	return RunnerStatus{
		Instance: name,
		Host:     host,
		Repo:     repo,
		Labels:   labels,
		Mode:     mode,
	}, lblBuf
}

func (m *Manager) Logs(h *host.Host, rc config.RunnerConfig, instanceName string) (string, error) {
	return m.logsNative(h, instanceName)
}

// expectedGitHubRunnerOS returns the expected OS label for GitHub API based on host OS.
func expectedGitHubRunnerOS(hostOS string) string {
	switch hostOS {
	case "windows":
		return "Windows"
	case "linux":
		return "Linux"
	case "darwin":
		return "macOS"
	default:
		return ""
	}
}

// scopeKey is the (scope, target) pair used to dedupe GitHub API calls per
// repo/org across multiple runner instances in EnrichWithGitHubStatus and
// CleanupOffline. Declared at package level so both call sites share a single
// type definition.
type scopeKey struct{ scope, target string }

func (m *Manager) EnrichWithGitHubStatus(statuses []RunnerStatus, cfg *config.Config) {
	keys := make(map[scopeKey]bool)
	for _, r := range cfg.Runners {
		keys[scopeKey{r.Scope(), r.ScopeTarget()}] = true
	}

	// One goroutine per scope; the fetched runners land in their own result
	// index and are folded into the map afterwards, so no lock is needed.
	scopes := make([]scopeKey, 0, len(keys))
	for key := range keys {
		scopes = append(scopes, key)
	}
	fetched := fanout.Indexed(scopes, func(_ int, k scopeKey) []GitHubRunner {
		runners, err := m.GitHub.ListRunnersScoped(k.scope, k.target)
		if err != nil {
			return nil
		}
		return runners
	})

	scopeRunners := make(map[scopeKey][]GitHubRunner, len(scopes))
	for i, key := range scopes {
		if fetched[i] == nil {
			continue
		}
		scopeRunners[key] = fetched[i]
	}

	m.enrichFromScopeRunners(statuses, cfg, scopeRunners)
}

// enrichSlot pairs a RunnerConfig with the number of instance names it
// generates. count mirrors InstanceNames' clamping (a count below 1 still
// yields the single instance `name-1`).
type enrichSlot struct {
	rc    *config.RunnerConfig
	count int
}

// enrichFromScopeRunners matches statuses against GitHub runner data already
// fetched in scopeRunners, mutating statuses[i].Remote/Busy in place. Extracted
// from EnrichWithGitHubStatus so the inner work can be benchmarked and unit-
// tested without going through the GitHub API.
//
// The lookup is keyed on the runner's base name instead of the expanded
// `name-N` instance names, and the per-status lookup splits the deterministic
// `-N` suffix off the existing instance string — a no-alloc view of it.
// Materialising `name-N` keys would cost one string allocation per instance
// (sum of Counts) on every enrich tick.
//
// The resolution rule is unchanged from the rcByInstance map this replaced:
// the owner of instance `B-N` is the *last* RunnerConfig named `B` whose count
// reaches N. Sharing a base name across hosts is legal (config validation
// only enforces instance-name uniqueness per host), so a runner with count 1
// configured after a runner with count 3 must not steal `B-2`/`B-3` from it.
// lastByName holds the last config per base name; sharedByName is allocated
// lazily and only for base names configured more than once, where an earlier
// config may still own the higher instance indexes.
func (m *Manager) enrichFromScopeRunners(statuses []RunnerStatus, cfg *config.Config, scopeRunners map[scopeKey][]GitHubRunner) {
	lastByName := make(map[string]enrichSlot, len(cfg.Runners))
	var sharedByName map[string][]enrichSlot
	for i := range cfg.Runners {
		rc := &cfg.Runners[i]
		count := rc.Count
		if count < 1 {
			count = 1
		}
		slot := enrichSlot{rc: rc, count: count}
		if prev, ok := lastByName[rc.Name]; ok {
			if sharedByName == nil {
				sharedByName = make(map[string][]enrichSlot)
			}
			if _, tracked := sharedByName[rc.Name]; !tracked {
				sharedByName[rc.Name] = []enrichSlot{prev}
			}
			sharedByName[rc.Name] = append(sharedByName[rc.Name], slot)
		}
		lastByName[rc.Name] = slot
	}

	for i := range statuses {
		hcfg, ok := cfg.Hosts[statuses[i].Host]
		if !ok {
			continue
		}
		base, index, ok := splitInstanceIndex(statuses[i].Instance)
		if !ok {
			continue
		}
		slot, ok := lastByName[base]
		if !ok {
			continue
		}
		if slot.count < index {
			// The last config with this base name does not reach this
			// instance index; an earlier one may still own it.
			shared := sharedByName[base]
			resolved := false
			for j := len(shared) - 1; j >= 0; j-- {
				if shared[j].count >= index {
					slot = shared[j]
					resolved = true
					break
				}
			}
			if !resolved {
				continue
			}
		}
		rc := slot.rc
		exp := expectedGitHubRunnerOS(hcfg.OS)
		key := scopeKey{rc.Scope(), rc.ScopeTarget()}
		for _, gr := range scopeRunners[key] {
			if gr.Name != statuses[i].Instance {
				continue
			}
			if exp != "" && gr.OS != "" && !strings.EqualFold(gr.OS, exp) {
				continue
			}
			statuses[i].Remote = gr.Status
			statuses[i].Busy = gr.Busy
			break
		}
	}
}

// splitInstanceIndex splits a runner instance name of the form `<base>-<n>`
// into its base name and instance index. The suffix must be a canonical
// positive decimal — no sign, no leading zeros — because the instance names
// this replaces were generated as `name + "-" + strconv.Itoa(j)`, so `ci-02`
// and `ci-x` were never instance names of a configured runner. Both views
// (base name and index) alias the input string; no copy is made.
func splitInstanceIndex(instance string) (base string, index int, ok bool) {
	dash := strings.LastIndex(instance, "-")
	if dash <= 0 || dash == len(instance)-1 {
		return "", 0, false
	}
	digits := instance[dash+1:]
	// More than 9 digits cannot be a real instance index (counts are small),
	// and the bound keeps the parse free of overflow.
	if len(digits) > 9 {
		return "", 0, false
	}
	n := 0
	for i := 0; i < len(digits); i++ {
		c := digits[i]
		if c < '0' || c > '9' {
			return "", 0, false
		}
		if i == 0 && c == '0' {
			return "", 0, false
		}
		n = n*10 + int(c-'0')
	}
	if n < 1 {
		return "", 0, false
	}
	return instance[:dash], n, true
}

func (m *Manager) CleanupOffline(cfg *config.Config) (int, error) {
	seen := make(map[scopeKey]bool)
	removed := 0

	for _, rc := range cfg.Runners {
		key := scopeKey{rc.Scope(), rc.ScopeTarget()}
		if seen[key] {
			continue
		}
		seen[key] = true
		runners, err := m.GitHub.ListRunnersScoped(key.scope, key.target)
		if err != nil {
			return removed, fmt.Errorf("listing runners for %s: %w", key.target, err)
		}
		for _, r := range runners {
			if r.Status == "offline" {
				if err := m.GitHub.deleteRunnerScoped(key.scope, key.target, r.ID); err != nil {
					return removed, fmt.Errorf("deleting runner %s (id=%d): %w", r.Name, r.ID, err)
				}
				removed++
			}
		}
	}
	return removed, nil
}
