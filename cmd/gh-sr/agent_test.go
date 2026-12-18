package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAgentCmd_SubcommandsAndFlags(t *testing.T) {
	t.Run("exposes run install uninstall status subcommands", func(t *testing.T) {
		cmd := agentCmd()
		var buf bytes.Buffer
		cmd.SetOut(&buf)
		cmd.SetArgs([]string{"--help"})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("agent --help: %v", err)
		}
		help := buf.String()
		for _, sub := range []string{"run", "install", "uninstall", "status"} {
			if !strings.Contains(help, sub) {
				t.Errorf("agent --help missing subcommand %q;\n%s", sub, help)
			}
		}
	})

	t.Run("install rejects mutually exclusive --interactive and --service", func(t *testing.T) {
		cmd := agentCmd()
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetArgs([]string{"install", "--interactive", "--service"})
		err := cmd.Execute()
		if err == nil || !strings.Contains(err.Error(), "mutually exclusive") {
			t.Fatalf("expected mutually exclusive error, got: %v", err)
		}
	})

	t.Run("status reads explicit --config path cleanly", func(t *testing.T) {
		tmp := t.TempDir()
		t.Setenv("HOME", tmp)
		t.Setenv("GH_SR_AGENT_TOKEN", "test-tok")
		cfgPath := filepath.Join(tmp, "agent.yml")
		cfgYAML := "control_plane_url: https://x1.tailnet.ts.net\nmax_slots: 3\nlabels:\n  - self-hosted\n  - Linux\n"
		if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
			t.Fatal(err)
		}

		cmd := agentCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetArgs([]string{"status", "--config", cfgPath})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("agent status: %v", err)
		}
		got := out.String()
		if !strings.Contains(got, "https://x1.tailnet.ts.net") || !strings.Contains(got, "Max Slots: 3") {
			t.Errorf("unexpected agent status output:\n%s", got)
		}
	})
}
