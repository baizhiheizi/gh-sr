---
title: "Introduction"
weight: 2
---

# Introduction

## The Problem

Self-hosted GitHub Actions runners give you more control over your CI/CD infrastructure — but managing them across multiple machines is tedious. To add a new runner you must SSH into each machine, download the runner software, configure it, start the process, and remember which machine has what. Monitoring, updating, and restarting runners means touching every machine individually. As the number of runners and machines grows, this overhead becomes unmanageable.

## What is gh sr?

**gh sr** is a CLI control plane that manages self-hosted GitHub Actions runners on remote machines from a single host — typically your laptop. Instead of SSHing into each machine, you describe your infrastructure in a YAML file and run commands like `gh sr setup`, `gh sr up`, and `gh sr status` to manage everything from one place.

gh sr handles:

- **Installation** — Downloads, caches, and configures the stock GitHub Actions runner software on each host
- **Lifecycle** — Starts, stops, and restarts native runner processes
- **Monitoring** — Pulls real-time status (including the job a busy runner is executing) and logs from each host and the GitHub API
- **Autostart** — Installs system services so runners survive reboots
- **Maintenance** — Disk usage and pruning, orphan cleanup, runner version updates

## How It Works

```
Your laptop (control plane)          Runner hosts
                                    ──────────────
  gh sr CLI ──────────────────────────►  Mac mini
        │                              Linux VPS
        │                              Windows PC
        │                              localhost
        │
        ▼
  ~/.gh-sr/runners.yml  (your config)
  gh auth login         (GitHub CLI token on the control machine)
```

1. **Config** — You describe hosts and runners in `~/.gh-sr/runners.yml`
2. **Connect** — gh sr reaches each host over SSH (or runs locally with `addr: local`)
3. **Install** — `gh sr setup` downloads the runner software (one cached tarball per host and version), installs its dependencies once per host, registers each instance using credentials from **`gh auth login`**, and writes the per-instance job hooks
4. **Manage** — `gh sr up` / `gh sr down` start and stop the runner processes
5. **Monitor** — `gh sr status` and `gh sr dashboard` show running state from each host alongside GitHub's online/offline view

```
  gh sr dashboard                                              3 runners

  INSTANCE      HOST         REPO                MODE    VERSION  LOCAL    GITHUB
  ───────────────────────────────────────────────────────────────────────────────
  runner-1      mac-mini     org/backend         native  2.331.0  running  online
  runner-2      linux-vps    org/frontend        native  2.331.0  running  busy
  runner-3      win-pc       org/infra           native  -        stopped  offline

  [enter] runner actions  [g] global menu  [f] filter  [j/k] navigate
```

Only the machine where gh sr runs needs the gh sr binary. Target hosts only need SSH access (or nothing extra for `addr: local`).

## Key Concepts

### Control plane vs execution plane

gh sr is a **control plane only**. The gh sr CLI runs on your machine and issues commands. The actual runner process always runs on the **target host** defined in your config — not on the machine where gh sr executes.

### Hosts

A **host** is a machine (physical or virtual) where runners run. You specify it in `runners.yml` as an address — either `addr: local` to run runners on the same machine as gh sr, or `user@hostname` for an SSH connection.

### Runners

A **runner** is a declared runner instance in your config. Each runner has a name, a target host, an OS type, a `count`, and labels. You can run multiple instances of the same runner with `count` — for example, `count: 4` creates `myrunner-1`, `myrunner-2`, `myrunner-3`, and `myrunner-4` on the same host.

### Native execution

Every runner runs **natively**: the stock actions runner is installed under `~/.gh-sr/runners/<instance>` and runs as an ordinary process (or under systemd / launchd / a scheduled task once you install `gh sr service`). Multiple pools and projects can share one host.

Jobs that use `container:` / `services:`, or run `docker` themselves, talk to the **host's** Docker daemon — gh sr does not run a per-runner Docker-in-Docker daemon. Per-instance `cpus` / `memory` caps are enforced as systemd quotas on Linux.

Container/DinD mode and GitHub Agentic Workflows (`gh-aw`) support were removed in **1.0.0**. Configs that still carry `runner_mode`, `profile`, `cache`, `registry_mirror`, `shared_caches`, or `container_runner_image` fail to load with a migration message; see the [changelog](https://github.com/baizhiheizi/gh-sr/blob/main/CHANGELOG.md) for the full removal list.

### Config and secrets

- **`~/.gh-sr/runners.yml`** — Declares all hosts and runners (OS, count, labels, resource caps, etc.)
- **`~/.gh-sr/env`** — Optional dotenv file for other tooling; GitHub API access for gh sr is via **`gh auth login`** only

### Instances

When `count` is greater than 1, gh sr creates multiple instances of a runner on the same host, each with its own directory, process, and credentials. Instances are named `<runner-name>-1`, `<runner-name>-2`, and so on.
