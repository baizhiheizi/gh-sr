---
title: "Configuration"
weight: 20
---

# Configuration

## Config file location

When you do **not** pass `--config` / `-c`, the config file is chosen in this order:

1. **`GH_SR_CONFIG`** — path to a YAML file (absolute or relative to the current working directory).
2. **`~/.gh-sr/runners.yml`** — default after `gh sr init`.

There is no automatic discovery of `./config/runners.yml` in the current directory; use `GH_SR_CONFIG` or `-c` if your file lives elsewhere.

If you pass `-c /path/to/runners.yml`, that path is always used (and `GH_SR_CONFIG` is ignored).

Run `gh sr config path` to see which config file and `~/.gh-sr/env` path apply in your environment.

## Authentication

**gh sr** uses the [GitHub CLI](https://cli.github.com/) only: run **`gh auth login`** on the machine where you run gh sr. Do not use `github.pat` in YAML or `GITHUB_PAT` / `GITHUB_TOKEN` for gh sr (legacy `github.pat` is rejected at load time).

See [Authentication](authentication.md) for permissions and troubleshooting.

## Secrets (`~/.gh-sr/env`)

Before the YAML file is loaded, **gh sr** applies environment variables from **`~/.gh-sr/env`** if that file exists (dotenv-style: `KEY=value`, optional `export `, `#` comments). This is optional and intended for other tooling if needed — not for GitHub API tokens used by gh sr. Create the directory and file with `gh sr init`, or run `gh sr config edit-env`.

Keep `~/.gh-sr` permissions tight (`chmod 700 ~/.gh-sr`, `chmod 600 ~/.gh-sr/env` if you create files by hand).

## Example `runners.yml`

Edit `~/.gh-sr/runners.yml` (after `gh sr init`), or set `GH_SR_CONFIG` / `-c` to another YAML file. You can open the resolved file in `$VISUAL` or `$EDITOR` with `gh sr config edit`.

```yaml
hosts:
  my-laptop:
    addr: local              # run on the local machine (no SSH)
    # os and arch are auto-detected; override if needed

  mac-mini:
    addr: user@192.168.1.50
    os: darwin
    arch: arm64

  win-pc:
    addr: user@192.168.1.51
    os: windows
    arch: amd64

  vps-1:
    addr: root@203.0.113.10
    os: linux
    arch: amd64

runners:
  - name: enjoy-local
    repo: an-lee/enjoy
    host: my-laptop
    count: 1
    labels: [self-hosted, Linux, X64]

  - name: enjoy-mac
    repo: an-lee/enjoy
    host: mac-mini
    count: 1
    labels: [self-hosted, macOS, ARM64]

  - name: enjoy-win
    repo: an-lee/enjoy
    host: win-pc
    count: 1
    labels: [self-hosted, Windows, X64]

  - name: hangar-ci
    repo: an-lee/hangar
    host: vps-1
    count: 2
    labels: [self-hosted, Linux, X64]

  # Organization-level runner — shared across all repos in the org.
  # Create runner groups in GitHub org settings before referencing group:.
  - name: myorg-ci
    org: my-org
    group: ci-pool
    host: vps-1
    count: 4
    labels: [self-hosted, Linux, X64]
```

See [Organization runners](guides/org-runners.md) for runner groups, workflow targeting, and migrating from per-repo runners.

## Config reference

| Field | Description |
|---|---|
| `hosts.<name>.addr` | SSH target (`user@host` or `user@ip`), or `local` to run on the machine where gh sr is running. Remote commands run as that user; on Linux, privilege expectations for `setup` / `update` follow [Linux SSH user and privileges](host-setup.md#linux-ssh-user-and-privileges). |
| `hosts.<name>.os` | `linux`, `darwin`, or `windows`. Auto-detected when `addr` is `local`. **Only these three values are accepted** — anything else (typos like `Linux` / `Darwin`, or unsupported OSes like `freebsd` / `illumos`) now surfaces an explicit `unsupported host OS %q` error from disk-prune and related paths instead of silently using the POSIX implementation. |
| `hosts.<name>.arch` | `amd64` or `arm64`. Auto-detected when `addr` is `local`. |
| `hosts.<name>.capacity` | Optional host-wide budget: `cpu_budget_percent` (1–100, share of host CPU the fleet should stay within), `memory_reserve` (size kept free for the OS, e.g. `"8GiB"`), `max_slots` (hard ceiling on the summed `count` values on that host — config load **rejects** a config that exceeds it). Unset = no explicit budget; `gh sr doctor` still reports slot count against probed cores/RAM and warns on gross oversubscription. |
| `hosts.<name>.windows_ps` | Optional; **Windows hosts only.** Which executable runs remote PowerShell payloads: `powershell` (default, `powershell.exe`) or `pwsh` (`pwsh.exe`). gh sr uses `-EncodedCommand` so the user’s SSH default shell (cmd.exe or pwsh) does not break nested quoting. |
| `runners[].name` | Base name (instances become `name-1`, `name-2`, ...) |
| `runners[].repo` | GitHub `owner/repo`. Required unless `org` is set. Mutually exclusive with `org`. |
| `runners[].org` | GitHub organization name. Use instead of `repo` for org-level runners shared across all repos in the org. Mutually exclusive with `repo`. See [Organization runners](guides/org-runners.md). |
| `runners[].group` | Runner group name (org-level runners only). Passed as `--runnergroup` during registration. The group must already exist in GitHub org settings. |
| `runners[].host` | References a key under `hosts` |
| `runners[].count` | Number of parallel instances (default: 1) |
| `runners[].private_loopback` | Linux only. Opt in to a Bubblewrap-backed command wrapper for tests that need private loopback (default: `false`). |
| `runners[].ephemeral` | Boolean (default `false`). Register as a **single-job** runner: GitHub deregisters it after one job, so the process handles one job and exits. gh sr passes `--ephemeral` at registration; useful for org pools where you want a fresh workspace per job. A one-job instance does not restart itself — run `gh sr up` again (or drive it from your own supervisor) to get another slot. |
| `runners[].labels` | Labels for workflow `runs-on` matching. When **`count > 1`**, every instance additionally registers a per-instance alias `<label>-<N>` for each label (N = instance number, 1-based): a pool labelled `ci` registers `ci` on every instance plus `ci-1` on instance 1 and `ci-2` on instance 2, so a workflow can pin itself with `runs-on: [self-hosted, ci-2]` or shard heavy jobs across instances instead of every instance racing for the same queue. **Labels are written at registration time only** (`config.sh --labels`). Newly created instances pick the current set up at creation; existing instances keep their registration-time labels until re-registered — `gh sr update <name>` re-registers without touching the `runners.yml` entry, whereas `gh sr remove <name>` also drops that entry and would leave `gh sr up` nothing to bring back. Until then, the `gh sr status` LABELS column shows the configured set, which can differ from what GitHub actually has registered. |
| `runners[].cpus` | Optional string (Linux: systemd `CPUQuota`). Caps each instance's CPU share (e.g. `"8"` or `"1.5"`); empty (default) = uncapped. Exists so one CPU-saturating job cannot starve other projects sharing the host. **Note this caps CPU and memory only — not disk I/O**, so a write-heavy job can still saturate the disk. Applied when the instance's systemd unit is (re)installed (`gh sr service install`), and via an svc drop-in at setup for svc.sh-managed units; on macOS/Windows it is recorded but not enforced. |
| `runners[].memory` | Optional string (Linux: systemd `MemoryMax`). Caps each instance's RAM, bounding swap pressure a runaway job puts on the host. Grammar is a decimal mantissa + optional `k`/`m`/`g`/`t`/`p` suffix (e.g. `"12g"`, `"512Mi"`, `"1073741824"`); values below the 6 MiB sanity floor are rejected at config load. Practical floor: **≥ 4g** — each instance runs the .NET runner plus the job itself. Empty (default) = uncapped. Same application points as `cpus`. |
| `npm_registry` | Optional top-level string. Written to the runner user's `~/.npmrc` during setup (read by npm/npx/pnpm/bun) to route installs through a regional mirror (e.g. `https://registry.npmmirror.com`). Empty = npm's default registry. Applied at `gh sr setup` time; existing instances pick it up on re-setup (`gh sr update`). |

### Private loopback for tests

Set `private_loopback: true` on a Linux pool. `gh sr setup <pool>` installs
Bubblewrap if needed and tests that the runner user can create a network
namespace. On hosts without passwordless sudo, preinstall `bubblewrap`.
`gh sr doctor` checks whether the namespace can actually be created.

Restart an existing pool during an idle window after setup so its listeners
read the new environment. A workflow can then run selected commands with:

```yaml
- run: '"$GH_SR_PRIVATE_LOOPBACK" flutter test --no-pub'
```

The command can reach its own local services but has no external network
interfaces. Resolve dependencies and prefetch assets in earlier steps.
To remove the wrapper and environment variable from existing instances after
disabling the option, run `gh sr update <pool>` during an idle window.

### `npm_registry:` — npm registry override

Optional top-level string. When set, `gh sr setup` writes it to the runner user's `~/.npmrc` — the one mechanism npm, npx, pnpm and bun all read under the runner user — so installs route through a regional mirror reachable without the WAN proxy (e.g. `https://registry.npmmirror.com`). Empty = npm's default `registry.npmjs.org`.

Configs that still contain the removed container-mode keys (`runner_mode`, `profile`, `awf_service_bridge`, `agentic_mcp_*`, `container_runner_image`, `cache`, `registry_mirror`, `shared_caches`) **fail to load** with a migration message — delete them. gh sr is native-only as of 1.0.0; see the [changelog](https://github.com/baizhiheizi/gh-sr/blob/main/CHANGELOG.md#100---2026-12-14).

## Recent behavior changes

These are user-visible changes to how `gh sr` interprets config. Internal refactors, test additions, and microbenchmarks are not listed here.

- **Per-instance label aliases with `count > 1`** (PR #641, issue #640) — every instance now also registers `<label>-<N>` for each of its labels (`ci-1`, `ci-2`), so workflows can pin or shard via `runs-on: [self-hosted, ci-2]`. Existing instances only pick this (or any `labels:` change) up at their next **registration**: new instances get it when created; already-registered ones need `gh sr update <name>`, which re-registers without touching the `runners.yml` entry (`gh sr remove <name>` would also drop that entry and leave `gh sr up` nothing to bring back). The `gh sr status` LABELS column reflects the configured set and can run ahead of what GitHub has registered until then.
- **`runners[].cpus` / `runners[].memory`** (PR #641, issue #640) — optional per-instance caps so one CPU- or RAM-heavy job cannot starve other projects sharing the host. On Linux they map to systemd `CPUQuota`/`MemoryMax`; memory is validated at config load (including a 6 MiB sanity floor). Caps do not cover disk I/O.

- **GitHub registration URL now has a single source of truth** (PR #142) — Registration goes through `(*RunnerConfig).GitHubRegistrationURL()`. When both `repo` and `org` are set in a runner block, **`org` wins**. This is the same precedence used by `Scope()` / `ScopeTarget()`. If you had `org` and `repo` set together, treat that as a config error and remove the field you don't want.
- **Unsupported `hosts.*.os` values now error explicitly** (PR #141) — Disk-prune and related disk-management paths used to silently fall into the POSIX branch for any unknown `h.OS` value. They now return an explicit `unsupported host OS %q` error for values outside `{linux, darwin, windows}` (typos like `Linux` / `Darwin`, or unsupported OSes like `freebsd` / `illumos`). Fix `hosts.*.os` in `runners.yml` if you see this error.
