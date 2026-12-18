package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/an-lee/gh-sr/internal/agent"
)

func agentCmd() *cobra.Command {
	var agentCfgFlag string

	cmd := &cobra.Command{
		Use:   "agent",
		Short: "Run or supervise the Railyard JIT node agent on this host",
		Long: `Run the slim, cross-OS Railyard Node Agent directly on a build host.

Unlike push-over-SSH runner management (gh sr up/down), gh sr agent connects
outbound over HTTPS to Railyard's /nodes/api/v1/* control plane, reports host
metrics and GUI-session availability, pulls single-use JIT runner leases, and
executes official actions/runner instances with per-slot cache isolation and
OS-native process-tree cleanup.

Subcommands:
  gh sr agent run [--config ~/.gh-sr/agent.yml]
  gh sr agent install [--interactive | --service] [--system]
  gh sr agent uninstall [--system]
  gh sr agent status [--system]`,
	}

	cmd.PersistentFlags().StringVarP(&agentCfgFlag, "config", "c", "", "agent config file path (default ~/.gh-sr/agent.yml or $GH_SR_AGENT_CONFIG)")

	resolveAgentCfgPath := func() (string, error) {
		flagVal := agentCfgFlag
		if flagVal == "" {
			flagVal = cfgFile
		}
		return agent.DefaultConfigPath(flagVal)
	}

	cmd.AddCommand(
		agentRunCmd(resolveAgentCfgPath),
		agentInstallCmd(resolveAgentCfgPath),
		agentUninstallCmd(resolveAgentCfgPath),
		agentStatusCmd(resolveAgentCfgPath),
	)
	return cmd
}

func agentRunCmd(resolveCfgPath func() (string, error)) *cobra.Command {
	return &cobra.Command{
		Use:   "run",
		Short: "Run the Railyard node agent foreground loop (graceful drain on SIGTERM/SIGINT)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfgPath, err := resolveCfgPath()
			if err != nil {
				return err
			}
			cfg, err := agent.LoadConfig(cfgPath)
			if err != nil {
				return err
			}
			token, err := cfg.ResolveToken()
			if err != nil {
				return err
			}

			logger := slog.New(slog.NewTextHandler(cmd.ErrOrStderr(), &slog.HandlerOptions{
				Level: slog.LevelInfo,
			}))
			client := agent.NewClient(cfg.ControlPlaneURL, token, version, nil)
			a, err := agent.New(agent.Options{
				Config:       cfg,
				Client:       client,
				Logger:       logger,
				AgentVersion: version,
			})
			if err != nil {
				return err
			}

			loopCtx, cancelLoop := context.WithCancel(cmd.Context())
			defer cancelLoop()
			jobCtx, cancelJobs := context.WithCancel(context.Background())
			defer cancelJobs()

			sigCh := make(chan os.Signal, 2)
			signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
			defer signal.Stop(sigCh)

			go func() {
				sig, ok := <-sigCh
				if !ok {
					return
				}
				logger.Info("received shutdown signal; draining active jobs (send signal again to force abort)", "signal", sig.String())
				cancelLoop()

				if sig2, ok := <-sigCh; ok {
					logger.Warn("received second shutdown signal; aborting active jobs", "signal", sig2.String())
					cancelJobs()
				}
			}()

			return a.RunWithJobContext(loopCtx, jobCtx)
		},
	}
}

func agentInstallCmd(resolveCfgPath func() (string, error)) *cobra.Command {
	var interactive bool
	var service bool
	var system bool

	cmd := &cobra.Command{
		Use:   "install",
		Short: "Install the OS-native supervisor for gh sr agent (systemd, macOS Aqua LaunchAgent, or Windows Scheduled Task)",
		Long: `Install the OS-native background supervisor for gh sr agent:

  Linux:   writes ghsr.slice + railyard-node-agent.service (systemd user unit by default, or /etc/systemd/system with --system)
  macOS:   writes ~/Library/LaunchAgents/com.railyard.node-agent.plist with LimitLoadToSessionType=Aqua (preserves GUI Keychain/Xcode access)
  Windows: registers Scheduled Task RailyardNodeAgent:
             --interactive  AtLogOn + LogonType Interactive (Session 1 for GUI/WebView2/Flutter/screen-capture tests)
             --service      AtStartup + LogonType S4U (Session 0 for headless builds; default on Windows)`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if interactive && service {
				return fmt.Errorf("--interactive and --service are mutually exclusive")
			}
			cfgPath, err := resolveCfgPath()
			if err != nil {
				return err
			}
			cfg, err := agent.LoadConfig(cfgPath)
			if err != nil {
				return err
			}
			return agent.InstallSupervisor(cmd.OutOrStdout(), agent.SupervisorOpts{
				ConfigPath:  cfgPath,
				Config:      cfg,
				Interactive: interactive,
				Service:     service,
				System:      system,
			})
		},
	}
	cmd.Flags().BoolVar(&interactive, "interactive", false, "Windows: install as interactive logon task (Session 1 GUI automation)")
	cmd.Flags().BoolVar(&service, "service", false, "Windows: install as headless AtStartup task (Session 0 builds)")
	cmd.Flags().BoolVar(&system, "system", false, "Linux: install system-wide systemd unit in /etc/systemd/system")
	return cmd
}

func agentUninstallCmd(resolveCfgPath func() (string, error)) *cobra.Command {
	var system bool
	cmd := &cobra.Command{
		Use:   "uninstall",
		Short: "Stop and remove the OS-native supervisor for gh sr agent",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfgPath, _ := resolveCfgPath()
			return agent.UninstallSupervisor(cmd.OutOrStdout(), agent.SupervisorOpts{
				ConfigPath: cfgPath,
				System:     system,
			})
		},
	}
	cmd.Flags().BoolVar(&system, "system", false, "Linux: uninstall system-wide systemd unit from /etc/systemd/system")
	return cmd
}

func agentStatusCmd(resolveCfgPath func() (string, error)) *cobra.Command {
	var system bool
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show supervisor status, local metrics, and agent configuration summary",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfgPath, err := resolveCfgPath()
			if err != nil {
				return err
			}
			var cfg *agent.Config
			if loaded, lerr := agent.LoadConfig(cfgPath); lerr == nil {
				cfg = loaded
			}
			return agent.SupervisorStatus(cmd.OutOrStdout(), agent.SupervisorOpts{
				ConfigPath: cfgPath,
				Config:     cfg,
				System:     system,
			})
		},
	}
	cmd.Flags().BoolVar(&system, "system", false, "Linux: inspect system-wide systemd unit in /etc/systemd/system")
	return cmd
}
