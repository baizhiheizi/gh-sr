#!/bin/bash
# gh-sr native job-completed hook — runs after every job's steps finish.
# Wired via ACTIONS_RUNNER_HOOK_JOB_COMPLETED in the instance .env.
#
# Removes the <instance>/current-job marker the job-started hook wrote
# (the status probe / TUI JOB column read it), then sweeps leftover
# processes a job spawned directly in the runner
# environment (browser suites, test daemons) that outlive their step and
# would otherwise hold memory for the rest of the runner's life. The list
# is an explicit allow-list on purpose: reverse-selecting "everything not
# in the runner's tree" is unsafe because legitimate long-lived processes
# (the runner listener itself, systemd) are also outside the job tree.
# Runner.Listener/Runner.Worker and dockerd/containerd are never matched.
#
# Always exits 0: a non-zero hook exit would fail an otherwise-good job.

set +e

log() { echo "[gh-sr:job-completed] $*"; }

# Clear the current-job marker job-started recorded (see its header).
_hook_path="${BASH_SOURCE[0]:-$0}"
case "$_hook_path" in
  */hooks/*) rm -f "$(dirname "$_hook_path")/../current-job" 2>/dev/null || true ;;
esac

for proc in chrome chrome_crashpad chromedriver ruby rspec rake bundle; do
    pkill -x "$proc" >/dev/null 2>&1
done
# Dart names its processes dart:<component> (comm truncated), so match the
# family by prefix rather than exact name.
pkill '^dart' >/dev/null 2>&1

log "teardown complete"
exit 0
