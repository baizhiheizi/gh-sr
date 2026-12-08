#!/bin/bash
# gh-sr job-completed hook — runs after every job's steps finish.
#
# Wired via ACTIONS_RUNNER_HOOK_JOB_COMPLETED (see entrypoint.sh). The Actions
# runner always runs this hook (even on job failure) as a synchronous "Complete
# runner" step. Its job is to tear down the gh-aw / AWF runtime state the job
# created so the NEXT job on this long-lived runner container starts pristine.
#
# IMPORTANT:
#   * Always exit 0. A non-zero exit from this hook fails an otherwise-successful
#     job (there is no continue-on-error for runner hooks).
#   * Never remove images / named volumes. The inner Docker image-layer cache under
#     /runner-state/docker-data is the persistent cache that lets the next job
#     start without re-pulling gh-aw's (large) images. We only remove containers
#     — WITH their anonymous volumes (`docker rm -f -v`): a postgres/redis service
#     container's anonymous data volume is garbage the moment its container is
#     gone, and one fleet accumulated 11k of them (~2.3 TiB) because nothing
#     did this —, unused networks, and the /tmp/gh-aw runtime tree.
#   * Scope container removal to gh-aw / AWF names so we do not race the runner's
#     own teardown of workflow `services:` containers (which happens AFTER this
#     hook and without `-v`; their leaked volumes are swept by job-started.sh at
#     the next job). `docker network prune` only touches networks with no attached
#     containers, so it is safe here too.
#   * gh-aw's default `docker` sandbox profile runs AWF rootless — no iptables
#     rules are installed at job runtime (isolation is pure inner-Docker
#     topology), so there is nothing to flush here.
#
# Name vocabulary (gh-aw ≥ v0.88): the MCP gateway is `awmg-mcpg` and the
# optional CLI-proxy sidecar `awmg-cli-proxy` (prefix `awmg-`); the firewall
# stack is `awf-*`; other gh-aw-created containers match `gh-aw`. The cli-proxy
# sidecar reuses the gh-aw-mcpg image, so the ancestor filter below covers it.

set +e

log() { echo "[gh-sr:job-completed] $*"; }

log "tearing down gh-aw/AWF runtime state (image cache preserved)..."

# 1. Remove gh-aw / AWF containers by name, together with their anonymous volumes
#    (gh-aw-postgres / gh-aw-redis from the generated `services:` step).
for filter in 'name=awmg-' 'name=awf-' 'name=gh-aw'; do
    docker ps -aq --filter "$filter" 2>/dev/null | xargs -r docker rm -f -v >/dev/null 2>&1
done

# 2. Defense-in-depth: also remove gh-aw / AWF containers by ancestor image, in case one
#    was started without a gh-aw-recognisable name (the name filters above would miss it).
#    This is scoped to gh-aw images only, so it never touches workflow `services:` containers.
for img in ghcr.io/github/gh-aw-mcpg \
           ghcr.io/github/gh-aw-firewall/agent \
           ghcr.io/github/gh-aw-firewall/squid \
           ghcr.io/github/gh-aw-firewall/api-proxy; do
    docker ps -aq --filter "ancestor=$img" 2>/dev/null | xargs -r docker rm -f -v >/dev/null 2>&1
done

# 3. Kill any lingering AWF service-bridge waiter armed by job-started. The
#    waiter exits on its own once it joins, when a network never appears
#    (timeout), or here — so it can never leak into the next job.
pkill -f /opt/gh-sr/hooks/awf-service-bridge.sh >/dev/null 2>&1

# 4. Kill leftover processes a job spawned in the OUTER container. Workflow
#    steps run directly in this container (browser suites, Flutter/Dart jobs),
#    and the daemons they start routinely outlive the step that launched them:
#    Chrome, its crashpad handler, chromedriver and the Dart analysis server.
#    Left running they hold memory for the rest of the container's life; killed
#    here they are reaped by PID 1 (tini) instead of piling up as zombies
#    (issue #605). Exact comm names only (pgrep matches comm, truncated to 15
#    chars — chrome_crashpad_handler's comm is chrome_crashpad) and only
#    process names a job can plausibly leave behind between jobs: never the
#    runner itself (Runner.Listener/Runner.Worker) and never the inner
#    dockerd/containerd tree, whose lifecycle belongs to the daemon — killing
#    a shim would corrupt its container's state.
#    Dart is the exception: its VM names processes `dart:<component>` (also
#    truncated to 15 chars — issue #605 measured `dart:dartdev_ao` and
#    `dart:build_runn`), so an exact `dart` never matches them. Match the whole
#    family by comm prefix instead.
#    Ruby (issue #640) is the other measured case: gh-sr's own Ruby test suite
#    leaves orphaned `ruby` workers behind (19 processes alive for ~24.5h on
#    x1, six of them parenting host-side zombies), and rake/rspec/bundle are
#    the other comm names the Ruby toolchain produces. The list stays an
#    explicit allow-list on purpose — killing everything whose parent is not
#    the runner's own tree would be broader, but PID-1 children also include
#    legitimate long-lived processes (the entrypoint shell itself), so a
#    reverse-select sweep is not safe here.
for proc in chrome chrome_crashpad chromedriver ruby rspec rake bundle; do
    pkill -x "$proc" >/dev/null 2>&1
done
pkill '^dart' >/dev/null 2>&1

# 5. Prune unused networks (awf-net, awmg-* sidecar networks, github_network_* once
#    their containers are gone).
docker network prune -f >/dev/null 2>&1

# 6. Remove the gh-aw runtime tree so the next job's setup starts from a clean slate.
rm -rf /tmp/gh-aw >/dev/null 2>&1

log "teardown complete"
exit 0
