package agent

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRenderLinuxUnits(t *testing.T) {
	cfg := &Config{
		CPUs:       "16",
		Memory:     "40g",
		MemoryHigh: "32g",
		IOWeight:   50,
		Slice:      "ghsr.slice",
	}
	slice, err := RenderLinuxSliceUnit(cfg)
	if err != nil {
		t.Fatalf("RenderLinuxSliceUnit: %v", err)
	}
	for _, want := range []string{
		"[Slice]",
		"CPUQuota=1600%",
		"MemoryMax=42949672960",
		"MemoryHigh=34359738368",
		"IOWeight=50",
	} {
		if !strings.Contains(slice, want) {
			t.Errorf("slice unit missing %q;\ngot:\n%s", want, slice)
		}
	}

	unit := RenderLinuxServiceUnit("/usr/local/bin/gh-sr", "/home/an-lee/.gh-sr/agent.yml", cfg, false, "", "")
	for _, want := range []string{
		"Slice=ghsr.slice",
		"ExecStart=/usr/local/bin/gh-sr agent run --config /home/an-lee/.gh-sr/agent.yml",
		"KillMode=process",
		"KillSignal=SIGTERM",
		"TimeoutStopSec=30min",
		"Restart=always",
		"WantedBy=default.target",
	} {
		if !strings.Contains(unit, want) {
			t.Errorf("service unit missing %q;\ngot:\n%s", want, unit)
		}
	}
}

func TestRenderDarwinLaunchAgentPlist(t *testing.T) {
	plist := RenderDarwinLaunchAgentPlist("/opt/homebrew/bin/gh-sr", "/Users/an-lee/.gh-sr/agent.yml", "/Users/an-lee/.gh-sr/agent/logs")
	for _, want := range []string{
		"<string>com.railyard.node-agent</string>",
		"<key>LimitLoadToSessionType</key>",
		"<string>Aqua</string>",
		"<key>ProcessType</key>",
		"<string>Interactive</string>",
		"<key>RunAtLoad</key>",
		"<key>KeepAlive</key>",
		"<string>/opt/homebrew/bin/gh-sr</string>",
		"<string>agent</string>",
		"<string>run</string>",
		"<string>--config</string>",
		"<string>/Users/an-lee/.gh-sr/agent.yml</string>",
	} {
		if !strings.Contains(plist, want) {
			t.Errorf("plist missing %q;\ngot:\n%s", want, plist)
		}
	}
}

func TestRenderWindowsInstallScript_InteractiveVsService(t *testing.T) {
	interactivePS := RenderWindowsInstallScript(`C:\tools\gh-sr.exe`, `C:\Users\ally\.gh-sr\agent.yml`, `C:\Users\ally\.gh-sr\agent`, true)
	for _, want := range []string{
		"RailyardNodeAgent",
		"[Security.Principal.WindowsIdentity]::GetCurrent().Name",
		"-AtLogOn -User $user",
		"-LogonType Interactive",
		"$st.ExecutionTimeLimit = 'PT0S'",
		"-RestartCount 999",
		`agent run --config`,
	} {
		if !strings.Contains(interactivePS, want) {
			t.Errorf("interactive PS missing %q;\ngot:\n%s", want, interactivePS)
		}
	}

	servicePS := RenderWindowsInstallScript(`C:\tools\gh-sr.exe`, `C:\Users\ally\.gh-sr\agent.yml`, `C:\Users\ally\.gh-sr\agent`, false)
	for _, want := range []string{
		"RailyardNodeAgent",
		"[Security.Principal.WindowsIdentity]::GetCurrent().Name",
		"-AtStartup",
		"-LogonType S4U",
		"$st.ExecutionTimeLimit = 'PT0S'",
	} {
		if !strings.Contains(servicePS, want) {
			t.Errorf("service PS missing %q;\ngot:\n%s", want, servicePS)
		}
	}
}

func TestSupervisorLifecycle_LinuxDarwinWindows(t *testing.T) {
	t.Run("mutually exclusive flags rejected", func(t *testing.T) {
		err := InstallSupervisor(nil, SupervisorOpts{Interactive: true, Service: true, ConfigPath: "/tmp/a.yml"})
		if err == nil || !strings.Contains(err.Error(), "mutually exclusive") {
			t.Fatalf("expected mutually exclusive error, got: %v", err)
		}
	})

	t.Run("linux user install status uninstall", func(t *testing.T) {
		home := t.TempDir()
		var cmds []string
		runCmd := func(name string, args ...string) (string, error) {
			cmds = append(cmds, name+" "+strings.Join(args, " "))
			if len(args) >= 2 && args[1] == "is-active" {
				return "active", nil
			}
			return "", nil
		}
		cfg := &Config{
			ControlPlaneURL: "https://x1.tailnet.ts.net",
			MaxSlots:        4,
			Labels:          []string{"self-hosted", "Linux", "X64"},
			WorkRoot:        filepath.Join(home, ".gh-sr", "agent"),
			CPUs:            "16",
			Memory:          "40g",
			Slice:           "ghsr.slice",
			OS:              "linux",
			Arch:            "amd64",
		}
		opts := SupervisorOpts{
			ConfigPath: filepath.Join(home, ".gh-sr", "agent.yml"),
			Config:     cfg,
			Executable: "/usr/local/bin/gh-sr",
			OS:         "linux",
			HomeDir:    home,
			RunCmd:     runCmd,
		}

		var out bytes.Buffer
		if err := InstallSupervisor(&out, opts); err != nil {
			t.Fatalf("InstallSupervisor(linux): %v", err)
		}
		sliceFile := filepath.Join(home, ".config", "systemd", "user", "ghsr.slice")
		unitFile := filepath.Join(home, ".config", "systemd", "user", LinuxServiceName+".service")
		if _, err := os.Stat(sliceFile); err != nil {
			t.Errorf("expected ghsr.slice at %s: %v", sliceFile, err)
		}
		if _, err := os.Stat(unitFile); err != nil {
			t.Errorf("expected service unit at %s: %v", unitFile, err)
		}

		out.Reset()
		if err := SupervisorStatus(&out, opts); err != nil {
			t.Fatalf("SupervisorStatus(linux): %v", err)
		}
		if !strings.Contains(out.String(), "systemd-user (active)") {
			t.Errorf("unexpected status output:\n%s", out.String())
		}

		out.Reset()
		if err := UninstallSupervisor(&out, opts); err != nil {
			t.Fatalf("UninstallSupervisor(linux): %v", err)
		}
		if _, err := os.Stat(unitFile); !os.IsNotExist(err) {
			t.Errorf("expected unit file removed after uninstall")
		}
	})

	t.Run("darwin Aqua LaunchAgent install status uninstall", func(t *testing.T) {
		home := t.TempDir()
		var cmds []string
		runCmd := func(name string, args ...string) (string, error) {
			cmds = append(cmds, name+" "+strings.Join(args, " "))
			if len(args) >= 1 && args[0] == "print" {
				return "state = running\npid = 12345\n", nil
			}
			return "", nil
		}
		opts := SupervisorOpts{
			ConfigPath: filepath.Join(home, ".gh-sr", "agent.yml"),
			Config:     &Config{ControlPlaneURL: "https://x1.ts.net", MaxSlots: 1, Labels: []string{"self-hosted", "macOS"}, OS: "darwin", Arch: "arm64"},
			Executable: "/opt/homebrew/bin/gh-sr",
			OS:         "darwin",
			HomeDir:    home,
			RunCmd:     runCmd,
		}

		var out bytes.Buffer
		if err := InstallSupervisor(&out, opts); err != nil {
			t.Fatalf("InstallSupervisor(darwin): %v", err)
		}
		plistPath := filepath.Join(home, "Library", "LaunchAgents", DarwinLaunchAgentLabel+".plist")
		raw, err := os.ReadFile(plistPath)
		if err != nil {
			t.Fatalf("expected plist at %s: %v", plistPath, err)
		}
		if !strings.Contains(string(raw), "<string>Aqua</string>") {
			t.Errorf("plist missing Aqua session type:\n%s", string(raw))
		}

		out.Reset()
		if err := SupervisorStatus(&out, opts); err != nil {
			t.Fatalf("SupervisorStatus(darwin): %v", err)
		}
		if !strings.Contains(out.String(), "Aqua LaunchAgent (loaded (gui))") {
			t.Errorf("unexpected darwin status:\n%s", out.String())
		}

		if err := UninstallSupervisor(&out, opts); err != nil {
			t.Fatalf("UninstallSupervisor(darwin): %v", err)
		}
		if _, err := os.Stat(plistPath); !os.IsNotExist(err) {
			t.Errorf("expected plist removed after uninstall")
		}
	})

	t.Run("windows interactive install status uninstall", func(t *testing.T) {
		var scripts []string
		runPS := func(script string) (string, error) {
			scripts = append(scripts, script)
			if strings.Contains(script, "logon_type=") {
				return "state=Running\nlogon_type=Interactive", nil
			}
			return "", nil
		}
		opts := SupervisorOpts{
			ConfigPath:  `C:\Users\ally\.gh-sr\agent.yml`,
			Config:      &Config{ControlPlaneURL: "https://x1.ts.net", MaxSlots: 1, Labels: []string{"self-hosted", "Windows"}, WorkRoot: `C:\Users\ally\.gh-sr\agent`, OS: "windows", Arch: "amd64"},
			Executable:  `C:\tools\gh-sr.exe`,
			OS:          "windows",
			HomeDir:     `C:\Users\ally`,
			Interactive: true,
			RunPS:       runPS,
		}

		var out bytes.Buffer
		if err := InstallSupervisor(&out, opts); err != nil {
			t.Fatalf("InstallSupervisor(windows): %v", err)
		}
		if len(scripts) == 0 || !strings.Contains(scripts[0], "-LogonType Interactive") {
			t.Errorf("expected Interactive logon script, got: %v", scripts)
		}

		out.Reset()
		if err := SupervisorStatus(&out, opts); err != nil {
			t.Fatalf("SupervisorStatus(windows): %v", err)
		}
		if !strings.Contains(out.String(), "logon_type=Interactive") {
			t.Errorf("unexpected windows status:\n%s", out.String())
		}

		if err := UninstallSupervisor(&out, opts); err != nil {
			t.Fatalf("UninstallSupervisor(windows): %v", err)
		}
	})
}

func TestMetricsParsers(t *testing.T) {
	if got := parseProcLoad1m("1.42 0.98 0.55 2/412 12345\n"); got != 1.42 {
		t.Errorf("parseProcLoad1m = %v, want 1.42", got)
	}
	total, avail := parseProcMeminfoMB("MemTotal:       62914560 kB\nMemFree:         4096000 kB\nMemAvailable:   43008000 kB\n")
	if total != 61440 || avail != 42000 {
		t.Errorf("parseProcMeminfoMB = (%d, %d), want (61440, 42000)", total, avail)
	}
	if got := parseDarwinLoad1m("{ 2.35 1.80 1.20 }\n"); got != 2.35 {
		t.Errorf("parseDarwinLoad1m = %v, want 2.35", got)
	}
	vmOut := `Mach Virtual Memory Statistics: (page size of 16384 bytes)
Pages free:                               10240.
Pages active:                             50000.
Pages inactive:                           20480.
Pages speculative:                         1024.
Pages purgeable:                           1024.
`
	if got := parseDarwinVMStatAvailMB(vmOut, 16384); got != 512 {
		t.Errorf("parseDarwinVMStatAvailMB = %d, want 512", got)
	}
	if !isDarwinAquaSession("Aqua\n") {
		t.Error("expected Aqua to be detected as GUI session")
	}
	if isDarwinAquaSession("Background\n") {
		t.Error("expected Background not to be detected as GUI session")
	}
}
