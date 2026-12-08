#!/bin/bash
# entrypoint.sh — runs inside each gh-sr container runner (root: DinD needs it).
#
# Startup (deterministic, single dockerd start):
#   1. Enable cgroup v2 nesting (DinD requirement).
#   2. Pin the inner/outer MTU when GH_SR_HOST_MTU says the host path MTU is
#      reduced, and wire GH_SR_REGISTRY_MIRROR into daemon.json registry-mirrors
#      (both strictly BEFORE the single dockerd start).
#   3. Start the inner dockerd ONCE. No bip/dns pinning: dockerd's IPAM avoids
#      subnets already routed on the container's interfaces (verified with
#      docker 29 — a runner container on the host's 172.17 bridge gets an
#      inner bridge at 172.18), and gh-aw's gateway/AWF pass their own
#      --add-host=host.docker.internal:host-gateway, so no baked DNS layer.
#   4. Register the actions runner against GitHub (idempotent; one-time token,
#      --disableupdate so the fork's CUSTOM_ACTIONS_RESULTS_URL-aware runner
#      never self-updates back to stock behavior).
#   5. Wire the per-job reset hooks + cache URL into the runner .env.
#   6. Supervise run.sh (the actions runner loop) from this shell — tini (the
#      image ENTRYPOINT) is PID 1, reaps every orphaned process and forwards
#      SIGTERM to the shutdown handler below; this shell must NOT exec into su,
#      which would make su PID 1 and leak every job's orphans as zombies.
#
# Per-job environment hygiene (clean /tmp/gh-aw, remove leftover containers,
# prune networks, repair _work ownership left by root-privileged jobs) is
# handled by /opt/gh-sr/hooks/job-started.sh and /opt/gh-sr/hooks/job-completed.sh,
# so every job runs from a known-clean state on this long-lived runner. A
# background loop (§6b) re-sweeps orphaned job processes every 5 minutes to
# catch jobs that crashed past their completed hook. The inner Docker
# image-layer cache under /runner-state/docker-data is preserved across jobs
# (never pruned).
#
# Environment variables injected by `docker run`:
#   GH_SR_RUNNER_NAME   — unique runner name (e.g. "myrepo-agentic-1")
#   GH_SR_RUNNER_TOKEN  — registration token from GitHub API
#   GH_SR_RUNNER_URL    — https://github.com/<owner>/<repo> or https://github.com/<org>
#   GH_SR_RUNNER_LABELS — comma-separated extra labels (e.g. "self-hosted,Linux,X64,agentic")
#   GH_SR_RUNNER_GROUP  — runner group (optional, default: "Default")
#   GH_SR_RUNNER_EPHEMERAL — "true" to register as ephemeral
#   GH_SR_CACHE_URL     — base URL of the per-host Actions cache server; when set,
#                         CUSTOM_ACTIONS_RESULTS_URL is exported so the fork runner
#                         sends cache traffic there (must include the trailing slash)
#   GH_SR_REGISTRY_MIRROR — URL of the per-host Docker registry pull-through mirror
#                         (http://host:port); when set, the inner dockerd's
#                         /etc/docker/daemon.json registry-mirrors points at it so
#                         Docker Hub pulls are served from the host mirror
#   GH_SR_NPM_REGISTRY  — npm registry override (runners.yml npm_registry); when
#                         set, written to /home/runner/.npmrc so npm/npx/pnpm/bun
#                         install from it (e.g. a mirror reachable without the
#                         WAN proxy). Not exported through `su -` on purpose: the
#                         npmrc is the one mechanism all four package managers
#                         actually read under the runner user
#   GH_SR_HOST_MTU      — host egress MTU to pin the inner/outer Docker MTU to when it is
#                         below 1500 (reduced-MTU host networks); unset/≥1500 ⇒ Docker default
#   GH_SR_DOCKERD_START_TIMEOUT — seconds to wait for inner dockerd (default 90)
#   GH_SR_BOOTSTRAP_MAX_RETRIES — consecutive dockerd-start failures before giving up (default 5)
#   GH_SR_AWF_SERVICE_BRIDGE — "1" to arm the AWF service bridge (runners.yml
#                         `awf_service_bridge: true`): forwarded to the runner
#                         .env so job-started.sh spawns the per-job waiter that
#                         joins this job's `services:` containers to awf-net
#   GH_SR_ANDROID_SDK_ROOT — mount path of the shared Android SDK volume
#                         (runners.yml `shared_caches.android_sdk: true`);
#                         when set, ANDROID_SDK_ROOT/ANDROID_HOME are written
#                         to the runner .env and re-exported through `su -`,
#                         because a docker -e env var alone does not survive
#                         the login-shell reset

set -euo pipefail

RUNNER_DIR="/home/runner"
RUNNER_STATE_DIR="/runner-state"
RUNNER_WORK_DIR="${RUNNER_STATE_DIR}/_work"
RUNNER_TEMP_DIR="${RUNNER_STATE_DIR}/_temp"

# Persistent inner-Docker image-layer cache. This is the ONLY state preserved across
# jobs; per-job runtime state (/tmp/gh-aw, leftover containers, networks) is reset by
# the job hooks. Keeping the cache here avoids re-pulling gh-aw's images.
DOCKER_DATA_ROOT="${RUNNER_STATE_DIR}/docker-data"
mkdir -p "${DOCKER_DATA_ROOT}"

# ── 1. cgroup v2 nesting ───────────────────────────────────────────────────────
# Enable cgroup v2 nesting so the inner dockerd can create child cgroups for its
# containers (otherwise awf's compose stack fails with
# `cannot enter cgroupv2 "/sys/fs/cgroup/docker" with domain controllers --
# it is in threaded mode`). Mirrors upstream docker:dind (moby/hack/dind).
if [ -f /sys/fs/cgroup/cgroup.controllers ]; then
    echo "[entrypoint] enabling cgroup v2 nesting..."
    mkdir -p /sys/fs/cgroup/init
    xargs -rn1 < /sys/fs/cgroup/cgroup.procs > /sys/fs/cgroup/init/cgroup.procs 2>/dev/null || true
    sed -e 's/ / +/g' -e 's/^/+/' < /sys/fs/cgroup/cgroup.controllers \
        > /sys/fs/cgroup/cgroup.subtree_control 2>/dev/null || \
        echo "[entrypoint] WARNING: failed to enable cgroup controllers (continuing anyway)"
fi

# ── 2. Reduced-MTU pinning (optional; strictly before the single dockerd start) ─
# GH_SR_HOST_MTU is injected by `docker create` (internal/runner/container.go) with the
# MTU of the HOST's primary egress interface when it is below Docker's 1500 default —
# e.g. cloud overlay networks (GCP defaults to 1460), VPN/WireGuard, or nested
# virtualisation. It can also be forced via runners.yml (container_runner_image.mtu).
#
# WHY THIS EXISTS: the outer runner container sits on the host's Docker bridge (MTU
# 1500) and the inner dockerd networks also default to 1500. When the real host path
# MTU is smaller and PMTUD is black-holed (ICMP "fragmentation needed" filtered — very
# common), small packets pass (DNS, TCP SYN/ACK) so connections OPEN, but large packets
# are silently dropped. TLS handshakes (ServerHello + certificate chain span several
# full-size segments) then stall and the socket is torn down mid-handshake. Node-based
# downloads surface this as "Client network socket disconnected before secure TLS
# connection was established" — exactly how actions/setup-go fails on such hosts while
# the host itself downloads fine (its real NIC never emits oversized frames).
#
# Pinning the inner networks' MTU (daemon.json `mtu`, applied to every network the
# inner dockerd creates) AND the outer container's egress interface MTU (below) to the
# host's real MTU makes TCP advertise a matching MSS in BOTH directions, so large TLS
# packets fit and never depend on PMTUD. We only ever LOWER the MTU; an unset/≥1500
# value leaves Docker's 1500 default untouched and no daemon.json is written at all.
BRIDGE_MTU=""
case "${GH_SR_HOST_MTU:-}" in
    '' | *[!0-9]*) ;;  # unset or non-numeric → keep Docker's 1500 default
    *)
        if [ "${GH_SR_HOST_MTU}" -ge 576 ] && [ "${GH_SR_HOST_MTU}" -lt 1500 ]; then
            BRIDGE_MTU="${GH_SR_HOST_MTU}"
        fi
        ;;
esac

mkdir -p /etc/docker

# daemon.json, written once before the only dockerd start (never after, and no
# dockerd restart — the daemon reads the final config here). The mtu key pins
# inner-bridge MTU on reduced-MTU hosts; the registry-mirrors key routes Docker
# Hub pulls through the per-host pull-through mirror (GH_SR_REGISTRY_MIRROR,
# injected by `docker create` when registry_mirror is enabled in runners.yml) so
# every runner on the host shares one copy of each image layer.
if [ -n "${BRIDGE_MTU}" ] && [ -n "${GH_SR_REGISTRY_MIRROR:-}" ]; then
    printf '{\n  "mtu": %s,\n  "registry-mirrors": ["%s"]\n}\n' "${BRIDGE_MTU}" "${GH_SR_REGISTRY_MIRROR}" > /etc/docker/daemon.json
    echo "[entrypoint] inner Docker MTU pinned to ${BRIDGE_MTU}; registry mirror ${GH_SR_REGISTRY_MIRROR}"
elif [ -n "${BRIDGE_MTU}" ]; then
    printf '{\n  "mtu": %s\n}\n' "${BRIDGE_MTU}" > /etc/docker/daemon.json
    echo "[entrypoint] inner Docker MTU pinned to ${BRIDGE_MTU} (host egress MTU)"
elif [ -n "${GH_SR_REGISTRY_MIRROR:-}" ]; then
    printf '{\n  "registry-mirrors": ["%s"]\n}\n' "${GH_SR_REGISTRY_MIRROR}" > /etc/docker/daemon.json
    echo "[entrypoint] inner Docker registry mirror ${GH_SR_REGISTRY_MIRROR}"
fi

if [ -n "${BRIDGE_MTU}" ]; then
    # Lower the runner container's OWN egress interface MTU too. Workflow setup steps
    # such as actions/setup-go run directly in THIS (outer) container — not the inner
    # Docker — so the inner-bridge MTU alone would not fix their downloads. Lowering
    # eth0's MTU makes the kernel advertise a matching TCP MSS for every connection
    # the runner opens. Best-effort: needs NET_ADMIN, which the --privileged runner
    # container always has.
    _egress_if=$(ip -o route show default 2>/dev/null | awk '{for (i=1;i<=NF;i++) if ($i=="dev") {print $(i+1); exit}}' || true)
    [ -n "${_egress_if}" ] || _egress_if=eth0
    if ip link set dev "${_egress_if}" mtu "${BRIDGE_MTU}" 2>/dev/null; then
        echo "[entrypoint] ${_egress_if} MTU pinned to ${BRIDGE_MTU} (host egress MTU)"
    else
        echo "[entrypoint] WARNING: could not set ${_egress_if} MTU to ${BRIDGE_MTU}"
    fi
fi

# ── 2c. npm registry override + shared cache volume ownership ──────────────────
# GH_SR_NPM_REGISTRY (runners.yml npm_registry) becomes the runner user's
# ~/.npmrc. The file (not an exported env var) is the delivery mechanism: npm,
# npx, pnpm and bun all read it, and it survives the `su -` login-shell
# environment reset that wipes every docker -e var. Overwrite, never append:
# the file is regenerated from env on every start, exactly like the runner
# .env below — job-time edits do not persist across restarts either way.
if [ -n "${GH_SR_NPM_REGISTRY:-}" ]; then
    printf 'registry=%s\n' "${GH_SR_NPM_REGISTRY}" > /home/runner/.npmrc
    chown runner:runner /home/runner/.npmrc
    echo "[entrypoint] npm registry ${GH_SR_NPM_REGISTRY}"
fi

# The shared cache volumes (docker create -v, runners.yml shared_caches) mount
# at /home/runner/.npm, /home/runner/.cache, /home/runner/.gradle,
# /home/runner/.pub-cache, /home/runner/.local/share/mise and /opt/android-sdk.
# A volume first mounted when the image carried no such path inits root-owned,
# and root-run job steps can leave root-owned entries behind; re-assert the
# runner user on every start so job-time writes never hit EACCES. Best-effort
# by design: chown failures (e.g. a read-only mount) must not abort the
# bootstrap, and paths that are not mounted simply do not exist.
chown -R runner:runner /home/runner/.npm /home/runner/.cache /home/runner/.gradle \
    /home/runner/.pub-cache /home/runner/.local/share/mise /opt/android-sdk 2>/dev/null || true

# ── 3. Inner dockerd (single start) ─────────────────────────────────────────────
# A previous boot may have ended without dockerd shutting down cleanly (crash,
# registration failure, host power loss). Its pid/socket files survive a
# `docker restart` in the container filesystem, and the stale containerd pid
# file makes the new dockerd refuse to start ("process with PID N is still
# running") for as long as the fresh pid namespace happens to reuse that PID.
# No dockerd is running at this point, so any leftover is stale — remove it.
rm -rf /run/docker /var/run/docker.pid /var/run/docker.sock 2>/dev/null || true
echo "[entrypoint] starting dockerd..."
dockerd \
    --data-root="${DOCKER_DATA_ROOT}" \
    --host=unix:///var/run/docker.sock \
    --log-level=warn \
    &>/runner-state/dockerd.log &

DOCKERD_PID=$!

# Wait until the socket is available (configurable; default 90s).
DOCKERD_START_TIMEOUT="${GH_SR_DOCKERD_START_TIMEOUT:-90}"
case "${DOCKERD_START_TIMEOUT}" in
    '' | *[!0-9]*) DOCKERD_START_TIMEOUT=90 ;;
    *)
        if [ "${DOCKERD_START_TIMEOUT}" -lt 30 ]; then DOCKERD_START_TIMEOUT=30; fi
        if [ "${DOCKERD_START_TIMEOUT}" -gt 300 ]; then DOCKERD_START_TIMEOUT=300; fi
        ;;
esac
BOOTSTRAP_MAX_RETRIES="${GH_SR_BOOTSTRAP_MAX_RETRIES:-5}"
case "${BOOTSTRAP_MAX_RETRIES}" in
    '' | *[!0-9]*) BOOTSTRAP_MAX_RETRIES=5 ;;
    *)
        if [ "${BOOTSTRAP_MAX_RETRIES}" -lt 1 ]; then BOOTSTRAP_MAX_RETRIES=1; fi
        if [ "${BOOTSTRAP_MAX_RETRIES}" -gt 20 ]; then BOOTSTRAP_MAX_RETRIES=20; fi
        ;;
esac
DOCKERD_FAILURES_FILE="${RUNNER_STATE_DIR}/dockerd-start-failures"
BOOTSTRAP_FAILED_FILE="${RUNNER_STATE_DIR}/bootstrap-failed"

for i in $(seq 1 "${DOCKERD_START_TIMEOUT}"); do
    if docker info &>/dev/null 2>&1; then
        echo "[entrypoint] dockerd is up"
        rm -f "${DOCKERD_FAILURES_FILE}"
        # Self-heal a marker left by a previous failed boot: a successful boot
        # must clear it, or status/doctor keep reporting "failed" for a healthy
        # runner (a host-side rm cannot reach it — the state dir may be
        # root-owned, while this entrypoint runs as root in the container).
        rm -f "${BOOTSTRAP_FAILED_FILE}"
        break
    fi
    # dockerd itself gives containerd a hard-coded 15 s to come up (moby
    # libcontainerd startupTimeout). On an IO-saturated disk containerd can
    # miss it and dockerd exits with "failed to start containerd: timeout
    # waiting for containerd to start"; polling a dead daemon for the rest of
    # the window only delays the retry (285 s of nothing with a 300 s window),
    # so fail this attempt as soon as dockerd is gone and let the restart
    # policy / next attempt try again. dockerd.log (stderr above) carries the
    # reason; the second docker info guards against a daemon that finished
    # shutting down after a successful handshake.
    if ! kill -0 "${DOCKERD_PID}" 2>/dev/null; then
        sleep 1
        if docker info &>/dev/null 2>&1; then
            echo "[entrypoint] dockerd is up"
            rm -f "${DOCKERD_FAILURES_FILE}" "${BOOTSTRAP_FAILED_FILE}"
            break
        fi
        echo "[entrypoint] dockerd exited during startup (see /runner-state/dockerd.log); retrying" >&2
        exit 1
    fi
    if [ "$i" -eq "${DOCKERD_START_TIMEOUT}" ]; then
        _failures=0
        if [ -f "${DOCKERD_FAILURES_FILE}" ]; then
            _failures=$(cat "${DOCKERD_FAILURES_FILE}" 2>/dev/null || echo 0)
            case "${_failures}" in '' | *[!0-9]*) _failures=0 ;; esac
        fi
        _failures=$(( _failures + 1 ))
        echo "${_failures}" > "${DOCKERD_FAILURES_FILE}"
        echo "[entrypoint] ERROR: dockerd did not start within ${DOCKERD_START_TIMEOUT} seconds (attempt ${_failures}/${BOOTSTRAP_MAX_RETRIES})" >&2
        if [ "${_failures}" -ge "${BOOTSTRAP_MAX_RETRIES}" ]; then
            date -u +"%Y-%m-%dT%H:%M:%SZ dockerd bootstrap failed after ${_failures} attempts" > "${BOOTSTRAP_FAILED_FILE}"
            echo "[entrypoint] ERROR: bootstrap failed after ${BOOTSTRAP_MAX_RETRIES} consecutive dockerd start failures; holding container (run gh sr up to retry after fixing the host)" >&2
            kill "${DOCKERD_PID}" 2>/dev/null || true
            exec sleep infinity
        fi
        exit 1
    fi
    sleep 1
done

# ── 4. Register the actions runner ──────────────────────────────────────────────
cd "${RUNNER_DIR}"

RUNNER_NAME="${GH_SR_RUNNER_NAME:-gh-sr-runner}"
RUNNER_URL="${GH_SR_RUNNER_URL:?GH_SR_RUNNER_URL is required}"
RUNNER_TOKEN="${GH_SR_RUNNER_TOKEN:?GH_SR_RUNNER_TOKEN is required}"
RUNNER_LABELS="${GH_SR_RUNNER_LABELS:-self-hosted,Linux,X64,agentic}"
RUNNER_GROUP="${GH_SR_RUNNER_GROUP:-Default}"

mkdir -p "${RUNNER_WORK_DIR}" "${RUNNER_TEMP_DIR}"
# Work and temp dirs are created as root; give the runner user ownership so it
# can create job workspaces inside them.
chown runner:runner "${RUNNER_WORK_DIR}" "${RUNNER_TEMP_DIR}"

CONFIG_ARGS=(
    --url "${RUNNER_URL}"
    --token "${RUNNER_TOKEN}"
    --name "${RUNNER_NAME}"
    --labels "${RUNNER_LABELS}"
    --work "${RUNNER_WORK_DIR}"
    --runnergroup "${RUNNER_GROUP}"
    --unattended
    --replace
    --disableupdate
)

if [ "${GH_SR_RUNNER_EPHEMERAL:-false}" = "true" ]; then
    CONFIG_ARGS+=(--ephemeral)
fi

# RUNNER_TEMP must not be /tmp (gh-aw explicitly requires a non-/tmp path).
export RUNNER_TEMP="${RUNNER_TEMP_DIR}"

# RUNNER_TOOL_CACHE must live OUTSIDE /opt/* — gh-aw's compiled AWF invocation
# (e.g. repo-assist.lock.yml) does:
#     if [[ "$GH_AW_TOOL_CACHE" != /opt/* ]]; then
#         GH_AW_TOOL_CACHE_MOUNT="$GH_AW_TOOL_CACHE:$GH_AW_TOOL_CACHE:ro"
#     fi
# i.e. it deliberately skips mounting any tool cache under /opt to avoid leaking
# other /opt/<x> (e.g. /opt/gh-aw control-plane files) into the agent container.
# /home/runner/.toolcache is owned by the runner user, ephemeral per container
# (same lifetime as the old /opt/hostedtoolcache), and passes gh-aw's guard so
# setup-* actions (Node, Go, Flutter, Python, …) are reachable from inside AWF.
#
# The Dockerfile also installs a /opt/hostedtoolcache -> /home/runner/.toolcache
# symlink so legacy actions (notably ruby/setup-ruby@v1, which hardcodes
# `/opt/hostedtoolcache` when it doesn't detect a self-hosted runner) can still
# `mkdir -p` their tool-cache subdir — they land in the same writable location,
# while $RUNNER_TOOL_CACHE and the AWF mount guard keep seeing /home/runner/...
export RUNNER_TOOL_CACHE="/home/runner/.toolcache"

# ── 5. Wire per-job reset hooks + local cache into the runner .env ──────────────
# The Actions runner reads .env at startup and applies the variables to its own
# process environment, so both the runner (fork Runner.cs reads
# CUSTOM_ACTIONS_RESULTS_URL to redirect cache traffic) and the job hooks see
# everything. We write it deterministically (the file lives in the image rootfs
# and persists across container restarts, so overwrite rather than append to stay
# idempotent).
{
    echo "RUNNER_TEMP=${RUNNER_TEMP_DIR}"
    echo "RUNNER_TOOL_CACHE=/home/runner/.toolcache"
    # bun's install cache defaults to ~/.bun/install/cache, which lives in the
    # container's private rootfs and dies with every container recreate — each
    # fresh container then re-downloads every npm tarball. Point it under
    # ~/.cache (the gh-sr-runner-cache volume when shared_caches.home_cache is
    # on) so the tarball cache is paid once per host, like npm's cacache.
    echo "BUN_INSTALL_CACHE_DIR=/home/runner/.cache/bun"
    if [ -n "${GH_SR_CACHE_URL:-}" ]; then
        echo "CUSTOM_ACTIONS_RESULTS_URL=${GH_SR_CACHE_URL}"
    fi
    if [ "${GH_SR_AWF_SERVICE_BRIDGE:-0}" = "1" ]; then
        echo "GH_SR_AWF_SERVICE_BRIDGE=1"
    fi
    if [ -n "${GH_SR_ANDROID_SDK_ROOT:-}" ]; then
        # GitHub-hosted runners export both; ANDROID_HOME is the legacy name
        # older Gradle Android plugin versions still read first.
        echo "ANDROID_SDK_ROOT=${GH_SR_ANDROID_SDK_ROOT}"
        echo "ANDROID_HOME=${GH_SR_ANDROID_SDK_ROOT}"
    fi
    echo "ACTIONS_RUNNER_HOOK_JOB_STARTED=/opt/gh-sr/hooks/job-started.sh"
    echo "ACTIONS_RUNNER_HOOK_JOB_COMPLETED=/opt/gh-sr/hooks/job-completed.sh"
} > "${RUNNER_DIR}/.env"
chown runner:runner "${RUNNER_DIR}/.env"

# su - resets the environment to a login shell's defaults, so RUNNER_TEMP,
# RUNNER_TOOL_CACHE and (when set) CUSTOM_ACTIONS_RESULTS_URL are re-exported on
# the runner-user side of every invocation below.
RUNNER_ENV="RUNNER_TEMP='${RUNNER_TEMP_DIR}' RUNNER_TOOL_CACHE='${RUNNER_TOOL_CACHE}'"
if [ -n "${GH_SR_CACHE_URL:-}" ]; then
    RUNNER_ENV="${RUNNER_ENV} CUSTOM_ACTIONS_RESULTS_URL='${GH_SR_CACHE_URL}'"
fi
if [ -n "${GH_SR_ANDROID_SDK_ROOT:-}" ]; then
    RUNNER_ENV="${RUNNER_ENV} ANDROID_SDK_ROOT='${GH_SR_ANDROID_SDK_ROOT}' ANDROID_HOME='${GH_SR_ANDROID_SDK_ROOT}'"
fi

# Only configure if not already done. GitHub registration tokens are one-time-use;
# running config.sh on every restart would consume the token and fail on the second start.
# (Same behaviour as native runners — configure once, restart many times.)
if [ ! -f "${RUNNER_DIR}/.runner" ]; then
    echo "[entrypoint] configuring runner..."
    su - runner -c "cd '${RUNNER_DIR}' && ${RUNNER_ENV} ./config.sh ${CONFIG_ARGS[*]@Q}" 2>&1
else
    echo "[entrypoint] runner already configured, skipping config.sh"
fi

# ── 6. Pre-pull gh-aw images (best-effort, background) ──────────────────────────
# The job's own download_docker_images.sh step pulls the digest-pinned copies it
# actually uses; this warms the inner cache with the floating tags so first jobs
# start faster.
su - runner -c "
    docker pull ghcr.io/github/gh-aw-firewall/agent:latest &>/dev/null &
    docker pull ghcr.io/github/gh-aw-firewall/squid:latest &>/dev/null &
    docker pull ghcr.io/github/gh-aw-firewall/api-proxy:latest &>/dev/null &
    docker pull ghcr.io/github/gh-aw-mcpg:latest &>/dev/null &
    docker pull ghcr.io/github/gh-aw-node:latest &>/dev/null &
" 2>/dev/null || true

# ── 6b. Periodic orphan sweep (background) ──────────────────────────────────────
# The job-completed hook (§5's ACTIONS_RUNNER_HOOK_JOB_COMPLETED) sweeps leftover
# job processes after every job — but only if it RUNS. A job that crashes the
# runner mid-step (OOM-killed Worker, hung Listener) skips the hook entirely and
# its leftover processes then hold memory for the rest of the container's life
# (issue #640 measured 19 orphaned `ruby` workers alive for ~24.5h on x1).
#
# This background loop re-runs the hook's process sweep every 5 minutes as a
# safety net, with TWO guards that make it safe to fire while work is live:
#
#   1. Job-in-flight gate: Runner.Worker exists only while a job runs (one per
#      job, spawned by Runner.Listener, exited by job end). While it runs, the
#      round is skipped entirely — because a step that backgrounded a process
#      (`rake server &`) and then exited hands that child to PID 1 exactly like
#      a crashed job's leftover would (the kernel reparents orphans to PID 1 /
#      tini, and nothing in the runner process tree is a child subreaper), so
#      "PPID 1" alone cannot distinguish leftover from live. The completed hook
#      still sweeps those backgrounded processes after the job ends; this loop
#      exists for jobs that crashed past the hook. Window note: the gate can
#      miss a job that is BETWEEN Worker spawn and its first visible process —
#      sub-millisecond in practice, and a job that young has not spawned any
#      sweepable family process yet.
#
#   2. PPID-1 narrowing: even between jobs, only processes reparented to PID 1
#      are touched (-P 1), never the runner's own tree (su → run.sh →
#      Runner.Listener) or the inner dockerd/containerd tree, whose lifecycle
#      belongs to the daemon. The family list is the same explicit allow-list
#      as the hook (chrome / crashpad / chromedriver / ruby toolchain / dart) —
#      see the hook's §4 comment for why the list is an allow-list rather than
#      a reverse-select of everything at PID 1: legitimate long-lived processes
#      (this entrypoint shell itself, among others) are also tini's direct
#      children, so a reverse-select sweep would kill them.
(
    while sleep 300; do
        if pgrep -x 'Runner.Worker' >/dev/null 2>&1; then
            continue
        fi
        _swept=0
        for proc in chrome chrome_crashpad chromedriver ruby rspec rake bundle; do
            if pgrep -P 1 -x "$proc" >/dev/null 2>&1; then
                pkill -P 1 -x "$proc" >/dev/null 2>&1 || true
                _swept=1
            fi
        done
        if pgrep -P 1 '^dart' >/dev/null 2>&1; then
            pkill -P 1 '^dart' >/dev/null 2>&1 || true
            _swept=1
        fi
        if [ "${_swept}" -eq 1 ]; then
            echo "[entrypoint] swept orphaned job processes (reparented to PID 1) — a job likely crashed past its completed hook"
        fi
    done
) &

# ── 7. Graceful shutdown handler ────────────────────────────────────────────────
# On SIGTERM (sent by `docker stop`, the Docker daemon, or systemd — tini, as
# PID 1, forwards it here), stop the runner and tear down the inner dockerd so
# its containers/networks do not leak. This handler used to be dead code: the
# run section below `exec`'d into su, which replaced this shell, discarded the
# trap and handed PID 1 to a process that never reaps orphans (issue #605) —
# so on stop, both the runner and the inner dockerd were left to the PID-
# namespace teardown (SIGKILL) with no graceful path at all.
#
# We deliberately do NOT call `config.sh remove --token ...` here:
#
#   - RUNNER_TOKEN is the GitHub *registration* token (one-time, ~1h TTL). After
#     it expires, `config.sh remove` fails silently and the call is a no-op.
#   - On the next start the entrypoint runs `config.sh --replace` (idempotent
#     against an existing runner with the same name), so the GitHub-side
#     registration is renewed automatically without us having to deregister.
#   - This matches native runners, whose `svc.sh` / systemd unit never
#     deregister on stop — they just let the next `gh sr up` re-attach.
#
# Exit 0 so `docker stop` is honored as an explicit operator action; the
# `--restart unless-stopped` policy on the container is what decides whether
# the next event (crash, OOM, daemon restart, host reboot) brings it back.
RUNNER_PID=""
_shutdown() {
    echo "[entrypoint] received SIGTERM — stopping runner..."
    # TERM Runner.Listener directly: a TERM to `su` only kills the intermediate
    # `bash -c` / run.sh shells, orphaning the listener — which would keep
    # serving jobs until the namespace teardown killed everything.
    pkill -TERM -f '/Runner\.Listener' 2>/dev/null || true
    if [ -n "${RUNNER_PID}" ]; then
        kill "${RUNNER_PID}" 2>/dev/null || true
        wait "${RUNNER_PID}" 2>/dev/null || true
    fi
    # Shut down the inner dockerd.
    kill "${DOCKERD_PID}" 2>/dev/null && wait "${DOCKERD_PID}" 2>/dev/null || true
    exit 0
}
trap _shutdown SIGTERM SIGINT

# ── 8. Run ──────────────────────────────────────────────────────────────────────
# Supervise the runner from this shell; tini (Dockerfile ENTRYPOINT) is PID 1
# and owns orphan reaping. Do NOT `exec su` here: that handed PID 1 to su,
# which never calls wait() on the processes the kernel reparents to it (PID 1
# is an implicit child subreaper), so every job's orphaned children — browser
# renderers, Dart analysis servers, inner-Docker shims — stayed a zombie for
# the life of the container (~48k zombies observed on one busy host;
# issue #605).
#
# The runner runs in the background so the §7 trap stays armed for `docker
# stop` / `gh sr down`. The entrypoint — and with it the container — exits
# with the runner's own exit status, exactly as the old `exec su` did:
# non-zero exits keep the `unless-stopped` policy restarting on crashes, and
# exit 0 keeps `docker stop` honored as an explicit operator action.
RUNNER_EXIT=0
echo "[entrypoint] starting actions runner as user 'runner'..."
su - runner -c "cd '${RUNNER_DIR}' && ${RUNNER_ENV} ./run.sh" &
RUNNER_PID=$!
wait "${RUNNER_PID}" || RUNNER_EXIT=$?
exit "${RUNNER_EXIT}"
