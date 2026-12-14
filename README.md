# Self-hosted runner manager for GitHub (`gh sr`)

**Self-hosted runner manager for GitHub** is a [GitHub CLI](https://cli.github.com/) extension for managing self-hosted [GitHub Actions](https://docs.github.com/en/actions) runners across many machines from one place—usually your laptop. It connects over **SSH** (or runs **locally** with `addr: local`), installs and starts runners, and gives you a **terminal UI** for day-to-day operations.

**Repository:** [github.com/baizhiheizi/gh-sr](https://github.com/baizhiheizi/gh-sr)  
**Go module:** `github.com/an-lee/gh-sr` (the declared module path; it is what `go install` and imports use).

## Features

- One set of commands for **Linux**, **macOS**, and **Windows** runners (`setup`, `up`, `down`, `status`, `logs`, `service`, …).
- **Declarative YAML** for hosts and runners; GitHub API auth via **`gh auth login`** only.
- **Native runners** — the stock actions runner installed per instance (one listener per instance, many pools per host); job `container:` / `services:` use the host Docker daemon.
- **Multi-host** from a single config; optional **TUI** dashboard (`gh sr` or `gh sr dashboard` on a TTY).

## Dashboard

```
  gh sr dashboard                                              3 runners

  INSTANCE      HOST         REPO                MODE    VERSION  LOCAL    GITHUB
  ───────────────────────────────────────────────────────────────────────────────
  runner-1      mac-mini     org/backend         native  2.331.0  running  online
  runner-2      linux-vps    org/frontend        native  2.331.0  running  busy
  runner-3      win-pc       org/infra           native  -        stopped  offline

  j/k: move  enter: runner actions  g: global menu  h: host metrics  f: filters
  r: refresh  ?: help  q: quit
```

The dashboard adapts to the terminal width: on wide terminals it also shows
the `JOB` and `LABELS` columns (`VERSION` is the installed runner version); as
the terminal narrows, long columns truncate with an `…` and the least essential
ones drop out, while the status columns stay intact. Hint lines, help text, and the
log/doctor/config views wrap and re-wrap on resize. A busy runner's `JOB`
column shows which repo's workflow it is executing
(`<owner>/<repo> · <workflow>`).

## Documentation

**Full documentation (user guide, architecture, config reference):**  
[https://baizhiheizi.github.io/gh-sr/](https://baizhiheizi.github.io/gh-sr/)

The Markdown sources live under [`docs/`](docs/) in this repo and are built with [Hugo](https://gohugo.io/) (Hugo Book theme).

## Install

Install as a GitHub CLI extension (recommended):

```bash
gh extension install baizhiheizi/gh-sr
```

Then use **`gh sr`** (for example `gh sr status`). Requires [GitHub CLI](https://cli.github.com/) (`gh`) and a recent `gh` version.

From source with Go:

```bash
go install github.com/an-lee/gh-sr/cmd/gh-sr@latest
```

Pin a specific release (same `v*` tags as [GitHub Releases](https://github.com/baizhiheizi/gh-sr/releases)):

```bash
gh extension install baizhiheizi/gh-sr --pin v1.0.0
go install github.com/an-lee/gh-sr/cmd/gh-sr@v1.0.0
```

The resulting binary is named `gh-sr`. To invoke it as **`gh sr`**, install the extension as above, or run `gh-sr` directly if it is on your `PATH`.

Requires a recent **Go** toolchain when building from source (see `go.mod` / CI for the exact version).

## Quick start

```bash
gh auth login           # required: gh sr uses the GitHub CLI token
gh sr init --quick        # interactive: prompts for repo + host, auto-detects everything else
gh sr up                  # auto-setup + start (all in one)
gh sr status
```

Or step by step:

```bash
gh sr init                            # create ~/.gh-sr with template config
gh sr add host my-vps root@10.0.0.1  # add a host (os/arch auto-detected)
gh sr add runner ci --repo owner/repo --host my-vps  # add a runner (labels auto-generated)
gh sr up                              # auto-setup + start
```

Then run `gh sr` on a terminal for the interactive dashboard, or use `gh sr status`, `gh sr logs <name>`, etc.

## Multiple projects on one host

Every runner runs **natively** on its host: one lightweight listener process per
instance, under `~/.gh-sr/runners/<instance>`, with its own credentials and
`_work` directory. A single host can carry many pools for many projects:

```yaml
hosts:
  my-vps:
    addr: root@10.0.0.1
    capacity:           # optional host-wide capacity budget
      cpu_budget_percent: 80
      memory_reserve: "8GiB"
      max_slots: 12

runners:
  - name: shared-linux          # one org pool shared by all repos in the org
    org: my-org
    host: my-vps
    count: 6
  - name: heavy-ci              # a heavy project gets its own pool and caps
    repo: owner/big-app
    host: my-vps
    count: 2
    cpus: "6"                   # systemd CPUQuota (Linux)
    memory: "12g"               # systemd MemoryMax (Linux)
```

Prefer one org-level shared pool with per-project labels (`runs-on` routing)
over one repo pool per project, so idle capacity is shared across projects.
Give each heavy project its own pool with `cpus`/`memory` caps so one
CPU-saturating job cannot starve the others. `gh sr doctor` reports each
host's capacity posture (slots vs cores/RAM).

Runners execute job code directly as the host user — only point them at
repositories whose CI you trust (for example your own private projects).

## Development

```bash
make check    # vet + tests (same idea as CI)
# or: go vet ./... && go test ./... -race -count=1

make bench    # run all benchmarks with memory stats
# or: go test ./... -run='^$' -bench=. -benchmem -count=3
```

Repository layout is described in [docs/reference/file-structure.md](docs/reference/file-structure.md).

### Git blame

The repo ships with a [`.git-blame-ignore-revs`](.git-blame-ignore-revs) file so `git blame` skips large code-movement commits (refactors, helper extractions, SSH round-trip folds) and surfaces the original author. Run `make blame-ignore` once to configure your local repo. GitHub's web UI picks up the file automatically.

### Automation labels

A few labels drive the repository's `baizhi` automation and its review loop:

- `ready-for-agent` — an issue a maintainer has approved for automated implementation; the agent implements it from `main` and opens a pull request.
- `baizhi` — a pull request opened by the automation; the automated review starts as soon as it is opened.
- `baizhi:changes-requested` — the automated review requested changes on the pull request.
- `baizhi:approved` — the automated review approved the pull request.
- `baizhi:needs-human` — the automation stopped and needs a maintainer decision before it can continue.
- `baizhi:review` — requests an automated review of the pull request.
- `baizhi:autofix` — allows the bot to push fixes to the pull request.
- `baizhi/round-1` .. `baizhi/round-3` — the round of the fix loop the pull request is currently in.

## Publishing documentation (maintainers)

Documentation deploys to GitHub Pages via **GitHub Actions** when changes land on `main`. In the GitHub repo, enable **Settings → Pages → Build and deployment → Source: GitHub Actions** once (no branch-based `/docs` hosting required for the built site).

Local preview:

```bash
# from the repository root:
git clone https://github.com/alex-shpak/hugo-book docs/themes/book --depth 1
cd docs && hugo server
```

Build (also run in CI):

```bash
cd docs && hugo --minify
```
