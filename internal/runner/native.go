package runner

import (
	"fmt"
	"strings"
	"time"

	"github.com/an-lee/gh-sr/internal/autostart"
	"github.com/an-lee/gh-sr/internal/config"
	"github.com/an-lee/gh-sr/internal/host"
	"github.com/an-lee/gh-sr/internal/hostshell"
)

// NativeRunnerConfigPresent reports whether the remote instance directory contains
// a fully-configured runner: the directory exists, run.sh/run.cmd is present, and .runner exists.
// This prevents EnsureSetup from skipping setup when only the .runner file exists but
// the runner binaries (run.sh) or directory are missing.
func NativeRunnerConfigPresent(h *host.Host, instanceName string) (bool, error) {
	dir := h.RunnerDir(instanceName)
	if h.OS == "windows" {
		out, err := h.RunShell(fmt.Sprintf(
			"%s; if ((Test-Path $runnerDir -PathType Container) -and (Test-Path (Join-Path $runnerDir 'run.cmd')) -and (Test-Path (Join-Path $runnerDir '.runner'))) { Write-Output 'yes' } else { Write-Output 'no' }",
			windowsRunnerDirAssignment(h, instanceName),
		))
		if err != nil {
			return false, err
		}
		return strings.TrimSpace(out) == "yes", nil
	}
	// dir is "$HOME/.gh-sr/runners/<instance>": the $HOME prefix is a literal
	// shell variable the remote sh expands. Do NOT PosixSingleQuote it (that
	// would freeze "$HOME" as a literal and break the probe); the instance-name
	// segment is already sanitized by SanitizeInstance, so passing it raw
	// matches the long-standing convention.
	return hostshell.RemoteBoolCheck(h, "test -d "+dir+" && test -f "+dir+"/run.sh && test -f "+dir+"/.runner")
}

// linuxSvcAndAutostartProbe runs a single SSH round-trip on Linux that returns
// whether svc.sh is deployed in the runner directory and the autostart kind
// for the instance. It replaces the previous pattern of running a svc.sh
// probe followed by `autostart.Detect(h, name)` (two separate SSH round-trips
// per instance) on the Start / Stop / removeNativeServices hot paths. Same
// win-class as orphanLinuxPlanProbe (PR #358), the systemd probe consolidation
// in autostart.Detect (PR #285), and the per-instance container presence
// one-shot (PR #350).
//
// Markers emitted by the shell on separate lines:
//
//	S - $DIR/svc.sh is present
//	U - user-level systemd unit is installed ($HOME/.config/systemd/user/...service)
//	Y - system-level systemd unit is installed (/etc/systemd/system/...service)
//
// The markers are independent: an instance with both svc.sh and a user unit
// emits both S and U. The Go-side parser maps the markers back to the
// (bool, Kind) tuple the call sites expect.
//
// On Windows and macOS, where svc.sh is never used, the helper delegates to
// autostart.Detect only (one SSH round-trip, same as before).
func linuxSvcAndAutostartProbe(h *host.Host, instanceName string) (svcSh bool, kind autostart.Kind, err error) {
	if h.OS != "linux" {
		k, derr := autostart.Detect(h, instanceName)
		return false, k, derr
	}
	result, err := linuxInstanceProbe(h, instanceName, false)
	return result.svcSh, result.kind, err
}

// posixSingleQuote and writeRemoteBytes were moved to internal/hostshell.
// Call sites use hostshell.PosixSingleQuote and hostshell.WriteRemoteBytes directly.

// RunnerArchiveURL returns the official GitHub Actions runner release archive
// URL for the given runner version, Go OS ("linux", "darwin", "windows"), and
// Go or GitHub arch ("amd64"/"x64", "arm64").
func RunnerArchiveURL(version, goOS, arch string) string {
	return runnerTarballURL(version, goOS, archForGitHub(arch))
}

// ArchForGitHub converts a Go GOARCH value to the GitHub Actions runner arch
// naming ("amd64" -> "x64", "arm64" -> "arm64").
func ArchForGitHub(arch string) string {
	return archForGitHub(arch)
}

func runnerTarballURL(version, osName, arch string) string {
	switch osName {
	case "darwin":
		return fmt.Sprintf(
			"https://github.com/actions/runner/releases/download/v%s/actions-runner-osx-%s-%s.tar.gz",
			version, arch, version,
		)
	case "linux":
		return fmt.Sprintf(
			"https://github.com/actions/runner/releases/download/v%s/actions-runner-linux-%s-%s.tar.gz",
			version, arch, version,
		)
	case "windows":
		a := arch
		if a == "amd64" {
			a = "x64"
		}
		return fmt.Sprintf(
			"https://github.com/actions/runner/releases/download/v%s/actions-runner-win-%s-%s.zip",
			version, a, version,
		)
	}
	return ""
}

func archForGitHub(arch string) string {
	switch arch {
	case "amd64":
		return "x64"
	case "arm64":
		return "arm64"
	}
	return arch
}

// powerShellSingleQuoted was moved to internal/hostshell.
// Call sites use hostshell.PowerShellSingleQuote directly.

// windowsRunnerDirAssignment returns the PowerShell snippet that assigns
// $runnerDir to the per-instance runner directory on Windows.
// The variable name is fixed: every Windows script in this package expects
// $runnerDir, so the helper has no second-variable form.
func windowsRunnerDirAssignment(h *host.Host, instanceName string) string {
	return "$runnerDir = " + h.RunnerDirPS(instanceName)
}

// The .runner_pid / runner.log file names are the contract between the
// native Windows scripts (start, stop, status, stale probe, logs): the
// start script writes the PID file the other four read. These statements
// are stated once here instead of being repeated across five script
// builders, so a rename or quoting fix is one edit.
const (
	windowsPidFileAssignment = "$pidFile = Join-Path $runnerDir '.runner_pid'"
	windowsLogFileAssignment = "$logFile = Join-Path $runnerDir 'runner.log'"
)

func windowsNativeInstallScript(h *host.Host, instanceName, version, url string) string {
	zipName := fmt.Sprintf("actions-runner-%s.zip", version)
	return strings.Join([]string{
		windowsRunnerDirAssignment(h, instanceName),
		"New-Item -ItemType Directory -Force -Path $runnerDir | Out-Null",
		fmt.Sprintf("$zip = Join-Path %s %s", h.TempDirPS(), hostshell.PowerShellSingleQuote(zipName)),
		"[Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12",
		fmt.Sprintf("if (-not (Test-Path $zip)) { Invoke-WebRequest -Uri %s -OutFile $zip }", hostshell.PowerShellSingleQuote(url)),
		fmt.Sprintf("try { Expand-Archive -Path $zip -DestinationPath $runnerDir -Force } catch { Remove-Item -Force $zip -EA SilentlyContinue; Invoke-WebRequest -Uri %s -OutFile $zip; Expand-Archive -Path $zip -DestinationPath $runnerDir -Force }", hostshell.PowerShellSingleQuote(url)),
	}, "; ")
}

func windowsNativeConfigScript(h *host.Host, rc config.RunnerConfig, instanceName, regToken string, instanceIndex int) string {
	labels := strings.Join(rc.EffectiveLabelsForInstance(h.OS, h.Arch, instanceIndex), ",")
	cmd := fmt.Sprintf(
		"& .\\config.cmd --unattended --url %s --token %s --name %s --labels %s --work '_work' --replace",
		hostshell.PowerShellSingleQuote(rc.GitHubRegistrationURL()),
		hostshell.PowerShellSingleQuote(regToken),
		hostshell.PowerShellSingleQuote(instanceName),
		hostshell.PowerShellSingleQuote(labels),
	)
	if rc.Group != "" {
		cmd += fmt.Sprintf(" --runnergroup %s", hostshell.PowerShellSingleQuote(rc.Group))
	}
	if rc.Ephemeral {
		cmd += " --ephemeral"
	}
	return strings.Join([]string{
		windowsRunnerDirAssignment(h, instanceName),
		"Set-Location -Path $runnerDir",
		cmd,
	}, "; ")
}

// nativeShellConfigScript is the POSIX (sh/bash) sibling of
// windowsNativeConfigScript. It returns a single-line `cd <dir> && ./config.sh ...`
// command string ready for h.Run. The flag set mirrors windowsNativeConfigScript
// (--unattended --url --token --name --labels --work '_work' --replace, plus
// --runnergroup when set and --ephemeral when ephemeral). The only cross-OS
// differences are quoting (`'%s'` vs hostshell.PowerShellSingleQuote) and the
// executable prefix (`./config.sh` vs `.\\config.cmd`).
//
// See issue #313 — this is option 3 (mirror the Windows helper) from the
// detector's recommendations. Option 1 (extract registrationFlags(rc) and
// share the flag list) is a follow-up once this helper exists.
func nativeShellConfigScript(h *host.Host, rc config.RunnerConfig, instanceName, regToken string, instanceIndex int) string {
	labels := strings.Join(rc.EffectiveLabelsForInstance(h.OS, h.Arch, instanceIndex), ",")
	dir := h.RunnerDir(instanceName)
	cmd := fmt.Sprintf(
		"cd %s && ./config.sh --unattended --url '%s' --token '%s' --name '%s' --labels '%s' --work '_work' --replace",
		dir, rc.GitHubRegistrationURL(), regToken, instanceName, labels,
	)
	if rc.Group != "" {
		cmd += fmt.Sprintf(" --runnergroup '%s'", rc.Group)
	}
	if rc.Ephemeral {
		cmd += " --ephemeral"
	}
	return cmd
}

// staleRegistrationMsg is the substring the Actions runner writes to its log when the
// server-side registration has been deleted (auto-pruned after inactivity).
const staleRegistrationMsg = "runner registration has been deleted from the server"

// staleRegistrationWarmup is the time the post-start probe waits for the runner
// process to either stay alive (healthy) or exit, before it greps runner.log for the
// stale-registration message. Centralised so a future tuning change is one line, not
// a search-and-replace across the Windows and POSIX probe snippets.
const staleRegistrationWarmup = 5 * time.Second

// staleRegistrationScript returns a single-line shell snippet (PowerShell on Windows,
// POSIX sh on Linux/macOS) that waits staleRegistrationWarmup, then reports whether
// the runner's registration has been auto-pruned on the GitHub side. The snippet
// writes "stale" to stdout if the runner process exited AND runner.log contains
// staleRegistrationMsg, otherwise "ok". Callers compare stdout to "stale" to decide
// whether to re-configure.
//
// Co-locating both OS shapes in one helper means a future change to the detection
// rule (different sleep, different log-line pattern, different "alive" check) is one
// edit instead of a two-edit hazard across OSes.
func staleRegistrationScript(h *host.Host, instanceName string) string {
	if h.OS == "windows" {
		return fmt.Sprintf(
			"%s; %s; %s; Start-Sleep -Seconds %d; "+
				"$pid = Get-Content $pidFile -EA SilentlyContinue; "+
				"$alive = $false; if ($pid) { try { Get-Process -Id $pid -EA Stop | Out-Null; $alive = $true } catch {} }; "+
				"if ($alive) { Write-Host 'ok' } "+
				"elseif ((Test-Path $logFile) -and (Select-String -Path $logFile -Pattern %s -Quiet)) { Write-Host 'stale' } "+
				"else { Write-Host 'ok' }",
			windowsRunnerDirAssignment(h, instanceName),
			windowsPidFileAssignment,
			windowsLogFileAssignment,
			int(staleRegistrationWarmup.Seconds()),
			hostshell.PowerShellSingleQuote(staleRegistrationMsg),
		)
	}
	dir := h.RunnerDir(instanceName)
	return fmt.Sprintf(
		`sleep %d && cd %s && pid=$(cat .runner_pid 2>/dev/null) && `+
			`if [ -n "$pid" ] && kill -0 "$pid" 2>/dev/null; then echo ok; `+
			`elif grep -q %q runner.log 2>/dev/null; then echo stale; `+
			`else echo ok; fi`,
		int(staleRegistrationWarmup.Seconds()),
		dir, staleRegistrationMsg,
	)
}

func windowsNativeStartScript(h *host.Host, instanceName string) string {
	// Win32-OpenSSH tears down the session job on disconnect, killing Start-Process children.
	// Win32_Process.Create starts outside that job so the listener survives after gh sr closes SSH.
	// ShowWindow=0 sets STARTF_USESHOWWINDOW + wShowWindow=SW_HIDE so no visible conhost window
	// pops up. CREATE_NO_WINDOW (0x08000000) cannot be set here: WMI's Win32_Process.Create
	// validates CreateFlags against a small allow-list and rejects 0x08000000 with
	// ERROR_INVALID_PARAMETER (21), which fails the whole start with no fallback.
	parts := []string{
		windowsRunnerDirAssignment(h, instanceName),
		windowsPidFileAssignment,
		windowsLogFileAssignment,
		`if (Test-Path $pidFile) { $existingPid = Get-Content $pidFile; try { Get-Process -Id $existingPid -EA Stop | Out-Null; Write-Host 'already running'; exit 0 } catch {} }`,
		`$cmdArg = 'cd /d "' + $runnerDir + '" && run.cmd > "' + $logFile + '" 2>&1'`,
		`$fullLine = 'cmd.exe /c ' + $cmdArg`,
		`$si = New-CimInstance -CimClass (Get-CimClass -ClassName Win32_ProcessStartup) -Property @{ShowWindow=0} -ClientOnly`,
		`$cim = Invoke-CimMethod -ClassName Win32_Process -MethodName Create -Arguments @{ CommandLine = $fullLine; CurrentDirectory = $runnerDir; ProcessStartupInformation = $si }`,
		`if ($cim.ReturnValue -ne 0) { Write-Host ('Win32_Process.Create failed: ' + $cim.ReturnValue); exit 1 }`,
		`$cim.ProcessId | Out-File -FilePath $pidFile -NoNewline`,
		`Write-Host ('started PID ' + $cim.ProcessId)`,
	}
	return strings.Join(parts, "; ")
}

// windowsDeleteRunnerConfig removes the .runner file so setupNative will re-configure.
func windowsDeleteRunnerConfig(h *host.Host, instanceName string) string {
	return fmt.Sprintf(
		"%s; Remove-Item -Force (Join-Path $runnerDir '.runner') -EA SilentlyContinue; "+
			"Remove-Item -Force (Join-Path $runnerDir '.credentials') -EA SilentlyContinue; "+
			"Remove-Item -Force (Join-Path $runnerDir '.credentials_rsaparams') -EA SilentlyContinue",
		windowsRunnerDirAssignment(h, instanceName),
	)
}

// posixHomeDir resolves the remote user's home directory on a POSIX host.
// Callers that PosixSingleQuote a path must use this absolute prefix, never
// h.RunnerDir's literal "$HOME/..." form: single-quoting that freezes $HOME
// as a literal directory name and silently no-ops (issue #727).
func posixHomeDir(h *host.Host) (string, error) {
	out, err := h.Run(`printf %s "$HOME"`)
	if err != nil {
		return "", err
	}
	home := strings.TrimSpace(out)
	if home == "" {
		return "", fmt.Errorf("empty $HOME")
	}
	return home, nil
}

// posixAbsRunnerDir returns the absolute runner directory for instanceName
// on a POSIX host, for use in PosixSingleQuoted commands (rm -rf, test -e,
// remote file writes). instanceName must be a single path segment: a name
// containing a separator would escape the runners directory.
func posixAbsRunnerDir(h *host.Host, instanceName string) (string, error) {
	if instanceName == "" || strings.ContainsAny(instanceName, "/\\\x00") {
		return "", fmt.Errorf("invalid instance name %q", instanceName)
	}
	home, err := posixHomeDir(h)
	if err != nil {
		return "", err
	}
	// Derive from RunnerDir rather than duplicating its layout, so a base-dir
	// change cannot drift the absolute path away from the $HOME form.
	rel, ok := strings.CutPrefix(h.RunnerDir(instanceName), "$HOME")
	if !ok {
		return "", fmt.Errorf("runner directory for %s is not under $HOME", instanceName)
	}
	return home + rel, nil
}

func (m *Manager) setupNative(h *host.Host, rc config.RunnerConfig) error {
	return m.setupNativeInstances(h, rc, rc.InstanceNames())
}

// setupNativeInstances is setupNative restricted to names (nil/empty = every
// instance). Instance indexes are preserved from the full InstanceNames list
// so per-instance labels stay correct for a subset.
func (m *Manager) setupNativeInstances(h *host.Host, rc config.RunnerConfig, names []string) error {
	if rc.PrivateLoopback {
		if err := ensurePrivateLoopback(h); err != nil {
			return err
		}
	}
	version, err := m.GitHub.GetLatestRunnerVersion()
	if err != nil {
		return err
	}

	if m.NPMRegistry != "" && h.OS != "windows" {
		if _, err := h.Run(fmt.Sprintf("printf 'registry=%s\\n' %s > \"$HOME/.npmrc\"", m.NPMRegistry, hostshell.PosixSingleQuote(m.NPMRegistry))); err != nil {
			fmt.Fprintf(m.out(), "  warning: failed to write ~/.npmrc for npm_registry: %v\n", err)
		}
	}

	ghArch := archForGitHub(h.Arch)
	url := runnerTarballURL(version, h.OS, ghArch)
	if url == "" {
		return fmt.Errorf("unsupported OS/arch: %s/%s", h.OS, h.Arch)
	}

	// Resolve the absolute home once: WriteRemoteBytes single-quotes paths,
	// so a literal "$HOME/..." path would create a literal $HOME directory
	// instead of writing into the runner dir. Shell snippets below keep
	// using dir (unquoted $HOME expands there); file writes use absDir.
	homeDir := ""
	if h.OS != "windows" {
		if homeOut, herr := h.Run(`printf %s "$HOME"`); herr == nil {
			homeDir = strings.TrimSpace(homeOut)
		}
	}
	if rc.PrivateLoopback && homeDir == "" {
		return fmt.Errorf("cannot resolve runner home for private_loopback")
	}
	absRunnerDir := func(name string) string {
		if homeDir == "" {
			return h.RunnerDir(name)
		}
		return homeDir + "/.gh-sr/runners/" + name
	}

	selected := make(map[string]bool, len(names))
	for _, n := range names {
		selected[n] = true
	}
	for i, name := range rc.InstanceNames() {
		if len(names) > 0 && !selected[name] {
			continue
		}
		dir := h.RunnerDir(name)
		absDir := absRunnerDir(name)

		installed, _ := NativeRunnerConfigPresent(h, name)
		if installed {
			if rc.PrivateLoopback {
				if err := configureExistingPrivateLoopback(h, absDir); err != nil {
					return err
				}
			}
			fmt.Fprintf(m.out(), "  %s: already installed, skipping\n", name)
			continue
		}

		fmt.Fprintf(m.out(), "  %s: installing runner v%s...\n", name, version)

		if h.OS == "linux" {
			// Check first, elevate only when actually installing: the hard
			// sudo prelude would abort setup on sudo-less hosts (single-user
			// local machines) even when curl/tar are already present.
			installDepsCmd := `
				if ! command -v curl >/dev/null 2>&1 || ! command -v tar >/dev/null 2>&1; then
` + sudoPrelude() + `
					if command -v apt-get >/dev/null 2>&1; then $SUDO apt-get update && $SUDO apt-get install -y curl tar;
					elif command -v yum >/dev/null 2>&1; then $SUDO yum install -y curl tar;
					elif command -v apk >/dev/null 2>&1; then $SUDO apk add curl tar;
					fi
				fi
			`
			if _, err := h.Run(installDepsCmd); err != nil {
				fmt.Fprintf(m.out(), "  %s: warning: failed to ensure curl/tar are installed: %v\n", name, err)
			}
		}

		if h.OS == "windows" {
			fmt.Fprintf(m.out(), "  %s: downloading runner package...\n", name)
			if _, err := h.RunShell(windowsNativeInstallScript(h, name, version, url)); err != nil {
				return fmt.Errorf("installing runner on Windows: %w", err)
			}
		} else {
			// Per-host tarball cache: the runner package is identical for every
			// instance on this host, so download it once (atomically, via .tmp
			// + mv) and extract from the local copy for each instance.
			cacheDir := "$HOME/.gh-sr/runner-cache"
			cacheFile := fmt.Sprintf("%s/actions-runner-%s-%s-%s.tar.gz", cacheDir, h.OS, ghArch, version)
			fmt.Fprintf(m.out(), "  %s: downloading runner v%s (per-host cache)...\n", name, version)
			// nodatacow on btrfs: the native runner's _work/_temp are the same
			// fsync-heavy checkouts and scratch as the container ones (see
			// hostshell.PosixNoDataCow); the dir is empty here, so everything the
			// runner creates in it inherits the flag.
			if _, err := h.Run(fmt.Sprintf("mkdir -p %s\n%s", dir, hostshell.PosixNoDataCow(dir))); err != nil {
				return fmt.Errorf("creating runner directory: %w", err)
			}
			cmds := fmt.Sprintf(
				"cd %s && cache=\"%s\" && mkdir -p \"%s\" && "+
					"if [ ! -s \"$cache\" ]; then curl -fSL --retry 8 --retry-all-errors --retry-delay 20 --connect-timeout 20 --speed-limit 10240 --speed-time 60 --max-time 1800 -o \"$cache.tmp\" '%s' && mv \"$cache.tmp\" \"$cache\"; fi && "+
					"tar xzf \"$cache\"",
				dir, cacheFile, cacheDir, url,
			)
			if _, err := h.Run(cmds); err != nil {
				return fmt.Errorf("downloading runner: %w", err)
			}
			fmt.Fprintf(m.out(), "  %s: extracting runner...\n", name)
		}

		hostshell.WriteRemoteBytes(h, absDir+"/.runner-version", []byte(version))

		if h.OS == "linux" {
			fmt.Fprintf(m.out(), "  %s: installing runner dependencies...\n", name)
			depsStamp := fmt.Sprintf("$HOME/.gh-sr/runner-cache/.deps-%s-%s-%s.done", h.OS, ghArch, version)
			depsCmd := fmt.Sprintf(
				"cd %s && stamp=\"%s\" && if [ ! -f \"$stamp\" ]; then\n%s\n$SUDO ./bin/installdependencies.sh && mkdir -p \"$(dirname \"$stamp\")\" && touch \"$stamp\"; fi",
				dir, depsStamp, strings.TrimSpace(sudoPrelude()),
			)
			if _, err := h.Run(depsCmd); err != nil {
				fmt.Fprintf(m.out(), "  %s: warning: failed to install runner dependencies: %v\n", name, err)
			}
		}

		regToken, err := m.GitHub.getRegistrationTokenScoped(rc.Scope(), rc.ScopeTarget())
		if err != nil {
			return err
		}

		fmt.Fprintf(m.out(), "  %s: registering runner with GitHub...\n", name)
		if h.OS == "windows" {
			if _, err := h.RunShell(windowsNativeConfigScript(h, rc, name, regToken, i)); err != nil {
				return fmt.Errorf("configuring runner on Windows: %w", err)
			}
		} else {
			if _, err := h.Run(nativeShellConfigScript(h, rc, name, regToken, i)); err != nil {
				return fmt.Errorf("configuring runner: %w", err)
			}
		}

		fmt.Fprintf(m.out(), "  %s: configured\n", name)

		// Deploy svc.sh and runsvc.sh for systemd-based service management on Linux.
		if h.OS == "linux" {
			// Deploy svc.sh to the runner directory
			if err := hostshell.WriteRemoteBytes(h, absDir+"/svc.sh", []byte(svcShContent)); err != nil {
				fmt.Fprintf(m.out(), "  %s: warning: failed to deploy svc.sh: %v\n", name, err)
			} else {
				h.Run(fmt.Sprintf("chmod +x %s/svc.sh", dir))
			}

			// Deploy the systemd service template
			if err := hostshell.WriteRemoteBytes(h, absDir+"/bin/actions.runner.service.template", []byte(serviceTemplateContent)); err != nil {
				fmt.Fprintf(m.out(), "  %s: warning: failed to deploy service template: %v\n", name, err)
			}

			// Copy runsvc.sh from the runner package to the runner root (runsvc.sh handles signals gracefully)
			if _, err := h.Run(fmt.Sprintf("cp %s/bin/runsvc.sh %s/runsvc.sh && chmod +x %s/runsvc.sh", dir, dir, dir)); err != nil {
				fmt.Fprintf(m.out(), "  %s: warning: failed to copy runsvc.sh: %v\n", name, err)
			}

			// Install svc.sh as a systemd service (requires root)
			installSvcCmd := fmt.Sprintf("cd %s && %s\n$SUDO ./svc.sh install", dir, strings.TrimSpace(sudoPrelude()))
			if _, err := h.Run(installSvcCmd); err != nil {
				fmt.Fprintf(m.out(), "  %s: warning: failed to install svc.sh service: %v\n", name, err)
			} else if rc.CPUs != "" || rc.Memory != "" {
				m.applySvcQuotaDropIn(h, name, dir, rc)
			}
		}

		if h.OS != "windows" {
			if err := m.deployNativeHooks(h, name, rc.PrivateLoopback); err != nil {
				if rc.PrivateLoopback {
					return err
				}
				fmt.Fprintf(m.out(), "  warning: %v\n", err)
			}
		}
	}

	return nil
}

// deployNativeHooks writes the per-job hooks and the instance .env (hook
// registration plus per-slot cache dirs for the concurrency-unsafe caches
// go-build and pip).
func (m *Manager) deployNativeHooks(h *host.Host, name string, privateLoopback bool) error {
	homeOut, err := h.Run(`printf %s "$HOME"`)
	if err != nil {
		return fmt.Errorf("%s: failed to resolve home for hook env: %w", name, err)
	}
	home := strings.TrimSpace(homeOut)
	if home == "" {
		return fmt.Errorf("%s: empty home for hook env", name)
	}
	slotCache := home + "/.gh-sr/slots/" + name + "/cache"
	absDir := home + "/.gh-sr/runners/" + name
	if err := hostshell.WriteRemoteBytes(h, absDir+"/hooks/job-started.sh", []byte(jobStartedHookContent)); err != nil {
		return fmt.Errorf("%s: failed to deploy job-started hook: %w", name, err)
	}
	if err := hostshell.WriteRemoteBytes(h, absDir+"/hooks/job-completed.sh", []byte(jobCompletedHookContent)); err != nil {
		return fmt.Errorf("%s: failed to deploy job-completed hook: %w", name, err)
	}
	// Shared per-host toolcache: persists across jobs and instances (unlike
	// the old container-image bake), so setup-* downloads are paid once per
	// host. The host-wide /opt/hostedtoolcache default is often not writable
	// by the runner user on a single-user host.
	toolCache := home + "/.gh-sr/toolcache"
	envContent := fmt.Sprintf("ACTIONS_RUNNER_HOOK_JOB_STARTED=%s/hooks/job-started.sh\nACTIONS_RUNNER_HOOK_JOB_COMPLETED=%s/hooks/job-completed.sh\nGOCACHE=%s/go-build\nPIP_CACHE_DIR=%s/pip\nRUNNER_TOOL_CACHE=%s\n",
		absDir, absDir, slotCache, slotCache, toolCache)
	if privateLoopback {
		if err := deployPrivateLoopback(h, absDir); err != nil {
			return err
		}
		envContent += privateLoopbackEnv(absDir) + "\n"
	}
	// Android SDK: export the first existing well-known location so
	// setup-android-style actions find the host SDK without re-downloading.
	if sdkOut, serr := h.Run(`for d in /opt/android-sdk "$HOME/.android/sdk" "$HOME/.local/share/android-sdk"; do if [ -d "$d" ]; then printf %s "$d"; break; fi; done`); serr == nil {
		if sdk := strings.TrimSpace(sdkOut); sdk != "" {
			envContent += fmt.Sprintf("ANDROID_SDK_ROOT=%s\nANDROID_HOME=%s\n", sdk, sdk)
		}
	}
	if err := hostshell.WriteRemoteBytes(h, absDir+"/.env", []byte(envContent)); err != nil {
		return fmt.Errorf("%s: failed to write runner .env: %w", name, err)
	}
	mkdirCmd := fmt.Sprintf("chmod +x %s/hooks/job-started.sh %s/hooks/job-completed.sh && mkdir -p %s %s %s",
		hostshell.PosixSingleQuote(absDir), hostshell.PosixSingleQuote(absDir),
		hostshell.PosixSingleQuote(slotCache+"/go-build"), hostshell.PosixSingleQuote(slotCache+"/pip"),
		hostshell.PosixSingleQuote(toolCache))
	if _, err := h.Run(mkdirCmd); err != nil {
		return fmt.Errorf("%s: failed to chmod hooks / create slot caches: %w", name, err)
	}
	return nil
}

// applySvcQuotaDropIn writes a systemd drop-in carrying CPUQuota/MemoryMax
// for the svc.sh-managed unit of this instance (the unit name is recorded
// in the instance's .service file by svc.sh install). Best-effort: a
// failure warns — the runner still starts, just without the cap.
func (m *Manager) applySvcQuotaDropIn(h *host.Host, name, dir string, rc config.RunnerConfig) {
	lines, err := autostart.QuotaLines(rc.CPUs, rc.Memory)
	if err != nil || lines == "" {
		if err != nil {
			fmt.Fprintf(m.out(), "  %s: warning: invalid resource quota: %v\n", name, err)
		}
		return
	}
	script := fmt.Sprintf("%s\nsvc=$(cat %s/.service 2>/dev/null) && [ -n \"$svc\" ] && $SUDO mkdir -p \"/etc/systemd/system/$svc.d\" && printf '[Service]\n%%s' %s | $SUDO tee \"/etc/systemd/system/$svc.d/gh-sr-quota.conf\" >/dev/null && ($SUDO systemctl daemon-reload || true)",
		strings.TrimSpace(sudoPrelude()), dir, hostshell.PosixSingleQuote(lines))
	if _, err := h.Run(script); err != nil {
		fmt.Fprintf(m.out(), "  %s: warning: failed to apply systemd quota drop-in: %v\n", name, err)
	}
}

func (m *Manager) startNative(h *host.Host, rc config.RunnerConfig, instanceName string) error {
	return m.startNativeOnce(h, rc, instanceName, true)
}

// startNativeOnce starts the runner and optionally detects a stale registration.
// When retryOnStale is true and the runner exits immediately with the stale-registration
// message, it clears local credentials, re-runs setupNative, and retries once.
func (m *Manager) startNativeOnce(h *host.Host, rc config.RunnerConfig, instanceName string, retryOnStale bool) error {
	dir := h.RunnerDir(instanceName)

	ok, err := NativeRunnerConfigPresent(h, instanceName)
	if err != nil {
		return fmt.Errorf("checking runner install at %s: %w", dir, err)
	}
	if !ok {
		fmt.Fprintf(m.out(), "  %s: not installed, running setup (this takes a few minutes)...\n", instanceName)
		if setupErr := m.setupNativeInstances(h, rc, []string{instanceName}); setupErr != nil {
			return fmt.Errorf("auto-setup for %s: %w", instanceName, setupErr)
		}
	}

	if h.OS == "windows" {
		out, err := h.RunShell(windowsNativeStartScript(h, instanceName))
		if err != nil {
			return err
		}
		fmt.Fprintf(m.out(), "  %s: %s\n", instanceName, strings.TrimSpace(out))

		if retryOnStale {
			fmt.Fprintf(m.out(), "  %s: waiting for runner to initialize...\n", instanceName)
			checkOut, _ := h.RunShell(staleRegistrationScript(h, instanceName))
			if strings.TrimSpace(checkOut) == "stale" {
				return m.handleStaleRegistration(h, rc, instanceName)
			}
		}
		return nil
	}

	// Unix (Linux / macOS)
	cmd := fmt.Sprintf(
		`cd %s; pid_file=".runner_pid"; `+
			`if [ -f "$pid_file" ] && kill -0 "$(cat "$pid_file")" 2>/dev/null; then echo "already running"; exit 0; fi; `+
			`nohup ./run.sh > runner.log 2>&1 & { echo $!; } > "$pid_file"; echo "started PID $!"`,
		dir,
	)
	out, err := h.Run(cmd)
	if err != nil {
		return err
	}
	fmt.Fprintf(m.out(), "  %s: %s\n", instanceName, strings.TrimSpace(out))

	if retryOnStale {
		fmt.Fprintf(m.out(), "  %s: waiting for runner to initialize...\n", instanceName)
		checkOut, _ := h.Run(staleRegistrationScript(h, instanceName))
		if strings.TrimSpace(checkOut) == "stale" {
			return m.handleStaleRegistration(h, rc, instanceName)
		}
	}
	return nil
}

func (m *Manager) handleStaleRegistration(h *host.Host, rc config.RunnerConfig, instanceName string) error {
	fmt.Fprintf(m.out(), "  %s: registration expired on GitHub, re-configuring...\n", instanceName)
	dir := h.RunnerDir(instanceName)

	if h.OS == "windows" {
		h.RunShell(windowsDeleteRunnerConfig(h, instanceName))
	} else {
		h.Run(fmt.Sprintf("rm -f %s/.runner %s/.credentials %s/.credentials_rsaparams", dir, dir, dir))
	}

	if err := m.setupNativeInstances(h, rc, []string{instanceName}); err != nil {
		return fmt.Errorf("re-configuring after stale registration: %w", err)
	}

	return m.startNativeOnce(h, rc, instanceName, false)
}

func (m *Manager) stopNative(h *host.Host, instanceName string) error {
	dir := h.RunnerDir(instanceName)

	if h.OS == "windows" {
		cmd := fmt.Sprintf(
			"%s; %s; "+
				"if (-not (Test-Path $pidFile)) { Write-Host 'not running'; exit 0 }; "+
				"$p = (Get-Content $pidFile | Select-Object -First 1).Trim(); "+
				"$null = & taskkill.exe /PID $p /T /F 2>&1; "+
				"if ($LASTEXITCODE -eq 0) { Write-Host 'stopped' } else { Write-Host 'not running' }; "+
				"Remove-Item $pidFile -Force -EA SilentlyContinue",
			windowsRunnerDirAssignment(h, instanceName),
			windowsPidFileAssignment,
		)
		out, err := h.RunShell(cmd)
		if err != nil {
			return err
		}
		fmt.Fprintf(m.out(), "  %s: %s\n", instanceName, strings.TrimSpace(out))
		return nil
	}

	cmd := fmt.Sprintf(
		`cd %s && pid_file=".runner_pid" && `+
			`if [ ! -f "$pid_file" ]; then echo "not running"; exit 0; fi && `+
			`pid=$(cat "$pid_file") && `+
			`if ! kill -0 "$pid" 2>/dev/null; then echo "not running"; rm -f "$pid_file"; exit 0; fi && `+
			`kill "$pid" && `+
			`for i in $(seq 1 10); do kill -0 "$pid" 2>/dev/null || break; sleep 1; done && `+
			`kill -0 "$pid" 2>/dev/null && kill -9 "$pid" 2>/dev/null; `+
			`rm -f "$pid_file" && echo "stopped"`,
		dir,
	)
	out, err := h.Run(cmd)
	if err != nil {
		return err
	}
	fmt.Fprintf(m.out(), "  %s: %s\n", instanceName, strings.TrimSpace(out))
	return nil
}

func (m *Manager) removeNative(h *host.Host, rc config.RunnerConfig, instanceName string) error {
	dir := h.RunnerDir(instanceName)

	m.removeNativeServices(h, instanceName)
	_ = m.stopNative(h, instanceName)

	removeToken, err := m.GitHub.GetRemovalTokenScoped(rc.Scope(), rc.ScopeTarget())
	if err != nil {
		fmt.Fprintf(m.out(), "  %s: warning: could not get removal token: %v\n", instanceName, err)
	} else {
		// Deregistration is best-effort (the runner directory is removed
		// either way), but only claim it happened when config.sh remove
		// actually succeeded — unconditional success messages hid the
		// no-op removal in issue #727.
		var deregErr error
		if h.OS == "windows" {
			cmd := fmt.Sprintf(
				"%s; Set-Location -Path $runnerDir; & .\\config.cmd remove --token %s",
				windowsRunnerDirAssignment(h, instanceName),
				hostshell.PowerShellSingleQuote(removeToken),
			)
			_, deregErr = h.RunShell(cmd)
		} else {
			cmd := fmt.Sprintf("cd %s && ./config.sh remove --token '%s'", dir, removeToken)
			_, deregErr = h.Run(cmd)
		}
		if deregErr != nil {
			fmt.Fprintf(m.out(), "  %s: warning: config remove failed: %v\n", instanceName, deregErr)
		} else {
			fmt.Fprintf(m.out(), "  %s: deregistered\n", instanceName)
		}
	}

	if err := m.removeNativeDirectory(h, instanceName); err != nil {
		return fmt.Errorf("removing runner directory %s: %w", dir, err)
	}
	fmt.Fprintf(m.out(), "  %s: runner directory removed\n", instanceName)

	fmt.Fprintf(m.out(), "  %s: removed\n", instanceName)
	return nil
}

func (m *Manager) removeNativeServices(h *host.Host, instanceName string) {
	dir := h.RunnerDir(instanceName)

	// Combined probe: one SSH round-trip answers both "is svc.sh deployed?" and
	// "which autostart kind is installed?". Replaces the previous
	// svc.sh probe + autostart.Detect pair (2 SSH per call).
	hasSvc, kind, _ := linuxSvcAndAutostartProbe(h, instanceName)
	if hasSvc {
		uninstallSvcCmd := fmt.Sprintf("cd %s && %s\n$SUDO ./svc.sh uninstall 2>/dev/null || true", dir, strings.TrimSpace(sudoPrelude()))
		h.Run(uninstallSvcCmd) // Ignore errors - we're removing anyway
		fmt.Fprintf(m.out(), "  %s: svc.sh service removed\n", instanceName)
	}

	if err := autostart.Uninstall(h, instanceName); err != nil {
		fmt.Fprintf(m.out(), "  %s: warning: failed to remove autostart: %v\n", instanceName, err)
	} else if kind != autostart.KindNone {
		fmt.Fprintf(m.out(), "  %s: autostart removed\n", instanceName)
	}
}

func (m *Manager) removeNativeDirectory(h *host.Host, instanceName string) error {
	if h.OS == "windows" {
		_, err := h.RunShell(fmt.Sprintf("%s; Remove-Item -Recurse -Force $runnerDir", windowsRunnerDirAssignment(h, instanceName)))
		return err
	}
	// h.RunnerDir returns the unexpanded "$HOME/.gh-sr/runners/<name>".
	// PosixSingleQuote-ing that freezes $HOME as a literal path segment, so
	// rm -rf targets a nonexistent relative $HOME directory, exits 0, and
	// the real runner directory survives (issue #727). Resolve $HOME to an
	// absolute path first (as setupNative does for file writes), quote the
	// absolute path, and verify the directory is actually gone afterwards.
	absDir, err := posixAbsRunnerDir(h, instanceName)
	if err != nil {
		return fmt.Errorf("resolving runner directory for %s: %w", instanceName, err)
	}
	quoted := hostshell.PosixSingleQuote(absDir)
	if _, err := h.Run(fmt.Sprintf("rm -rf %s", quoted)); err != nil {
		return err
	}
	exists, err := hostshell.RemoteBoolCheck(h, "test -e "+quoted)
	if err != nil {
		return fmt.Errorf("verifying runner directory %s was removed: %w", absDir, err)
	}
	if exists {
		return fmt.Errorf("runner directory %s still exists after rm -rf", absDir)
	}
	return nil
}

// statusNativeAndVersionAndJob returns the local runner state, the
// .runner-version value, and the current-job marker label for a native
// (non-container) instance. On Linux, the combined probe
// (linuxInstanceProbe) folds the version and current-job reads into the
// same SSH round-trip that already reports svc.sh + autostart kind
// (V marker), so all responses arrive in one round-trip — strictly N→1
// vs the previous "statusNative + nativeRunnerVersion" pair that always
// paid an extra round-trip for the version (whether the runner was
// svc.sh-managed, autostart-managed, or direct-started). Same win-class
// as the svc.sh + autostart fold (PR #361), orphanLinuxPlanProbe
// (PR #358), the systemd probe consolidation in autostart.Detect
// (PR #285), and the per-instance container presence one-shot (PR #350).
// On macOS/Windows the shape is unchanged (separate autostart probe +
// version/current-job probe) — the fold only applies to Linux because
// that is where the combined probe is in play.
//
// Returns "-" for the version when the .runner-version file is missing
// or unreadable, mirroring the prior nativeRunnerVersion contract so the
// TUI BUILD cell renders the same dash. The job label is "" when no
// current-job marker exists.
func statusNativeAndVersionAndJob(h *host.Host, instanceName string) (string, string, string) {
	dir := h.RunnerDir(instanceName)

	if h.OS == "linux" {
		// Primary Linux path: the same shell fragment the Status batch runs,
		// for one instance in one SSH round trip (local state + version +
		// current job). previously this was the linuxInstanceProbe marker
		// probe plus the Go-orchestrated statusNativeState probes — 2–5
		// round trips that re-derived the same state machine the batch
		// script already carried.
		if local, version, job, ok := statusNativeOneShot(h, instanceName); ok {
			if version == "" {
				version = "-"
			}
			return local, version, job
		}
		// One-shot error: fall through to the non-Linux two-probe path so a
		// transient probe failure does not blank the Status row.
	}

	// Non-Linux / Linux one-shot-error fallback: the
	// statusNativeOneshotNonLinux shape is unchanged from the previous
	// statusNative + nativeRunnerVersion pair. The version and
	// current-job reads share one probe (nativeVersionAndJob), so the
	// job label costs no extra round trip here either.
	version, job := nativeVersionAndJob(h, instanceName)
	return statusNativeOneshotNonLinux(h, instanceName, dir), version, job
}

// statusNativeOneshotNonLinux preserves the pre-fold statusNative state
// machine verbatim for non-Linux hosts (macOS launchd, Windows
// scheduled-task) and as the fallback when the Linux one-shot probe
// errors. Mirrors the original statusNative (svc.sh / autostart.Detect
// + ServiceActiveState / IsServiceActive / PID-file branches) without
// any of the new combined-probe machinery — same SSH round-trip count
// as before so there is no behaviour change on macOS/Windows or on a
// probe-error fallback for Linux.
func statusNativeOneshotNonLinux(h *host.Host, instanceName, dir string) string {
	hasSvc, kind, _ := linuxSvcAndAutostartProbe(h, instanceName)
	return statusNativeState(h, instanceName, dir, hasSvc, kind)
}

// statusNativeState is the single copy of the native status state machine:
// svc.sh systemd probe → autostart ServiceActiveState/IsServiceActive →
// PID-file fallback. Both entry points above feed it, so a change here can
// no longer drift between the probe-shape variants (the duplication this
// replaces had to be updated in lockstep — see the former comment on
// statusNativeFromProbe).
//
// For svc.sh-managed runners the service name is read from the .service
// marker file written by "svc.sh install" and queried via systemctl.
// Autostart may be installed but the runner started directly (e.g. macOS
// with no GUI session for launchd), which is why a non-matching autostart
// state falls through to the PID file check rather than reporting stopped.
func statusNativeState(h *host.Host, instanceName, dir string, hasSvc bool, kind autostart.Kind) string {
	if hasSvc {
		out, err := h.Run(fmt.Sprintf(
			`svc_file="%s/.service"; `+
				`if [ -f "$svc_file" ]; then `+
				`svc=$(cat "$svc_file"); `+
				`systemctl is-active "$svc" 2>/dev/null || echo inactive; `+
				`fi`,
			dir,
		))
		if err == nil {
			state := strings.TrimSpace(out)
			if state == "active" {
				return "running"
			}
			if state != "" {
				return "stopped"
			}
		}
	}

	if kind != autostart.KindNone {
		if state, serr := autostart.ServiceActiveState(h, instanceName, kind); serr == nil {
			switch state {
			case "active":
				return "running"
			case "failed", "activating":
				return "service error"
			}
		}
		active, err := autostart.IsServiceActive(h, instanceName, kind)
		if err == nil && active {
			return "running"
		}
	}

	return statusNativePIDFile(h, instanceName, dir)
}

// statusNativePIDFile contains the Linux PID-file / Windows Get-Process
// tail of the statusNative state machine. Extracted so
// statusNativeAndVersionAndJob (Linux path) and the surviving statusNative
// (non-Linux / fallback path) share a single implementation.
//
// On Linux (returns "running"|"stopped"|"not installed"|"unknown") the
// single SSH call below is the second (and last) round-trip in the
// statusNativeAndVersionAndJob path; the first was the combined
// linuxInstanceProbe. On Windows it is the only round-trip and returns
// the same string the previous inline implementation did.
func statusNativePIDFile(h *host.Host, instanceName, dir string) string {
	if h.OS == "windows" {
		cmd := fmt.Sprintf(
			"%s; if (-not (Test-Path (Join-Path $runnerDir '.runner'))) { Write-Host 'not installed'; exit 0 }; "+
				"%s; "+
				"if (-not (Test-Path $pidFile)) { Write-Host 'stopped'; exit 0 }; "+
				"$p = Get-Content $pidFile; "+
				"try { Get-Process -Id $p -EA Stop | Out-Null; Write-Host 'running' } catch { Write-Host 'stopped' }",
			windowsRunnerDirAssignment(h, instanceName),
			windowsPidFileAssignment,
		)
		out, _ := h.RunShell(cmd)
		return strings.TrimSpace(out)
	}

	cmd := fmt.Sprintf(
		`d="%s" && `+
			`if [ ! -f "$d/.runner" ]; then echo "not installed"; exit 0; fi && `+
			`pid_file="$d/.runner_pid" && `+
			`if [ ! -f "$pid_file" ]; then echo "stopped"; exit 0; fi && `+
			`pid=$(cat "$pid_file") && `+
			`if kill -0 "$pid" 2>/dev/null; then echo "running"; else echo "stopped"; fi`,
		dir,
	)
	out, err := h.Run(cmd)
	if err != nil {
		return "unknown"
	}
	return strings.TrimSpace(out)
}

// currentJobSep separates the version and current-job reads folded
// into nativeVersionAndJob's single SSH probe. It must be a line no
// runner version can contain (versions are single-word) — the first
// line equal to it splits the two payloads.
const currentJobSep = "---gh-sr-current-job---"

// sanitizeCurrentJob normalizes a current-job marker label for display:
// first line only, pipes/CRs blanked, whitespace runs collapsed. The
// shell probes already apply the same rules; this is the belt against a
// marker file (or mock) that bypassed them.
func sanitizeCurrentJob(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	s = strings.NewReplacer("|", " ", "\r", " ").Replace(s)
	return strings.Join(strings.Fields(s), " ")
}

// nativeVersionAndJob reads .runner-version and the current-job marker
// in one SSH round trip (the non-Linux / Linux-fallback companion to
// the one-shot marker). Returns "-" for a missing version, mirroring
// the prior nativeRunnerVersion contract, and "" for a missing marker.
// The POSIX probe emits "<version>", "<sep>", "<job>" lines; a response
// without the separator (older remote, partial failure) is treated as a
// bare version with no job. Windows has no job hooks deployed, so it
// keeps the version-only probe and always reports "" for the job.
//
// The parse is line-based, NOT a Cut on "\n<sep>\n": the host executor
// returns TrimSpace'd stdout (host.runWithCapture), so an empty version
// line (missing file) or empty job line (no marker) loses its newline
// at the edges — the trimmed output can start or end with the separator
// itself. Splitting into lines and matching the separator line exactly
// makes every trimmed/untrimmed shape decode the same way.
func nativeVersionAndJob(h *host.Host, instanceName string) (string, string) {
	dir := h.RunnerDir(instanceName)
	if h.OS == "windows" {
		ps := fmt.Sprintf(`if (Test-Path (Join-Path %s '.runner-version')) { Get-Content (Join-Path %s '.runner-version') -EA Stop }`, h.RunnerDirPS(instanceName), h.RunnerDirPS(instanceName))
		out, err := h.RunShell(ps)
		if err != nil {
			return "-", ""
		}
		v := strings.TrimSpace(out)
		if v == "" {
			return "-", ""
		}
		return v, ""
	}
	out, err := h.Run(fmt.Sprintf("printf '%%s\\n' \"$(cat %s/.runner-version 2>/dev/null)\"; echo '%s'; head -n 1 %s/current-job 2>/dev/null; true", dir, currentJobSep, dir))
	if err != nil {
		return "-", ""
	}
	lines := strings.Split(out, "\n")
	for i, line := range lines {
		if strings.TrimSpace(line) != currentJobSep {
			continue
		}
		v := strings.TrimSpace(strings.Join(lines[:i], "\n"))
		if v == "" {
			v = "-"
		}
		return v, sanitizeCurrentJob(strings.Join(lines[i+1:], "\n"))
	}
	// No separator: the whole response is the version payload
	// (pre-current-job probe shape).
	if v := strings.TrimSpace(out); v != "" {
		return v, ""
	}
	return "-", ""
}

func (m *Manager) logsNative(h *host.Host, instanceName string) (string, error) {
	dir := h.RunnerDir(instanceName)

	if h.OS == "windows" {
		cmd := fmt.Sprintf(
			"%s; %s; "+
				"$diagDir = Join-Path $runnerDir '_diag'; "+
				"$tailMain = { if (Test-Path $logFile) { $lines = @(Get-Content -LiteralPath $logFile -Tail 50 -EA SilentlyContinue); "+
				"$j = [string]::Join([Environment]::NewLine, $lines); "+
				"if ($lines.Count -gt 0 -and ($j -match '\\S')) { $j } else { $null } } else { $null } }; "+
				"$main = & $tailMain; "+
				"if ($null -ne $main) { Write-Output $main } "+
				"elseif (Test-Path $diagDir) { "+
				"$latest = Get-ChildItem -Path $diagDir -Filter *.log -File -EA SilentlyContinue | Sort-Object LastWriteTime -Descending | Select-Object -First 1; "+
				"if ($latest) { Write-Output ('--- _diag/' + $latest.Name + ' (last 50 lines) ---'); Get-Content -LiteralPath $latest.FullName -Tail 50 } "+
				"else { Write-Output 'no logs found' } } "+
				"else { Write-Output 'no logs found' }",
			windowsRunnerDirAssignment(h, instanceName),
			windowsLogFileAssignment,
		)
		return h.RunShell(cmd)
	}

	cmd := fmt.Sprintf("tail -50 %s/runner.log 2>/dev/null || echo 'no logs found'", dir)
	return h.Run(cmd)
}
