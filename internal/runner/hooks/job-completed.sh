#!/bin/bash
# gh-sr native job-completed hook — runs after every job's steps finish.
# Wired via ACTIONS_RUNNER_HOOK_JOB_COMPLETED in the instance .env.
#
# 1. Removes the <instance>/current-job marker the job-started hook wrote
#    (the status probe / TUI JOB column read it).
# 2. Sweeps leftover processes a job spawned directly in the runner
#    environment (browser suites, test daemons) that outlive their step and
#    would otherwise hold memory for the rest of the runner's life.
#
# Ownership, not name, bounds the sweep. The allow-list below only says
# which process names a job can plausibly leak; a process is killed only
# when this job owned it — its cwd is inside this runner's _work tree or
# its cmdline references that tree (steps run with cwd in _work, and
# daemons inherit it). Name alone is not ownership: native runners share
# the host PID namespace with long-lived host processes that merely share
# a comm — the user's Chrome, and production services whose comm is
# `ruby`. This sweep was transplanted from the container hook, where
# `pkill` by comm could only see the container's own processes; on a
# shared desktop host the same code killed the host's Chrome and the
# railyard production Ruby services after unrelated jobs on 2026-12-10.
# When ownership cannot be proven (no _work derivation, unreadable
# /proc, a daemon that chdir'd away) the process is left alone: a leaked
# orphan costs memory, a wrong kill costs the host service. The sweep is
# Linux /proc based; elsewhere it no-ops rather than guessing.
# Runner.Listener/Runner.Worker are never matched (not in the name list),
# and neither are dockerd/containerd-spawned container processes, whose
# cwd/cmdline live outside _work — their lifecycle belongs to the
# runner's own teardown.
#
# Always exits 0: a non-zero hook exit would fail an otherwise-good job.

set +e

log() { echo "[gh-sr:job-completed] $*"; }

# Clear the current-job marker job-started recorded (see its header), and
# derive this runner's root from the hook's own path for the sweep below.
# pwd -P makes the root physical, matching readlink /proc/<pid>/cwd even
# when the instance dir is reached through a symlink. The runner always
# invokes the hook by absolute path; a bare-name invocation derives
# nothing and the sweep stays off (fail-safe).
_hook_path="${BASH_SOURCE[0]:-$0}"
_runner_root=''
case "$_hook_path" in
  */hooks/*|hooks/*)
    rm -f "$(dirname "$_hook_path")/../current-job" 2>/dev/null || true
    _runner_root="$(cd "$(dirname "$_hook_path")/.." 2>/dev/null && pwd -P)"
    ;;
esac

_work_root="${_runner_root:+$_runner_root/_work}"
_in_work() {
    local _pid=$1 _cwd
    _cwd=$(readlink "/proc/$_pid/cwd" 2>/dev/null || true)
    _cwd="${_cwd% (deleted)}"
    case "$_cwd" in
        "$_work_root"|"$_work_root"/*) return 0 ;;
    esac
    # cwd outside _work (or unreadable): fall back to the cmdline, which
    # for daemons launched from the workspace usually still names it.
    tr '\0' ' ' < "/proc/$_pid/cmdline" 2>/dev/null | grep -qF -- "$_work_root"
}
if [ -n "$_work_root" ] && [ -d "$_work_root" ]; then
    for proc in chrome chrome_crashpad chromedriver ruby rspec rake bundle; do
        for pid in $(pgrep -x "$proc" 2>/dev/null); do
            _in_work "$pid" && kill "$pid" 2>/dev/null
        done
    done
    # Dart names its processes dart:<component> (comm truncated), so match
    # the family by prefix rather than exact name.
    for pid in $(pgrep '^dart' 2>/dev/null); do
        _in_work "$pid" && kill "$pid" 2>/dev/null
    done
fi

log "teardown complete"
exit 0
