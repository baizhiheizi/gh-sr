package ops

import (
	"fmt"
	"io"

	"github.com/an-lee/gh-sr/internal/config"
	"github.com/an-lee/gh-sr/internal/fanout"
	"github.com/an-lee/gh-sr/internal/host"
	"github.com/an-lee/gh-sr/internal/runner"
)

// ConnectHost opens a connection to the configured host (SSH or local).
func ConnectHost(hostName string, hcfg config.HostConfig) (*host.Host, error) {
	h := host.NewHost(hostName, hcfg)
	if err := h.Connect(); err != nil {
		return nil, err
	}
	return h, nil
}

// connectHostFn is the host-connection factory used by every orchestrator in this
// package. It points at ConnectHost by default and is swapped in tests so the
// orchestrators can be exercised against host.Executor mocks without standing up
// an SSH server. Tests that override it must restore it via t.Cleanup so they
// don't leak state into other tests.
var connectHostFn = ConnectHost

// writeHostBanner writes "<prefix> (local)..." or "<prefix> (<addr>)..." to w.
// Callers compose `prefix` with whatever verb/object they need (e.g.
// "Setting up on h1" or "Autostart for ci on h1"); the helper handles the
// local-vs-SSH suffix so the wording stays uniform across orchestrators.
func writeHostBanner(w io.Writer, prefix, addr string) {
	if config.IsLocalAddr(addr) {
		fmt.Fprintf(w, "%s (local)...\n", prefix)
	} else {
		fmt.Fprintf(w, "%s (%s)...\n", prefix, addr)
	}
}

// hostGroup bundles runners that share the same host, preserving the order
// in which they were discovered. Callers use this to issue a single SSH
// connection per host and process that host's runners sequentially on it.
type hostGroup struct {
	name    string
	runners []config.RunnerConfig
}

// groupRunnersByHost buckets runners by their Host field, preserving the
// original input order within each group and the discovery order of groups
// (so multi-host runs are deterministic).
func groupRunnersByHost(runners []config.RunnerConfig) []hostGroup {
	groups := make([]hostGroup, 0)
	groupIdx := make(map[string]int)
	for _, rc := range runners {
		if i, ok := groupIdx[rc.Host]; ok {
			groups[i].runners = append(groups[i].runners, rc)
		} else {
			groupIdx[rc.Host] = len(groups)
			groups = append(groups, hostGroup{name: rc.Host, runners: []config.RunnerConfig{rc}})
		}
	}
	return groups
}

// resolveAndFilter runs resolveHostInfo and returns the filtered runners.
// It is the common preamble to every orchestrator in this package; each
// orchestrator then dispatches the per-runner work in its own way
// (runPerHostParallel, a custom goroutine fan-out, a sequential loop, etc.).
// Logs does not use this helper because it operates on a single resolved
// runner instance rather than the broad FilterRunners result.
func resolveAndFilter(w io.Writer, cfg *config.Config, filterHost, filterRepo string, nameArgs []string) ([]config.RunnerConfig, error) {
	if err := resolveHostInfo(w, cfg); err != nil {
		return nil, err
	}
	return config.FilterRunners(cfg, filterHost, filterRepo, nameArgs), nil
}

// fanoutResult is one host's outcome from fanOutHosts: either ConnectErr is
// set (fn was never invoked for that host) or Val/Err carry fn's result.
type fanoutResult[T any] struct {
	Name       string
	ConnectErr error
	Val        T
	Err        error
}

// fanOutHostsCore is the single per-host concurrent fan-out. It owns the
// connection lifecycle, the goroutine fan-out, serialised writes, host Close,
// deterministic result ordering, and the connect-error policy. Both
// fanOutHosts (result-collecting callers) and runPerHostParallel (error-only
// callers) are thin adapters over it, so the concurrency logic lives in one
// module instead of being implemented twice.
//
// One goroutine per host group opens a single SSH connection, runs fn against
// that host, and records the outcome in results (in group order). A connect
// failure records the error in ConnectErr without invoking fn; when
// warnOnConnectErr is set it also emits the package-standard warning line to
// w. Writes to w are serialised (the serialised writer lives in
// internal/fanout, shared with the doctor and runner fan-outs); pass nil to
// discard output. The connect factory is captured before spawning so tests
// that swap connectHostFn see a consistent view for the whole call.
func fanOutHostsCore[T any](
	w io.Writer,
	cfg *config.Config,
	groups []hostGroup,
	warnOnConnectErr bool,
	fn func(w io.Writer, h *host.Host, g hostGroup) (T, error),
) []fanoutResult[T] {
	var out io.Writer = io.Discard
	if w != nil {
		out = fanout.NewLockedWriter(w)
	}

	connect := connectHostFn

	return fanout.Indexed(groups, func(_ int, g hostGroup) fanoutResult[T] {
		res := fanoutResult[T]{Name: g.name}
		h, err := connect(g.name, cfg.Hosts[g.name])
		if err != nil {
			res.ConnectErr = err
			if warnOnConnectErr {
				fmt.Fprintf(out, "Warning: cannot connect to %s: %v\n", g.name, err)
			}
			return res
		}
		defer h.Close()
		val, err := fn(out, h, g)
		res.Val = val
		res.Err = err
		return res
	})
}

// fanOutHosts connects to every group's host concurrently (one goroutine per
// group), runs fn against the connected host, and returns results in group
// order. Connect failures emit the standard warning line and are recorded in
// ConnectErr; callers decide how to surface them (skip, synthesise rows,
// aggregate an error). It is the result-collecting adapter over
// fanOutHostsCore.
func fanOutHosts[T any](
	w io.Writer,
	cfg *config.Config,
	groups []hostGroup,
	fn func(w io.Writer, h *host.Host, g hostGroup) (T, error),
) []fanoutResult[T] {
	return fanOutHostsCore(w, cfg, groups, true, fn)
}

// foldFanoutResults flattens fanOutHosts results whose per-host value is a
// slice into one slice, in group order. It owns the historical disk
// contract previously duplicated by CollectDiskUsage and PruneDisk: when
// w != nil, unreachable hosts surface as an aggregated connect error;
// nil-writer callers instead get partial results (the skip list was only
// populated when a writer was attached). The first per-host fn error, in
// group order, aborts the fold.
func foldFanoutResults[E any](w io.Writer, results []fanoutResult[[]E]) ([]E, error) {
	if w != nil {
		if skipped := skippedHosts(results); len(skipped) > 0 {
			return nil, connectError(skipped)
		}
	}
	var all []E
	for _, r := range results {
		if r.Err != nil {
			return nil, r.Err
		}
		all = append(all, r.Val...)
	}
	return all, nil
}

// runPerHostParallel groups runners by host and executes fn for each runner
// concurrently across hosts. Within each host group runners are processed
// sequentially on a single SSH connection (O(N_hosts) connections, not
// O(N_runners)); all groups run in parallel, so total latency is
// O(SSH_latency). It surfaces the first connect or fn error in group order,
// staying silent on connect failures. It is the error-only adapter over
// fanOutHostsCore: the per-runner fn is folded into a single per-group
// function, and the collected results are reduced to one error.
func runPerHostParallel(
	w io.Writer,
	cfg *config.Config,
	runners []config.RunnerConfig,
	fn func(w io.Writer, h *host.Host, rc config.RunnerConfig) error,
) error {
	groups := groupRunnersByHost(runners)
	results := fanOutHostsCore(w, cfg, groups, false,
		func(w io.Writer, h *host.Host, g hostGroup) (struct{}, error) {
			for _, rc := range g.runners {
				if err := fn(w, h, rc); err != nil {
					return struct{}{}, err
				}
			}
			return struct{}{}, nil
		})
	for _, r := range results {
		if r.ConnectErr != nil {
			return r.ConnectErr
		}
		if r.Err != nil {
			return r.Err
		}
	}
	return nil
}

// The config-to-Manager wiring lives in runner.NewManagerFromConfig now.
// Every manager passed to an orchestrator is built from config at construction
// (cmd/gh-sr/main.go, the TUI dashboard, ServiceCleanup), so no orchestrator
// re-applies the mapping and no call site can forget it.

// Setup installs and configures runners, mirroring the gh sr setup command.
func Setup(w io.Writer, cfg *config.Config, mgr *runner.Manager, filterHost, filterRepo string, nameArgs []string) error {
	runners, err := resolveAndFilter(w, cfg, filterHost, filterRepo, nameArgs)
	if err != nil {
		return err
	}
	hostsDone := map[string]bool{}
	for _, rc := range runners {
		if hostsDone[rc.Host] {
			continue
		}
		hostsDone[rc.Host] = true
		hcfg := cfg.Hosts[rc.Host]

		writeHostBanner(w, "Setting up on "+rc.Host, hcfg.Addr)
		if err := setupHost(w, cfg, mgr, rc); err != nil {
			return err
		}
	}

	fmt.Fprintln(w, "\nSetup complete.")
	fmt.Fprintln(w, "Start runners with: gh sr up [runner-names...] (setup registers the runner; up launches the listener.)")
	return nil
}

func setupHost(w io.Writer, cfg *config.Config, mgr *runner.Manager, rc config.RunnerConfig) error {
	h, err := connectHostFn(rc.Host, cfg.Hosts[rc.Host])
	if err != nil {
		return err
	}
	defer h.Close()
	if err := ensureContainerServices(w, h, rc, cacheSettings(cfg), registrySettings(cfg)); err != nil {
		return err
	}
	return mgr.Setup(h, rc)
}

// Up starts runners, automatically running setup first if needed.
//
// Runners are grouped by host so that each host requires only one SSH connection.
// All host groups are started concurrently, reducing wall-clock time from
// O(N_hosts × SSH_latency) to O(SSH_latency) for multi-host configurations.
func Up(w io.Writer, cfg *config.Config, mgr *runner.Manager, filterHost, filterRepo string, nameArgs []string) error {
	runners, err := resolveAndFilter(w, cfg, filterHost, filterRepo, nameArgs)
	if err != nil {
		return err
	}
	cacheSet := cacheSettings(cfg)
	registrySet := registrySettings(cfg)
	err = runPerHostParallel(w, cfg, runners, func(w io.Writer, h *host.Host, rc config.RunnerConfig) error {
		if err := ensureContainerServices(w, h, rc, cacheSet, registrySet); err != nil {
			return err
		}
		fmt.Fprintf(w, "Starting %s on %s...\n", rc.Name, rc.Host)
		if err := mgr.EnsureSetup(h, rc); err != nil {
			return err
		}
		return mgr.Start(h, rc)
	})
	if err != nil {
		return err
	}
	// Best-effort prefetch pass once every container is up: registry_mirror
	// .prefetch images are pulled once per host and loaded into the runners'
	// inner dockerds (no-op without prefetch entries).
	return syncPrefetchAfterStart(w, cfg, runners)
}

// Down stops runners.
//
// Runners are grouped by host so that each host requires only one SSH connection.
// All host groups are stopped concurrently, reducing wall-clock time from
// O(N_hosts × SSH_latency) to O(SSH_latency) for multi-host configurations.
func Down(w io.Writer, cfg *config.Config, mgr *runner.Manager, filterHost, filterRepo string, nameArgs []string) error {
	runners, err := resolveAndFilter(w, cfg, filterHost, filterRepo, nameArgs)
	if err != nil {
		return err
	}
	return runPerHostParallel(w, cfg, runners, func(w io.Writer, h *host.Host, rc config.RunnerConfig) error {
		fmt.Fprintf(w, "Stopping %s on %s...\n", rc.Name, rc.Host)
		return mgr.Stop(h, rc)
	})
}

// Restart stops then starts runners.
//
// Runners are grouped by host so that each host requires only one SSH connection.
// All host groups are restarted concurrently, reducing wall-clock time from
// O(N_hosts × SSH_latency) to O(SSH_latency) for multi-host configurations.
func Restart(w io.Writer, cfg *config.Config, mgr *runner.Manager, filterHost, filterRepo string, nameArgs []string) error {
	runners, err := resolveAndFilter(w, cfg, filterHost, filterRepo, nameArgs)
	if err != nil {
		return err
	}
	return runPerHostParallel(w, cfg, runners, func(w io.Writer, h *host.Host, rc config.RunnerConfig) error {
		fmt.Fprintf(w, "Restarting %s on %s...\n", rc.Name, rc.Host)
		_ = mgr.Stop(h, rc)
		return mgr.Start(h, rc)
	})
}

// partitionRebuildTargets splits runners into container-mode targets vs native rows (skipped by rebuild).
func partitionRebuildTargets(runners []config.RunnerConfig) (container []config.RunnerConfig, skipped []config.RunnerConfig) {
	for _, rc := range runners {
		if rc.IsContainerMode() {
			container = append(container, rc)
		} else {
			skipped = append(skipped, rc)
		}
	}
	return container, skipped
}

// RebuildImage rebuilds the container runner Docker image for container-mode
// runners (agentic or not), recreates the containers (preserving state), and
// starts them. Native-mode runners in the selection are skipped (logged); only
// container-mode runners are rebuilt.
func RebuildImage(w io.Writer, cfg *config.Config, mgr *runner.Manager, filterHost, filterRepo string, nameArgs []string) error {
	runners, err := resolveAndFilter(w, cfg, filterHost, filterRepo, nameArgs)
	if err != nil {
		return err
	}
	containerRunners, skipped := partitionRebuildTargets(runners)
	for _, rc := range skipped {
		fmt.Fprintf(w, "Skipping %s (runner_mode: native); gh sr rebuild applies only to runner_mode: container\n", rc.Name)
	}
	if len(containerRunners) == 0 {
		fmt.Fprintln(w, "No container-mode runners to rebuild.")
		return nil
	}
	cacheSet := cacheSettings(cfg)
	registrySet := registrySettings(cfg)
	err = runPerHostParallel(w, cfg, containerRunners, func(w io.Writer, h *host.Host, rc config.RunnerConfig) error {
		// Every runner here is container-mode (partitionRebuildTargets
		// filtered the list), so the guard inside
		// ensureContainerServices is a no-op here.
		if err := ensureContainerServices(w, h, rc, cacheSet, registrySet); err != nil {
			return err
		}
		fmt.Fprintf(w, "Rebuilding image for %s on %s...\n", rc.Name, rc.Host)
		return mgr.RebuildImage(h, rc)
	})
	if err != nil {
		return err
	}
	// Rebuild recreated every container — the inner image stores are empty
	// again. Prefetch repopulates them from one host-side pull per image
	// (no-op without registry_mirror.prefetch entries).
	return syncPrefetchAfterStart(w, cfg, containerRunners)
}

// Update removes, sets up, and starts runners again.
//
// Runners are grouped by host so that each host requires only one SSH connection.
// All host groups are updated concurrently, reducing wall-clock time from
// O(N_hosts × SSH_latency) to O(SSH_latency) for multi-host configurations.
func Update(w io.Writer, cfg *config.Config, mgr *runner.Manager, filterHost, filterRepo string, nameArgs []string) error {
	runners, err := resolveAndFilter(w, cfg, filterHost, filterRepo, nameArgs)
	if err != nil {
		return err
	}
	cacheSet := cacheSettings(cfg)
	registrySet := registrySettings(cfg)
	if err := runPerHostParallel(w, cfg, runners, func(w io.Writer, h *host.Host, rc config.RunnerConfig) error {
		if err := ensureContainerServices(w, h, rc, cacheSet, registrySet); err != nil {
			return err
		}
		fmt.Fprintf(w, "Updating %s on %s...\n", rc.Name, rc.Host)
		_ = mgr.Remove(h, rc)
		if err := mgr.Setup(h, rc); err != nil {
			return err
		}
		return mgr.Start(h, rc)
	}); err != nil {
		return err
	}
	if err := syncPrefetchAfterStart(w, cfg, runners); err != nil {
		return err
	}

	fmt.Fprintln(w, "\nUpdate complete.")
	return nil
}

// Remove deregisters a runner from GitHub, removes it from the host, and removes it from the local config.
func Remove(w io.Writer, cfg *config.Config, mgr *runner.Manager, filterHost, filterRepo string, nameArgs []string) error {
	runners, err := resolveAndFilter(w, cfg, filterHost, filterRepo, nameArgs)
	if err != nil {
		return err
	}
	if len(runners) == 0 {
		return fmt.Errorf("no runners matching the given filters")
	}

	cfgPath, err := config.ResolveConfigPath("")
	if err != nil {
		return err
	}

	for _, rc := range runners {
		hcfg := cfg.Hosts[rc.Host]
		writeHostBanner(w, fmt.Sprintf("Removing %s from %s", rc.Name, rc.Host), hcfg.Addr)
		if err := removeHost(w, cfg, mgr, cfgPath, rc); err != nil {
			return err
		}
	}

	fmt.Fprintln(w, "\nRemove complete.")
	return nil
}

func removeHost(w io.Writer, cfg *config.Config, mgr *runner.Manager, cfgPath string, rc config.RunnerConfig) error {
	h, err := connectHostFn(rc.Host, cfg.Hosts[rc.Host])
	if err != nil {
		return err
	}
	defer h.Close()

	if err := mgr.Remove(h, rc); err != nil {
		return err
	}

	if err := config.RemoveRunner(cfgPath, rc.Name); err != nil {
		return fmt.Errorf("removing %s from config: %w", rc.Name, err)
	}

	fmt.Fprintf(w, "  %s: removed from host and config\n", rc.Name)
	return nil
}

// CollectStatus gathers runner status rows like gh sr status.
//
// Runners are grouped by host so that each host requires only one SSH connection.
// All host groups are queried concurrently, reducing wall-clock time from
// O(N_hosts × SSH_latency) to O(SSH_latency) for multi-host configurations.
func CollectStatus(w io.Writer, cfg *config.Config, mgr *runner.Manager, filterHost, filterRepo string, nameArgs []string) ([]runner.RunnerStatus, error) {
	// Mirror the Setup/Start/Stop/Remove orchestrators: status needs the same
	// image-revision inputs (CLI version, extra apt packages) as the build, or
	// it computes a "stale" build fingerprint that disagrees with the one
	// stamped on the running image. Without this call ContainerImageExtraApt
	// is nil and every container with `container_runner_image.extra_apt_packages`
	// reports "stale" indefinitely even when the layout actually matches.
	runners, err := resolveAndFilter(w, cfg, filterHost, filterRepo, nameArgs)
	if err != nil {
		return nil, err
	}

	// Group runners by host, preserving original order for deterministic output.
	groups := groupRunnersByHost(runners)

	results := fanOutHosts(w, cfg, groups, func(w io.Writer, h *host.Host, g hostGroup) ([]runner.RunnerStatus, error) {
		var statuses []runner.RunnerStatus
		for _, rc := range g.runners {
			s, err := mgr.Status(h, rc)
			if err != nil {
				return nil, err
			}
			statuses = append(statuses, s...)
		}
		return statuses, nil
	})

	var allStatuses []runner.RunnerStatus
	for i, r := range results {
		if r.ConnectErr != nil {
			// An unreachable host must not abort the sweep: synthesise one
			// "unreachable" row per instance so the TUI still lists them.
			for _, rc := range groups[i].runners {
				for _, name := range rc.InstanceNames() {
					allStatuses = append(allStatuses, runner.RunnerStatus{
						Instance:            name,
						Host:                rc.Host,
						Repo:                rc.DisplayTarget(),
						Mode:                "native",
						Local:               "unreachable",
						ContainerImageBuild: "-",
					})
				}
			}
			continue
		}
		if r.Err != nil {
			return nil, r.Err
		}
		allStatuses = append(allStatuses, r.Val...)
	}

	mgr.EnrichWithGitHubStatus(allStatuses, cfg)
	return allStatuses, nil
}

// Logs returns recent log lines for a runner instance or base name.
func Logs(cfg *config.Config, mgr *runner.Manager, filterHost, target string) (string, error) {
	if err := resolveHostInfo(nil, cfg); err != nil {
		return "", err
	}
	rc, err := cfg.FindRunnerForLogs(target, filterHost)
	if err != nil {
		return "", err
	}
	instance, err := rc.ResolveRunnerInstance(target)
	if err != nil {
		return "", err
	}
	hcfg := cfg.Hosts[rc.Host]
	h, err := connectHostFn(rc.Host, hcfg)
	if err != nil {
		return "", err
	}
	defer h.Close()
	return mgr.Logs(h, *rc, instance)
}

// CleanupOffline removes offline runners via the GitHub API.
func CleanupOffline(w io.Writer, cfg *config.Config, mgr *runner.Manager) (int, error) {
	fmt.Fprintln(w, "Cleaning up offline runners...")
	removed, err := mgr.CleanupOffline(cfg)
	if err != nil {
		return 0, err
	}
	if removed == 0 {
		fmt.Fprintln(w, "No offline runners found.")
	} else {
		fmt.Fprintf(w, "Removed %d offline runner(s).\n", removed)
	}
	return removed, nil
}
