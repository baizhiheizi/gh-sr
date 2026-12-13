package doctor

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/an-lee/gh-sr/internal/config"
	"github.com/an-lee/gh-sr/internal/fanout"
	"github.com/an-lee/gh-sr/internal/host"
	"github.com/an-lee/gh-sr/internal/runner"
)

const (
	sevOK   = "OK"
	sevWarn = "WARN"
	sevFail = "FAIL"
)

// Result aggregates doctor check outcomes for exit code decisions.
type Result struct {
	Fail int
	Warn int
}

// ExitCode returns a process exit code: 1 if any FAIL, or if strict and any WARN.
func ExitCode(res Result, strict bool) int {
	if res.Fail > 0 {
		return 1
	}
	if strict && res.Warn > 0 {
		return 1
	}
	return 0
}

// RunInput carries everything Run needs about the calling process's wiring:
// where the config and env files live, what was loaded from them (Config +
// ConfigErr, the config.LoadFromPath contract), the GitHub client for
// API-backed checks, and the run's scoping flags. Callers assemble it once —
// session.Session.DoctorInput is the production assembler — instead of
// re-listing ten positional parameters per call site.
type RunInput struct {
	ConfigPath string
	EnvPath    string
	Config     *config.Config
	ConfigErr  error
	GitHub     *runner.GitHubClient
	FilterHost string
	FilterRepo string
	Strict     bool
}

// Run prints diagnostics to w. Config and ConfigErr come from config.LoadFromPath
// (or session.Load) after BootstrapEnv. If Config is nil (load error), GitHub and
// host checks are skipped after the configuration section.
func Run(w io.Writer, in RunInput) Result {
	var r Result

	fmt.Fprintln(w, "=== Local environment ===")

	if _, err := os.Stat(in.ConfigPath); err != nil {
		r.failf(w, "local", "config path: %v", err)
	} else {
		printLine(w, sevOK, "local", fmt.Sprintf("config file exists: %s", in.ConfigPath))
	}

	switch _, err := os.Stat(in.EnvPath); {
	case os.IsNotExist(err):
		r.warnf(w, "local", "env file not found: %s (optional)", in.EnvPath)
	case err != nil:
		r.warnf(w, "local", "env file: %v", err)
	default:
		printLine(w, sevOK, "local", fmt.Sprintf("env file present: %s", in.EnvPath))
	}

	needSSH := in.Config == nil
	if in.Config != nil {
		for _, rc := range config.FilterRunners(in.Config, in.FilterHost, in.FilterRepo, nil) {
			hc := in.Config.Hosts[rc.Host]
			if !config.IsLocalAddr(hc.Addr) {
				needSSH = true
				break
			}
		}
	}
	if needSSH {
		if host.HasSSHAuth() {
			printLine(w, sevOK, "local", "SSH client auth available (agent or default ~/.ssh keys)")
		} else {
			r.warnf(w, "local", "no SSH agent (SSH_AUTH_SOCK) or default ~/.ssh keys; required for remote hosts")
		}
	} else {
		printLine(w, sevOK, "local", "only local hosts in scope; SSH client keys not required")
	}

	fmt.Fprintln(w, "\n=== Configuration ===")
	if in.ConfigErr != nil {
		r.failf(w, "config", "%s", in.ConfigErr.Error())
		printSummary(w, r, in.Strict)
		return r
	}
	printLine(w, sevOK, "config", "YAML valid and constraints satisfied")

	runners := config.FilterRunners(in.Config, in.FilterHost, in.FilterRepo, nil)
	if len(runners) == 0 {
		r.warnf(w, "config", "no runners match --host / --repo filters")
		printSummary(w, r, in.Strict)
		return r
	}

	fmt.Fprintln(w, "\n=== GitHub API ===")
	if in.GitHub == nil {
		r.failf(w, "github", "skipped: no GitHub token (run `gh auth login`)")
	} else {
		repos := uniqueStringsBy(runners, func(rc config.RunnerConfig) string { return rc.Repo })
		orgs := uniqueStringsBy(runners, func(rc config.RunnerConfig) string { return rc.Org })

		repoResults := make([]apiResult, len(repos))
		orgResults := make([]apiResult, len(orgs))

		var apiWg sync.WaitGroup
		checkRunnerScope(&apiWg, in.GitHub, "repo", repos, repoResults,
			func(name string, err error) string { return fmt.Sprintf("%s: %v", name, err) },
			func(name string, n int) string { return fmt.Sprintf("%s: list runners OK (%d registered)", name, n) },
		)
		checkRunnerScope(&apiWg, in.GitHub, "org", orgs, orgResults,
			formatOrgAPIError,
			func(name string, n int) string {
				return fmt.Sprintf("org %s: list runners OK (%d registered)", name, n)
			},
		)
		apiWg.Wait()

		printAPIFailures(w, &r, repoResults)
		printAPIFailures(w, &r, orgResults)
	}

	fmt.Fprintln(w, "\n=== Hosts ===")
	hostOrder := uniqueStringsBy(runners, func(rc config.RunnerConfig) string { return rc.Host })

	type hostResult struct {
		buf bytes.Buffer
		r   Result
	}
	// One goroutine per host; each writes into its own buffer, so the results
	// need no synchronisation beyond the fan-out's own ordering.
	hostResults := fanout.Indexed(hostOrder, func(_ int, hostName string) *hostResult {
		hr := &hostResult{}
		hcfg := in.Config.Hosts[hostName]

		h := host.NewHost(hostName, hcfg)
		if err := h.Connect(); err != nil {
			hr.r.failf(&hr.buf, hostName, "connect: %v", err)
			return hr
		}
		if err := ensureDoctorHostOS(h, hcfg.Addr); err != nil {
			hr.r.failf(&hr.buf, hostName, "detect os: %v", err)
			_ = h.Close()
			return hr
		}

		defer h.Close()
		printLine(&hr.buf, sevOK, hostName, fmt.Sprintf("connected (%s)", addrSummary(hcfg.Addr)))
		runHostChecks(&hr.buf, hostName, h, runners, in.Config, &hr.r)
		return hr
	})

	for i := range hostOrder {
		hr := hostResults[i]
		_, _ = io.Copy(w, &hr.buf)
		r.Fail += hr.r.Fail
		r.Warn += hr.r.Warn
	}

	printSummary(w, r, in.Strict)
	return r
}

func printLine(w io.Writer, sev, scope, msg string) {
	fmt.Fprintf(w, "%-5s [%-12s] %s\n", sev, scope, msg)
}

// warnf prints a WARN line for scope and counts it on r; failf is its FAIL
// counterpart. sevf is the runtime-severity variant, for the sites whose
// severity comes from the data rather than from the call site.
//
// Every WARN/FAIL line the doctor emits goes through one of these three, so a
// line and its counter cannot drift apart. The invariant is greppable:
//
//	grep -rn 'printLine(w, sevWar[n]\|printLine(w, sevFai[l]' internal/doctor/
//
// must match only these three helpers. The bracket in the pattern keeps this
// comment from matching itself. OK lines call printLine directly — they are
// not counted.
func (r *Result) warnf(w io.Writer, scope, format string, args ...any) {
	printLine(w, sevWarn, scope, fmt.Sprintf(format, args...))
	r.Warn++
}

func (r *Result) failf(w io.Writer, scope, format string, args ...any) {
	printLine(w, sevFail, scope, fmt.Sprintf(format, args...))
	r.Fail++
}

// sevf prints a line whose severity is decided at runtime and counts it in
// the matching counter. An OK severity prints without counting.
func (r *Result) sevf(w io.Writer, sev, scope, format string, args ...any) {
	printLine(w, sev, scope, fmt.Sprintf(format, args...))
	switch sev {
	case sevFail:
		r.Fail++
	case sevWarn:
		r.Warn++
	}
}

func printSummary(w io.Writer, r Result, strict bool) {
	fmt.Fprintln(w, "\n--- Summary ---")
	fmt.Fprintf(w, "%d failed, %d warnings", r.Fail, r.Warn)
	if strict {
		fmt.Fprint(w, " (strict: warnings fail the run)")
	}
	fmt.Fprintln(w)
}

func addrSummary(addr string) string {
	if config.IsLocalAddr(addr) {
		return "local"
	}
	return "ssh " + addr
}

// ensureDoctorHostOS sets h.OS when empty: local hosts use runtime.GOOS; remote hosts use DetectOS over the existing connection.
func ensureDoctorHostOS(h *host.Host, addr string) error {
	if h.OS != "" {
		return nil
	}
	if config.IsLocalAddr(addr) {
		h.OS = runtime.GOOS
		return nil
	}
	detected, err := host.DetectOS(h)
	if err != nil {
		return err
	}
	h.OS = detected
	return nil
}

// uniqueStringsBy returns a sorted, deduplicated list of the strings produced
// by applying key to each runner. Empty keys are skipped so callers don't
// need a guard for the absent-Repo / absent-Org case.
func uniqueStringsBy(runners []config.RunnerConfig, key func(config.RunnerConfig) string) []string {
	seen := make(map[string]struct{})
	for _, rc := range runners {
		k := key(rc)
		if k == "" {
			continue
		}
		seen[k] = struct{}{}
	}
	out := make([]string, 0, len(seen))
	for v := range seen {
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}

// formatOrgAPIError formats a GitHub org runner API failure with a permission
// hint when the error looks like missing org admin access.
func formatOrgAPIError(org string, err error) string {
	msg := fmt.Sprintf("org %s: %v", org, err)
	if err == nil {
		return msg
	}
	lower := strings.ToLower(err.Error())
	if strings.Contains(lower, "http 403") || strings.Contains(lower, "permission") || strings.Contains(lower, "forbidden") {
		msg += " (org-level runners require org owner access or admin:org scope — run `gh auth login` with sufficient org permissions)"
	}
	return msg
}

// apiResult is one (severity, message) pair produced by the GitHub-API
// section of Run. Shared by the repo and org checks so both can flow through
// the same waitgroup / print / counter-update plumbing.
type apiResult struct {
	sev string
	msg string
}

// checkRunnerScope runs gh.ListRunnersScoped in parallel for each name in
// names and fills results[i] with the (sev, msg) pair produced by errMsg /
// okMsg. The caller owns the WaitGroup so it can fan both the repo and org
// scopes out on the same wg before waiting once. errMsg and okMsg are passed
// per scope because the repo and org surfaces use different wording (plain
// "name: err" vs formatOrgAPIError; no prefix vs "org " prefix).
func checkRunnerScope(wg *sync.WaitGroup, gh *runner.GitHubClient, scope string, names []string, results []apiResult, errMsg func(string, error) string, okMsg func(string, int) string) {
	for i, name := range names {
		wg.Add(1)
		go func(idx int, name string) {
			defer wg.Done()
			list, err := gh.ListRunnersScoped(scope, name)
			if err != nil {
				results[idx] = apiResult{sevFail, errMsg(name, err)}
			} else {
				results[idx] = apiResult{sevOK, okMsg(name, len(list))}
			}
		}(i, name)
	}
}

// printAPIFailures writes each apiResult to w as a `github` line and bumps
// r.Fail for every FAIL entry. Used for both the repo and org slices in Run
// so the print + counter-update lives in one place.
func printAPIFailures(w io.Writer, r *Result, results []apiResult) {
	for _, res := range results {
		r.sevf(w, res.sev, "github", "%s", res.msg)
	}
}

// installTargetsForHost lists (instanceName, runnerConfigName) pairs for
// runners on hostName that satisfy predicate.
func installTargetsForHost(runners []config.RunnerConfig, hostName string, predicate func(*config.RunnerConfig) bool) [][2]string {
	var out [][2]string
	for i := range runners {
		rc := &runners[i]
		if rc.Host != hostName || !predicate(rc) {
			continue
		}
		for _, inst := range rc.InstanceNames() {
			out = append(out, [2]string{inst, rc.Name})
		}
	}
	return out
}

// runnersForHost returns filtered runners assigned to hostName.
func runnersForHost(runners []config.RunnerConfig, hostName string) []config.RunnerConfig {
	var out []config.RunnerConfig
	for _, rc := range runners {
		if rc.Host == hostName {
			out = append(out, rc)
		}
	}
	return out
}

// runHostChecks runs the native doctor checks for hostName using the
// already-filtered runners slice (respects --host / --repo filters).
func runHostChecks(w io.Writer, hostName string, h *host.Host, runners []config.RunnerConfig, cfg *config.Config, r *Result) {
	hostRunners := runnersForHost(runners, hostName)
	if h.OS == "linux" {
		checkHostDNS(w, hostName, h, r)
	}
	checkNative(w, hostName, h, r)
	checkNativeRunnerInstall(w, hostName, h, runners, r)
	if h.OS == "linux" {
		checkLinuxSudo(w, hostName, h, r)
	}
	for _, rc := range hostRunners {
		if rc.PrivateLoopback {
			if err := runner.CheckPrivateLoopback(h); err != nil {
				r.failf(w, hostName, "%v; run: gh sr setup %s", err, rc.Name)
			} else {
				printLine(w, sevOK, hostName, "native: private loopback available")
			}
			break
		}
	}
	checkCapacity(w, hostName, h, hostRunners, cfg, r)
	if h.OS == "linux" || h.OS == "darwin" || h.OS == "windows" {
		checkOrphanRunners(w, hostName, h, runners, r)
	}
	checkRunnerDiskUsage(w, hostName, h, runners, r)
}

// checkCapacity reports the host's slot posture: summed runner counts
// against the probed core count. It warns only on gross oversubscription
// (>2 slots per core) — jobs often block on I/O or network, so 1:1 is not a
// requirement — and otherwise records the posture as an OK row so a future
// overload investigation starts from the numbers.
func checkCapacity(w io.Writer, hostName string, h *host.Host, hostRunners []config.RunnerConfig, cfg *config.Config, r *Result) {
	slots := 0
	for _, rc := range hostRunners {
		cnt := rc.Count
		if cnt < 1 {
			cnt = 1
		}
		slots += cnt
	}
	budget := ""
	if cfg != nil {
		capCfg := cfg.Hosts[hostName].Capacity
		if capCfg.MaxSlots > 0 {
			budget = fmt.Sprintf(", max_slots=%d", capCfg.MaxSlots)
		}
		if capCfg.CPUBudgetPercent > 0 {
			budget += fmt.Sprintf(", cpu_budget=%d%%", capCfg.CPUBudgetPercent)
		}
	}
	if h.OS != "linux" {
		printLine(w, sevOK, hostName, fmt.Sprintf("capacity: %d slot(s)%s", slots, budget))
		return
	}
	out, err := h.Run(`nproc 2>/dev/null; awk '/^MemTotal:/{print $2}' /proc/meminfo 2>/dev/null`)
	if err != nil {
		printLine(w, sevOK, hostName, fmt.Sprintf("capacity: %d slot(s)%s (host size probe failed)", slots, budget))
		return
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	cores, cerr := strconv.Atoi(strings.TrimSpace(lines[0]))
	if cerr != nil || cores < 1 {
		printLine(w, sevOK, hostName, fmt.Sprintf("capacity: %d slot(s)%s", slots, budget))
		return
	}
	memGiB := 0.0
	if len(lines) > 1 {
		if kb, perr := strconv.ParseFloat(strings.TrimSpace(lines[1]), 64); perr == nil {
			memGiB = kb / 1024 / 1024
		}
	}
	if slots > 2*cores {
		r.warnf(w, hostName, "capacity: %d slot(s) on a %d-core host is grossly oversubscribed (>2 slots/core); jobs will contend for CPU and memory — reduce count values or split projects across hosts", slots, cores)
		return
	}
	printLine(w, sevOK, hostName, fmt.Sprintf("capacity: %d slot(s) on %d core(s), %.0f GiB RAM%s", slots, cores, memGiB, budget))
}

// checkHostDNS probes host-side resolution of api.github.com on a Linux host.
//
// A host whose stub resolver is wedged (systemd-resolved accepting connections
// but never answering, a stale dnsmasq, a blackholed upstream) passes every
// other doctor row: runner directories exist, docker is healthy, the published
// cache/registry ports answer on their IP literals. It only surfaces
// downstream as "missing .runner" on the runners registered from that host —
// container entrypoints fail `config.sh` on the resolve and crash-loop while
// the host-side rows stay green — which sends remediation at `gh sr setup`
// instead of at the resolver that is actually broken.
//
// getent is wrapped in `timeout`: a wedged resolver does not answer, it hangs,
// and an unbounded probe would stall the whole doctor run behind the SSH
// session rather than reporting a row.
func checkHostDNS(w io.Writer, hostName string, h *host.Host, r *Result) {
	out, err := h.Run(`r=$(timeout 5 getent hosts api.github.com 2>/dev/null); [ -n "$r" ] && echo ok || echo noresolve`)
	if err != nil {
		r.warnf(w, hostName, "dns: could not check name resolution: %v", err)
		return
	}
	switch strings.TrimSpace(out) {
	case "ok":
		printLine(w, sevOK, hostName, "dns: resolves api.github.com")
	default:
		r.failf(w, hostName, "dns: host cannot resolve api.github.com; runner registration and job-time network access will fail until the host resolver is fixed (e.g. sudo systemctl restart systemd-resolved), then re-run: gh sr setup")
	}
}

func checkNativeRunnerInstall(w io.Writer, hostName string, h *host.Host, runners []config.RunnerConfig, r *Result) {
	for _, pair := range installTargetsForHost(runners, hostName, func(rc *config.RunnerConfig) bool { return true }) {
		inst, runnerName := pair[0], pair[1]
		dir := h.RunnerDir(inst)
		ok, err := runner.NativeRunnerConfigPresent(h, inst)
		if err != nil {
			r.failf(w, hostName, "native: instance %s: %v", inst, err)
			continue
		}
		if !ok {
			r.failf(w, hostName, "native: instance %s not installed (missing .runner under %s); run: gh sr setup %s", inst, dir, runnerName)
			continue
		}
		printLine(w, sevOK, hostName, fmt.Sprintf("native: instance %s installed", inst))
	}
}

// checkShellOK runs cmd on h and reports whether trimmed stdout equals want.
// On success it prints okMsg with sevOK; on failure it prints failMsg with
// sevFail (including the underlying err in parentheses), increments r.Fail,
// and returns false. Used by checkNative to collapse the repeated
// run+trim+check idiom across the linux and darwin branches.
func checkShellOK(w io.Writer, hostName string, h *host.Host, r *Result, cmd, want, okMsg, failMsg string) bool {
	out, err := h.Run(cmd)
	out = strings.TrimSpace(out)
	if err != nil || out != want {
		r.failf(w, hostName, "%s (%v)", failMsg, err)
		return false
	}
	printLine(w, sevOK, hostName, okMsg)
	return true
}

func checkNative(w io.Writer, hostName string, h *host.Host, r *Result) {
	switch h.OS {
	case "linux":
		checkShellOK(w, hostName, h, r,
			`if command -v curl >/dev/null 2>&1 && command -v tar >/dev/null 2>&1; then echo ok; else echo missing; fi`,
			"ok",
			"native: curl and tar present",
			"native: need curl and tar on PATH")
	case "darwin":
		checkShellOK(w, hostName, h, r,
			`command -v curl >/dev/null 2>&1 && echo ok || echo missing`,
			"ok",
			"native: curl present",
			"native: need curl")
	case "windows":
		out, err := h.RunShell(`$PSVersionTable.PSVersion.ToString()`)
		out = strings.TrimSpace(out)
		if err != nil || out == "" {
			r.failf(w, hostName, "native: PowerShell check failed (%v)", err)
			return
		}
		printLine(w, sevOK, hostName, fmt.Sprintf("native: PowerShell %s", out))
	default:
		r.warnf(w, hostName, "native: unknown os %q", h.OS)
	}
}

// linuxSudoUIDErrToken marks a failed `id -u` in the folded probe's output.
const linuxSudoUIDErrToken = "uiderr"

// linuxSudoProbeScript folds the uid gate and the sudo probe into one SSH
// round trip: separately they cost two remote invocations for information one
// remote shell can produce in a single pass.
//
// It writes exactly one token on stdout:
//
//	"root"   — the remote user is root, so no sudo probe is needed
//	"ok"     — non-root with passwordless sudo
//	"no"     — non-root without passwordless sudo
//	"uiderr" — `id -u` itself failed; the rest of the line is id's stderr
//
// The uiderr token keeps the pre-fold diagnostic. The two-probe code ran
// `id -u` on its own, so a failing id (exit 127 when id is not on PATH, exit
// 1 when the SSH account has no passwd entry) surfaced as "could not check
// uid" and the sudo probe never ran. Folding the probes into one script
// would otherwise swallow that failure — `$( )` discards the command's exit
// status — and report the misleading "passwordless sudo not available" for a
// host whose real problem is an unresolvable account.
const linuxSudoProbeScript = `u=$(id -u 2>&1) || { echo "uiderr $u"; exit 0; }; [ "$u" = "0" ] && echo root || { sudo -n true 2>/dev/null && echo ok || echo no; }`

// checkLinuxSudo runs the folded uid+sudo probe (linuxSudoProbeScript) and
// maps its tokens back to the two-probe contract this replaced: "root"
// returns silently, "ok"/"no" map to the OK/WARN lines, "uiderr" maps to
// the uid-check failure, and a transport error still reports the uid-check
// failure rather than a misleading missing-sudo warning.
func checkLinuxSudo(w io.Writer, hostName string, h *host.Host, r *Result) {
	out, err := h.Run(linuxSudoProbeScript)
	out = strings.TrimSpace(out)
	switch {
	case err != nil:
		r.warnf(w, hostName, "linux: could not check uid: %v", err)
	case strings.HasPrefix(out, linuxSudoUIDErrToken):
		r.warnf(w, hostName, "linux: could not check uid: %s", uidErrDetail(out))
	case out == "root":
		return
	case out != "ok":
		r.warnf(w, hostName, "linux: passwordless sudo not available; gh sr setup/update may fail for package installs")
	default:
		printLine(w, sevOK, hostName, "linux: non-root user has passwordless sudo")
	}
}

// uidErrDetail extracts id's own error text from the folded probe's
// "uiderr <detail>" output. id writes one line of stderr, but a shell
// "command not found" line carries its own prefix; only the first line is
// reported so the warning stays a single line.
func uidErrDetail(out string) string {
	detail := strings.TrimSpace(strings.TrimPrefix(out, linuxSudoUIDErrToken))
	if i := strings.IndexByte(detail, '\n'); i >= 0 {
		detail = strings.TrimSpace(detail[:i])
	}
	if detail == "" {
		return "id -u failed on the remote host"
	}
	return detail
}

func checkOrphanRunners(w io.Writer, hostName string, h *host.Host, runners []config.RunnerConfig, r *Result) {
	configured := runner.ConfiguredInstanceSet(runners, hostName)
	orphans, err := runner.OrphanInstances(h, configured)
	if err != nil {
		r.warnf(w, hostName, "orphan runners: list: %v", err)
		return
	}
	if len(orphans) == 0 {
		return
	}
	r.warnf(w, hostName, "orphan runners: %d instance(s) not in runners.yml (%s); run: gh sr service cleanup", len(orphans), strings.Join(orphans, ", "))
}

func checkRunnerDiskUsage(w io.Writer, hostName string, h *host.Host, runners []config.RunnerConfig, r *Result) {
	threshold := runner.DiskWarnThresholdBytes()
	inv := runner.HostInventoryFor(h, runners, hostName, true)
	if inv.ListErr != nil {
		// Degradation policy: still report the configured instances, but say
		// why the on-disk half (and any orphans) is missing instead of
		// silently dropping them.
		r.warnf(w, hostName, "disk: could not list on-disk runner directories: %v", inv.ListErr)
	}
	instances := inv.Names()
	rcByInstance := inv.ConfigByInstance()

	// One batched SSH round-trip per host replaces the prior per-instance
	// MeasureDiskUsage loop (N+1 fold; matches the win-class of PRs
	// #358/#361/#372/#380/#379).
	entries := runner.MeasureDiskUsageBatch(h, hostName, instances, rcByInstance)
	for _, inst := range instances {
		entry := entries[inst]
		if entry.Err != nil {
			r.warnf(w, hostName, "disk: instance %s: %v", inst, entry.Err)
			continue
		}
		if entry.TotalBytes >= threshold {
			label := inst
			if entry.Orphan {
				label = inst + " (orphan)"
			}
			r.warnf(w, hostName, "disk: instance %s uses %s under %s; run: gh sr disk prune --yes", label, runner.FormatBytesHuman(entry.TotalBytes), entry.Path)
		}
		if entry.NoDataCowKnown && !entry.NoDataCow {
			r.warnf(w, hostName, "disk: instance %s is on btrfs without nodatacow; fsync-heavy writes under CI load pay COW + compression on every fsync; run: chattr +C %s (new instances get it automatically)", inst, entry.Path)
		}
	}
}
