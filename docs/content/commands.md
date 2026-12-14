---
title: "Commands"
weight: 50
---

# Commands

Running **`gh sr` with no subcommand** opens the interactive dashboard on a **TTY** (same as `gh sr dashboard`). If stdout is not a terminal (for example in a pipe or CI), gh sr prints a short hint to stderr and exits successfully; use `gh sr status` or `gh sr --help` in those environments.

```bash
gh sr                      # Open dashboard (TTY only; see above)
gh sr init [--force] [--quick]    # Create ~/.gh-sr with template runners.yml and env file (--quick: interactive setup)
gh sr doctor [--strict] [--fix]                # Check config, GitHub API, and host prerequisites
gh sr setup [names...]     # Install runner binary and configure on hosts
gh sr up [names...]        # Start runners
gh sr down [names...]      # Stop runners
gh sr restart [names...]   # Stop then start
gh sr status               # Show status table
gh sr hosts                # Show host resource usage (CPU, memory, disk, load, uptime)
gh sr logs <name>          # Show recent logs from a runner
gh sr cleanup              # Remove offline/ghost runners from GitHub
gh sr disk                 # Show per-instance disk usage under ~/.gh-sr/runners
gh sr disk prune           # Reclaim disk on idle runners (use --yes to execute)
gh sr disk schedule install   # Daily automatic disk prune on this machine
gh sr update [names...]    # Update runner binary (remove + setup + start)
gh sr service install [--system] [names...]   # OS autostart (systemd / launchd / task)
gh sr service uninstall [names...]            # Remove gh sr-installed autostart
gh sr service status [names...]               # Autostart + unit state
gh sr service cleanup [--dry-run]             # Remove orphan autostart units + runner dirs not in runners.yml
gh sr config path          # Print resolved config and ~/.gh-sr/env paths
gh sr config show          # Print resolved configuration (token source summarized)
gh sr config edit          # Edit resolved runners.yml in $VISUAL / $EDITOR
gh sr config edit-env      # Edit ~/.gh-sr/env in $VISUAL / $EDITOR
gh sr config validate      # Validate config (exit 0 if OK)
gh sr dashboard            # Same as bare gh sr: launch interactive TUI dashboard
gh sr version              # Print gh sr version
gh sr remove [names...]    # Remove runners from hosts + GitHub + config (no re-setup)
```

Use `gh sr add host <name> <addr>` and `gh sr add runner <name>` to append hosts and runners to your resolved `runners.yml` from the CLI; see [Add host / runner](#add-host--runner) below for flags and examples.

The dashboard includes live status, per-runner actions (setup, up, down, restart, update, logs), global actions (doctor, cleanup, show/validate/edit config and env), and host/repo filters. Press `h` to open the host metrics panel (CPU, memory, disk, load, uptime) or `?` for the full key map. When a runner is busy, the `JOB` column shows which repo's workflow it is executing (`<owner>/<repo> · <workflow>`, recorded on the host by the job-started hook and removed when the job completes; only shown while GitHub reports the runner busy). Existing runners pick the marker up after `gh sr update <name>`; Windows runners (no deployed hooks yet) show `-`.

**Backward compatibility:** older releases treated `gh sr config` as “print configuration”. That is now `gh sr config show`; plain `gh sr config` lists subcommands. Older scripts that expected bare `gh sr` to print usage should use `gh sr --help` instead.

## Filters

All commands accept `--host` and `--repo` flags:

```bash
gh sr doctor --host mac-mini
gh sr status --host mac-mini
gh sr logs myapp-1 --host win-pc   # disambiguate when the same instance name exists on multiple hosts
gh sr up --repo an-lee/enjoy
gh sr down enjoy-win-1
```

## Doctor

`gh sr doctor` validates local paths, configuration, GitHub API access, and host prerequisites. Checks are scoped to runners matching `--host` / `--repo` filters:

- Host prerequisites: DNS resolution, curl/tar (or PowerShell on Windows), runner install dirs, Linux passwordless sudo when needed for setup.
- Capacity posture per host: summed slot counts against probed cores/RAM and any `hosts[].capacity` budget.

By default only **FAIL** lines produce a non-zero exit. Use **`--strict`** to fail on **WARN** as well (useful in CI). Use **`--fix`** to re-run `gh sr setup` when doctor reports failures, then always re-run doctor; the final exit code reflects the post-fix result.

## Quick start sequence

```bash
# 0. Verify config, GitHub access, and hosts (optional but recommended)
gh sr doctor

# 1. Set up runners on all hosts
gh sr setup

# 2. Start everything
gh sr up

# 3. Check status
gh sr status

# 4. Launch dashboard for live monitoring (or run `gh sr` alone on a TTY)
gh sr
# gh sr dashboard   # equivalent
```

For what each lifecycle command does on the host, see [Architecture — Lifecycle commands](architecture.md#lifecycle-commands-what-they-do).

## Add host / runner

The `gh sr add` subcommands append a new entry to your resolved `runners.yml` so you do not have to edit YAML by hand. Both subcommands resolve the config via `gh sr --config` (default `~/.gh-sr/runners.yml`), append the entry, and rewrite the file in place — comments and other entries are preserved, and the file is re-serialized in canonical YAML style — then print a confirmation line to stdout.

```bash
gh sr add host vps-1 user@vps.example             # name + user@host (port optional)
gh sr add host mac-mini user@192.168.1.50:2222    # custom SSH port
gh sr add host win-pc user@10.0.0.5                # Windows hosts work the same way

gh sr add runner backend-1 --repo owner/repo --host vps-1
gh sr add runner backend-1 --repo owner/repo --host vps-1 --count 3
gh sr add runner backend-1 --repo owner/repo --host vps-1 --labels linux,x64,docker
gh sr add runner backend-1 --repo owner/repo --host vps-1 --ephemeral
gh sr add runner org-runner --org my-org --group my-group --host vps-1   # org-level + group
```

**Flags — `gh sr add host <name> <addr>`:** positional `<name>` and `<addr>` only. The addr accepts `user@host`, `user@host:port`, `host`, or `host:port`. `os` and `arch` are auto-detected over SSH on the next `setup` / `up` / `doctor` run.

**Flags — `gh sr add runner <name>`:**

- `--repo owner/repo` *or* `--org my-org` — exactly one is required; the runner is scoped to that target.
- `--host <name>` — required, must match an existing host entry.
- `--count <n>` — number of parallel instances, registered as `<name>-1` … `<name>-N` (default 1).
- `--labels a,b,c` — GitHub runner labels; auto-generated from the host OS/arch when omitted.
- `--ephemeral` — register as a single-job runner that GitHub deregisters after one job.
- `--group <name>` — assign the runner to a runner group (org-level runners only).

After either subcommand, run `gh sr doctor && gh sr setup && gh sr up` to roll the new host/runner out. For background and field-by-field reference, see the [Organization runners guide](https://baizhiheizi.github.io/gh-sr/guides/org-runners/) (for `--org` / `--group`) and [Host setup](host-setup.md) (for the full `host:` / `runner:` schema).

## Remove runner

**`gh sr remove`** removes each runner from its host, deregisters it from GitHub, and drops the entry from your resolved `runners.yml`. It does **not** re-setup afterward (use `gh sr update` if you want a tear-down + setup). The same filters as the runner lifecycle commands apply (`--host`, `--repo`):

```bash
gh sr remove backend-1           # remove one runner (stops + deregisters + drops config entry)
gh sr remove --host vps-1        # remove every runner on vps-1
gh sr remove --repo owner/web    # remove every runner scoped to owner/web
```

## Host metrics

**`gh sr hosts`** collects and displays real-time resource usage from every configured host over SSH. All hosts are queried **concurrently**, so the command completes in roughly the time it takes to collect metrics from the slowest single host regardless of how many hosts you have configured:

```
HOST         CPU%   MEM              DISK              LOAD             UPTIME
──────────────────────────────────────────────────────────────────────────────
mac-mini      12%   3.2 / 16.0 GiB   45 / 500 GiB     0.42 0.38 0.31  5 days
linux-vps     55%   1.8 /  4.0 GiB    8 /  80 GiB     1.20 0.95 0.80  12 days
win-pc         8%   6.1 / 32.0 GiB   80 / 500 GiB     -               3 days
```

The same panel is available interactively in `gh sr dashboard` by pressing `h`.

Use `--host` to limit output to a single host:

```bash
gh sr hosts --host mac-mini
```

> **Note:** Load averages are not available on Windows and show as `-`.

## Disk usage and cleanup

Runner workspaces under `~/.gh-sr/runners/<instance>` accumulate job checkouts (`_work`) and temp files (`_temp`). `gh sr disk usage` breaks down total/work/temp per instance; `gh sr disk prune` reclaims them on idle runners.

```bash
gh sr disk usage                    # breakdown per host/instance
gh sr disk usage --host my-linux    # filter by host
gh sr disk prune --dry-run          # preview reclaim (default without --yes)
gh sr disk prune --yes              # clear _work/_temp on idle runners
gh sr disk prune --yes --prune-docker  # also prune unused host docker images/build cache (once per host)
gh sr disk prune --yes --include-orphans     # also remove dirs not in runners.yml
gh sr disk prune --yes --force               # also prune runners whose GitHub status is unknown
gh sr disk schedule install         # daily prune at 03:00 on this machine
gh sr disk schedule status
gh sr disk schedule uninstall
```

**Notes:**

- The `_work`/`_temp` clear is skipped on busy runners (active job on GitHub) and on runners whose GitHub status cannot be determined unless `--force` is passed. `--prune-docker` only removes images/build cache nothing references, so it is safe to run any time.
- Container jobs (`container:`/`services:`) run on the host Docker daemon and share its image store; dangling volumes from service containers removed without `-v` accumulate there — `--prune-docker` does not remove volumes, use `docker volume prune` yourself if needed.
- `gh sr cleanup` removes **offline GitHub registrations** only — it does not free disk. Use `gh sr disk prune` for workspace cleanup.
- `gh sr doctor` warns when any instance directory exceeds 50 GiB (including orphan dirs).
- `gh sr disk schedule install` runs on **this machine** (where you run gh), not on runner hosts. Ensure `gh` is on PATH, `gh auth login` is done, and `~/.gh-sr/env` contains any tokens needed for remote hosts. On Linux headless servers, run `loginctl enable-linger $USER` so the systemd user timer runs without an interactive login. SSH keys for remote hosts must be available to the scheduled job's user environment.
