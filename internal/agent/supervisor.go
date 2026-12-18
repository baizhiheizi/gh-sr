package agent

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/an-lee/gh-sr/internal/autostart"
	"github.com/an-lee/gh-sr/internal/hostshell"
)

const (
	// LinuxServiceName is the systemd unit basename (without .service) for the node agent.
	LinuxServiceName = "railyard-node-agent"

	// DarwinLaunchAgentLabel is the macOS LaunchAgent label (Aqua GUI session).
	DarwinLaunchAgentLabel = "com.railyard.node-agent"

	// WindowsTaskName is the Windows Scheduled Task name for the node agent.
	WindowsTaskName = "RailyardNodeAgent"
)

// SupervisorOpts configures `gh sr agent install|uninstall|status`.
type SupervisorOpts struct {
	ConfigPath  string
	Config      *Config
	Executable  string // defaults to os.Executable()
	OS          string // defaults to runtime.GOOS
	HomeDir     string // defaults to os.UserHomeDir()
	Interactive bool   // Windows: Scheduled Task with LogonType Interactive (Session 1 GUI)
	Service     bool   // Windows: Scheduled Task with AtStartup + LogonType S4U (Session 0)
	System      bool   // Linux: install under /etc/systemd/system instead of user systemd

	// RunCmd executes an OS supervisor command (defaults to local os/exec).
	// Overridden in tests to avoid mutating the host's live supervisor.
	RunCmd func(name string, args ...string) (string, error)
	// RunPS executes a PowerShell snippet on Windows (defaults to hostshell.PowerShellCombinedOutput).
	RunPS func(script string) (string, error)
}

func (o *SupervisorOpts) resolveDefaults() error {
	if o.OS == "" {
		o.OS = runtime.GOOS
	}
	if o.HomeDir == "" {
		h, err := os.UserHomeDir()
		if err != nil {
			return fmt.Errorf("resolving home directory: %w", err)
		}
		o.HomeDir = h
	}
	if o.Executable == "" {
		exe, err := os.Executable()
		if err != nil {
			return fmt.Errorf("resolving executable path: %w", err)
		}
		if resolved, err := filepath.EvalSymlinks(exe); err == nil {
			exe = resolved
		}
		o.Executable = exe
	}
	if o.RunCmd == nil {
		o.RunCmd = defaultRunCmd
	}
	if o.RunPS == nil {
		o.RunPS = defaultRunPS
	}
	return nil
}

func defaultRunCmd(name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func defaultRunPS(script string) (string, error) {
	out, err := hostshell.PowerShellCombinedOutput(script)
	return strings.TrimSpace(string(out)), err
}

// RenderLinuxSliceUnit renders a systemd .slice unit (default ghsr.slice) with
// optional CPUQuota, MemoryHigh, MemoryMax, and IOWeight resource limits.
func RenderLinuxSliceUnit(cfg *Config) (string, error) {
	var limits strings.Builder
	if cfg != nil {
		quotaLines, err := autostart.QuotaLines(cfg.CPUs, cfg.Memory)
		if err != nil {
			return "", err
		}
		limits.WriteString(quotaLines)
		if strings.TrimSpace(cfg.MemoryHigh) != "" {
			// Reuse autostart.QuotaLines's memory grammar validation by asking it
			// to parse MemoryHigh as a memory value and translating the key.
			highLine, err := autostart.QuotaLines("", cfg.MemoryHigh)
			if err != nil {
				return "", fmt.Errorf("invalid memory_high %q: %w", cfg.MemoryHigh, err)
			}
			limits.WriteString(strings.Replace(highLine, "MemoryMax=", "MemoryHigh=", 1))
		}
		if cfg.IOWeight > 0 {
			fmt.Fprintf(&limits, "IOWeight=%d\n", cfg.IOWeight)
		}
	}

	return fmt.Sprintf(`[Unit]
Description=Railyard CI Node Agent Slice (gh-sr)
Before=slices.target

[Slice]
CPUAccounting=true
MemoryAccounting=true
IOAccounting=true
%s`, limits.String()), nil
}

// RenderLinuxServiceUnit renders the systemd unit file for `gh sr agent run`.
// KillMode=process + TimeoutStopSec=30min allow SIGTERM to trigger graceful
// draining of active JIT CI jobs without prematurely killing child processes.
func RenderLinuxServiceUnit(exePath, configPath string, cfg *Config, system bool, userName, groupName string) string {
	sliceName := DefaultLinuxSlice
	if cfg != nil && strings.TrimSpace(cfg.Slice) != "" {
		sliceName = strings.TrimSpace(cfg.Slice)
	}
	if !strings.HasSuffix(sliceName, ".slice") {
		sliceName += ".slice"
	}

	var userLines string
	wantedBy := "default.target"
	if system {
		wantedBy = "multi-user.target"
		if userName != "" {
			userLines += fmt.Sprintf("User=%s\n", userName)
		}
		if groupName != "" {
			userLines += fmt.Sprintf("Group=%s\n", groupName)
		}
	}

	execStart := fmt.Sprintf("%s agent run --config %s", systemdQuoteArg(exePath), systemdQuoteArg(configPath))
	return fmt.Sprintf(`[Unit]
Description=Railyard Node Agent (gh sr agent)
After=network-online.target
Wants=network-online.target
StartLimitIntervalSec=60
StartLimitBurst=5

[Service]
Type=simple
%sSlice=%s
ExecStart=%s
Restart=always
RestartSec=5
KillMode=process
KillSignal=SIGTERM
TimeoutStopSec=30min

[Install]
WantedBy=%s
`, userLines, sliceName, execStart, wantedBy)
}

func systemdQuoteArg(s string) string {
	if !strings.ContainsAny(s, " \t\"'\\") {
		return s
	}
	escaped := strings.ReplaceAll(s, `\`, `\\`)
	escaped = strings.ReplaceAll(escaped, `"`, `\"`)
	return `"` + escaped + `"`
}

// RenderDarwinLaunchAgentPlist renders a macOS Aqua LaunchAgent plist for
// `com.railyard.node-agent`. LimitLoadToSessionType=Aqua keeps the agent in
// the user's GUI session so Xcode and Apple codesigning keychains work.
func RenderDarwinLaunchAgentPlist(exePath, configPath, logDir string) string {
	stdoutPath := filepath.Join(logDir, "agent.stdout.log")
	stderrPath := filepath.Join(logDir, "agent.stderr.log")
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>%s</string>
	<key>ProgramArguments</key>
	<array>
		<string>%s</string>
		<string>agent</string>
		<string>run</string>
		<string>--config</string>
		<string>%s</string>
	</array>
	<key>LimitLoadToSessionType</key>
	<string>Aqua</string>
	<key>ProcessType</key>
	<string>Interactive</string>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<true/>
	<key>StandardOutPath</key>
	<string>%s</string>
	<key>StandardErrorPath</key>
	<string>%s</string>
	<key>EnvironmentVariables</key>
	<dict>
		<key>PATH</key>
		<string>/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin</string>
	</dict>
</dict>
</plist>
`,
		hostshell.PlistEscape(DarwinLaunchAgentLabel),
		hostshell.PlistEscape(exePath),
		hostshell.PlistEscape(configPath),
		hostshell.PlistEscape(stdoutPath),
		hostshell.PlistEscape(stderrPath),
	)
}

// RenderWindowsInstallScript renders the PowerShell script that registers the
// Windows Scheduled Task for the Railyard Node Agent:
//   - interactive=true:  AtLogOn + LogonType Interactive (Session 1 for GUI/WebView2/Flutter/screen-capture tests)
//   - interactive=false: AtStartup + LogonType S4U (Session 0 headless builds)
//
// Uses [Security.Principal.WindowsIdentity]::GetCurrent().Name instead of
// $env:USERDOMAIN\$env:USERNAME because $env:USERDOMAIN can be empty under
// Win32-OpenSSH (causing Register-ScheduledTask 0x80070534), and sets
// ExecutionTimeLimit = 'PT0S' explicitly so the default PT72H limit never kills
// a long-lived agent.
func RenderWindowsInstallScript(exePath, configPath, workRoot string, interactive bool) string {
	argStr := fmt.Sprintf(`agent run --config "%s"`, strings.ReplaceAll(configPath, `"`, `\"`))
	triggerLine := "$tr = New-ScheduledTaskTrigger -AtStartup"
	principalLine := "$principal = New-ScheduledTaskPrincipal -UserId $user -LogonType S4U -RunLevel Limited"
	if interactive {
		triggerLine = "$tr = New-ScheduledTaskTrigger -AtLogOn -User $user"
		principalLine = "$principal = New-ScheduledTaskPrincipal -UserId $user -LogonType Interactive -RunLevel Limited"
	}

	return strings.TrimSpace(fmt.Sprintf(`
$tn = %s
$exe = %s
$args = %s
$wd = %s
$user = [Security.Principal.WindowsIdentity]::GetCurrent().Name
New-Item -ItemType Directory -Force -Path $wd | Out-Null
Unregister-ScheduledTask -TaskName $tn -Confirm:$false -ErrorAction SilentlyContinue
$act = New-ScheduledTaskAction -Execute $exe -Argument $args -WorkingDirectory $wd
%s
$st = New-ScheduledTaskSettingsSet -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -StartWhenAvailable -ExecutionTimeLimit (New-TimeSpan -Seconds 0) -RestartCount 999 -RestartInterval (New-TimeSpan -Minutes 1)
$st.ExecutionTimeLimit = 'PT0S'
%s
Register-ScheduledTask -TaskName $tn -Action $act -Trigger $tr -Settings $st -Principal $principal -Force | Out-Null
Start-ScheduledTask -TaskName $tn
`,
		hostshell.PowerShellSingleQuote(WindowsTaskName),
		hostshell.PowerShellSingleQuote(exePath),
		hostshell.PowerShellSingleQuote(argStr),
		hostshell.PowerShellSingleQuote(workRoot),
		triggerLine,
		principalLine,
	))
}

// RenderWindowsUninstallScript renders the PowerShell script to stop and remove
// the Railyard Node Agent scheduled task.
func RenderWindowsUninstallScript() string {
	return strings.TrimSpace(fmt.Sprintf(`
$tn = %s
Stop-ScheduledTask -TaskName $tn -ErrorAction SilentlyContinue
Unregister-ScheduledTask -TaskName $tn -Confirm:$false -ErrorAction SilentlyContinue
`, hostshell.PowerShellSingleQuote(WindowsTaskName)))
}

// RenderWindowsStatusScript renders the PowerShell status query reporting state
// and LogonType (Interactive vs S4U) for the scheduled task.
func RenderWindowsStatusScript() string {
	return strings.TrimSpace(fmt.Sprintf(`
$tn = %s
$t = Get-ScheduledTask -TaskName $tn -ErrorAction SilentlyContinue
if (-not $t) { Write-Output 'not-installed'; exit 0 }
Write-Output ("state=" + $t.State)
Write-Output ("logon_type=" + $t.Principal.LogonType)
`, hostshell.PowerShellSingleQuote(WindowsTaskName)))
}

// InstallSupervisor installs and activates the OS-native supervisor for `gh sr agent`.
func InstallSupervisor(w io.Writer, opts SupervisorOpts) error {
	if w == nil {
		w = io.Discard
	}
	if opts.Interactive && opts.Service {
		return fmt.Errorf("--interactive and --service are mutually exclusive")
	}
	if err := opts.resolveDefaults(); err != nil {
		return err
	}
	if opts.ConfigPath == "" {
		return fmt.Errorf("agent config path is required")
	}

	switch opts.OS {
	case "linux":
		return installLinuxSupervisor(w, opts)
	case "darwin":
		return installDarwinSupervisor(w, opts)
	case "windows":
		return installWindowsSupervisor(w, opts)
	default:
		return fmt.Errorf("agent supervisor install is not supported on OS %q", opts.OS)
	}
}

func installLinuxSupervisor(w io.Writer, opts SupervisorOpts) error {
	sliceName := DefaultLinuxSlice
	if opts.Config != nil && strings.TrimSpace(opts.Config.Slice) != "" {
		sliceName = strings.TrimSpace(opts.Config.Slice)
	}
	if !strings.HasSuffix(sliceName, ".slice") {
		sliceName += ".slice"
	}

	sliceContent, err := RenderLinuxSliceUnit(opts.Config)
	if err != nil {
		return err
	}

	var userName, groupName string
	if opts.System {
		if u, err := user.Current(); err == nil {
			userName = u.Username
			if g, gerr := user.LookupGroupId(u.Gid); gerr == nil {
				groupName = g.Name
			}
		}
	}
	unitContent := RenderLinuxServiceUnit(opts.Executable, opts.ConfigPath, opts.Config, opts.System, userName, groupName)

	if opts.System {
		slicePath := filepath.Join("/etc/systemd/system", sliceName)
		unitPath := filepath.Join("/etc/systemd/system", LinuxServiceName+".service")
		if err := os.WriteFile(slicePath, []byte(sliceContent), 0o644); err != nil {
			return fmt.Errorf("writing %s (root/sudo required for --system): %w", slicePath, err)
		}
		if err := os.WriteFile(unitPath, []byte(unitContent), 0o644); err != nil {
			return fmt.Errorf("writing %s: %w", unitPath, err)
		}
		if out, err := opts.RunCmd("systemctl", "daemon-reload"); err != nil {
			return fmt.Errorf("systemctl daemon-reload: %w (%s)", err, out)
		}
		if out, err := opts.RunCmd("systemctl", "enable", "--now", LinuxServiceName+".service"); err != nil {
			return fmt.Errorf("systemctl enable --now: %w (%s)", err, out)
		}
		fmt.Fprintf(w, "Installed and started systemd system service %s (slice: %s)\n", unitPath, slicePath)
		return nil
	}

	unitDir := filepath.Join(opts.HomeDir, ".config", "systemd", "user")
	if err := os.MkdirAll(unitDir, 0o755); err != nil {
		return fmt.Errorf("creating systemd user dir %s: %w", unitDir, err)
	}
	slicePath := filepath.Join(unitDir, sliceName)
	unitPath := filepath.Join(unitDir, LinuxServiceName+".service")

	if err := os.WriteFile(slicePath, []byte(sliceContent), 0o644); err != nil {
		return fmt.Errorf("writing %s: %w", slicePath, err)
	}
	if err := os.WriteFile(unitPath, []byte(unitContent), 0o644); err != nil {
		return fmt.Errorf("writing %s: %w", unitPath, err)
	}
	if out, err := opts.RunCmd("systemctl", "--user", "daemon-reload"); err != nil {
		return fmt.Errorf("systemctl --user daemon-reload: %w (%s)", err, out)
	}
	if out, err := opts.RunCmd("systemctl", "--user", "enable", "--now", LinuxServiceName+".service"); err != nil {
		return fmt.Errorf("systemctl --user enable --now: %w (%s)", err, out)
	}
	fmt.Fprintf(w, "Installed and started systemd user service %s (slice: %s)\n", unitPath, slicePath)
	fmt.Fprintln(w, "Tip: on headless Linux servers, ensure linger is enabled: loginctl enable-linger \"$USER\"")
	return nil
}

func installDarwinSupervisor(w io.Writer, opts SupervisorOpts) error {
	launchAgentsDir := filepath.Join(opts.HomeDir, "Library", "LaunchAgents")
	if err := os.MkdirAll(launchAgentsDir, 0o755); err != nil {
		return fmt.Errorf("creating LaunchAgents dir: %w", err)
	}

	workRoot := filepath.Join(opts.HomeDir, ".gh-sr", "agent")
	if opts.Config != nil && opts.Config.WorkRoot != "" {
		workRoot = opts.Config.WorkRoot
	}
	logDir := filepath.Join(workRoot, "logs")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		return fmt.Errorf("creating agent log dir: %w", err)
	}

	plistPath := filepath.Join(launchAgentsDir, DarwinLaunchAgentLabel+".plist")
	plist := RenderDarwinLaunchAgentPlist(opts.Executable, opts.ConfigPath, logDir)
	if err := os.WriteFile(plistPath, []byte(plist), 0o644); err != nil {
		return fmt.Errorf("writing LaunchAgent plist %s: %w", plistPath, err)
	}

	uid := fmt.Sprintf("%d", os.Getuid())
	guiDomain := "gui/" + uid
	_, _ = opts.RunCmd("launchctl", "bootout", guiDomain+"/"+DarwinLaunchAgentLabel)
	if out, err := opts.RunCmd("launchctl", "bootstrap", guiDomain, plistPath); err != nil {
		return fmt.Errorf("launchctl bootstrap %s %s: %w (%s) — Aqua LaunchAgents require an active macOS GUI login session", guiDomain, plistPath, err, out)
	}
	_, _ = opts.RunCmd("launchctl", "enable", guiDomain+"/"+DarwinLaunchAgentLabel)
	_, _ = opts.RunCmd("launchctl", "kickstart", "-k", guiDomain+"/"+DarwinLaunchAgentLabel)

	fmt.Fprintf(w, "Installed and started macOS Aqua LaunchAgent %s\n", plistPath)
	return nil
}

func installWindowsSupervisor(w io.Writer, opts SupervisorOpts) error {
	workRoot := filepath.Join(opts.HomeDir, ".gh-sr", "agent")
	if opts.Config != nil && opts.Config.WorkRoot != "" {
		workRoot = opts.Config.WorkRoot
	}
	interactive := opts.Interactive && !opts.Service
	script := RenderWindowsInstallScript(opts.Executable, opts.ConfigPath, workRoot, interactive)
	if out, err := opts.RunPS(script); err != nil {
		return fmt.Errorf("registering Windows scheduled task %s: %w (%s)", WindowsTaskName, err, out)
	}
	modeDesc := "service (AtStartup / Session 0 headless)"
	if interactive {
		modeDesc = "interactive (AtLogOn / Session 1 GUI automation)"
	}
	fmt.Fprintf(w, "Installed and started Windows Scheduled Task %s [%s]\n", WindowsTaskName, modeDesc)
	return nil
}

// UninstallSupervisor stops and removes the OS-native supervisor for `gh sr agent`.
func UninstallSupervisor(w io.Writer, opts SupervisorOpts) error {
	if w == nil {
		w = io.Discard
	}
	if err := opts.resolveDefaults(); err != nil {
		return err
	}

	switch opts.OS {
	case "linux":
		if opts.System {
			_, _ = opts.RunCmd("systemctl", "disable", "--now", LinuxServiceName+".service")
			unitPath := filepath.Join("/etc/systemd/system", LinuxServiceName+".service")
			_ = os.Remove(unitPath)
			_, _ = opts.RunCmd("systemctl", "daemon-reload")
			fmt.Fprintf(w, "Uninstalled systemd system service %s\n", unitPath)
			return nil
		}
		_, _ = opts.RunCmd("systemctl", "--user", "disable", "--now", LinuxServiceName+".service")
		unitPath := filepath.Join(opts.HomeDir, ".config", "systemd", "user", LinuxServiceName+".service")
		_ = os.Remove(unitPath)
		_, _ = opts.RunCmd("systemctl", "--user", "daemon-reload")
		fmt.Fprintf(w, "Uninstalled systemd user service %s\n", unitPath)
		return nil

	case "darwin":
		uid := fmt.Sprintf("%d", os.Getuid())
		_, _ = opts.RunCmd("launchctl", "bootout", "gui/"+uid+"/"+DarwinLaunchAgentLabel)
		_, _ = opts.RunCmd("launchctl", "bootout", "user/"+uid+"/"+DarwinLaunchAgentLabel)
		plistPath := filepath.Join(opts.HomeDir, "Library", "LaunchAgents", DarwinLaunchAgentLabel+".plist")
		_ = os.Remove(plistPath)
		fmt.Fprintf(w, "Uninstalled macOS LaunchAgent %s\n", plistPath)
		return nil

	case "windows":
		if out, err := opts.RunPS(RenderWindowsUninstallScript()); err != nil {
			return fmt.Errorf("uninstalling Windows scheduled task %s: %w (%s)", WindowsTaskName, err, out)
		}
		fmt.Fprintf(w, "Uninstalled Windows Scheduled Task %s\n", WindowsTaskName)
		return nil

	default:
		return fmt.Errorf("agent supervisor uninstall is not supported on OS %q", opts.OS)
	}
}

// SupervisorStatus inspects and prints the OS-native supervisor status for `gh sr agent`.
func SupervisorStatus(w io.Writer, opts SupervisorOpts) error {
	if w == nil {
		w = io.Discard
	}
	if err := opts.resolveDefaults(); err != nil {
		return err
	}

	var buf bytes.Buffer
	switch opts.OS {
	case "linux":
		unitPath := filepath.Join(opts.HomeDir, ".config", "systemd", "user", LinuxServiceName+".service")
		args := []string{"--user", "is-active", LinuxServiceName + ".service"}
		scope := "systemd-user"
		if opts.System {
			unitPath = filepath.Join("/etc/systemd/system", LinuxServiceName+".service")
			args = []string{"is-active", LinuxServiceName + ".service"}
			scope = "systemd-system"
		}
		if _, err := os.Stat(unitPath); os.IsNotExist(err) {
			fmt.Fprintf(&buf, "Supervisor: %s (not installed at %s)\n", scope, unitPath)
		} else {
			out, _ := opts.RunCmd("systemctl", args...)
			state := strings.TrimSpace(out)
			if state == "" {
				state = "unknown"
			}
			fmt.Fprintf(&buf, "Supervisor: %s (%s)\nUnit: %s\n", scope, state, unitPath)
		}

	case "darwin":
		plistPath := filepath.Join(opts.HomeDir, "Library", "LaunchAgents", DarwinLaunchAgentLabel+".plist")
		if _, err := os.Stat(plistPath); os.IsNotExist(err) {
			fmt.Fprintf(&buf, "Supervisor: launchd (not installed at %s)\n", plistPath)
		} else {
			uid := fmt.Sprintf("%d", os.Getuid())
			out, err := opts.RunCmd("launchctl", "print", "gui/"+uid+"/"+DarwinLaunchAgentLabel)
			state := "loaded (gui)"
			if err != nil {
				out, err = opts.RunCmd("launchctl", "print", "user/"+uid+"/"+DarwinLaunchAgentLabel)
				if err != nil {
					state = "not loaded"
				} else {
					state = "loaded (user)"
				}
			}
			fmt.Fprintf(&buf, "Supervisor: launchd Aqua LaunchAgent (%s)\nPlist: %s\n", state, plistPath)
			if strings.Contains(out, "state = ") {
				for line := range strings.SplitSeq(out, "\n") {
					t := strings.TrimSpace(line)
					if strings.HasPrefix(t, "state = ") || strings.HasPrefix(t, "pid = ") {
						fmt.Fprintf(&buf, "  %s\n", t)
					}
				}
			}
		}

	case "windows":
		out, err := opts.RunPS(RenderWindowsStatusScript())
		if err != nil {
			return fmt.Errorf("querying Windows scheduled task %s: %w (%s)", WindowsTaskName, err, out)
		}
		if strings.TrimSpace(out) == "not-installed" {
			fmt.Fprintf(&buf, "Supervisor: windows-task (not installed: %s)\n", WindowsTaskName)
		} else {
			fmt.Fprintf(&buf, "Supervisor: windows-task (%s)\n", WindowsTaskName)
			for line := range strings.SplitSeq(out, "\n") {
				if t := strings.TrimSpace(line); t != "" {
					fmt.Fprintf(&buf, "  %s\n", t)
				}
			}
		}

	default:
		fmt.Fprintf(&buf, "Supervisor: unsupported on %s\n", opts.OS)
	}

	if opts.Config != nil {
		m := CollectMetrics(opts.Config.WorkRoot)
		fmt.Fprintf(&buf, "Control Plane: %s\nOS/Arch: %s/%s (gui_session=%v)\nMax Slots: %d\nLabels: %s\n",
			opts.Config.ControlPlaneURL,
			WireOS(opts.OS),
			WireArch(opts.Config.Arch),
			m.GUISession,
			opts.Config.MaxSlots,
			strings.Join(opts.Config.Labels, ", "),
		)
	}

	_, err := io.Copy(w, &buf)
	return err
}
