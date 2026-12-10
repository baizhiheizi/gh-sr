#!/bin/bash
# gh-sr native job-started hook — runs after a job is assigned to this
# runner, before its steps run. Wired via ACTIONS_RUNNER_HOOK_JOB_STARTED
# in the instance .env (written by `gh sr setup`).
#
# 1. Stale-.git repair: a workspace whose .git can neither be reused
#    ("not a git repository") nor deleted (root-owned leftovers) makes
#    actions/checkout fail. Move the broken .git aside into RUNNER_TEMP so
#    checkout starts from a fresh clone.
# 2. Foreign-owned sweep: steps running in root containers (job containers
#    default to root) leave uid-0 files in the shared _work workspace; the
#    runner user cannot delete them and every later checkout fails with
#    EACCES. Remove entries not owned by the runner uid (elevated via
#    passwordless sudo when available) and fail loudly if any survive —
#    checkout would fail anyway.

set +e

log() { echo "[gh-sr:job-started] $*"; }

WS="${GITHUB_WORKSPACE:-$PWD}"

# 1. Stale .git repair.
if [ -e "$WS/.git" ] && ! git -C "$WS" rev-parse --git-dir >/dev/null 2>&1; then
    TMP="${RUNNER_TEMP:-}"
    if [ -z "$TMP" ]; then TMP=$(mktemp -d 2>/dev/null); fi
    if [ -n "$TMP" ]; then
        mkdir -p "$TMP" 2>/dev/null
        if mv "$WS/.git" "$TMP/broken-git.$(date +%s%N)" 2>/dev/null; then
            log "moved stale .git aside to $TMP (checkout will start fresh)"
        else
            log "WARNING: could not move stale .git in $WS aside; checkout may fail"
        fi
    fi
fi

# 2. Foreign-owned entry sweep (elevated scan AND removal; see header).
if [ -d "$WS" ]; then
    _uid=$(id -u)
    _sweep_foreign() {
        sudo -n find "$WS" -xdev -mindepth 1 \( ! -uid "${_uid}" \) -print0 2>/dev/null
    }
    if sudo -n true 2>/dev/null; then
        _orphans=$(_sweep_foreign | tr '\0' '\n' | grep -c . || true)
        if [ "${_orphans:-0}" -gt 0 ]; then
            log "removing ${_orphans} foreign-owned workspace entr(ies) not owned by uid ${_uid} (left by root-privileged jobs)..."
            _sweep_foreign | sudo -n xargs -r -0 rm -rf --
            _left=$(_sweep_foreign | tr '\0' '\n' | grep -c . || true)
            if [ "${_left:-0}" -gt 0 ]; then
                log "ERROR: ${_left} foreign-owned entries survived the removal in $WS (immutable bits or a read-only mount?); clear the workspace as root, then re-run the job"
                exit 1
            fi
            log "workspace ownership repaired"
        fi
    else
        log "WARNING: passwordless sudo unavailable; skipping workspace ownership repair"
    fi
fi

exit 0
