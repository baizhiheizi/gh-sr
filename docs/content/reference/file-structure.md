---
title: "File Structure"
weight: 10
---

# File structure

Layout of this repository (module `github.com/an-lee/gh-sr`; GitHub repo `baizhiheizi/gh-sr`):

```text
gh-sr/                      # repository root (GitHub: gh-sr)
  cmd/
    gh-sr/
      main.go               # CLI entry point (binary name: gh-sr; command: gh sr)
  internal/
    autostart/              # systemd / launchd / Windows task install, Detect/Start/Stop, quotas
    config/                 # runners.yml parsing, validation, templates, ~/.gh-sr/env, paths
    diskschedule/           # `gh sr disk schedule` timer install/parse on this machine
    doctor/                 # `gh sr doctor` diagnostics (local, GitHub API, host, capacity)
    editor/                 # $VISUAL / $EDITOR / platform default
    fanout/                 # bounded per-item fan-out (ordered results, serialised writer)
    host/                   # SSH connection and `addr: local` command execution (Executor)
    hostshell/              # POSIX / PowerShell snippets shared by the remote probes
    ops/                    # setup/up/down/restart/update/status/logs/cleanup (CLI + TUI)
    probe/                  # tagged one-round-trip probe wire format (emit + parse)
    runner/                 # native install, status probes, job hooks, GitHub API, disk
    session/                # config → token → Manager wiring every entry point uses
    table/                  # width-aware table rendering (CLI + dashboard)
    testutil/               # MockExecutor, in-process SSH server, round-trip accounting
    tui/                    # interactive dashboard (model, views, styles)
  config/
    runners.yml             # Example YAML (not auto-loaded; use GH_SR_CONFIG or -c)
  scripts/
    gh-extension-release-build.sh   # cross-compile matrix invoked by the release workflow
    benchstat/              # benchmark comparison tool used by bench-compare
  docs/                     # Hugo source (this site)
  go.mod
  go.sum
```

Every runner is native — there is no container-mode package or runner image directory.
The actions runner is downloaded, cached per host, and run as an ordinary process; jobs
that use `container:` / `services:` talk to the host Docker daemon.
