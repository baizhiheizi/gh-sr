package runner

import (
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/an-lee/gh-sr/internal/autostart"
	"github.com/an-lee/gh-sr/internal/cache"
	"github.com/an-lee/gh-sr/internal/config"
	"github.com/an-lee/gh-sr/internal/fanout"
	"github.com/an-lee/gh-sr/internal/host"
	"github.com/an-lee/gh-sr/internal/registry"
	"github.com/an-lee/gh-sr/internal/sharedcache"
)

type Manager struct {
	GitHub *GitHubClient
	// Out receives progress messages from runner operations. If nil, os.Stdout is used.
	Out io.Writer
	// GhSrVersion is the gh-sr CLI version (e.g. Makefile -X main.version). Used for
	// container image layout revision and Docker image labels.
	GhSrVersion string
	// ContainerImageExtraApt is global extra apt packages for the gh-sr/agentic-runner
	// image (from runners.yml container_runner_image). Set by ops before container setup.
	ContainerImageExtraApt []string
	// ContainerImageToolcache is the global tool-cache bake list for the
	// gh-sr/agentic-runner image (from runners.yml container_runner_image.toolcache).
	// Set by ops before container setup.
	ContainerImageToolcache []config.ContainerToolcacheEntry
	// ContainerImageBaseImage is the base (fork) runner image the gh-sr/agentic-runner
	// image derives FROM (from runners.yml container_runner_image.base_image). Empty
	// means the defaultForkRunnerImage constant; see containerImageBaseImage().
	ContainerImageBaseImage string
	// Cache optionally wires the per-host local Actions cache server (from the
	// runners.yml cache: section; nil = disabled = runners use GitHub's cache
	// service). Read-only for the Manager: createContainerInstance resolves the
	// runner-facing URL per host so concurrent host goroutines never share
	// mutable state. Deployed by ops via the cache package.
	Cache *cache.Settings
	// RegistryMirror optionally wires the per-host Docker registry pull-through
	// mirror (from the runners.yml registry_mirror: section; nil = disabled =
	// runners' inner dockerd pulls straight from Docker Hub). Read-only for the
	// Manager: createContainerInstance resolves the runner-facing URL per host
	// so concurrent host goroutines never share mutable state. Deployed by ops
	// via the registry package.
	RegistryMirror *registry.Settings
	// NPMRegistry, when non-empty, is injected as GH_SR_NPM_REGISTRY so the
	// entrypoint writes /home/runner/.npmrc pointing npm/npx/pnpm/bun at an
	// alternative registry (runners.yml npm_registry; e.g. a mirror reachable
	// without the WAN proxy). Empty = npm's default registry.
	NPMRegistry string
	// SharedCaches lists the shared cache volumes to mount into every
	// container-mode runner instance (runners.yml shared_caches). The single
	// per-cache definition — volume name, container mount path, env export,
	// default — lives in the sharedcache module; this is just the resolved
	// enabled set, in table order. Empty = no shared volumes. Baked at
	// `docker create`: containers predating an enablement keep the old
	// mounts until recreated (doctor's checkContainerExtras guards that
	// drift).
	SharedCaches []sharedcache.Cache
	// ContainerMTU, when > 0, forces the inner/outer Docker MTU for container-mode runners
	// (overriding host egress MTU auto-detection). From runners.yml
	// container_runner_image.mtu; set by ops before container setup. 0 = auto-detect.
	ContainerMTU int
	// ContainerDockerdStartTimeout is seconds to wait for inner dockerd bootstrap.
	ContainerDockerdStartTimeout int
	// ContainerBootstrapMaxRetries is consecutive dockerd bootstrap failures before giving up.
	ContainerBootstrapMaxRetries int
	// ContainerStartStaggerSeconds is delay between starting container instances on one host.
	ContainerStartStaggerSeconds int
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
	// ContainerImage is the Docker image ref from the container config (runner_mode: container only).
	// Empty for native runners or when the container does not exist.
	ContainerImage string
	// ContainerImageRevision is the gh-sr.image-revision label on the running image (empty if missing).
	ContainerImageRevision string
	// ContainerImageBuild is a short match hint: "-", "?", "ok (hexprefix)", "stale (hexprefix)".
	ContainerImageBuild string
	Local               string // "running", "stopped", "not installed", "service error", "restarting", "failed"
	Remote              string // from GitHub API: "online", "offline", ""
	Busy                bool
}

func (m *Manager) Setup(h *host.Host, rc config.RunnerConfig) error {
	if rc.IsContainerMode() {
		return m.setupContainer(h, rc)
	}
	return m.setupNative(h, rc)
}

func (m *Manager) containerImageExtraApt() []string {
	if m == nil {
		return nil
	}
	return m.ContainerImageExtraApt
}

// containerImageToolcache returns the configured tool-cache bake list (nil-safe).
func (m *Manager) containerImageToolcache() []config.ContainerToolcacheEntry {
	if m == nil {
		return nil
	}
	return m.ContainerImageToolcache
}

// containerImageBaseImage returns the configured fork base image, defaulting to
// defaultForkRunnerImage when unset so Manager works in zero-config contexts
// (tests, native-only hosts) without ops wiring.
func (m *Manager) containerImageBaseImage() string {
	if m == nil || m.ContainerImageBaseImage == "" {
		return defaultForkRunnerImage
	}
	return m.ContainerImageBaseImage
}

// containerMTU returns the configured MTU override for container runners (0 = auto-detect).
func (m *Manager) containerMTU() int {
	if m == nil {
		return 0
	}
	return m.ContainerMTU
}

// NeedsSetup checks whether a runner requires setup before it can start.
// Checks if any instance is missing the .runner config file (native) or container (container mode).
func (m *Manager) NeedsSetup(h *host.Host, rc config.RunnerConfig) bool {
	if rc.IsContainerMode() {
		return m.needsSetupContainer(h, rc)
	}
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

// RebuildImage rebuilds the container runner Docker image for container-mode
// runners (agentic or not), recreates each container instance (preserving runner
// state), and starts them. Native-mode runners are a no-op (return nil).
func (m *Manager) RebuildImage(h *host.Host, rc config.RunnerConfig) error {
	if !rc.IsContainerMode() {
		fmt.Fprintf(m.out(), "  %s: skipping rebuild (not runner_mode: container)\n", rc.Name)
		return nil
	}
	return m.rebuildContainerImage(h, rc)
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
	if rc.IsContainerMode() {
		stagger := m.containerStartStaggerSeconds()
		for i, name := range rc.InstanceNames() {
			if i > 0 && stagger > 0 {
				time.Sleep(time.Duration(i*stagger) * time.Second)
			}
			env := m.newContainerEnvironment(h, rc, i, name)
			if err := env.Start(); err != nil {
				return err
			}
			fmt.Fprintf(m.out(), "  %s: container started\n", name)
			if containerLogsContainStaleRegistration(h, name) {
				fmt.Fprintf(m.out(), "  %s: registration expired on GitHub, re-creating container...\n", name)
				if err := m.recoverContainerStaleRegistration(h, rc, i, name); err != nil {
					return fmt.Errorf("recovering stale registration for %s: %w", name, err)
				}
				fmt.Fprintf(m.out(), "  %s: container re-created with fresh registration\n", name)
			}
			// Health-gate: confirm the slot is actually ready (inner dockerd up,
			// runner registered) before treating it as available. Non-fatal so a
			// slow first boot does not fail `gh sr up`; doctor surfaces persistent issues.
			if err := env.AwaitHealthy(defaultContainerHealthTimeout); err != nil {
				fmt.Fprintf(m.out(), "  %s: warning: not ready yet: %v\n", name, err)
			} else {
				fmt.Fprintf(m.out(), "  %s: ready (inner dockerd up, runner registered)\n", name)
			}
		}
		return nil
	}

	for _, name := range rc.InstanceNames() {
		// One SSH round-trip per instance that answers both "is svc.sh deployed?"
		// and "which autostart kind is installed?". Replaces the previous
		// svc.sh probe + autostart.Detect pair (2 SSH per instance).
		hasSvc, kind, derr := linuxSvcAndAutostartProbe(h, name)
		if derr != nil {
			return fmt.Errorf("starting %s: %w", name, derr)
		}

		// Prefer svc.sh for Linux if it's deployed
		if hasSvc {
			dir := h.RunnerDir(name)
			// Install the systemd unit first if not already installed (.service file is the marker).
			cmd := fmt.Sprintf("cd %s && %s\nif [ ! -f .service ]; then $SUDO ./svc.sh install; fi\n$SUDO ./svc.sh start", dir, strings.TrimSpace(sudoPrelude()))
			out, err := h.Run(cmd)
			if err != nil {
				return fmt.Errorf("starting %s via svc.sh: %w", name, err)
			}
			fmt.Fprintf(m.out(), "  %s: %s\n", name, strings.TrimSpace(out))
			continue
		}

		var err error
		if kind != autostart.KindNone {
			err = m.startAutostartWithDarwinFallback(h, rc, name)
		} else {
			// Auto-install autostart for non-ephemeral runners so the runner
			// auto-restarts on crash and starts on boot.
			if !rc.Ephemeral {
				fmt.Fprintf(m.out(), "  %s: installing autostart for always-on...\n", name)
				if ierr := autostart.Install(h, name, autostart.InstallOpts{}); ierr != nil {
					fmt.Fprintf(m.out(), "  %s: warning: failed to install autostart: %v\n", name, ierr)
					// Fall back to direct start; autostart install failure is non-fatal.
				}
				// Re-detect after install attempt.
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
	}
	return nil
}

func (m *Manager) Stop(h *host.Host, rc config.RunnerConfig) error {
	if rc.IsContainerMode() {
		for _, name := range rc.InstanceNames() {
			if err := m.stopContainer(h, name); err != nil {
				return err
			}
			fmt.Fprintf(m.out(), "  %s: container stopped\n", name)
		}
		return nil
	}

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
	for _, name := range rc.InstanceNames() {
		if rc.IsContainerMode() {
			if err := m.removeContainer(h, rc, name); err != nil {
				return fmt.Errorf("removing %s: %w", name, err)
			}
		} else {
			if err := m.removeNative(h, rc, name); err != nil {
				return fmt.Errorf("removing %s: %w", name, err)
			}
		}
	}
	return nil
}

func (m *Manager) Status(h *host.Host, rc config.RunnerConfig) ([]RunnerStatus, error) {
	// Hoist loop-invariant values: EffectiveRunnerMode, DisplayTarget, and the
	// container-image layout revision return the same result for every
	// instance of a given RunnerConfig (containerImageLayoutRevision only
	// depends on m.GhSrVersion + m.containerImageBaseImage() +
	// m.containerImageExtraApt(), which are static during one Status() call).
	// Computing them once outside the loop saves N-1 repeat calls; for a
	// Count=10 RunnerConfig that is 9 wasted sha256-hashes-of-the-embedded-
	// container-image (~30µs and 150KB per call) on every per-tick refresh.
	//
	// Labels are the one value that legitimately differs per row since #640:
	// with Count > 1 every instance carries `<label>-<N>` aliases, so the
	// joined string cannot be hoisted. Rendering it is still allocation-lean:
	// the core set (CoreLabels) and a scratch buffer are materialized once
	// below, and each row pays exactly ONE allocation — the final string copy
	// out of the shared buffer (config.AppendJoinedLabelsFromCore writes into
	// lblBuf[:0]). Building the row strings via EffectiveLabelsForInstance +
	// strings.Join instead cost ~8 allocs per row and tripled Status's
	// allocs/op on the Count=16 bench (75 → 200), tripping bench-compare's
	// fail gate; this form stays inside it. With Count <= 1 the rows are
	// identical again and we hoist a single string exactly like the pre-#640
	// layout (strings.Join(core, ", ") is the same two allocs the hoisted
	// EffectiveLabelsForInstance call used to cost).
	mode := rc.EffectiveRunnerMode()
	repo := rc.DisplayTarget()
	host := rc.Host
	isContainer := rc.IsContainerMode()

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

	var expectedLayoutRev string
	if isContainer {
		expectedLayoutRev = containerImageLayoutRevision(m.GhSrVersion, m.containerImageBaseImage(), m.containerImageExtraApt(), m.containerImageToolcache())
	}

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
	if len(names) > 0 {
		if isContainer {
			batch, batchOK = containerStatusBatch(h, names)
		} else if h.OS == "linux" {
			batch, batchOK = statusNativeBatch(h, names)
		}
	}

	if batchOK {
		for i, name := range names {
			var s RunnerStatus
			s, lblBuf = statusRow(i, name, host, repo, mode, baseLabels, labelsIdentical, core, rc.Count, lblBuf)
			if isContainer {
				s.Local = batch[i].local
				s.ContainerImage = batch[i].image
				s.ContainerImageRevision = batch[i].imageRev
				s.ContainerImageBuild = formatContainerImageBuild(s.Local, expectedLayoutRev, s.ContainerImageRevision)
			} else {
				s.Local = batch[i].local
				// Version "-" mirrors statusNativeAndVersion's missing
				// .runner-version contract so the BUILD cell renders the
				// same dash.
				if batch[i].version == "" {
					batch[i].version = "-"
				}
				s.ContainerImageBuild = batch[i].version
			}
			statuses = append(statuses, s)
		}
		return statuses, nil
	}

	for i, name := range names {
		var s RunnerStatus
		s, lblBuf = statusRow(i, name, host, repo, mode, baseLabels, labelsIdentical, core, rc.Count, lblBuf)

		if isContainer {
			s.Local, s.ContainerImage, s.ContainerImageRevision = m.containerLocalStatusImageAndRevision(h, name)
			s.ContainerImageBuild = formatContainerImageBuild(s.Local, expectedLayoutRev, s.ContainerImageRevision)
		} else {
			// statusNativeAndVersion folds the .runner-version read into
			// the same Linux combined probe (V marker), so the per-tick
			// native path saves one SSH round-trip per instance vs the
			// previous separate statusNative + nativeRunnerVersion pair.
			s.Local, s.ContainerImageBuild = statusNativeAndVersion(h, name)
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
// caller populates Local / ContainerImage* afterwards, path-specifically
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
	if rc.IsContainerMode() {
		return m.logsContainer(h, instanceName)
	}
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

func formatContainerImageBuild(local, expected, actual string) string {
	if local == "not installed" {
		return "-"
	}
	if actual == "" {
		return "?"
	}
	short := func(s string) string {
		if len(s) <= 8 {
			return s
		}
		return s[:8]
	}
	if actual == expected {
		return "ok (" + short(expected) + ")"
	}
	return "stale (" + short(actual) + ")"
}
