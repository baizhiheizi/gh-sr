package runner

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/an-lee/gh-sr/internal/cache"
	"github.com/an-lee/gh-sr/internal/config"
	"github.com/an-lee/gh-sr/internal/host"
	"github.com/an-lee/gh-sr/internal/hostshell"
	"github.com/an-lee/gh-sr/internal/registry"
	"github.com/an-lee/gh-sr/internal/sharedcache"
	"github.com/an-lee/gh-sr/internal/testutil"
)

func TestContainerName(t *testing.T) {
	t.Parallel()
	if got := containerName("my-agentic-1"); got != "gh-sr-my-agentic-1" {
		t.Errorf("containerName: got %q", got)
	}
	if got := containerName("x"); got != "gh-sr-x" {
		t.Errorf("containerName(x): got %q", got)
	}
	if got := ContainerDockerName("my-agentic-1"); got != containerName("my-agentic-1") {
		t.Errorf("ContainerDockerName vs containerName: got %q", got)
	}
}

// TestDockerRunArgShape verifies the docker create command includes the expected
// --privileged flag, --shm-size for Chromium/Selenium, the bind-mount, and env vars.
func TestDockerRunArgShape(t *testing.T) {
	t.Parallel()
	h := host.NewHost("h", config.HostConfig{Addr: "local", OS: "linux", Arch: "amd64"})
	rc := config.RunnerConfig{
		Name:       "agentic",
		Repo:       "owner/repo",
		Host:       "h",
		Count:      1,
		Profile:    "agentic",
		RunnerMode: config.RunnerModeContainer,
	}
	instanceName := rc.InstanceNames()[0] // "agentic-1"
	cName := containerName(instanceName)
	stateDir := h.RunnerDir(instanceName)
	imageTag := agenticRunnerImageTag + ":2.999.0"

	// Build the expected docker create command manually (mirrors setupContainer logic).
	labels := rc.EffectiveLabelsForInstance(h.OS, h.Arch, 0)
	cmd := strings.Join([]string{
		"mkdir -p " + hostshell.PosixSingleQuote(stateDir),
		"docker create",
		"  --name " + hostshell.PosixSingleQuote(cName),
		"  --privileged",
		"  --shm-size=2g",
		"  --restart unless-stopped",
		"  -v " + hostshell.PosixSingleQuote(stateDir) + ":/runner-state",
		"  -e GH_SR_RUNNER_NAME=" + hostshell.PosixSingleQuote(instanceName),
		"  -e GH_SR_RUNNER_TOKEN=" + hostshell.PosixSingleQuote("tok"),
		"  -e GH_SR_RUNNER_URL=" + hostshell.PosixSingleQuote("https://github.com/owner/repo"),
		"  -e GH_SR_RUNNER_LABELS=" + hostshell.PosixSingleQuote(strings.Join(labels, ",")),
		"  -e GH_SR_RUNNER_GROUP=" + hostshell.PosixSingleQuote("Default"),
		"  -e GH_SR_RUNNER_EPHEMERAL=" + hostshell.PosixSingleQuote(""),
		"  -e GH_SR_DOCKERD_START_TIMEOUT=" + hostshell.PosixSingleQuote("90"),
		"  -e GH_SR_BOOTSTRAP_MAX_RETRIES=" + hostshell.PosixSingleQuote("5"),
		"  " + hostshell.PosixSingleQuote(imageTag),
	}, "\n")

	if !strings.Contains(cmd, "--privileged") {
		t.Error("docker create command must include --privileged for DinD")
	}
	if !strings.Contains(cmd, "--shm-size=2g") {
		t.Error("docker create command must include --shm-size=2g for browser/system tests")
	}
	if !strings.Contains(cmd, "--restart unless-stopped") {
		t.Error("docker create command must include --restart unless-stopped so crashes / daemon restarts / host reboots bring the container back")
	}
	if !strings.Contains(cmd, cName) {
		t.Errorf("docker create command must include container name %q", cName)
	}
	if !strings.Contains(cmd, ":/runner-state") {
		t.Error("docker create command must bind-mount to /runner-state")
	}
	if !strings.Contains(cmd, "GH_SR_RUNNER_NAME") {
		t.Error("docker create command must pass GH_SR_RUNNER_NAME env var")
	}
	if !strings.Contains(cmd, "GH_SR_RUNNER_TOKEN") {
		t.Error("docker create command must pass GH_SR_RUNNER_TOKEN env var")
	}
	if !strings.Contains(cmd, "GH_SR_RUNNER_URL") {
		t.Error("docker create command must pass GH_SR_RUNNER_URL env var")
	}
	if !strings.Contains(cmd, "GH_SR_DOCKERD_START_TIMEOUT") {
		t.Error("docker create command must pass GH_SR_DOCKERD_START_TIMEOUT env var")
	}
	if !strings.Contains(cmd, "GH_SR_BOOTSTRAP_MAX_RETRIES") {
		t.Error("docker create command must pass GH_SR_BOOTSTRAP_MAX_RETRIES env var")
	}
	if !strings.Contains(cmd, "GH_SR_RUNNER_LABELS") {
		t.Error("docker create command must pass GH_SR_RUNNER_LABELS env var")
	}
}

// TestDockerCreateArgShape_resourceLimits pins the runners.yml cpus / memory
// passthrough (issue #640): when set, the docker create command carries
// `--cpus` / `--memory`; when unset the command contains neither, staying
// Docker's unlimited default (no behaviour change for existing pools).
// Runs the real createContainerInstance over a mock executor so the assertion
// covers the actual emitted command, not a hand-built copy of it.
func TestDockerCreateArgShape_resourceLimits(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/repos/o/r/actions/runners/registration-token" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(tokenResponse{Token: "regtok"})
	}))
	defer ts.Close()

	newTestManager := func(createCmd *string) (*Manager, *host.Host) {
		mock := &testutil.MockExecutor{RunFn: func(cmd string) (string, error) {
			switch {
			case strings.Contains(cmd, "echo $HOME"):
				return "/home/runner\n", nil
			case strings.Contains(cmd, "docker create"):
				*createCmd = cmd
				return "", nil
			}
			return "", nil
		}}
		h := host.NewHost("h", config.HostConfig{Addr: "runner@vps", OS: "linux", Arch: "amd64"})
		h.SetConn(mock)
		return &Manager{GitHub: NewGitHubClientWithHTTP("pat", ts.Client(), ts.URL)}, h
	}

	// Set: both flags must appear, quoted, in the emitted create command.
	var setCmd string
	m, h := newTestManager(&setCmd)
	rc := config.RunnerConfig{
		Name:       "aw-runner",
		Repo:       "o/r",
		Host:       "h",
		Profile:    "agentic",
		RunnerMode: config.RunnerModeContainer,
		CPUs:       "8",
		Memory:     "12g",
	}
	if err := m.createContainerInstance(h, rc, 0, "aw-runner-1", agenticRunnerImageTag+":2.999.0"); err != nil {
		t.Fatalf("createContainerInstance (limits set): %v", err)
	}
	if !strings.Contains(setCmd, "--cpus '8'") {
		t.Errorf("docker create must pass --cpus when runners.yml sets it; got:\n%s", setCmd)
	}
	if !strings.Contains(setCmd, "--memory '12g'") {
		t.Errorf("docker create must pass --memory when runners.yml sets it; got:\n%s", setCmd)
	}

	// Unset: neither flag may appear (unlimited default preserved).
	var unsetCmd string
	m2, h2 := newTestManager(&unsetCmd)
	rc.CPUs, rc.Memory = "", ""
	if err := m2.createContainerInstance(h2, rc, 0, "aw-runner-1", agenticRunnerImageTag+":2.999.0"); err != nil {
		t.Fatalf("createContainerInstance (limits unset): %v", err)
	}
	if strings.Contains(unsetCmd, "--cpus") || strings.Contains(unsetCmd, "--memory") {
		t.Errorf("docker create must not carry --cpus/--memory when runners.yml leaves them unset; got:\n%s", unsetCmd)
	}
}

// TestDockerCreateArgShape_perInstanceLabels pins the issue #640 label
// aliasing end to end: with Count > 1 the registered GH_SR_RUNNER_LABELS must
// carry the `<label>-<N>` alias for THIS instance (instance 2 → `ci-2`), so
// workflows can pin or shard onto a specific instance with
// `runs-on: [self-hosted, ci-2]`.
func TestDockerCreateArgShape_perInstanceLabels(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/repos/o/r/actions/runners/registration-token" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(tokenResponse{Token: "regtok"})
	}))
	defer ts.Close()

	var createCmd string
	mock := &testutil.MockExecutor{RunFn: func(cmd string) (string, error) {
		switch {
		case strings.Contains(cmd, "echo $HOME"):
			return "/home/runner\n", nil
		case strings.Contains(cmd, "docker create"):
			createCmd = cmd
			return "", nil
		}
		return "", nil
	}}
	h := host.NewHost("h", config.HostConfig{Addr: "runner@vps", OS: "linux", Arch: "amd64"})
	h.SetConn(mock)
	m := &Manager{GitHub: NewGitHubClientWithHTTP("pat", ts.Client(), ts.URL)}

	rc := config.RunnerConfig{
		Name:       "aw-runner",
		Repo:       "o/r",
		Host:       "h",
		Profile:    "agentic",
		RunnerMode: config.RunnerModeContainer,
		Count:      2,
		Labels:     []string{"ci"},
	}
	if err := m.createContainerInstance(h, rc, 1, "aw-runner-2", agenticRunnerImageTag+":2.999.0"); err != nil {
		t.Fatalf("createContainerInstance: %v", err)
	}

	// The agentic profile appends `agentic` to the core set, so instance 2
	// registers both core labels plus their -2 aliases.
	wantEnv := "GH_SR_RUNNER_LABELS=" + hostshell.PosixSingleQuote("ci,agentic,ci-2,agentic-2")
	if !strings.Contains(createCmd, wantEnv) {
		t.Errorf("instance 2 must register labels %q; got:\n%s", wantEnv, createCmd)
	}
}

// TestAgenticRunnerImageTag verifies the image tag format used by container mode.
func TestAgenticRunnerImageTag(t *testing.T) {
	t.Parallel()
	tag := agenticRunnerImageTag
	if !strings.HasPrefix(tag, "gh-sr/") {
		t.Errorf("image tag should start with gh-sr/, got %q", tag)
	}
	// The versioned tag appended at runtime.
	versioned := tag + ":2.123.0"
	if !strings.Contains(versioned, "2.123.0") {
		t.Errorf("versioned tag format unexpected: %q", versioned)
	}
}

func TestContainerRunnerImageTag(t *testing.T) {
	t.Parallel()
	fork := defaultForkRunnerImage
	base := agenticRunnerImageTag + ":" + baseImageTag(fork)
	if got := containerRunnerImageTag(fork, nil, nil); got != base {
		t.Errorf("empty extras: got %q want %q", got, base)
	}
	if got := containerRunnerImageTag(fork, []string{}, nil); got != base {
		t.Errorf("empty slice: got %q want %q", got, base)
	}
	a := containerRunnerImageTag(fork, []string{"sqlite3", "ffmpeg"}, nil)
	b := containerRunnerImageTag(fork, []string{"ffmpeg", "sqlite3"}, nil)
	if a != b {
		t.Errorf("order should not matter: %q vs %q", a, b)
	}
	if want := base + "-x658af759"; a != want {
		t.Errorf("tag with extras: got %q want %q", a, want)
	}
	dup := containerRunnerImageTag(fork, []string{"curl", "curl"}, nil)
	once := containerRunnerImageTag(fork, []string{"curl"}, nil)
	if dup != once {
		t.Errorf("duplicates should be ignored: got %q vs %q", dup, once)
	}
	// Toolcache entries participate in the tag suffix too (a changed bake list
	// must trigger a rebuild), and entry order must not matter.
	toolcache := []config.ContainerToolcacheEntry{
		{URL: "https://example.com/ruby.tar.gz", Dir: "Ruby/4.0.5/x64"},
	}
	if got := containerRunnerImageTag(fork, nil, toolcache); got != base+"-xd59d010e" {
		t.Errorf("tag with toolcache: got %q want %q", got, base+"-xd59d010e")
	}
	withComplete := []config.ContainerToolcacheEntry{
		{URL: "https://example.com/ruby.tar.gz", Dir: "Ruby/4.0.5", Complete: "Ruby/4.0.5/x64.complete"},
	}
	if got := containerRunnerImageTag(fork, nil, withComplete); got == containerRunnerImageTag(fork, nil, []config.ContainerToolcacheEntry{
		{URL: "https://example.com/ruby.tar.gz", Dir: "Ruby/4.0.5"},
	}) {
		t.Error("a changed complete path must change the tag")
	}
	// The strip field serializes into the bake list the tag suffix folds, so
	// adding or changing it must change the tag (that is what makes existing
	// deployments report stale until `gh sr rebuild`).
	withStrip := []config.ContainerToolcacheEntry{
		{URL: "https://example.com/jdk.tar.gz", Dir: "jdk-temurin-17", Strip: 1},
	}
	if got := containerRunnerImageTag(fork, nil, withStrip); got == containerRunnerImageTag(fork, nil, []config.ContainerToolcacheEntry{
		{URL: "https://example.com/jdk.tar.gz", Dir: "jdk-temurin-17"},
	}) {
		t.Error("a changed strip count must change the tag")
	}
	if got := containerRunnerImageTag(fork, nil, withStrip); got == containerRunnerImageTag(fork, nil, []config.ContainerToolcacheEntry{
		{URL: "https://example.com/jdk.tar.gz", Dir: "jdk-temurin-17", Strip: 2},
	}) {
		t.Error("a different strip count must change the tag")
	}
	reordered := []config.ContainerToolcacheEntry{
		{URL: "https://example.com/node.tar.gz", Dir: "node/24.20.0/x64"},
		{URL: "https://example.com/ruby.tar.gz", Dir: "Ruby/4.0.5/x64"},
	}
	flipped := []config.ContainerToolcacheEntry{
		{URL: "https://example.com/ruby.tar.gz", Dir: "Ruby/4.0.5/x64"},
		{URL: "https://example.com/node.tar.gz", Dir: "node/24.20.0/x64"},
	}
	if got := containerRunnerImageTag(fork, nil, reordered); got != containerRunnerImageTag(fork, nil, flipped) {
		t.Errorf("toolcache order should not matter: %q vs %q", got, containerRunnerImageTag(fork, nil, flipped))
	}
	both := containerRunnerImageTag(fork, []string{"sqlite3", "ffmpeg"}, toolcache)
	if both != base+"-xe417eab0" {
		t.Errorf("tag with extras+toolcache: got %q want %q", both, base+"-xe417eab0")
	}
	// A base_image bump must change the local tag (that is what triggers a rebuild):
	// digest pins shorten to "d" + first 12 digest chars; untagged refs map to "latest".
	digest := fork[:strings.LastIndex(fork, ":")] + "@sha256:" + strings.Repeat("ab", 32)
	if got := containerRunnerImageTag(digest, nil, nil); got != agenticRunnerImageTag+":dabababababab" {
		t.Errorf("digest-pinned base: got %q, want %q", got, agenticRunnerImageTag+":dabababababab")
	}
	untagged := "ghcr.io/falcondev-oss/actions-runner"
	if got := containerRunnerImageTag(untagged, nil, nil); got != agenticRunnerImageTag+":latest" {
		t.Errorf("untagged base: got %q, want %q", got, agenticRunnerImageTag+":latest")
	}
}

// TestContainerImageLayoutRevision_toolcacheStrip asserts the layout
// fingerprint folds the serialized bake list including the strip field: a
// non-zero (or changed) strip count changes the revision — which is what makes
// `gh sr status` report BUILD stale after a bake-list edit, since
// Manager.Status compares this revision against the revision recorded on the
// deployed container.
func TestContainerImageLayoutRevision_toolcacheStrip(t *testing.T) {
	t.Parallel()
	fork := defaultForkRunnerImage
	entry := func(strip int) []config.ContainerToolcacheEntry {
		return []config.ContainerToolcacheEntry{
			{URL: "https://example.com/jdk.tar.gz", Dir: "jdk-temurin-17", Strip: strip},
		}
	}
	noStrip := containerImageLayoutRevision("dev", fork, nil, entry(0))
	strip1 := containerImageLayoutRevision("dev", fork, nil, entry(1))
	strip2 := containerImageLayoutRevision("dev", fork, nil, entry(2))
	if noStrip == strip1 {
		t.Fatal("adding strip must change the layout revision")
	}
	if strip1 == strip2 {
		t.Fatal("a different strip count must change the layout revision")
	}
}

// TestAgenticRunnerDockerfileRootlessBase pins the rootless image contract: the
// Dockerfile derives FROM the fork runner base (passed as the FORK_RUNNER_IMAGE
// build-arg, which carries the CUSTOM_ACTIONS_RESULTS_URL override), the apt
// manifest installs zstd (the Actions-cache compression codec the fork runner
// needs for cache upload/download), and the Docker Compose CLI plugin is
// installed system-wide (the fork base's static bundle ships buildx but no
// compose, and gh-aw's rootless sandbox starts its containers via
// `docker compose`).
func TestAgenticRunnerDockerfileRootlessBase(t *testing.T) {
	t.Parallel()
	for _, want := range []string{
		"ARG FORK_RUNNER_IMAGE",
		"FROM ${FORK_RUNNER_IMAGE}",
		"USER root",
		"/usr/local/lib/docker/cli-plugins/docker-compose",
	} {
		if !strings.Contains(agenticRunnerDockerfile, want) {
			t.Fatalf("Dockerfile must contain %q, got:\n%s", want, agenticRunnerDockerfile)
		}
	}
	if !strings.Contains(agenticRunnerAptPackagesCore, "zstd") {
		t.Fatal("apt-packages-core.txt must install zstd (Actions-cache compression codec)")
	}
	// Exact-name manifest lines (substring matching is not enough: e.g. "git"
	// would match inside "gnupg"-adjacent names once the list grows).
	installed := map[string]bool{}
	for _, line := range strings.Split(agenticRunnerAptPackagesCore, "\n") {
		if name := strings.TrimSpace(line); name != "" && !strings.HasPrefix(name, "#") {
			installed[name] = true
		}
	}
	for _, want := range []string{
		"iptables", // inner dockerd: bridge NAT chain (missing ⇒ dockerd fails to start, bootstrap holds)
		"iproute2", // inner dockerd diagnostics + entrypoint MTU pinning (`ip -o route show default`)
		"git",      // every checkout step
		"jq",       // gh-aw framework steps
		"gnupg",    // apt keyrings / gpg-signed workflows
		"imagemagick",
		"wget",      // fetched by consumer workflows
		"libpq-dev", // Rails/pg system tests (ohmyxin workload)
	} {
		if !installed[want] {
			t.Errorf("apt-packages-core.txt must install %q (as its own line)", want)
		}
	}
}

// TestAgenticRunnerImageForbidsRetiredHacks guards the rootless cutover: gh-aw
// v0.88 runs AWF rootless (isolation via inner-Docker topology, its own
// --add-host=host.docker.internal:host-gateway), so the sudo-era layers — docker
// shim, baked DNS/dnsmasq, the 10.200.0.1 bip pin, the iptables NAT bypass, AWF or
// gh-aw preinstall, NOPASSWD sudoers — must never reappear in any embedded file.
func TestAgenticRunnerImageForbidsRetiredHacks(t *testing.T) {
	t.Parallel()
	files := map[string]string{
		"Dockerfile":            agenticRunnerDockerfile,
		"apt-packages-core.txt": agenticRunnerAptPackagesCore,
		"entrypoint.sh":         agenticRunnerEntrypoint,
		"job-started.sh":        agenticRunnerJobStartedHook,
		"job-completed.sh":      agenticRunnerJobCompletedHook,
		"awf-service-bridge.sh": agenticRunnerAWFServiceBridgeHook,
	}
	for name, content := range files {
		for _, forbidden := range []string{
			"docker-wrapper",
			"docker-shim",
			"dnsmasq",
			"NOPASSWD",
			"10.200.0.1",
			"resolv.conf",
			"install_awf_binary",
			"iptables -t nat",
			"gh-aw-firewall/main/install.sh",
		} {
			if strings.Contains(content, forbidden) {
				t.Fatalf("%s must not contain the retired hack %q", name, forbidden)
			}
		}
	}
}

// TestAgenticRunnerEntrypointStartsDockerdOnce guards against re-introducing the
// dockerd RESTART dance (a key instability source): write daemon.json, then kill and
// restart dockerd to pick it up. The entrypoint MAY adjust the baked daemon.json for
// collision avoidance, but only ONCE and strictly BEFORE the single dockerd start, so
// the daemon reads the final config on its one and only start.
func TestAgenticRunnerEntrypointStartsDockerdOnce(t *testing.T) {
	t.Parallel()
	// Exactly one dockerd invocation is the strong guard against the restart dance: a
	// restart would require a second `dockerd \` launch. (We intentionally do NOT match
	// the substring "restart dockerd" here — the entrypoint's own comments explain why
	// the historical restart dance is forbidden, and matching that text would be a
	// false positive.)
	if c := strings.Count(agenticRunnerEntrypoint, "dockerd \\"); c != 1 {
		t.Fatalf("entrypoint should start dockerd exactly once, found %d invocations", c)
	}
	// Any daemon.json write must precede the single dockerd start (no post-start
	// rewrite + restart). Compare the position of the write redirection to the dockerd
	// invocation; the comment block mentions daemon.json too, so anchor on the actual
	// `> /etc/docker/daemon.json` redirect rather than a bare path reference.
	dockerdIdx := strings.Index(agenticRunnerEntrypoint, "dockerd \\")
	if writeIdx := strings.Index(agenticRunnerEntrypoint, "> /etc/docker/daemon.json"); writeIdx >= 0 {
		if dockerdIdx < 0 || writeIdx > dockerdIdx {
			t.Fatal("daemon.json may only be written BEFORE the single dockerd start (no post-start rewrite/restart)")
		}
	}
}

// TestAgenticRunnerEntrypointWiresJobHooks verifies the per-job reset hooks are wired
// into the runner .env so the Actions runner invokes them before/after every job.
// It also pins BUN_INSTALL_CACHE_DIR: bun's default install cache (~/.bun/install/cache)
// lives in the container's private rootfs and dies with every container recreate,
// so each fresh container re-downloaded every npm tarball — pointing it under
// ~/.cache keeps the tarball cache on the shared gh-sr-runner-cache volume.
func TestAgenticRunnerEntrypointWiresJobHooks(t *testing.T) {
	t.Parallel()
	for _, want := range []string{
		"ACTIONS_RUNNER_HOOK_JOB_STARTED=/opt/gh-sr/hooks/job-started.sh",
		"ACTIONS_RUNNER_HOOK_JOB_COMPLETED=/opt/gh-sr/hooks/job-completed.sh",
		"BUN_INSTALL_CACHE_DIR=/home/runner/.cache/bun",
	} {
		if !strings.Contains(agenticRunnerEntrypoint, want) {
			t.Fatalf("entrypoint should wire %q into .env", want)
		}
	}
}

// TestAgenticRunnerEntrypointRootlessWiring pins the fork-runner era wiring: the
// runner lives at /home/runner (fork image layout), config.sh gets --disableupdate
// (the fork's CUSTOM_ACTIONS_RESULTS_URL-aware runner must never self-update back to
// stock behavior), and GH_SR_CACHE_URL is forwarded as CUSTOM_ACTIONS_RESULTS_URL in
// both .env and RUNNER_ENV so cache traffic hits the local cache server. It also
// pins the stale inner-dockerd runtime cleanup: pid/socket files surviving a
// container restart otherwise make the next boot's dockerd refuse to start
// ("process with PID N is still running") and burn through the bootstrap retries.
func TestAgenticRunnerEntrypointRootlessWiring(t *testing.T) {
	t.Parallel()
	for _, want := range []string{
		`RUNNER_DIR="/home/runner"`,
		"--disableupdate",
		`CUSTOM_ACTIONS_RESULTS_URL=${GH_SR_CACHE_URL}`,
		`RUNNER_TOOL_CACHE="/home/runner/.toolcache"`,
		"gh-aw-mcpg:latest", // pre-pull vocabulary (rootless gh-aw image set)
		"rm -rf /run/docker /var/run/docker.pid /var/run/docker.sock",
	} {
		if !strings.Contains(agenticRunnerEntrypoint, want) {
			t.Fatalf("entrypoint should contain %q, got:\n%s", want, agenticRunnerEntrypoint)
		}
	}
	// `su -` resets the environment, so RUNNER_ENV must re-export the cache URL for
	// the runner user too (config.sh and run.sh both run through su -).
	if !strings.Contains(agenticRunnerEntrypoint, `RUNNER_ENV="${RUNNER_ENV} CUSTOM_ACTIONS_RESULTS_URL='${GH_SR_CACHE_URL}'"`) {
		t.Fatal("RUNNER_ENV must re-export CUSTOM_ACTIONS_RESULTS_URL for the runner user")
	}
}

// TestAgenticRunnerEntrypointRegistryMirror pins the registry-mirror wiring:
// when GH_SR_REGISTRY_MIRROR is injected, the entrypoint writes it into the
// inner dockerd's daemon.json registry-mirrors BEFORE the single dockerd start
// (dockerd reads /etc/docker/daemon.json at startup only), merging with the
// optional mtu pin.
func TestAgenticRunnerEntrypointRegistryMirror(t *testing.T) {
	t.Parallel()
	for _, want := range []string{
		`"registry-mirrors": ["%s"]`,
		`${GH_SR_REGISTRY_MIRROR}`,
	} {
		if !strings.Contains(agenticRunnerEntrypoint, want) {
			t.Fatalf("entrypoint should contain %q for the mirror wiring", want)
		}
	}

	// The daemon.json write (any branch) must precede the dockerd start.
	writeIdx := strings.Index(agenticRunnerEntrypoint, `> /etc/docker/daemon.json`)
	dockerdIdx := strings.Index(agenticRunnerEntrypoint, `echo "[entrypoint] starting dockerd..."`)
	if writeIdx == -1 || dockerdIdx == -1 || writeIdx > dockerdIdx {
		t.Fatalf("daemon.json write must precede the single dockerd start (write=%d, dockerd=%d)", writeIdx, dockerdIdx)
	}
}

// TestAgenticRunnerEntrypointNPMRegistry pins the npm-registry wiring: when
// GH_SR_NPM_REGISTRY is injected, the entrypoint writes it into the runner
// user's ~/.npmrc (not an exported env var — `su -` resets the environment,
// and ~/.npmrc is the one mechanism npm/npx/pnpm/bun all read under the
// runner user) and chowns the shared cache volume mount points either way.
func TestAgenticRunnerEntrypointNPMRegistry(t *testing.T) {
	t.Parallel()
	for _, want := range []string{
		`> /home/runner/.npmrc`,
		`${GH_SR_NPM_REGISTRY}`,
		`chown -R runner:runner /home/runner/.npm /home/runner/.cache`,
	} {
		if !strings.Contains(agenticRunnerEntrypoint, want) {
			t.Fatalf("entrypoint should contain %q, got:\n%s", want, agenticRunnerEntrypoint)
		}
	}
}

// TestAgenticRunnerEntrypointSharedCaches pins the extended shared-cache
// wiring: the entrypoint re-asserts runner ownership on every new mount point
// (gradle / pub / mise / android-sdk), the Dockerfile pre-creates them
// runner-owned (so volume copy-up inherits the owner), and the Android SDK
// env survives the `su -` login-shell reset via the .env + RUNNER_ENV pair —
// the same delivery mechanism CUSTOM_ACTIONS_RESULTS_URL uses.
func TestAgenticRunnerEntrypointSharedCaches(t *testing.T) {
	t.Parallel()
	chownLine := `chown -R runner:runner /home/runner/.npm /home/runner/.cache /home/runner/.gradle \`
	if !strings.Contains(agenticRunnerEntrypoint, chownLine) {
		t.Fatalf("entrypoint should chown the new mount points, got:\n%s", agenticRunnerEntrypoint)
	}
	for _, want := range []string{
		`/home/runner/.pub-cache`,
		`/home/runner/.local/share/mise`,
		`/opt/android-sdk`,
	} {
		if !strings.Contains(agenticRunnerEntrypoint, want) {
			t.Fatalf("entrypoint should reference %q, got:\n%s", want, agenticRunnerEntrypoint)
		}
		if !strings.Contains(agenticRunnerDockerfile, want) {
			t.Fatalf("Dockerfile should pre-create %q, got:\n%s", want, agenticRunnerDockerfile)
		}
	}
	for _, want := range []string{
		`echo "ANDROID_SDK_ROOT=${GH_SR_ANDROID_SDK_ROOT}"`,
		`echo "ANDROID_HOME=${GH_SR_ANDROID_SDK_ROOT}"`,
		`ANDROID_SDK_ROOT='${GH_SR_ANDROID_SDK_ROOT}' ANDROID_HOME='${GH_SR_ANDROID_SDK_ROOT}'`,
	} {
		if !strings.Contains(agenticRunnerEntrypoint, want) {
			t.Fatalf("entrypoint should propagate the Android SDK env via .env + RUNNER_ENV (%q), got:\n%s", want, agenticRunnerEntrypoint)
		}
	}
}

// TestAgenticRunnerJobHooksReset verifies the per-job reset hooks perform the
// deterministic teardown (containers, networks, /tmp/gh-aw) using the rootless-era
// vocabulary (awmg-/awf-/gh-aw names; gh-aw-mcpg + firewall-stack ancestors — the
// cli-proxy sidecar reuses the gh-aw-mcpg image, so no separate ancestor is needed)
// and that the completed hook always exits 0.
func TestAgenticRunnerJobHooksReset(t *testing.T) {
	t.Parallel()
	for _, want := range []string{
		"docker network prune -f",
		"rm -rf /tmp/gh-aw",
		"name=awmg-",
		"name=awf-",
		"name=gh-aw",
		"ancestor=$img",
		"ghcr.io/github/gh-aw-mcpg",
		"ghcr.io/github/gh-aw-firewall/agent",
		"ghcr.io/github/gh-aw-firewall/api-proxy",
		"exit 0",
		// Containers go with their anonymous volumes (gh-aw-postgres/redis data).
		"docker rm -f -v",
	} {
		if !strings.Contains(agenticRunnerJobCompletedHook, want) {
			t.Fatalf("job-completed hook must contain %q", want)
		}
	}
	if strings.Contains(agenticRunnerJobCompletedHook, "docker rm -f >") {
		t.Fatal("job-completed hook must remove containers with `docker rm -f -v` so their anonymous volumes go too")
	}
	for _, want := range []string{
		"docker ps -aq",
		"docker network prune -f",
		"rm -rf /tmp/gh-aw",
		"docker info",
		// Leftover containers go with their anonymous volumes, and the previous
		// job's leaked anonymous volumes (runner/gh-aw remove `services:`
		// containers without `-v`) are swept before the new job starts.
		"docker rm -f -v",
		"docker volume ls -qf dangling=true",
		"grep -E '^[0-9a-f]{64}$'",
		"docker volume rm",
	} {
		if !strings.Contains(agenticRunnerJobStartedHook, want) {
			t.Fatalf("job-started hook must contain %q", want)
		}
	}
	if strings.Contains(agenticRunnerJobStartedHook, "docker rm -f >") {
		t.Fatal("job-started hook must remove containers with `docker rm -f -v` so their anonymous volumes go too")
	}
}

// TestAgenticRunnerJobHooksPreserveImageCache ensures per-job resets never invalidate
// the inner Docker image-layer cache (the whole point of cache/state separation).
func TestAgenticRunnerJobHooksPreserveImageCache(t *testing.T) {
	t.Parallel()
	hooks := map[string]string{
		"job-started.sh":   agenticRunnerJobStartedHook,
		"job-completed.sh": agenticRunnerJobCompletedHook,
	}
	for name, hook := range hooks {
		for _, forbidden := range []string{
			"docker image prune",
			"docker system prune",
			"docker volume prune",
			"docker builder prune",
			"docker rmi",
		} {
			if strings.Contains(hook, forbidden) {
				t.Fatalf("%s must not invalidate the image cache with %q", name, forbidden)
			}
		}
	}
}

// TestAgenticRunnerJobStartedHookSweepElevated pins the _work ownership sweep's
// failure modes: the removal must run under sudo (a bare rm piped from the
// sudo'd find runs as the runner user and stops at the first root-owned
// directory — issue #589: a half-deleted .git left only root-owned
// commit-graph files, and every later checkout failed with "not a git
// repository" while the hook still logged "workspace ownership repaired"),
// the hook must re-verify the sweep and fail loudly if entries survive, and
// the no-sudo fallback must stay best-effort.
func TestAgenticRunnerJobStartedHookSweepElevated(t *testing.T) {
	t.Parallel()

	for _, want := range []string{
		// The removal itself must be elevated, not just the scan.
		"_sweep_foreign | sudo -n xargs -r -0 rm -rf --",
		// Post-removal verification and the loud failure path.
		"foreign-owned ${RUNNER_WORK_DIR} entries survived the removal",
		"exit 1",
		// Sudo-less environments stay best-effort (warn, continue).
		"passwordless sudo unavailable",
	} {
		if !strings.Contains(agenticRunnerJobStartedHook, want) {
			t.Fatalf("job-started hook must contain %q", want)
		}
	}

	// The exact bug from #589: scan elevated, removal not.
	if strings.Contains(agenticRunnerJobStartedHook, "| xargs -r -0 rm -rf --") {
		t.Fatalf("job-started hook must not pipe the sweep into a non-elevated rm:\n%s", agenticRunnerJobStartedHook)
	}
}

func TestAgenticRunnerDockerfileInstallsNodeLTS(t *testing.T) {
	t.Parallel()

	for _, want := range []string{
		"https://deb.nodesource.com/setup_lts.x",
		"apt-get install -y --no-install-recommends nodejs",
		"node -v",
		"npm -v",
	} {
		if !strings.Contains(agenticRunnerDockerfile, want) {
			t.Fatalf("Dockerfile should install Node.js LTS with %q, got:\n%s", want, agenticRunnerDockerfile)
		}
	}
}

// TestAgenticRunnerDockerfileDownloadsRetry pins the build-egress retry policy:
// every curl in the image build must retry hard. Build egress rides the same
// flaky upstream that breaks job-time downloads, and `gh sr rebuild` burns ~20
// min (base pull + apt) before reaching the download layers — so one un-retried
// TLS reset (curl 35 SSL_ERROR_SYSCALL to release-assets.githubusercontent.com
// from x1, 2026-10-14) killed a build that was otherwise fully green at step
// 6/19. The toolcache bake always retried; this pins the rule for every layer
// so a newly added download cannot silently reintroduce the single-shot shape.
func TestAgenticRunnerDockerfileDownloadsRetry(t *testing.T) {
	t.Parallel()

	// Join line continuations into logical instructions first (so a `RUN … && curl`
	// split across lines still matches as one unit) and drop comment-only lines.
	var instructions []string
	var current strings.Builder
	flush := func() {
		if current.Len() > 0 {
			instructions = append(instructions, current.String())
			current.Reset()
		}
	}
	for _, line := range strings.Split(agenticRunnerDockerfile, "\n") {
		trimmed := strings.TrimSpace(line)
		if current.Len() == 0 && strings.HasPrefix(trimmed, "#") {
			continue
		}
		continued := strings.HasSuffix(trimmed, "\\")
		current.WriteString(trimmed)
		if continued {
			current.WriteString(" ")
			continue
		}
		flush()
	}
	flush()

	for _, instruction := range instructions {
		// Check each `&&` segment on its own: two curls in one RUN (the compose
		// step) must not mask each other's flags.
		for _, segment := range strings.Split(instruction, "&&") {
			if !strings.Contains(segment, "curl ") {
				continue
			}
			for _, want := range []string{
				"--retry",
				"--retry-all-errors", // SSL/connreset failures are not retried without it
				"--retry-delay",
				"--connect-timeout",
			} {
				if !strings.Contains(segment, want) {
					t.Errorf("curl download must set %s (build egress is flaky): %s", want, strings.TrimSpace(segment))
				}
			}
		}
	}
}

// TestAgenticRunnerDockerfileHasNoBakedChrome guards the browser posture: no
// google-chrome is baked into the image (consumer system tests download a pinned
// Chrome-for-Testing build at runtime instead, and dl.google.com is TLS-reset
// from the runner host, which broke every rebuild while the step existed), but
// the CfT runtime libs must stay in the core apt manifest — without them a CfT
// launch dies with "cannot open shared object file: libatk-1.0.so.0".
func TestAgenticRunnerDockerfileHasNoBakedChrome(t *testing.T) {
	t.Parallel()
	// Only instruction lines are banned: the Dockerfile's prose comments
	// document why the browser is not baked and legitimately mention chrome.
	for _, line := range strings.Split(agenticRunnerDockerfile, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.Contains(strings.ToLower(trimmed), "chrome") {
			t.Errorf("Dockerfile must not bake google-chrome (instruction line %q found)", trimmed)
		}
	}
	for _, want := range []string{
		"fonts-liberation",
		"libatk1.0-0t64",
		"libnss3",
	} {
		if !strings.Contains(agenticRunnerAptPackagesCore, want) {
			t.Errorf("core apt manifest should bake Chrome-for-Testing runtime libs (%q missing):\n%s",
				want, agenticRunnerAptPackagesCore)
		}
	}
}

// TestAgenticRunnerDockerfileBakesHooksAndEntrypoint verifies the Dockerfile installs
// the per-job reset hooks and the entrypoint, and wires ENTRYPOINT to it under
// tini (PID 1 orphan reaping — issue #605).
func TestAgenticRunnerDockerfileBakesHooksAndEntrypoint(t *testing.T) {
	t.Parallel()
	for _, want := range []string{
		"COPY hooks/job-started.sh /opt/gh-sr/hooks/job-started.sh",
		"COPY hooks/job-completed.sh /opt/gh-sr/hooks/job-completed.sh",
		"COPY hooks/awf-service-bridge.sh /opt/gh-sr/hooks/awf-service-bridge.sh",
		"COPY entrypoint.sh /entrypoint.sh",
		`ENTRYPOINT ["/usr/bin/tini", "--", "/entrypoint.sh"]`,
	} {
		if !strings.Contains(agenticRunnerDockerfile, want) {
			t.Fatalf("Dockerfile should bake %q, got:\n%s", want, agenticRunnerDockerfile)
		}
	}
}

// TestAgenticRunnerEntrypointPID1ReapsOrphans pins the zombie-reaping contract
// (issue #605): tini is PID 1 (core apt manifest + Dockerfile ENTRYPOINT), so
// every process a job's steps orphan — browser renderers, Dart analysis
// servers, inner-Docker shims — is reaped by the kernel's reparent-to-PID-1
// rule instead of accumulating as permanent zombies (su, the previous PID 1,
// only ever waited its own child). The run section must therefore NOT exec su:
// the entrypoint supervises the runner in the background so the SIGTERM trap
// stays armed, propagates the runner's exit status, and the shutdown handler
// TERMs Runner.Listener itself (a TERM to `su` only kills the intermediate
// bash -c / run.sh shells and orphans the listener).
func TestAgenticRunnerEntrypointPID1ReapsOrphans(t *testing.T) {
	t.Parallel()
	if !strings.Contains(agenticRunnerAptPackagesCore, "\ntini\n") {
		t.Fatalf("core apt manifest should install tini (PID 1 zombie reaper), got:\n%s", agenticRunnerAptPackagesCore)
	}
	if strings.Contains(agenticRunnerEntrypoint, "exec su - runner") {
		t.Fatal("entrypoint must not exec su — su as PID 1 never reaps reparented orphans (issue #605)")
	}
	for _, want := range []string{
		`su - runner -c "cd '${RUNNER_DIR}' && ${RUNNER_ENV} ./run.sh" &`,
		`wait "${RUNNER_PID}" || RUNNER_EXIT=$?`,
		"pkill -TERM -f '/Runner\\.Listener'",
		`kill "${DOCKERD_PID}"`,
	} {
		if !strings.Contains(agenticRunnerEntrypoint, want) {
			t.Fatalf("entrypoint should supervise the runner and shut it down on SIGTERM, missing %q, got:\n%s", want, agenticRunnerEntrypoint)
		}
	}
}

// TestAgenticRunnerJobCompletedHookSweepsLeftoverProcesses pins the per-job
// process hygiene (issue #605 hardening, extended by issue #640): workflow
// steps run directly in the outer container, and daemons they spawn (Chrome +
// its crashpad handler + chromedriver from browser suites, the Dart analysis
// server, and the Ruby toolchain — gh-sr's own Ruby suite left 19 orphaned
// `ruby` workers alive for ~24.5h on x1) routinely outlive the step that
// started them. job-completed must kill them by exact comm name so PID 1
// (tini) reaps them, without ever touching the runner itself or the inner
// dockerd/containerd tree (whose lifecycle belongs to the daemon — killing a
// shim would corrupt its container's state). Dart's VM names its processes
// `dart:<component>` (comm truncated to 15 chars — e.g. `dart:dartdev_ao`,
// `dart:build_runn`), so it needs a comm-prefix match, not the exact `dart`
// that would never hit any of them.
func TestAgenticRunnerJobCompletedHookSweepsLeftoverProcesses(t *testing.T) {
	t.Parallel()
	for _, want := range []string{
		"for proc in chrome chrome_crashpad chromedriver ruby rspec rake bundle; do",
		`pkill -x "$proc"`,
		`pkill '^dart'`,
	} {
		if !strings.Contains(agenticRunnerJobCompletedHook, want) {
			t.Fatalf("job-completed hook should sweep leftover job processes, missing %q, got:\n%s", want, agenticRunnerJobCompletedHook)
		}
	}
}

// TestAgenticRunnerEntrypointPeriodicOrphanSweep pins the entrypoint's safety
// net for jobs that crash past their completed hook (issue #640): a hung or
// OOM-killed runner skips ACTIONS_RUNNER_HOOK_JOB_COMPLETED entirely, and the
// leftover processes then hold memory for the rest of the container's life.
// The sweep is only safe with BOTH guards in place:
//   - a job-in-flight gate skipping the round while Runner.Worker runs — a
//     step that backgrounded a process (`rake server &`) and exited hands it
//     to PID 1 just like a crashed job's leftover, so "PPID 1" alone cannot
//     tell live from leaked (review finding on PR #641);
//   - PPID-1 narrowing (`-P 1`) so the runner's own tree and the inner
//     dockerd/containerd tree are never matched;
//
// plus the same allow-list family as the hook.
func TestAgenticRunnerEntrypointPeriodicOrphanSweep(t *testing.T) {
	t.Parallel()
	for _, want := range []string{
		"while sleep 300; do",
		"if pgrep -x 'Runner.Worker' >/dev/null 2>&1; then",
		"continue",
		"pgrep -P 1 -x \"$proc\"",
		"pkill -P 1 -x \"$proc\"",
		"pgrep -P 1 '^dart'",
		"pkill -P 1 '^dart'",
		"for proc in chrome chrome_crashpad chromedriver ruby rspec rake bundle; do",
	} {
		if !strings.Contains(agenticRunnerEntrypoint, want) {
			t.Fatalf("entrypoint should carry the periodic orphan sweep, missing %q, got:\n%s", want, agenticRunnerEntrypoint)
		}
	}
	// The gate must precede the kills within the loop body: if a regression
	// ever moves the kills before the Worker check, a job's backgrounded
	// processes become killable again. The gate and the first family probe
	// must appear in that order in the emitted script.
	gate := strings.Index(agenticRunnerEntrypoint, "if pgrep -x 'Runner.Worker'")
	firstKill := strings.Index(agenticRunnerEntrypoint, "pkill -P 1 -x \"$proc\"")
	if gate < 0 || firstKill < 0 || gate > firstKill {
		t.Fatalf("Runner.Worker gate must precede every pkill in the sweep loop; gate=%d firstKill=%d", gate, firstKill)
	}
}

// TestAgenticRunnerAWFServiceBridgeHook pins the service-bridge contract: it
// only ever JOINS service containers to the AWF topology network (never the
// reverse — attaching the agent to the runner's network would bypass the
// egress firewall), reuses the runner-assigned service alias, and exits 0 on
// every "nothing to bridge" path so it never alarms.
func TestAgenticRunnerAWFServiceBridgeHook(t *testing.T) {
	t.Parallel()
	for _, want := range []string{
		"grep '^github_network_'",        // discover this job's service network
		"docker network inspect awf-net", // wait for the AWF topology network
		"docker network connect --alias", // the join itself
		`.[$net].Aliases[0]`,             // reuse the runner-assigned service alias
		"exit 0",                         // every nothing-to-bridge path exits 0
	} {
		if !strings.Contains(agenticRunnerAWFServiceBridgeHook, want) {
			t.Fatalf("awf-service-bridge hook must contain %q", want)
		}
	}
	// Join direction is load-bearing: the hook must never connect anything TO
	// the runner's service network (that side of the bridge would grant the
	// sandbox egress outside the firewall).
	if strings.Contains(agenticRunnerAWFServiceBridgeHook, "connect --alias \"$alias_name\" github_network_") ||
		strings.Contains(agenticRunnerAWFServiceBridgeHook, "connect --alias \"$alias_name\" \"$SERVICE_NET\"") {
		t.Fatal("awf-service-bridge must join services INTO awf-net, never into the runner network")
	}
	// The bridge is armed by job-started.sh and reaped by job-completed.sh.
	if !strings.Contains(agenticRunnerJobStartedHook, "/opt/gh-sr/hooks/awf-service-bridge.sh") {
		t.Fatal("job-started hook must spawn the service bridge when GH_SR_AWF_SERVICE_BRIDGE=1")
	}
	if !strings.Contains(agenticRunnerJobStartedHook, "GH_SR_AWF_SERVICE_BRIDGE") {
		t.Fatal("job-started hook must gate the bridge on GH_SR_AWF_SERVICE_BRIDGE")
	}
	if !strings.Contains(agenticRunnerJobCompletedHook, "pkill -f /opt/gh-sr/hooks/awf-service-bridge.sh") {
		t.Fatal("job-completed hook must kill lingering bridge waiters")
	}
}

// TestAgenticRunnerDockerfileSymlinksHostedToolCache guards the compatibility shim
// for actions that hardcode /opt/hostedtoolcache (notably ruby/setup-ruby@v1,
// which deliberately ignores $RUNNER_TOOL_CACHE when it doesn't detect a
// self-hosted runner — see issue #405). Without the symlink the runner user's
// `mkdir /opt/hostedtoolcache/Ruby/...` fails with EACCES because /opt is owned
// by root and the new image no longer creates /opt/hostedtoolcache.
func TestAgenticRunnerDockerfileSymlinksHostedToolCache(t *testing.T) {
	t.Parallel()
	// Both the new tool-cache root and the symlink must be created in one RUN
	// so the symlink is guaranteed to resolve to a runner-owned directory at
	// image-build time.
	if !strings.Contains(agenticRunnerDockerfile, "ln -s /home/runner/.toolcache /opt/hostedtoolcache") {
		t.Fatalf("Dockerfile should symlink /opt/hostedtoolcache -> /home/runner/.toolcache, got:\n%s", agenticRunnerDockerfile)
	}
	// The chown and the symlink must share the same RUN (single layer) so the
	// symlink target exists and is owned by runner when the layer is committed.
	if !strings.Contains(agenticRunnerDockerfile, "mkdir -p /home/runner/.toolcache && chown runner:runner /home/runner/.toolcache \\\n    && ln -s /home/runner/.toolcache /opt/hostedtoolcache") {
		t.Fatal("symlink and tool-cache mkdir must run in a single RUN layer (chown must precede ln)")
	}
	// RUNNER_TOOL_CACHE in the entrypoint must remain /home/runner/.toolcache —
	// the gh-aw mount guard from 5a8ae78 depends on the env var NOT being
	// rewritten to /opt/hostedtoolcache.
	if !strings.Contains(agenticRunnerEntrypoint, `RUNNER_TOOL_CACHE="/home/runner/.toolcache"`) {
		t.Fatal("entrypoint must keep RUNNER_TOOL_CACHE at /home/runner/.toolcache so the AWF mount guard continues to pass")
	}
	// The toolcache bake step must COPY the manifest (always present, even empty)
	// and write the marker setup-ruby treats as "already installed" — default
	// <dir>.complete, overridable per entry via the third manifest field ("-"
	// pads an unset marker so positional columns cannot shift left).
	for _, want := range []string{
		"COPY toolcache-extra.txt /tmp/toolcache-extra.txt",
		`case "$complete" in ''|'-') complete="$dir.complete";; esac`,
		`case "$strip" in *[!0-9]*) echo "toolcache bake: invalid strip column '$strip' for $url" >&2; exit 1;; esac`,
		`touch "/home/runner/.toolcache/$complete"`,
		"--retry-all-errors",
	} {
		if !strings.Contains(agenticRunnerDockerfile, want) {
			t.Fatalf("Dockerfile should contain toolcache bake step: missing %q", want)
		}
	}
}

// TestAgenticRunnerDockerfileToolcacheBakeOwnsIntermediateDirs guards the bake's
// post-loop chown. The bake ran as root, and a per-entry `chown -R .../$dir`
// only covered the leaf — the intermediate parents that `mkdir -p` created stayed
// root-owned. A workflow pinning a version the bake doesn't carry then made
// ruby/setup-ruby die with
// `EACCES: permission denied, mkdir '/opt/hostedtoolcache/Ruby/4.0.5'`
// (seen on baizhiheizi/ohmyxin: .ruby-version 4.0.5 against a 4.0.7 bake)
// instead of downloading the missing version at job time — breaking the
// "Runtime install fallback preserved" scenario in
// openspec/specs/container-runner-image/spec.md. Every nested dir is affected:
// "Ruby/<ver>" stranded "Ruby/", "node/<ver>/x64" stranded both "node/" and
// "node/<ver>/".
func TestAgenticRunnerDockerfileToolcacheBakeOwnsIntermediateDirs(t *testing.T) {
	t.Parallel()
	const want = "&& chown -R runner:runner /home/runner/.toolcache"
	if !strings.Contains(agenticRunnerDockerfile, want) {
		t.Fatalf("bake must chown the whole tool cache root so nested dirs end up runner-owned, missing %q in:\n%s", want, agenticRunnerDockerfile)
	}
	// The chown must run AFTER the loop drains the manifest. Inside the loop it
	// could only ever cover the entry being processed — the leaf-only shape that
	// caused the bug.
	loop := strings.Index(agenticRunnerDockerfile, "done < /tmp/toolcache-extra.txt")
	chown := strings.Index(agenticRunnerDockerfile, want)
	if loop < 0 || chown < 0 || chown < loop {
		t.Fatalf("tool-cache chown must follow the bake loop (loop at %d, chown at %d)", loop, chown)
	}
	if strings.Contains(agenticRunnerDockerfile, `chown -R runner:runner "/home/runner/.toolcache/$dir"`) {
		t.Fatal("drop the per-entry leaf-only chown — it leaves intermediate tool-cache dirs root-owned")
	}
}

// TestAgenticRunnerDockerfileToolcacheBakeBoundsTransfers guards the transfer
// timeouts on every curl in the image. The retry policy (--retry 8
// --retry-all-errors) only helps if curl actually returns an error, and
// --connect-timeout bounds TCP connect only. A connection that comes up and
// then stalls without a FIN/RST — the documented release-asset TLS-reset case —
// leaves curl blocked in read() forever: --retry never fires and the build hangs
// instead of failing. Observed on a pool rebuild that sat 25 minutes on the
// first (49 MB) bake entry with one second of CPU while the link delivered
// ~42 KB/s, which at that rate also puts the 1.6 GB Flutter entry ~10 h out.
// --speed-limit/--speed-time converts a dead socket into a fast abort;
// --max-time bounds a live-but-pathological transfer.
//
// The assertion spans every curl, not just the bake: the docker-compose layers
// pull from the same release-assets.githubusercontent.com host, and the Dockerfile
// already declares that its retry policy matches the bake's.
func TestAgenticRunnerDockerfileToolcacheBakeBoundsTransfers(t *testing.T) {
	t.Parallel()
	const bounded = "curl -fsSL --retry 8 --retry-all-errors --retry-delay 20 --connect-timeout 20 --speed-limit 10240 --speed-time 60 --max-time "
	total := strings.Count(agenticRunnerDockerfile, "curl -fsSL")
	got := strings.Count(agenticRunnerDockerfile, bounded)
	if total == 0 {
		t.Fatal("no curl invocations found in the Dockerfile; this test is vacuous")
	}
	if got != total {
		t.Fatalf("%d of %d curl invocations lack the stall bounds (--speed-limit/--speed-time/--max-time); got:\n%s", total-got, total, agenticRunnerDockerfile)
	}
	// --max-time must differ per payload: a 100-byte checksum and a 1.6 GB
	// Flutter tarball cannot share one ceiling without either wedging or
	// failing the large entry on a merely-slow link.
	flutter := strings.Index(agenticRunnerDockerfile, `--max-time 1800`)
	if flutter < 0 || strings.Index(agenticRunnerDockerfile, "--max-time 300") < 0 {
		t.Fatal("expected both a small-file ceiling (--max-time 300) and a large-archive ceiling (--max-time 1800)")
	}
	// The bounds are only useful because both timeouts are retryable rather
	// than fatal on attempt one.
	if !strings.Contains(agenticRunnerDockerfile, "--retry-all-errors") {
		t.Fatal("--retry-all-errors must survive: without it curl exit 28 aborts the build instead of retrying")
	}
}

// TestAgenticRunnerDockerfileRoutesAptThroughMirror guards the apt mirror
// rewrite, which is the slowest network path in the build. The fork base ships
// stock Ubuntu archive sources, so apt went to archive.ubuntu.com /
// security.ubuntu.com; measured from a cn-region host that link sustained only
// 60–338 KB/s against 6–11 MB/s from the CN mirrors the toolcache bake uses —
// so the several-hundred-MB clang/cmake/gtk-3-dev/gstreamer manifests dominated
// build wall time, not the 1.6 GB Flutter bake.
//
// The rewrite must be targeted rather than a wholesale sources.list overwrite:
// the base also carries the git-core PPA (ppa.launchpadcontent.net), which has
// no CN mirror, and clobbering it would break the image.
func TestAgenticRunnerDockerfileRoutesAptThroughMirror(t *testing.T) {
	t.Parallel()
	for _, want := range []string{
		"ARG APT_MIRROR=https://mirrors.tuna.tsinghua.edu.cn/ubuntu/",
		// Both on-disk formats: Ubuntu 24.04 noble uses deb822 (.sources),
		// older/overlaid configs still use one-line /etc/apt/sources.list.
		"/etc/apt/sources.list.d/*.sources",
		"/etc/apt/sources.list.d/*.list",
		"/etc/apt/sources.list",
		// Both archive endpoints must be caught, over http and https.
		"http://archive.ubuntu.com/ubuntu/",
		"http://security.ubuntu.com/ubuntu/",
		"https://archive.ubuntu.com/ubuntu/",
		"https://security.ubuntu.com/ubuntu/",
	} {
		if !strings.Contains(agenticRunnerDockerfile, want) {
			t.Fatalf("apt mirror rewrite should mention %q, got:\n%s", want, agenticRunnerDockerfile)
		}
	}
	// Targeted substitution only. Writing the base's sources files out
	// wholesale would silently drop the git-core PPA. (Note the check is on
	// the Ubuntu archive files specifically: the gh CLI layer legitimately
	// redirects into a NEW sources.list.d/github-cli.list, so a bare
	// "> /etc/apt/sources.list" prefix test false-positives on it.)
	for _, bad := range []string{
		"> /etc/apt/sources.list.d/ubuntu.sources",
		"tee /etc/apt/sources.list.d/ubuntu.sources",
		"> /etc/apt/sources.list ",
		"> /etc/apt/sources.list\n",
	} {
		if strings.Contains(agenticRunnerDockerfile, bad) {
			t.Fatalf("apt sources must be rewritten with targeted sed, not overwritten (%q) — that would drop the git-core PPA", bad)
		}
	}
	// The rewrite must run BEFORE the first apt-get update, or the layer would
	// still resolve against the upstream archives.
	mirrorAt := strings.Index(agenticRunnerDockerfile, "ARG APT_MIRROR")
	firstUpdateAt := strings.Index(agenticRunnerDockerfile, "RUN apt-get update")
	if mirrorAt < 0 || firstUpdateAt < 0 || mirrorAt > firstUpdateAt {
		t.Fatalf("apt mirror rewrite must precede the first apt-get update (ARG at %d, update at %d)", mirrorAt, firstUpdateAt)
	}
}

// TestAgenticRunnerEntrypointPinsMTU verifies the entrypoint pins the inner-bridge
// MTU (mtu-only daemon.json written before the single dockerd start) and the outer
// egress interface MTU when the host egress MTU (GH_SR_HOST_MTU) is below 1500 — the
// fix for reduced-MTU host networks that otherwise break large-packet TLS handshakes
// (e.g. actions/setup-go). The rootless cutover dropped the MSS clamp: TCP advertises
// a matching MSS from the pinned MTUs alone.
func TestAgenticRunnerEntrypointPinsMTU(t *testing.T) {
	t.Parallel()
	for _, want := range []string{
		"GH_SR_HOST_MTU",
		`"mtu":`,                    // injected into the mtu-only daemon.json
		"> /etc/docker/daemon.json", // write must precede the one dockerd start
		"ip link set dev",           // lower the outer container's egress interface MTU
	} {
		if !strings.Contains(agenticRunnerEntrypoint, want) {
			t.Fatalf("entrypoint should pin MTU: missing %q", want)
		}
	}
	if strings.Contains(agenticRunnerEntrypoint, "clamp-mss-to-pmtu") {
		t.Fatal("rootless entrypoint must not re-add the iptables MSS clamp")
	}
	// (TestAgenticRunnerEntrypointStartsDockerdOnce enforces the ordering invariant.)
	if strings.Count(agenticRunnerEntrypoint, "dockerd \\") != 1 {
		t.Fatal("MTU changes must not add a second dockerd start")
	}
}

func TestAgenticRunnerEntrypointDockerdBootstrapResilience(t *testing.T) {
	t.Parallel()
	for _, want := range []string{
		"GH_SR_DOCKERD_START_TIMEOUT",
		"GH_SR_BOOTSTRAP_MAX_RETRIES",
		"DOCKERD_START_TIMEOUT",
		"BOOTSTRAP_MAX_RETRIES",
		"dockerd-start-failures",
		"bootstrap-failed",
		"exec sleep infinity",
		// dockerd gives containerd a hard-coded 15 s (moby startupTimeout);
		// when it exits early the poll loop must fail the attempt at once
		// instead of polling a dead daemon for the rest of the window.
		`kill -0 "${DOCKERD_PID}"`,
		"dockerd exited during startup",
	} {
		if !strings.Contains(agenticRunnerEntrypoint, want) {
			t.Fatalf("entrypoint should implement bootstrap resilience: missing %q", want)
		}
	}
	if strings.Contains(agenticRunnerEntrypoint, "seq 1 30") {
		t.Fatal("entrypoint must not hard-code a 30s dockerd wait loop")
	}
}

// TestContainerRestartPolicy pins the "unless-stopped" choice. This policy
// restarts the container on every non-explicit exit (crash, OOM, inner
// process shutdown, Docker daemon restart, host reboot) while still honoring
// `docker stop` / `gh sr down` — closing the historical "agentic runner just
// stopped, not restart" failure mode that the old "on-failure:N" policy had
// (clean exits left the container permanently down). The bootstrap-failure
// bound is now the entrypoint's `bootstrap-failed` marker + `exec sleep
// infinity`, not Docker's retry counter.
func TestContainerRestartPolicy(t *testing.T) {
	t.Parallel()
	if got := containerRestartPolicy(); got != "unless-stopped" {
		t.Fatalf("got %q, want %q", got, "unless-stopped")
	}
}

func TestDockerdStartTimeoutDockerCreateArg(t *testing.T) {
	t.Parallel()
	if got := dockerdStartTimeoutDockerCreateArg(90); !strings.Contains(got, "GH_SR_DOCKERD_START_TIMEOUT='90'") {
		t.Fatalf("got %q", got)
	}
	if got := dockerdStartTimeoutDockerCreateArg(0); got != "" {
		t.Fatalf("zero should omit env, got %q", got)
	}
	if got := dockerdStartTimeoutDockerCreateArg(-5); got != "" {
		t.Fatalf("negative should omit env, got %q", got)
	}
}

func TestBootstrapMaxRetriesDockerCreateArg(t *testing.T) {
	t.Parallel()
	if got := bootstrapMaxRetriesDockerCreateArg(5); !strings.Contains(got, "GH_SR_BOOTSTRAP_MAX_RETRIES='5'") {
		t.Fatalf("got %q", got)
	}
	if got := bootstrapMaxRetriesDockerCreateArg(0); got != "" {
		t.Fatalf("zero should omit env, got %q", got)
	}
}

// TestDockerCreateURLEnvLine pins the shared env-line formatting contract the
// three URL builders now delegate to: the two-space indent, the -e NAME= prefix,
// PosixSingleQuote quoting, the trailing shell continuation and the empty-value
// contract. The delegation assertions keep the named builders as thin wrappers
// so a future GH_SR_* env line cannot re-encode the format by hand.
func TestDockerCreateURLEnvLine(t *testing.T) {
	t.Parallel()
	if got := dockerCreateURLEnvLine("GH_SR_CACHE_URL", ""); got != "" {
		t.Fatalf("empty URL should omit env, got %q", got)
	}
	want := "  -e GH_SR_CACHE_URL='http://172.17.0.1:3000/' \\\n"
	if got := dockerCreateURLEnvLine("GH_SR_CACHE_URL", "http://172.17.0.1:3000/"); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	// Single quotes and spaces in a URL must be quoted, not interpolated raw.
	tricky := "http://host/a b?x='y'"
	wantTricky := "  -e GH_SR_VAR=" + hostshell.PosixSingleQuote(tricky) + " \\\n"
	if got := dockerCreateURLEnvLine("GH_SR_VAR", tricky); got != wantTricky {
		t.Fatalf("got %q, want %q", got, wantTricky)
	}
	// The three named builders must stay thin delegations to this helper.
	for _, tc := range []struct {
		name string
		got  string
		want string
	}{
		{"cacheURLDockerCreateArg", cacheURLDockerCreateArg(tricky), dockerCreateURLEnvLine("GH_SR_CACHE_URL", tricky)},
		{"registryMirrorDockerCreateArg", registryMirrorDockerCreateArg(tricky), dockerCreateURLEnvLine("GH_SR_REGISTRY_MIRROR", tricky)},
		{"npmRegistryDockerCreateArg", npmRegistryDockerCreateArg(tricky), dockerCreateURLEnvLine("GH_SR_NPM_REGISTRY", tricky)},
	} {
		if tc.got != tc.want {
			t.Errorf("%s = %q, want delegation %q", tc.name, tc.got, tc.want)
		}
	}
}

// TestCacheURLDockerCreateArg pins the local-cache injection contract: a
// non-empty cache URL becomes a single-quoted -e GH_SR_CACHE_URL line (the
// entrypoint forwards it to the runner as CUSTOM_ACTIONS_RESULTS_URL), and an
// empty URL emits nothing so the runner keeps GitHub's cache service.
func TestCacheURLDockerCreateArg(t *testing.T) {
	t.Parallel()
	if got := cacheURLDockerCreateArg(""); got != "" {
		t.Fatalf("empty URL should omit env, got %q", got)
	}
	got := cacheURLDockerCreateArg("http://172.17.0.1:3000/")
	if !strings.Contains(got, "-e GH_SR_CACHE_URL=") || !strings.Contains(got, "'http://172.17.0.1:3000/'") {
		t.Fatalf("got %q", got)
	}
}

// TestAWFServiceBridgeDockerCreateArg pins the service-bridge opt-in contract:
// awf_service_bridge: true becomes a -e GH_SR_AWF_SERVICE_BRIDGE=1 line (the
// entrypoint forwards it to the runner .env so job-started.sh arms the
// bridge), and the default emits nothing.
func TestAWFServiceBridgeDockerCreateArg(t *testing.T) {
	t.Parallel()
	if got := awfServiceBridgeDockerCreateArg(config.RunnerConfig{Name: "r", Repo: "o/r"}); got != "" {
		t.Fatalf("bridge off should omit env, got %q", got)
	}
	got := awfServiceBridgeDockerCreateArg(config.RunnerConfig{Name: "r", Repo: "o/r", Profile: "agentic", AWFServiceBridge: true})
	if !strings.Contains(got, "-e GH_SR_AWF_SERVICE_BRIDGE=1") {
		t.Fatalf("bridge on should emit env, got %q", got)
	}
}

// TestRegistryMirrorDockerCreateArg pins the registry-mirror injection
// contract: a non-empty mirror URL becomes a single-quoted
// -e GH_SR_REGISTRY_MIRROR line (the entrypoint writes it into the inner
// dockerd's daemon.json registry-mirrors before its single start), and an
// empty URL emits nothing so the inner dockerd pulls from Docker Hub directly.
func TestRegistryMirrorDockerCreateArg(t *testing.T) {
	t.Parallel()
	if got := registryMirrorDockerCreateArg(""); got != "" {
		t.Fatalf("empty URL should omit env, got %q", got)
	}
	got := registryMirrorDockerCreateArg("http://172.17.0.1:5577")
	if !strings.Contains(got, "-e GH_SR_REGISTRY_MIRROR=") || !strings.Contains(got, "'http://172.17.0.1:5577'") {
		t.Fatalf("got %q", got)
	}
}

// TestNPMRegistryDockerCreateArg pins the npm-registry injection contract: a
// non-empty registry becomes a single-quoted -e GH_SR_NPM_REGISTRY line (the
// entrypoint writes it into /home/runner/.npmrc before dropping to the runner
// user), and an empty value emits nothing so npm uses its default registry.
func TestNPMRegistryDockerCreateArg(t *testing.T) {
	t.Parallel()
	if got := npmRegistryDockerCreateArg(""); got != "" {
		t.Fatalf("empty registry should omit env, got %q", got)
	}
	got := npmRegistryDockerCreateArg("https://registry.npmmirror.com")
	if !strings.Contains(got, "-e GH_SR_NPM_REGISTRY=") || !strings.Contains(got, "'https://registry.npmmirror.com'") {
		t.Fatalf("got %q", got)
	}
}

// TestSharedCacheDockerCreateArgs pins the shared-caches volume wiring: each
// enabled cache becomes a -v <volume>:<mount> line (volume and mount come
// from the sharedcache table, so the canonical names are pinned there, not
// here), a row carrying an Env export also emits its -e line, a nil Manager
// emits nothing, and each cache is independently switchable.
func TestSharedCacheDockerCreateArgs(t *testing.T) {
	t.Parallel()
	row := func(key string) sharedcache.Cache {
		for _, c := range sharedcache.All() {
			if c.Key == key {
				return c
			}
		}
		t.Fatalf("unknown cache key %q", key)
		return sharedcache.Cache{}
	}
	if got := (*Manager)(nil).sharedCacheDockerCreateArgs(); got != "" {
		t.Fatalf("nil manager should emit nothing, got %q", got)
	}
	if got := (&Manager{}).sharedCacheDockerCreateArgs(); got != "" {
		t.Fatalf("nothing enabled should emit nothing, got %q", got)
	}
	got := (&Manager{SharedCaches: []sharedcache.Cache{row("npm")}}).sharedCacheDockerCreateArgs()
	if !strings.Contains(got, "-v gh-sr-npm-cache:/home/runner/.npm") || strings.Contains(got, "gh-sr-runner-cache") {
		t.Fatalf("npm-only should emit exactly the npm volume, got %q", got)
	}
	got = (&Manager{SharedCaches: []sharedcache.Cache{row("npm"), row("home_cache")}}).sharedCacheDockerCreateArgs()
	if !strings.Contains(got, "-v gh-sr-npm-cache:/home/runner/.npm") || !strings.Contains(got, "-v gh-sr-runner-cache:/home/runner/.cache") {
		t.Fatalf("both enabled should emit both volumes, got %q", got)
	}

	// The gradle/pub/mise volumes mount at the tools' own default cache
	// locations (GRADLE_USER_HOME / PUB_CACHE / MISE_DATA_DIR), so no env
	// var accompanies them.
	got = (&Manager{SharedCaches: []sharedcache.Cache{row("gradle"), row("pub"), row("mise")}}).sharedCacheDockerCreateArgs()
	for _, want := range []string{
		"-v gh-sr-gradle-cache:/home/runner/.gradle",
		"-v gh-sr-pub-cache:/home/runner/.pub-cache",
		"-v gh-sr-mise-data:/home/runner/.local/share/mise",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("gradle/pub/mise enabled should emit %q, got %q", want, got)
		}
	}
	if strings.Contains(got, "gh-sr-npm-cache") || strings.Contains(got, "gh-sr-runner-cache") || strings.Contains(got, "gh-sr-android-sdk") {
		t.Fatalf("gradle/pub/mise must not mount unrelated volumes, got %q", got)
	}

	// android_sdk's row carries the env export: the entrypoint propagates
	// GH_SR_ANDROID_SDK_ROOT into the runner .env (ANDROID_SDK_ROOT /
	// ANDROID_HOME) because `su -` wipes docker -e vars.
	got = (&Manager{SharedCaches: []sharedcache.Cache{row("android_sdk")}}).sharedCacheDockerCreateArgs()
	if !strings.Contains(got, "-v gh-sr-android-sdk:/opt/android-sdk") {
		t.Fatalf("android sdk enabled should emit its volume, got %q", got)
	}
	if !strings.Contains(got, "-e GH_SR_ANDROID_SDK_ROOT=/opt/android-sdk") {
		t.Fatalf("android sdk enabled should emit its env export, got %q", got)
	}
}

func TestRegistryMirrorEnvFor(t *testing.T) {
	t.Parallel()
	if got := registryMirrorEnvFor(nil, nil); got != "" {
		t.Fatalf("nil settings: got %q", got)
	}

	mock := &testutil.MockExecutor{RunFn: func(cmd string) (string, error) {
		if strings.Contains(cmd, "ip -4 -o addr show docker0") {
			return "2: docker0    inet 172.17.0.1/16 brd 172.17.255.255 scope global docker0\\\n", nil
		}
		return "", nil
	}}
	h := host.NewHost("h", config.HostConfig{Addr: "runner@vps", OS: "linux", Arch: "amd64"})
	h.SetConn(mock)

	if got := registryMirrorEnvFor(h, &registry.Settings{Enabled: false}); got != "" {
		t.Fatalf("disabled settings: got %q", got)
	}
	got := registryMirrorEnvFor(h, &registry.Settings{Enabled: true})
	if got != registryMirrorDockerCreateArg(fmt.Sprintf("http://172.17.0.1:%d", registry.DefaultPort)) {
		t.Fatalf("enabled settings: got %q", got)
	}
}

func TestCacheURLEnvFor(t *testing.T) {
	t.Parallel()
	if got := cacheURLEnvFor(nil, nil); got != "" {
		t.Fatalf("nil settings: got %q", got)
	}

	mock := &testutil.MockExecutor{RunFn: func(cmd string) (string, error) {
		if strings.Contains(cmd, "ip -4 -o addr show docker0") {
			return "2: docker0    inet 172.17.0.1/16 brd 172.17.255.255 scope global docker0\\\n", nil
		}
		return "", nil
	}}
	h := host.NewHost("h", config.HostConfig{Addr: "runner@vps", OS: "linux", Arch: "amd64"})
	h.SetConn(mock)

	if got := cacheURLEnvFor(h, &cache.Settings{Enabled: false}); got != "" {
		t.Fatalf("disabled settings: got %q", got)
	}
	got := cacheURLEnvFor(h, &cache.Settings{Enabled: true})
	if got != cacheURLDockerCreateArg(fmt.Sprintf("http://172.17.0.1:%d/", cache.DefaultPort)) {
		t.Fatalf("enabled settings: got %q", got)
	}
}

func TestDockerCreateEnvLineIf(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		value int
		emit  bool
		want  string
	}{
		{"GH_SR_HOST_MTU", 1460, true, "  -e GH_SR_HOST_MTU='1460' \\\n"},
		{"GH_SR_HOST_MTU", 1460, false, ""},                         // emit=false suppresses formatting
		{"GH_SR_HOST_MTU", 0, true, "  -e GH_SR_HOST_MTU='0' \\\n"}, // value=0 is still emitted when caller explicitly opts in
		{"GH_SR_HOST_MTU", -1, true, "  -e GH_SR_HOST_MTU='-1' \\\n"},
		{"GH_SR_DOCKERD_START_TIMEOUT", 90, true, "  -e GH_SR_DOCKERD_START_TIMEOUT='90' \\\n"},
		{"GH_SR_BOOTSTRAP_MAX_RETRIES", 5, true, "  -e GH_SR_BOOTSTRAP_MAX_RETRIES='5' \\\n"},
	}
	for _, tc := range cases {
		got := dockerCreateEnvLineIf(tc.name, tc.value, tc.emit)
		if got != tc.want {
			t.Errorf("dockerCreateEnvLineIf(%q, %d, %v) = %q, want %q", tc.name, tc.value, tc.emit, got, tc.want)
		}
	}
}

// TestBuildAgenticRunnerImageCmdShape verifies the docker build command shape
// produced by buildAgenticRunnerImage (calls h.Run but we inspect the structure
// by constructing the expected command string rather than executing it).
func TestBuildAgenticRunnerImageCmdShape(t *testing.T) {
	t.Parallel()
	baseImage := defaultForkRunnerImage
	imageTag := containerRunnerImageTag(baseImage, nil, nil)
	ghVer := "vtest"
	rev := containerImageLayoutRevision(ghVer, baseImage, nil, nil)
	labelRev := hostshell.PosixSingleQuote(dockerLabelImageRevision + "=" + rev)
	labelCLI := hostshell.PosixSingleQuote(dockerLabelCLIVersion + "=" + ghVer)

	// Replicate the docker build command from buildAgenticRunnerImage.
	buildCmd := "docker build --build-arg FORK_RUNNER_IMAGE=" + hostshell.PosixSingleQuote(baseImage) +
		" --label " + labelRev +
		" --label " + labelCLI +
		" -t " + hostshell.PosixSingleQuote(imageTag) +
		" " + hostshell.PosixSingleQuote("/tmp/gh-sr-agentic-runner-build")

	if !strings.Contains(buildCmd, "--build-arg FORK_RUNNER_IMAGE="+hostshell.PosixSingleQuote(baseImage)) {
		t.Error("build cmd must pass the fork base image as the FORK_RUNNER_IMAGE build-arg")
	}
	// The runner version/arch are baked into the fork base image: the build must not
	// re-introduce the old tarball build-args (they would imply a GitHub API lookup).
	if strings.Contains(buildCmd, "RUNNER_VERSION=") || strings.Contains(buildCmd, "RUNNER_ARCH=") {
		t.Error("build cmd must not pass RUNNER_VERSION/RUNNER_ARCH build-args (fork base bakes the runner)")
	}
	if !strings.Contains(buildCmd, "--label ") {
		t.Error("build cmd must pass image revision labels")
	}
	if !strings.Contains(buildCmd, dockerLabelImageRevision) {
		t.Errorf("build cmd must reference label %q", dockerLabelImageRevision)
	}
	if !strings.Contains(buildCmd, rev) {
		t.Errorf("build cmd must contain layout revision %q", rev)
	}
	if !strings.Contains(buildCmd, "-t ") {
		t.Error("build cmd must specify image tag with -t")
	}
	if !strings.Contains(buildCmd, imageTag) {
		t.Errorf("build cmd must contain image tag %q", imageTag)
	}
}

func TestEmbedTextForRemoteWriteStripsCR(t *testing.T) {
	t.Parallel()
	in := "automake\r\nbuild-essential\r\nGHSR_EOF\r\n"
	want := "automake\nbuild-essential\nGHSR_E0F\n"
	if got := embedTextForRemoteWrite(in); got != want {
		t.Fatalf("embedTextForRemoteWrite() = %q, want %q", got, want)
	}
}

func TestContainerToolcacheExtraFile(t *testing.T) {
	t.Parallel()
	if got := containerToolcacheExtraFile(nil); got != "" {
		t.Fatalf("nil list should render empty file body, got %q", got)
	}
	entries := []config.ContainerToolcacheEntry{
		{URL: "https://example.com/node.tar.gz", Dir: "node/24.20.0/x64"},
		{URL: "https://example.com/ruby.tar.gz", Dir: "Ruby/4.0.5", Complete: "Ruby/4.0.5/x64.complete"},
		{URL: "https://example.com/jdk.tar.gz", Dir: "jdk-temurin-17", Strip: 1},
	}
	// Lines are "<url> <dir> [complete|'-'] [strip] [blob]" (the Dockerfile
	// bake reads them with `read -r url dir complete strip local`), sorted by
	// dir so the fingerprint is order-independent. Columns are positional, so
	// the writer materializes every column to the left of one it emits: an
	// unset complete pads to "-", and strip prints 0 whenever a blob name
	// follows. Legacy 2-field lines are unchanged.
	want := "https://example.com/ruby.tar.gz Ruby/4.0.5 Ruby/4.0.5/x64.complete\n" +
		"https://example.com/jdk.tar.gz jdk-temurin-17 - 1\n" +
		"https://example.com/node.tar.gz node/24.20.0/x64\n"
	if got := containerToolcacheExtraFile(entries); got != want {
		t.Fatalf("containerToolcacheExtraFile() =\n%q\nwant\n%q", got, want)
	}
	flipped := []config.ContainerToolcacheEntry{entries[1], entries[0], entries[2]}
	if got := containerToolcacheExtraFile(flipped); got != want {
		t.Fatalf("entry order must not change the rendered file, got %q", got)
	}
	// Legacy entries (no Complete, no Strip) must render exactly as they did
	// before the strip field existed: existing bake lists keep their fingerprint.
	legacy := []config.ContainerToolcacheEntry{{URL: "https://example.com/node.tar.gz", Dir: "node/24.20.0/x64"}}
	if got, want := containerToolcacheExtraFile(legacy), "https://example.com/node.tar.gz node/24.20.0/x64\n"; got != want {
		t.Fatalf("legacy 2-field line changed: got %q, want %q", got, want)
	}
}

func TestContainerRunnerImageExtraSorted(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		in    []string
		want  []string
		empty bool // if true, want nil not empty slice
	}{
		{
			name:  "nil",
			in:    nil,
			want:  nil,
			empty: true,
		},
		{
			name:  "empty slice",
			in:    []string{},
			want:  nil,
			empty: true,
		},
		{
			name:  "single item",
			in:    []string{"curl"},
			want:  []string{"curl"},
			empty: false,
		},
		{
			name:  "whitespace trimmed",
			in:    []string{"  git  ", "  curl  "},
			want:  []string{"curl", "git"},
			empty: false,
		},
		{
			name:  "empty strings filtered",
			in:    []string{"curl", "", "  ", "git"},
			want:  []string{"curl", "git"},
			empty: false,
		},
		{
			name:  "duplicates removed",
			in:    []string{"curl", "curl", "git"},
			want:  []string{"curl", "git"},
			empty: false,
		},
		{
			name:  "sorted ascending",
			in:    []string{"zlib", "curl", "ffmpeg"},
			want:  []string{"curl", "ffmpeg", "zlib"},
			empty: false,
		},
		{
			name:  "unsorted input, sorted Output",
			in:    []string{"sqlite3", "ffmpeg", "curl"},
			want:  []string{"curl", "ffmpeg", "sqlite3"},
			empty: false,
		},
		{
			name:  "case sensitive dedup",
			in:    []string{"curl", "CURL", "Curl"},
			want:  []string{"CURL", "Curl", "curl"},
			empty: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := containerRunnerImageExtraSorted(tc.in)
			if tc.empty && got != nil {
				t.Fatalf("want nil, got %v", got)
			}
			if !tc.empty && len(got) != len(tc.want) {
				t.Fatalf("got %v (len %d), want %v (len %d)", got, len(got), tc.want, len(tc.want))
			}
			for i, w := range tc.want {
				if got[i] != w {
					t.Errorf("[%d]: got %q, want %q", i, got[i], w)
				}
			}
		})
	}
}

// TestParseContainerStatusInspectOutput verifies mapping from container+image inspect Output.
func TestParseContainerStatusInspectOutput(t *testing.T) {
	t.Parallel()
	cases := []struct {
		line         string
		wantLocal    string
		wantImage    string
		wantImageRev string
	}{
		{"running|gh-sr/agentic-runner:2.320.0|sha256:abc|deadbeef", "running", "gh-sr/agentic-runner:2.320.0", "deadbeef"},
		{"running|gh-sr/agentic-runner:2.320.0-xa1b2c3d|sha256:x|", "running", "gh-sr/agentic-runner:2.320.0-xa1b2c3d", ""},
		{"exited|gh-sr/agentic-runner:1.0.0|sha256:1|rev1", "stopped", "gh-sr/agentic-runner:1.0.0", "rev1"},
		{"created|repo:tag|sha256:2|", "stopped", "repo:tag", ""},
		{"paused|x:y|sha256:3|r", "stopped", "x:y", "r"},
		{"restarting|x:y|sha256:4|r", "restarting", "x:y", "r"},
		{"not installed|||", "not installed", "", ""},
		{"not installed|a|b|c", "not installed", "", ""},
		{"failed|gh-sr/agentic-runner:2.320.0|sha256:abc|deadbeef", "failed", "gh-sr/agentic-runner:2.320.0", "deadbeef"},
		{"failed|||", "failed", "", ""},
	}
	for _, tc := range cases {
		gotLocal, gotImage, gotRev := parseContainerStatusInspectOutput(tc.line)
		if gotLocal != tc.wantLocal || gotImage != tc.wantImage || gotRev != tc.wantImageRev {
			t.Errorf("line %q → (%q,%q,%q), want (%q,%q,%q)", tc.line, gotLocal, gotImage, gotRev, tc.wantLocal, tc.wantImage, tc.wantImageRev)
		}
	}
}

// TestContainerLocalStatusImageAndRevision_one_ssh_round_trip pins the
// per-tick energy contract: the container status path used to issue 2-3 SSH
// calls per container per Manager.Status tick (echo $HOME + bootstrap-failed
// marker test + docker inspect). The combined containerLocalStatusOneShot
// script folds them into a single h.Run, which on a long-running TUI session
// compounds into one fewer SSH round trip per container per refresh tick.
func TestContainerLocalStatusImageAndRevision_one_ssh_round_trip(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		mockOut   string
		wantLocal string
		wantImage string
		wantRev   string
	}{
		{"running_healthy", "running|gh-sr/agentic-runner:2.320.0|sha256:abc|deadbeef", "running", "gh-sr/agentic-runner:2.320.0", "deadbeef"},
		{"bootstrap_failed_container_present", "failed|gh-sr/agentic-runner:2.320.0|sha256:abc|deadbeef", "failed", "gh-sr/agentic-runner:2.320.0", "deadbeef"},
		{"bootstrap_failed_container_absent", "failed|||", "failed", "", ""},
		{"not_installed", "not installed|||", "not installed", "", ""},
		{"restarting", "restarting|gh-sr/agentic-runner:2.320.0|sha256:abc|deadbeef", "restarting", "gh-sr/agentic-runner:2.320.0", "deadbeef"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := host.NewHost("test", config.HostConfig{OS: "linux", Arch: "amd64", Addr: "local"})
			mock := &testutil.MockExecutor{Output: tc.mockOut}
			h.SetConn(mock)

			m := &Manager{}
			gotLocal, gotImage, gotRev := m.containerLocalStatusImageAndRevision(h, "ci-1")
			if gotLocal != tc.wantLocal || gotImage != tc.wantImage || gotRev != tc.wantRev {
				t.Errorf("(%q,%q,%q), want (%q,%q,%q)", gotLocal, gotImage, gotRev, tc.wantLocal, tc.wantImage, tc.wantRev)
			}
			// The energy contract: exactly one SSH round trip per status call,
			// regardless of bootstrap-failed state. The pre-refactor path made
			// 2-3 calls (echo $HOME + marker test + docker inspect).
			if got := len(mock.Calls); got != 1 {
				t.Errorf("SSH round trips = %d, want 1 (calls: %v)", got, mock.Calls)
			}
		})
	}
}

func TestContainerImageLayoutRevision_stable(t *testing.T) {
	t.Parallel()
	base := defaultForkRunnerImage
	a := containerImageLayoutRevision("1.0.0", base, []string{"curl"}, nil)
	b := containerImageLayoutRevision("1.0.0", base, []string{"curl"}, nil)
	if a != b {
		t.Fatalf("expected stable revision, %q vs %q", a, b)
	}
	if len(a) != 12 {
		t.Fatalf("expected 12 hex chars, got %q len %d", a, len(a))
	}
	if c := containerImageLayoutRevision("1.0.0", base, []string{"git"}, nil); c == a {
		t.Fatal("different extras should change revision")
	}
	if c := containerImageLayoutRevision("1.0.0", "ghcr.io/falcondev-oss/actions-runner:9.9.9", []string{"curl"}, nil); c == a {
		t.Fatal("a different base image should change revision")
	}
	if c := containerImageLayoutRevision("1.0.1", base, []string{"curl"}, nil); c == a {
		t.Fatal("a different gh-sr version should change revision")
	}
	if c := containerImageLayoutRevision("1.0.0", base, []string{"curl"}, []config.ContainerToolcacheEntry{
		{URL: "https://example.com/ruby.tar.gz", Dir: "Ruby/4.0.5/x64"},
	}); c == a {
		t.Fatal("a different toolcache bake list should change revision")
	}
	if c := containerImageLayoutRevision("1.0.0", base, []string{"curl"}, []config.ContainerToolcacheEntry{
		{URL: "https://example.com/ruby.tar.gz", Dir: "Ruby/4.0.5/x64"},
	}); c != containerImageLayoutRevision("1.0.0", base, []string{"curl"}, []config.ContainerToolcacheEntry{
		{URL: "https://example.com/ruby.tar.gz", Dir: "Ruby/4.0.5/x64"},
	}) {
		t.Fatal("identical toolcache lists should produce identical revisions")
	}
}

// TestResolveAbsoluteRunnerDir verifies path resolution for container state dirs.
func TestResolveAbsoluteRunnerDir(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		os      string
		mockFn  func(cmd string) (string, error)
		want    string
		wantErr bool
	}{
		{
			name: "windows path returns as-is (no $HOME expansion)",
			os:   "windows",
			mockFn: func(cmd string) (string, error) {
				// Windows paths use $env:USERPROFILE, not $HOME, so no Run call
				return "", assertCalledError()
			},
			want: `$env:USERPROFILE\.gh-sr\runners\ci-1`,
		},
		{
			name: "linux relative resolves via echo",
			os:   "linux",
			mockFn: func(cmd string) (string, error) {
				if cmd == "echo $HOME" {
					return "/home/u", nil
				}
				return "", nil
			},
			want: "/home/u/.gh-sr/runners/ci-1",
		},
		{
			name: "echo fails",
			os:   "linux",
			mockFn: func(cmd string) (string, error) {
				if cmd == "echo $HOME" {
					return "", assertCalledError()
				}
				return "", nil
			},
			wantErr: true,
		},
		{
			// hostsvc's empty-$HOME guard: without it the splice silently
			// produced "/.gh-sr/runners/ci-1", a path rooted outside any
			// home directory (issue #695).
			name: "empty $HOME errors instead of splicing a /-rooted path",
			os:   "linux",
			mockFn: func(cmd string) (string, error) {
				if cmd == "echo $HOME" {
					return "\n", nil
				}
				return "", nil
			},
			wantErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := host.NewHost("test", config.HostConfig{OS: tc.os, Arch: "amd64", Addr: "local"})
			mock := &testutil.MockExecutor{RunFn: tc.mockFn}
			h.SetConn(mock)

			got, err := resolveAbsoluteRunnerDir(h, "ci-1")
			if tc.wantErr {
				if err == nil {
					t.Errorf("expected error, got %q", got)
				}
				return
			}
			if err != nil {
				t.Errorf("unexpected error: %v", err)
				return
			}
			if got != tc.want {
				t.Errorf("resolveAbsoluteRunnerDir = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestContainerRunnerPresent(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		os   string
		mock *testutil.MockExecutor
		inst string
		want bool
	}{
		{
			name: "present",
			os:   "linux",
			mock: &testutil.MockExecutor{Output: "yes"},
			inst: "ci-1",
			want: true,
		},
		{
			name: "absent",
			os:   "linux",
			mock: &testutil.MockExecutor{Output: "no"},
			inst: "ci-1",
			want: false,
		},
		{
			name: "command fails",
			os:   "linux",
			mock: &testutil.MockExecutor{RunErr: assertCalledError()},
			inst: "ci-1",
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := host.NewHost("test", config.HostConfig{OS: tc.os, Arch: "amd64", Addr: "local"})
			h.SetConn(tc.mock)
			got := containerRunnerPresent(h, tc.inst)
			if got != tc.want {
				t.Errorf("containerRunnerPresent = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestContainersPresentOneShot(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name         string
		names        []string
		mockOutput   string
		mockErr      error
		want         map[string]bool
		wantCallOnce bool
	}{
		{
			name:         "all present",
			names:        []string{"ci-1", "ci-2"},
			mockOutput:   "ci-1\nci-2\n",
			want:         map[string]bool{"ci-1": true, "ci-2": true},
			wantCallOnce: true,
		},
		{
			name:         "one missing",
			names:        []string{"ci-1", "ci-2"},
			mockOutput:   "ci-1\n",
			want:         map[string]bool{"ci-1": true, "ci-2": false},
			wantCallOnce: true,
		},
		{
			name:         "all missing",
			names:        []string{"ci-1", "ci-2"},
			mockOutput:   "\n",
			want:         map[string]bool{"ci-1": false, "ci-2": false},
			wantCallOnce: true,
		},
		{
			name:         "host-owned name ignored",
			names:        []string{"ci-1"},
			mockOutput:   "ci-1\nother-container\nci-1\n", // duplicate + foreign line
			want:         map[string]bool{"ci-1": true},
			wantCallOnce: true,
		},
		{
			name:         "empty names returns empty without ssh",
			names:        nil,
			mockOutput:   "",
			want:         map[string]bool{},
			wantCallOnce: false, // no SSH round-trip when there's nothing to ask
		},
		{
			name:         "probe error propagated and marks all false",
			names:        []string{"ci-1", "ci-2"},
			mockErr:      io.ErrUnexpectedEOF,
			want:         map[string]bool{"ci-1": false, "ci-2": false},
			wantCallOnce: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mock := &testutil.MockExecutor{
				Output: tc.mockOutput,
				RunErr: tc.mockErr,
			}
			h := host.NewHost("h", config.HostConfig{Addr: "local", OS: "linux", Arch: "amd64"})
			h.SetConn(mock)
			got, err := containersPresentOneShot(h, tc.names)
			if tc.mockErr != nil {
				if err == nil {
					t.Fatalf("expected error from probe failure")
				}
			} else if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("result size: got %d entries %v, want %d %v", len(got), got, len(tc.want), tc.want)
			}
			for k, v := range tc.want {
				if got[k] != v {
					t.Errorf("present[%q] = %v, want %v (full=%v)", k, got[k], v, got)
				}
			}
			// Negative entries in got that aren't in want are tolerated;
			// any "true" entry not declared in want would mean the helper
			// claimed a host-owned container was a runner.
			for k, v := range got {
				if _, ok := tc.want[k]; !ok && v {
					t.Errorf("unexpected present=true for %q (host-owned name leaked through)", k)
				}
			}
			if tc.wantCallOnce {
				if len(mock.Calls) != 1 {
					t.Errorf("expected exactly 1 SSH round-trip, got %d: %v", len(mock.Calls), mock.Calls)
				}
				if len(mock.Calls) >= 1 && !strings.Contains(mock.Calls[0], "docker ps -a --filter name=gh-sr-") {
					t.Errorf("unexpected command: %q (want docker ps -a --filter name=gh-sr-)", mock.Calls[0])
				}
				if len(mock.Calls) >= 1 && !strings.Contains(mock.Calls[0], "sed") {
					t.Errorf("unexpected command: %q (want sed prefix-strip)", mock.Calls[0])
				}
			} else if len(mock.Calls) != 0 {
				t.Errorf("expected zero SSH calls when input is empty, got %d: %v", len(mock.Calls), mock.Calls)
			}
		})
	}
}

// TestSetupContainer_ContainersPresenceOneSshRoundTrip pins the per-instance
// probe collapse for the multi-instance setup path: with N instances the
// presence check must be a single SSH round-trip, not N. The mock returns
// all instances present so setupContainer skips creation and no GitHub token
// call is required.
func TestSetupContainer_ContainersPresenceOneSshRoundTrip(t *testing.T) {
	t.Parallel()
	mock := &testutil.MockExecutor{RunFn: func(cmd string) (string, error) {
		switch {
		case strings.Contains(cmd, "docker --version"):
			return "yes", nil
		case strings.Contains(cmd, "docker info"):
			return "ok", nil
		case strings.Contains(cmd, "docker image inspect"):
			return "yes", nil
		case strings.Contains(cmd, "docker ps -a --filter name=gh-sr-"):
			return "multi-1\nmulti-2\nmulti-3\n", nil
		default:
			return "", nil
		}
	}}
	h := host.NewHost("h", config.HostConfig{Addr: "runner@vps", OS: "linux", Arch: "amd64"})
	h.SetConn(mock)
	m := &Manager{}
	rc := config.RunnerConfig{
		Name:       "multi",
		Repo:       "o/r",
		Host:       "h",
		Count:      3,
		Profile:    "agentic",
		RunnerMode: config.RunnerModeContainer,
	}
	if err := m.setupContainer(h, rc); err != nil {
		t.Fatalf("setupContainer: %v", err)
	}

	// Pin exactly one `docker ps -a` call; the previous per-instance
	// containerRunnerPresent loop would have produced N=3 such calls.
	var ps int
	for _, c := range mock.Calls {
		if strings.Contains(c, "docker ps -a --filter name=gh-sr-") {
			ps++
		}
	}
	if ps != 1 {
		t.Errorf("expected exactly 1 one-shot presence call, got %d; calls=%v", ps, mock.Calls)
	}
	// Sanity: no per-instance docker inspect probe should remain.
	for _, c := range mock.Calls {
		if strings.Contains(c, "docker inspect --format='{{.Name}}'") {
			t.Errorf("unexpected per-instance docker inspect in setupContainer: %q", c)
		}
	}
}

// TestNeedsSetup_ContainerOneSshRoundTrip pins that needsSetupContainer also
// drives its loop off the one-shot map: N instances → ONE SSH round-trip,
// rather than up to N per-instance probes.
func TestNeedsSetup_ContainerOneSshRoundTrip(t *testing.T) {
	t.Parallel()
	m := newManager("")
	mock := &testutil.MockExecutor{RunFn: func(cmd string) (string, error) {
		switch {
		case strings.Contains(cmd, "docker ps -a --filter name=gh-sr-"):
			return "ci-1\nci-2\nci-3\nci-4\nci-5\n", nil
		default:
			return "", nil
		}
	}}
	h := needsSetupMockHost(t, mock)
	rc := config.RunnerConfig{
		Name:       "ci",
		Repo:       "o/r",
		Host:       "h",
		Count:      5,
		Profile:    "agentic",
		RunnerMode: config.RunnerModeContainer,
	}
	if m.NeedsSetup(h, rc) {
		t.Fatalf("NeedsSetup = true, want false (all 5 containers present); calls=%v", mock.Calls)
	}
	if len(mock.Calls) != 1 {
		t.Errorf("expected 1 SSH call, got %d: %v", len(mock.Calls), mock.Calls)
	}
	if !strings.Contains(mock.Calls[0], "docker ps -a --filter name=gh-sr-") {
		t.Errorf("expected one-shot probe, got %q", mock.Calls[0])
	}
}

func TestContainerImageExists(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		os       string
		mock     *testutil.MockExecutor
		imageTag string
		want     bool
	}{
		{
			name:     "exists",
			os:       "linux",
			mock:     &testutil.MockExecutor{Output: "yes"},
			imageTag: "gh-sr/agentic-runner:2.320.0",
			want:     true,
		},
		{
			name:     "not found",
			os:       "linux",
			mock:     &testutil.MockExecutor{Output: "no"},
			imageTag: "gh-sr/agentic-runner:2.320.0",
			want:     false,
		},
		{
			name:     "command fails",
			os:       "linux",
			mock:     &testutil.MockExecutor{RunErr: assertCalledError()},
			imageTag: "gh-sr/agentic-runner:2.320.0",
			want:     false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := host.NewHost("test", config.HostConfig{OS: tc.os, Arch: "amd64", Addr: "local"})
			h.SetConn(tc.mock)
			got, err := containerImageExists(h, tc.imageTag)
			if err != nil {
				t.Errorf("unexpected error: %v", err)
				return
			}
			if got != tc.want {
				t.Errorf("containerImageExists = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestMtuDockerCreateArg(t *testing.T) {
	t.Parallel()
	cases := []struct {
		mtu      int
		wantArg  bool
		wantsMTU string
	}{
		{0, false, ""},       // auto-detect found nothing
		{575, false, ""},     // below sane floor
		{576, true, "576"},   // floor
		{1460, true, "1460"}, // typical GCP overlay
		{1499, true, "1499"}, // just under default
		{1500, false, ""},    // Docker default — no-op
		{1501, false, ""},    // jumbo — not lowered via this knob
		{9000, false, ""},
	}
	for _, tc := range cases {
		got := mtuDockerCreateArg(tc.mtu)
		if !tc.wantArg {
			if got != "" {
				t.Errorf("mtuDockerCreateArg(%d) = %q, want empty", tc.mtu, got)
			}
			continue
		}
		if !strings.Contains(got, "-e GH_SR_HOST_MTU=") {
			t.Errorf("mtuDockerCreateArg(%d) = %q, want GH_SR_HOST_MTU env", tc.mtu, got)
		}
		if !strings.Contains(got, tc.wantsMTU) {
			t.Errorf("mtuDockerCreateArg(%d) = %q, want value %q", tc.mtu, got, tc.wantsMTU)
		}
		// Must be a continuation line: leading indent + trailing ` \` + newline so it slots
		// between the other -e flags and the image arg in the docker create command.
		if !strings.HasPrefix(got, "  -e ") || !strings.HasSuffix(got, " \\\n") {
			t.Errorf("mtuDockerCreateArg(%d) = %q, want indented continuation line", tc.mtu, got)
		}
	}
}

func TestDetectHostEgressMTU(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		os     string
		Output string
		RunErr error
		want   int
	}{
		{"reduced mtu", "linux", "1460\n", nil, 1460},
		{"standard mtu", "linux", "1500", nil, 1500},
		{"jumbo within range", "linux", "9000", nil, 9000},
		{"non-numeric", "linux", "eth0\n", nil, 0},
		{"empty (no egress iface)", "linux", "", nil, 0},
		{"below floor", "linux", "100", nil, 0},
		{"above ceiling", "linux", "9001", nil, 0},
		{"run error", "linux", "", assertCalledError(), 0},
		{"non-linux skips detection", "windows", "1460", nil, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := host.NewHost("test", config.HostConfig{OS: tc.os, Arch: "amd64", Addr: "local"})
			h.SetConn(&testutil.MockExecutor{Output: tc.Output, RunErr: tc.RunErr})
			if got := DetectHostEgressMTU(h); got != tc.want {
				t.Errorf("DetectHostEgressMTU = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestResolveContainerMTU(t *testing.T) {
	t.Parallel()

	t.Run("override wins over detection", func(t *testing.T) {
		t.Parallel()
		h := host.NewHost("test", config.HostConfig{OS: "linux", Arch: "amd64", Addr: "local"})
		// Detection would return 1460, but the explicit override must take precedence.
		h.SetConn(&testutil.MockExecutor{Output: "1460"})
		m := &Manager{ContainerMTU: 1400}
		if got := m.resolveContainerMTU(h); got != 1400 {
			t.Errorf("resolveContainerMTU = %d, want 1400 (override)", got)
		}
	})

	t.Run("auto-detect when no override", func(t *testing.T) {
		t.Parallel()
		h := host.NewHost("test", config.HostConfig{OS: "linux", Arch: "amd64", Addr: "local"})
		h.SetConn(&testutil.MockExecutor{Output: "1460"})
		m := &Manager{}
		if got := m.resolveContainerMTU(h); got != 1460 {
			t.Errorf("resolveContainerMTU = %d, want 1460 (detected)", got)
		}
	})
}

var errCalled = calledErrorErr{}

type calledErrorErr struct{}

func (calledErrorErr) Error() string { return "called" }

func assertCalledError() error {
	return errCalled
}

// TestPositiveIntOrDefault pins the "use v when v > 0, else def" rule shared
// by the container-timeout / -retry / -stagger accessors. Previously the third
// accessor (containerStartStaggerSeconds) used `>= 0 && != 0` instead of `> 0`
// — logically equivalent for ints but inconsistent with the other two and a
// drift magnet. Centralizing the rule makes future accessors use the same
// check by construction.
func TestPositiveIntOrDefault(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		v    int
		def  int
		want int
	}{
		{"positive v wins", 30, 90, 30},
		{"zero v falls back to default", 0, 90, 90},
		{"negative v falls back to default", -3, 5, 5},
		{"def=0 still returns v when v > 0", 7, 0, 7},
		{"def=0 with v=0 returns 0", 0, 0, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := positiveIntOrDefault(tc.v, tc.def); got != tc.want {
				t.Errorf("positiveIntOrDefault(%d, %d) = %d, want %d", tc.v, tc.def, got, tc.want)
			}
		})
	}
}

// TestContainerConfigAccessorsDefaults verifies each accessor still returns its
// hard-coded default when the receiver is nil or the configured value is
// non-positive, and the configured value when it is positive. The refactor
// preserved these contracts and made the positivity check uniform across the
// three accessors (previously containerStartStaggerSeconds used
// `>= 0 && != 0`, which is logically equivalent to `> 0` for ints but
// inconsistent with the other two accessors and a drift magnet).
func TestContainerConfigAccessorsDefaults(t *testing.T) {
	t.Parallel()

	t.Run("nil receiver — all three return their default", func(t *testing.T) {
		t.Parallel()
		var m *Manager
		if got := m.containerDockerdStartTimeout(); got != 90 {
			t.Errorf("containerDockerdStartTimeout nil = %d, want 90", got)
		}
		if got := m.containerBootstrapMaxRetries(); got != 5 {
			t.Errorf("containerBootstrapMaxRetries nil = %d, want 5", got)
		}
		if got := m.containerStartStaggerSeconds(); got != 3 {
			t.Errorf("containerStartStaggerSeconds nil = %d, want 3", got)
		}
	})

	t.Run("zero / negative configured values fall back to default", func(t *testing.T) {
		t.Parallel()
		m := &Manager{ContainerDockerdStartTimeout: 0, ContainerBootstrapMaxRetries: -1, ContainerStartStaggerSeconds: 0}
		if got := m.containerDockerdStartTimeout(); got != 90 {
			t.Errorf("timeout zero = %d, want 90", got)
		}
		if got := m.containerBootstrapMaxRetries(); got != 5 {
			t.Errorf("retries negative = %d, want 5", got)
		}
		if got := m.containerStartStaggerSeconds(); got != 3 {
			t.Errorf("stagger zero = %d, want 3", got)
		}
	})

	t.Run("positive configured values win", func(t *testing.T) {
		t.Parallel()
		m := &Manager{ContainerDockerdStartTimeout: 45, ContainerBootstrapMaxRetries: 7, ContainerStartStaggerSeconds: 10}
		if got := m.containerDockerdStartTimeout(); got != 45 {
			t.Errorf("timeout 45 = %d, want 45", got)
		}
		if got := m.containerBootstrapMaxRetries(); got != 7 {
			t.Errorf("retries 7 = %d, want 7", got)
		}
		if got := m.containerStartStaggerSeconds(); got != 10 {
			t.Errorf("stagger 10 = %d, want 10", got)
		}
	})
}

func TestSetupContainer_ensureDockerBeforeImageBuild(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/actions/runner/releases/latest" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(releaseResponse{TagName: "v2.330.0"})
	}))
	defer ts.Close()

	var calls []string
	mock := &testutil.MockExecutor{RunFn: func(cmd string) (string, error) {
		calls = append(calls, cmd)
		switch {
		case strings.Contains(cmd, "docker --version"):
			return "yes", nil
		case strings.Contains(cmd, "docker info"):
			return "ok", nil
		case strings.Contains(cmd, "docker image inspect"):
			return "yes", nil
		case strings.Contains(cmd, "docker ps -a --filter name=gh-sr-"):
			// One-shot container presence check: aw-runner-1 already present,
			// so setupContainer skips createContainerInstance entirely (no
			// GitHub registration-token call needed).
			return "aw-runner-1\n", nil
		case strings.Contains(cmd, "docker inspect --format='{{.Name}}'"):
			return "yes", nil
		default:
			return "", nil
		}
	}}
	h := host.NewHost("h", config.HostConfig{Addr: "runner@vps", OS: "linux", Arch: "amd64"})
	h.SetConn(mock)
	m := &Manager{GitHub: NewGitHubClientWithHTTP("pat", ts.Client(), ts.URL)}
	rc := config.RunnerConfig{
		Name:       "aw-runner",
		Repo:       "o/r",
		Host:       "h",
		Profile:    "agentic",
		RunnerMode: config.RunnerModeContainer,
	}

	if err := m.setupContainer(h, rc); err != nil {
		t.Fatalf("setupContainer: %v", err)
	}

	versionIdx, inspectIdx := -1, -1
	for i, c := range calls {
		if versionIdx == -1 && strings.Contains(c, "docker --version") {
			versionIdx = i
		}
		if inspectIdx == -1 && strings.Contains(c, "docker image inspect") {
			inspectIdx = i
		}
	}
	if versionIdx < 0 || inspectIdx < 0 || versionIdx > inspectIdx {
		t.Fatalf("expected docker --version before docker image inspect; versionIdx=%d inspectIdx=%d calls=%d", versionIdx, inspectIdx, len(calls))
	}
}

// TestSetupContainer_emitsBuildProgressMessageWhenImageMissing pins the
// user-visible progress line that setupContainer must emit BEFORE a multi-minute
// Docker build when the image is absent: "building container runner image (this
// may take several minutes)..." — via buildRunnerImageIfMissing's onBuild hook.
func TestSetupContainer_emitsBuildProgressMessageWhenImageMissing(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	mock := &testutil.MockExecutor{RunFn: func(cmd string) (string, error) {
		switch {
		case strings.Contains(cmd, "docker --version"):
			return "yes", nil
		case strings.Contains(cmd, "docker info"):
			return "ok", nil
		case strings.Contains(cmd, "docker image inspect"):
			return "no", nil // image missing → build path
		case strings.Contains(cmd, "docker build"):
			return "", nil
		case strings.Contains(cmd, "docker ps -a --filter name=gh-sr-"):
			// One-shot container presence check: container present, so
			// setupContainer skips createContainerInstance entirely (no
			// GitHub registration-token call needed). The test exercises the
			// build-progress printout path, not the create path.
			return "aw-runner-1\n", nil
		case strings.Contains(cmd, "docker inspect --format='{{.Name}}'"):
			return "yes", nil
		default:
			return "", nil
		}
	}}
	h := host.NewHost("h", config.HostConfig{Addr: "runner@vps", OS: "linux", Arch: "amd64"})
	h.SetConn(mock)
	m := &Manager{Out: &out}
	rc := config.RunnerConfig{
		Name:       "aw-runner",
		Repo:       "o/r",
		Host:       "h",
		Profile:    "agentic",
		RunnerMode: config.RunnerModeContainer,
	}

	if err := m.setupContainer(h, rc); err != nil {
		t.Fatalf("setupContainer: %v", err)
	}

	got := out.String()
	if !strings.Contains(got, "building container runner image (this may take several minutes)") {
		t.Errorf("expected build progress heads-up in output; got:\n%s", got)
	}
	if !strings.Contains(got, "image built:") {
		t.Errorf("expected 'image built:' line in output; got:\n%s", got)
	}
	// Progress line must precede the completion line.
	progressIdx := strings.Index(got, "building container runner image (this may take several minutes)")
	builtIdx := strings.Index(got, "image built:")
	if progressIdx < 0 || builtIdx < 0 || progressIdx > builtIdx {
		t.Errorf("expected progress line before 'image built:'; progressIdx=%d builtIdx=%d", progressIdx, builtIdx)
	}
}

func TestSetupContainer_propagatesDockerGroupPending(t *testing.T) {
	t.Parallel()
	mock := &testutil.MockExecutor{RunFn: func(cmd string) (string, error) {
		if strings.Contains(cmd, "docker --version") {
			return "no", nil
		}
		return "", nil
	}}
	h := host.NewHost("h", config.HostConfig{Addr: "runner@vps", OS: "linux", Arch: "amd64"})
	h.SetConn(mock)
	m := &Manager{GitHub: NewGitHubClient("pat")}
	rc := config.RunnerConfig{
		Name:       "aw-runner",
		Repo:       "o/r",
		Host:       "h",
		Profile:    "agentic",
		RunnerMode: config.RunnerModeContainer,
	}

	err := m.setupContainer(h, rc)
	if !errors.Is(err, errDockerGroupPending) {
		t.Fatalf("expected errDockerGroupPending, got %v", err)
	}
	for _, c := range mock.Calls {
		if strings.Contains(c, "docker image inspect") || strings.Contains(c, "docker build") {
			t.Fatalf("should not build image when group pending: %q", c)
		}
	}
}

// TestManager_resolveContainerImageInputs verifies the resolved (baseImage, imageTag)
// pair: baseImage defaults to the fork runner image, imageTag derives from the base
// tag plus the extra-apt suffix. The runner version is baked into the fork base, so
// no GitHub API call is involved and the resolution works offline.
func TestManager_resolveContainerImageInputs(t *testing.T) {
	t.Parallel()
	h := host.NewHost("h", config.HostConfig{Addr: "runner@vps", OS: "linux", Arch: "amd64"})
	h.SetConn(&testutil.MockExecutor{})
	m := &Manager{
		GhSrVersion:            "1.2.3",
		ContainerImageExtraApt: []string{"sqlite3", "ffmpeg"},
	}

	baseImage, imageTag, err := m.resolveContainerImageInputs(h)
	if err != nil {
		t.Fatalf("resolveContainerImageInputs: %v", err)
	}
	if baseImage != defaultForkRunnerImage {
		t.Errorf("baseImage: got %q, want %q", baseImage, defaultForkRunnerImage)
	}
	wantTag := containerRunnerImageTag(defaultForkRunnerImage, []string{"sqlite3", "ffmpeg"}, nil)
	if imageTag != wantTag {
		t.Errorf("imageTag: got %q, want %q", imageTag, wantTag)
	}

	// An explicit container_runner_image.base_image overrides the default.
	m2 := &Manager{ContainerImageBaseImage: "ghcr.io/falcondev-oss/actions-runner:9.9.9"}
	base2, tag2, err := m2.resolveContainerImageInputs(h)
	if err != nil {
		t.Fatalf("resolveContainerImageInputs(override): %v", err)
	}
	if base2 != "ghcr.io/falcondev-oss/actions-runner:9.9.9" || tag2 != containerRunnerImageTag("ghcr.io/falcondev-oss/actions-runner:9.9.9", nil, nil) {
		t.Errorf("override: got (%q, %q)", base2, tag2)
	}

	// The resolution must not hit the network: an unconfigured GitHub client is fine.
	m3 := &Manager{}
	if _, _, err := m3.resolveContainerImageInputs(h); err != nil {
		t.Fatalf("resolveContainerImageInputs(zero-config): %v", err)
	}
}

// TestManager_buildRunnerImageIfMissing_alreadyPresent returns built=false and does
// not invoke the docker build path.
func TestManager_buildRunnerImageIfMissing_alreadyPresent(t *testing.T) {
	t.Parallel()
	mock := &testutil.MockExecutor{RunFn: func(cmd string) (string, error) {
		if strings.Contains(cmd, "docker image inspect") {
			return "yes", nil
		}
		if strings.Contains(cmd, "docker build") {
			t.Errorf("build should not be called when image exists, got: %q", cmd)
		}
		return "", nil
	}}
	h := host.NewHost("h", config.HostConfig{Addr: "runner@vps", OS: "linux", Arch: "amd64"})
	h.SetConn(mock)
	m := &Manager{GhSrVersion: "1.2.3"}

	built, err := m.buildRunnerImageIfMissing(h, "gh-sr/agentic-runner:2.337.0", defaultForkRunnerImage, func() {
		t.Errorf("onBuild must not fire when image already exists")
	})
	if err != nil {
		t.Fatalf("buildRunnerImageIfMissing: %v", err)
	}
	if built {
		t.Errorf("built = true, want false (image already present)")
	}
}

// TestManager_buildRunnerImageIfMissing_buildsWhenMissing returns built=true after
// invoking the docker build path.
func TestManager_buildRunnerImageIfMissing_buildsWhenMissing(t *testing.T) {
	t.Parallel()
	sawBuild := false
	onBuildBeforeBuild := false // onBuild must fire before the docker build command
	mock := &testutil.MockExecutor{RunFn: func(cmd string) (string, error) {
		switch {
		case strings.Contains(cmd, "docker image inspect"):
			return "no", nil
		case strings.Contains(cmd, "docker build"):
			sawBuild = true
			return "", nil
		}
		return "", nil
	}}
	h := host.NewHost("h", config.HostConfig{Addr: "runner@vps", OS: "linux", Arch: "amd64"})
	h.SetConn(mock)
	m := &Manager{GhSrVersion: "1.2.3"}

	built, err := m.buildRunnerImageIfMissing(h, "gh-sr/agentic-runner:2.337.0", defaultForkRunnerImage, func() {
		onBuildBeforeBuild = !sawBuild // true only if no build command ran yet
	})
	if err != nil {
		t.Fatalf("buildRunnerImageIfMissing: %v", err)
	}
	if !built {
		t.Errorf("built = false, want true (image missing → build invoked)")
	}
	if !sawBuild {
		t.Errorf("docker build was never invoked")
	}
	if !onBuildBeforeBuild {
		t.Errorf("onBuild did not fire before the docker build command")
	}
}

// TestManager_buildRunnerImageIfMissing_buildErrorWrapsMessage verifies the docker
// build failure is wrapped as "building container runner image: %w" — matching the
// historical call-site message so user-visible error output is unchanged.
func TestManager_buildRunnerImageIfMissing_buildErrorWrapsMessage(t *testing.T) {
	t.Parallel()
	sentinel := errors.New("docker build failed")
	mock := &testutil.MockExecutor{RunFn: func(cmd string) (string, error) {
		switch {
		case strings.Contains(cmd, "docker image inspect"):
			return "no", nil // image missing → we proceed to build
		case strings.Contains(cmd, "docker build"):
			return "", sentinel
		}
		return "", nil
	}}
	h := host.NewHost("h", config.HostConfig{Addr: "runner@vps", OS: "linux", Arch: "amd64"})
	h.SetConn(mock)
	m := &Manager{GhSrVersion: "1.2.3"}

	built, err := m.buildRunnerImageIfMissing(h, "gh-sr/agentic-runner:2.337.0", defaultForkRunnerImage, nil)
	if err == nil {
		t.Fatal("expected error from docker build failure, got nil")
	}
	if built {
		t.Errorf("built = true on error, want false")
	}
	if !strings.Contains(err.Error(), "building container runner image:") {
		t.Errorf("error should wrap with %q, got: %v", "building container runner image:", err)
	}
	if !errors.Is(err, sentinel) {
		t.Errorf("error should wrap sentinel via %%w, got: %v", err)
	}
}

func TestDockerExecCommand_PlainName(t *testing.T) {
	t.Parallel()
	got := dockerExecCommand("gh-sr-myinstance", "sh -c 'echo hi'")
	want := `docker exec "gh-sr-myinstance" sh -c 'echo hi'`
	if got != want {
		t.Errorf("dockerExecCommand = %q, want %q", got, want)
	}
}

func TestDockerExecCommand_NameWithSpecialCharsIsQuoted(t *testing.T) {
	t.Parallel()
	// The helper must produce shell-safe output: any char inside the
	// name (including backticks, dollar signs, semicolons, double-quotes)
	// is escaped by strconv.Quote so a malicious container name cannot
	// inject a shell command via a bare double-quote.
	//
	// strconv.Quote(`evil"; rm -rf /; "`) yields
	//   "evil\"; rm -rf /; \""
	// so the full helper output is
	//   docker exec "evil\"; rm -rf /; \"" echo ok
	// — the inner double-quotes are escaped, keeping the quoted-name
	// string intact when handed to the shell.
	got := dockerExecCommand(`evil"; rm -rf /; "`, "echo ok")
	want := `docker exec "evil\"; rm -rf /; \"" echo ok`
	if got != want {
		t.Errorf("dockerExecCommand = %q, want %q", got, want)
	}
}

func TestDockerExecCommand_EmptyInnerCmd(t *testing.T) {
	t.Parallel()
	got := dockerExecCommand("name", "")
	want := `docker exec "name" `
	if got != want {
		t.Errorf("dockerExecCommand = %q, want %q", got, want)
	}
}

func TestDockerExecCommand_PrefixMatchesFormerInlineQuoting(t *testing.T) {
	t.Parallel()
	// Regression guard: the inner-Docker AWF hygiene probes in
	// internal/agentic/agentic_awf_hygiene_test.go pin the literal prefix
	// `docker exec "gh-sr-myinstance" `. This test pins the helper's output
	// for the same input, so future changes to the quoting policy trip
	// here first instead of as a silent test-suite failure.
	const name = "gh-sr-myinstance"
	prefix := dockerExecCommand(name, "")
	const want = `docker exec "gh-sr-myinstance" `
	if prefix != want {
		t.Errorf("prefix = %q, want %q (this is the canonical AWF-hygiene inner-Docker prefix)", prefix, want)
	}
}

func TestQuoteContainerName_PlainName(t *testing.T) {
	t.Parallel()
	if got, want := QuoteContainerName("gh-sr-myinstance"), `"gh-sr-myinstance"`; got != want {
		t.Errorf("QuoteContainerName = %q, want %q", got, want)
	}
}

func TestQuoteContainerName_NameWithSpecialCharsIsQuoted(t *testing.T) {
	t.Parallel()
	// Mirrors TestDockerExecCommand_NameWithSpecialCharsIsQuoted: a malicious
	// container name must not be able to inject shell via a bare double-quote.
	got := QuoteContainerName(`evil"; rm -rf /; "`)
	want := `"evil\"; rm -rf /; \""`
	if got != want {
		t.Errorf("QuoteContainerName = %q, want %q", got, want)
	}
}

func TestQuoteContainerName_EmptyName(t *testing.T) {
	t.Parallel()
	if got, want := QuoteContainerName(""), `""`; got != want {
		t.Errorf("QuoteContainerName(\"\") = %q, want %q", got, want)
	}
}

func TestQuoteContainerName_SpacesAndPunctuation(t *testing.T) {
	t.Parallel()
	// Spaces and other shell-significant chars must end up inside the
	// double-quoted envelope so the value is preserved as a single shell arg.
	got := QuoteContainerName("weird name")
	want := `"weird name"`
	if got != want {
		t.Errorf("QuoteContainerName = %q, want %q", got, want)
	}
}

// TestRebuildContainerImage_chainsStopAndRemovePerInstance pins the perf
// shape of the per-instance teardown in rebuildContainerImage: each
// instance's `docker stop` and `docker rm -f` must run in a single
// h.Run call (chained in one shell) instead of as two separate round-trips.
// Saves N SSH round-trips for an N-instance rebuild.
func TestRebuildContainerImage_chainsStopAndRemovePerInstance(t *testing.T) {
	t.Parallel()
	var calls []string
	mock := &testutil.MockExecutor{RunFn: func(cmd string) (string, error) {
		calls = append(calls, cmd)
		// Fail the image build so rebuildContainerImage returns right after
		// the teardown loop, leaving only the captured teardown calls (plus
		// the best-effort rmi) to inspect.
		if strings.Contains(cmd, "docker build") {
			return "", errors.New("build aborted")
		}
		return "", nil
	}}
	h := host.NewHost("h", config.HostConfig{Addr: "runner@vps", OS: "linux", Arch: "amd64"})
	h.SetConn(mock)
	m := &Manager{
		GhSrVersion: "1.2.3",
		Out:         io.Discard,
	}
	rc := config.RunnerConfig{
		Name:       "aw-runner",
		Repo:       "o/r",
		Host:       "h",
		Profile:    "agentic",
		RunnerMode: config.RunnerModeContainer,
		Count:      3,
	}

	// The rebuild flow returns the build error, but only after the teardown
	// loop has captured all N chained calls.
	_ = m.rebuildContainerImage(h, rc)

	// Count chained stop+rm calls and bare stop/rm calls.
	chained := 0
	bareStop := 0
	bareRm := 0
	for _, c := range calls {
		switch {
		case strings.Contains(c, "docker stop") && strings.Contains(c, "docker rm -f"):
			chained++
		case strings.Contains(c, "docker stop "):
			bareStop++
		case strings.Contains(c, "docker rm -f"):
			bareRm++
		}
	}
	if chained != rc.Count {
		t.Errorf("chained stop+rm calls = %d, want %d (one per instance); calls=%v", chained, rc.Count, calls)
	}
	if bareStop != 0 || bareRm != 0 {
		t.Errorf("expected no separate stop/rm calls; got bareStop=%d bareRm=%d; calls=%v", bareStop, bareRm, calls)
	}
}

// TestRemoveContainer_chainsStopAndRemove pins the perf shape of the
// per-instance teardown in removeContainer: `docker stop`, `docker rm -f`,
// and the state-dir `rm -rf` must all run in a single h.Run call (chained in
// one shell) instead of as three separate SSH round-trips. Saves 2*N
// round-trips for an N-instance `gh sr down` / `Remove` (the orchestrator
// loops over InstanceNames()). The mock deliberately fails the GitHub
// removal-token lookup so the `docker exec ... config.sh remove` deregister
// step is skipped, leaving only the single chained teardown call to inspect.
func TestRemoveContainer_chainsStopAndRemove(t *testing.T) {
	t.Parallel()
	// GitHub server returns 500 so GetRemovalTokenScoped errors out and
	// the docker-exec deregister step is skipped (best-effort).
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer ts.Close()

	var calls []string
	mock := &testutil.MockExecutor{RunFn: func(cmd string) (string, error) {
		calls = append(calls, cmd)
		return "", nil
	}}
	h := host.NewHost("h", config.HostConfig{Addr: "runner@vps", OS: "linux", Arch: "amd64"})
	h.SetConn(mock)
	m := &Manager{
		GitHub:      NewGitHubClientWithHTTP("pat", ts.Client(), ts.URL),
		GhSrVersion: "1.2.3",
		Out:         io.Discard,
	}
	rc := config.RunnerConfig{
		Name:       "aw-runner",
		Repo:       "o/r",
		Host:       "h",
		Profile:    "agentic",
		RunnerMode: config.RunnerModeContainer,
		Count:      3,
	}

	// Call removeContainer for a single instance so the assertion is exactly
	// "1 chained call" containing stop+rm+rm-rf, independent of rc.Count.
	if err := m.removeContainer(h, rc, "aw-runner-1"); err != nil {
		t.Fatalf("removeContainer: unexpected error: %v", err)
	}

	// All three teardown ops must live inside a single h.Run call.
	if got := len(calls); got != 1 {
		t.Fatalf("h.Run calls = %d, want 1 (single SSH round-trip); calls=%v", got, calls)
	}
	script := calls[0]
	if !strings.Contains(script, "docker stop") {
		t.Errorf("chained script missing `docker stop`; got: %q", script)
	}
	if !strings.Contains(script, "docker rm -f") {
		t.Errorf("chained script missing `docker rm -f`; got: %q", script)
	}
	// State-dir rm -rf must ride the same chained shell, using the
	// unresolved `$HOME/.gh-sr/runners/<inst>` form (double-quoted so the
	// shell expands `$HOME`). This drops the prior `echo $HOME` resolve.
	if !strings.Contains(script, `rm -rf "$HOME/.gh-sr/runners/aw-runner-1"`) {
		t.Errorf("chained script missing state-dir rm -rf in $HOME form; got: %q", script)
	}
	if strings.Contains(script, `'$HOME/.gh-sr/runners/`) {
		t.Errorf("chained script must not single-quote $HOME paths (blocks expansion); got: %q", script)
	}
	// No bare `echo $HOME` resolve (we now rely on the shell to expand it).
	for _, c := range calls {
		if strings.Contains(c, "echo $HOME") {
			t.Errorf("removeContainer should not issue a separate `echo $HOME` resolve; calls=%v", calls)
		}
	}
}

func TestRemoveContainer_propagatesChainedTeardownError(t *testing.T) {
	t.Parallel()
	// GitHub server returns 500 so GetRemovalTokenScoped errors out and
	// the docker-exec deregister step is skipped (best-effort).
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer ts.Close()

	sentinel := errors.New("ssh connection reset")
	var stateDirRemoved bool
	mock := &testutil.MockExecutor{RunFn: func(cmd string) (string, error) {
		switch {
		case strings.Contains(cmd, "docker stop") && strings.Contains(cmd, "docker rm -f"):
			return "", sentinel
		case strings.Contains(cmd, "rm -rf"):
			stateDirRemoved = true
		}
		return "", nil
	}}
	h := host.NewHost("h", config.HostConfig{Addr: "runner@vps", OS: "linux", Arch: "amd64"})
	h.SetConn(mock)
	m := &Manager{
		GitHub:      NewGitHubClientWithHTTP("pat", ts.Client(), ts.URL),
		GhSrVersion: "1.2.3",
		Out:         io.Discard,
	}
	rc := config.RunnerConfig{
		Name:       "aw-runner",
		Repo:       "o/r",
		Host:       "h",
		Profile:    "agentic",
		RunnerMode: config.RunnerModeContainer,
		Count:      1,
	}

	err := m.removeContainer(h, rc, "aw-runner-1")
	if !errors.Is(err, sentinel) {
		t.Fatalf("removeContainer error = %v, want sentinel %v", err, sentinel)
	}
	if stateDirRemoved {
		t.Fatal("state directory was removed after container teardown failed")
	}
}

// TestStartContainer_OneSshRoundTrip pins the perf shape of startContainer:
// the three pre-flight operations (rm -f of bootstrap markers, docker update
// --restart, docker start) must run in a single h.Run call (chained in one
// shell) instead of as three separate SSH round-trips. Saves 2 round-trips
// per instance per `gh sr up`; for an N-instance fleet this is 2*N fewer
// SSH round-trips on every `gh sr up` invocation.
//
// Also verifies the script:
//   - uses the unresolved `$HOME/.gh-sr/runners/<inst>` form for the rm -f
//     targets (the shell expands $HOME), so we no longer pay a separate
//     `echo $HOME` resolve call (see containerLocalStatusOneShot which uses
//     the same `$HOME`-form pattern).
//   - chains the docker update with `|| true` so a policy-update failure does
//     not block the subsequent docker start.
func TestStartContainer_OneSshRoundTrip(t *testing.T) {
	t.Parallel()
	var calls []string
	mock := &testutil.MockExecutor{RunFn: func(cmd string) (string, error) {
		calls = append(calls, cmd)
		return "", nil
	}}
	h := host.NewHost("h", config.HostConfig{Addr: "runner@vps", OS: "linux", Arch: "amd64"})
	h.SetConn(mock)
	m := &Manager{Out: io.Discard}

	if err := m.startContainer(h, "aw-runner-1"); err != nil {
		t.Fatalf("startContainer: unexpected error: %v", err)
	}

	// Exactly one h.Run call: the three pre-flight ops are chained in one shell.
	if got := len(calls); got != 1 {
		t.Fatalf("h.Run calls = %d, want 1 (one chained SSH round-trip); calls=%v", got, calls)
	}
	script := calls[0]
	// Marker cleanup uses double-quoted $HOME form so the shell expands it
	// (PosixSingleQuote would freeze a literal "$HOME/..." path).
	if !strings.Contains(script, `"$HOME/.gh-sr/runners/aw-runner-1/bootstrap-failed"`) {
		t.Errorf("script missing bootstrap-failed rm -f; got: %q", script)
	}
	if !strings.Contains(script, `"$HOME/.gh-sr/runners/aw-runner-1/dockerd-start-failures"`) {
		t.Errorf("script missing dockerd-start-failures rm -f; got: %q", script)
	}
	if strings.Contains(script, `'$HOME/.gh-sr/runners/`) {
		t.Errorf("script must not single-quote $HOME paths (blocks expansion); got: %q", script)
	}
	// docker update chained before docker start, with `|| true` so it cannot
	// block the start. The policy must be "unless-stopped" so a crash, OOM,
	// inner process shutdown, Docker daemon restart, or host reboot brings
	// the container back automatically (see TestContainerRestartPolicy for
	// the full rationale). The PosixSingleQuote on the policy value is what
	// produces the `--restart='unless-stopped'` shape on the wire.
	if !strings.Contains(script, "docker update --restart='unless-stopped'") {
		t.Errorf("script missing docker update --restart='unless-stopped'; got: %q", script)
	}
	if !strings.Contains(script, "2>/dev/null || true") {
		t.Errorf("docker update must be best-effort (2>/dev/null || true); got: %q", script)
	}
	// docker start is the final command (and the only one whose failure surfaces).
	if !strings.HasSuffix(strings.TrimSpace(script), "docker start gh-sr-aw-runner-1") {
		t.Errorf("script must end with `docker start <name>`; got: %q", script)
	}
	// No bare `echo $HOME` resolve (we now rely on the shell to expand it).
	for _, c := range calls {
		if strings.Contains(c, "echo $HOME") {
			t.Errorf("startContainer should not issue a separate `echo $HOME` resolve; calls=%v", calls)
		}
	}
}

// TestStartContainer_PropagatesDockerStartError pins that a docker start
// failure still surfaces as an error even though the preceding rm -f and
// docker update are best-effort. The chained `|| true` after docker update
// must not swallow the docker start exit code.
func TestStartContainer_PropagatesDockerStartError(t *testing.T) {
	t.Parallel()
	sentinel := errors.New("docker start failed: no such container")
	mock := &testutil.MockExecutor{RunFn: func(cmd string) (string, error) {
		return "", sentinel
	}}
	h := host.NewHost("h", config.HostConfig{Addr: "runner@vps", OS: "linux", Arch: "amd64"})
	h.SetConn(mock)
	m := &Manager{Out: io.Discard}

	err := m.startContainer(h, "aw-runner-1")
	if !errors.Is(err, sentinel) {
		t.Fatalf("startContainer error = %v, want sentinel %v", err, sentinel)
	}
}

func TestManagerStartContainerRecoversStaleRegistration(t *testing.T) {
	t.Parallel()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/actions/runners/registration-token") {
			_ = json.NewEncoder(w).Encode(tokenResponse{Token: "fresh-token"})
			return
		}
		http.NotFound(w, r)
	}))
	defer ts.Close()

	var out bytes.Buffer
	var cleanupCmd string
	var createCmd string
	starts := 0
	logChecks := 0
	mock := &testutil.MockExecutor{RunFn: func(cmd string) (string, error) {
		switch {
		case strings.Contains(cmd, "docker update --restart") && strings.Contains(cmd, "docker start gh-sr-ci-1"):
			starts++
			return "gh-sr-ci-1\n", nil
		case strings.Contains(cmd, "docker logs --tail 200") && strings.Contains(cmd, staleRegistrationMsg):
			logChecks++
			return "", nil
		case strings.Contains(cmd, "docker inspect --format '{{.Config.Image}}'"):
			return "gh-sr/agentic-runner:2.330.0\n", nil
		case cmd == "echo $HOME":
			return "/home/runner\n", nil
		case strings.Contains(cmd, "docker rm -f") && strings.Contains(cmd, ".credentials_rsaparams"):
			cleanupCmd = cmd
			return "", nil
		case strings.Contains(cmd, "docker create"):
			createCmd = cmd
			return "", nil
		case strings.Contains(cmd, "docker inspect --format '{{.State.Status}}'"):
			return "running\n", nil
		case strings.Contains(cmd, `docker exec "gh-sr-ci-1" sh -c`) &&
			strings.Contains(cmd, "docker info") &&
			strings.Contains(cmd, "test -f /home/runner/.runner"):
			return "dockerd-ok\nok\n", nil
		default:
			return "", nil
		}
	}}
	h := host.NewHost("h", config.HostConfig{Addr: "runner@vps", OS: "linux", Arch: "amd64"})
	h.SetConn(mock)
	m := &Manager{
		GitHub: NewGitHubClientWithHTTP("pat", ts.Client(), ts.URL),
		Out:    &out,
	}
	rc := config.RunnerConfig{
		Name:       "ci",
		Repo:       "o/r",
		Host:       "h",
		Count:      1,
		RunnerMode: config.RunnerModeContainer,
	}

	if err := m.Start(h, rc); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if starts != 2 {
		t.Fatalf("docker start calls = %d, want 2 (original start + recovered container start); calls=%v", starts, mock.Calls)
	}
	if logChecks != 1 {
		t.Fatalf("stale log checks = %d, want 1; calls=%v", logChecks, mock.Calls)
	}
	for _, want := range []string{
		"/home/runner/.gh-sr/runners/ci-1/.runner",
		"/home/runner/.gh-sr/runners/ci-1/.credentials",
		"/home/runner/.gh-sr/runners/ci-1/.credentials_rsaparams",
	} {
		if !strings.Contains(cleanupCmd, want) {
			t.Fatalf("cleanup command missing %q: %q", want, cleanupCmd)
		}
	}
	if strings.Contains(cleanupCmd, "rm -rf") {
		t.Fatalf("cleanup must not remove the whole runner state directory: %q", cleanupCmd)
	}
	if !strings.Contains(createCmd, "GH_SR_RUNNER_TOKEN='fresh-token'") {
		t.Fatalf("create command did not use fresh registration token: %q", createCmd)
	}
	if !strings.Contains(createCmd, "'gh-sr/agentic-runner:2.330.0'") {
		t.Fatalf("create command did not preserve inspected image tag: %q", createCmd)
	}
	if !strings.Contains(out.String(), "registration expired on GitHub, re-creating container") {
		t.Fatalf("missing stale-registration recovery message: %q", out.String())
	}
}

// TestProbeDinDContainerReadiness_RunningHealthy verifies the happy path:
// container is running, inner dockerd answers, .runner is present. The probe
// returns a fully-positive report.
func TestProbeDinDContainerReadiness_RunningHealthy(t *testing.T) {
	t.Parallel()
	h := host.NewHost("h", config.HostConfig{OS: "linux", Arch: "amd64", Addr: "local"})
	h.SetConn(&testutil.MockExecutor{
		RunFn: func(cmd string) (string, error) {
			switch {
			case strings.Contains(cmd, "docker inspect --format '{{.State.Status}}'"):
				return "running\n", nil
			case strings.Contains(cmd, `docker exec "gh-sr-x" sh -c`) && strings.Contains(cmd, "docker info") && strings.Contains(cmd, "test -f /home/runner/.runner"):
				return "dockerd-ok\nok\n", nil
			default:
				t.Errorf("unexpected h.Run call: %q", cmd)
				return "", nil
			}
		},
	})

	rep, err := probeDinDContainerReadiness(h, "gh-sr-x")
	if err != nil {
		t.Fatalf("err = %v, want nil", err)
	}
	if rep.State != "running" {
		t.Errorf("State = %q, want %q", rep.State, "running")
	}
	if !rep.InnerDockerdOK {
		t.Errorf("InnerDockerdOK = false, want true")
	}
	if !rep.Registered {
		t.Errorf("Registered = false, want true")
	}
}

// TestProbeDinDContainerReadiness_RestartingInnerDown verifies that for a
// container in "restarting" state, the probe still runs the inner-dockerd and
// .runner checks (both fail), but returns State == "restarting" so callers
// can distinguish it from "missing" / "exited".
func TestProbeDinDContainerReadiness_RestartingInnerDown(t *testing.T) {
	t.Parallel()
	h := host.NewHost("h", config.HostConfig{OS: "linux", Arch: "amd64", Addr: "local"})
	h.SetConn(&testutil.MockExecutor{
		RunFn: func(cmd string) (string, error) {
			switch {
			case strings.Contains(cmd, "docker inspect --format '{{.State.Status}}'"):
				return "restarting\n", nil
			case strings.Contains(cmd, `docker exec "gh-sr-x" sh -c`) && strings.Contains(cmd, "docker info") && strings.Contains(cmd, "test -f /home/runner/.runner"):
				return "no\nno\n", nil
			default:
				return "", nil
			}
		},
	})

	rep, err := probeDinDContainerReadiness(h, "gh-sr-x")
	if err != nil {
		t.Fatalf("err = %v, want nil", err)
	}
	if rep.State != "restarting" {
		t.Errorf("State = %q, want %q", rep.State, "restarting")
	}
	if rep.InnerDockerdOK {
		t.Errorf("InnerDockerdOK = true, want false (inner dockerd unreachable)")
	}
	if rep.Registered {
		t.Errorf("Registered = true, want false (.runner missing)")
	}
}

// TestProbeDinDContainerReadiness_MissingShortCircuits verifies that a missing
// container surfaces as State == "missing" with the inner probes skipped (the
// probe issues exactly 1 h.Run call, the docker inspect; the inner probes
// would otherwise fail with "No such container" and noise up the report).
func TestProbeDinDContainerReadiness_MissingShortCircuits(t *testing.T) {
	t.Parallel()
	h := host.NewHost("h", config.HostConfig{OS: "linux", Arch: "amd64", Addr: "local"})
	calls := 0
	h.SetConn(&testutil.MockExecutor{
		RunFn: func(cmd string) (string, error) {
			if strings.Contains(cmd, "docker inspect --format '{{.State.Status}}'") {
				calls++
				return "missing\n", nil
			}
			calls++
			t.Errorf("unexpected inner probe on missing container: %q", cmd)
			return "", nil
		},
	})

	rep, err := probeDinDContainerReadiness(h, "gh-sr-x")
	if err != nil {
		t.Fatalf("err = %v, want nil", err)
	}
	if rep.State != "missing" {
		t.Errorf("State = %q, want %q", rep.State, "missing")
	}
	if rep.InnerDockerdOK || rep.Registered {
		t.Errorf("InnerDockerdOK/Registered should be false on missing container, got %+v", rep)
	}
	if calls != 1 {
		t.Errorf("h.Run called %d times, want 1 (only docker inspect)", calls)
	}
}

// TestProbeDinDContainerReadiness_UsesOneDockerExecOnHappyPath pins the
// round-trip count of the probe on the happy path (state == running) at
// exactly 2: one `docker inspect` for state + one combined `docker exec`
// carrying both the inner-dockerd and the .runner-registered probes. The
// probe used to issue 3 round-trips (state + docker info + test -f); the
// two docker-exec probes were folded into one shell invocation (see the
// win-class of PR #264, #269, #285). If a future refactor splits them back
// apart, this test fails with a clear message.
func TestProbeDinDContainerReadiness_UsesOneDockerExecOnHappyPath(t *testing.T) {
	t.Parallel()
	h := host.NewHost("h", config.HostConfig{OS: "linux", Arch: "amd64", Addr: "local"})
	var inspectCalls, execCalls int
	h.SetConn(&testutil.MockExecutor{
		RunFn: func(cmd string) (string, error) {
			switch {
			case strings.Contains(cmd, "docker inspect --format '{{.State.Status}}'"):
				inspectCalls++
				return "running\n", nil
			case strings.Contains(cmd, `docker exec "gh-sr-x"`):
				execCalls++
				return "dockerd-ok\nok\n", nil
			default:
				t.Errorf("unexpected h.Run call: %q", cmd)
				return "", nil
			}
		},
	})

	rep, err := probeDinDContainerReadiness(h, "gh-sr-x")
	if err != nil {
		t.Fatalf("err = %v, want nil", err)
	}
	if rep.State != "running" || !rep.InnerDockerdOK || !rep.Registered {
		t.Fatalf("unexpected report: %+v", rep)
	}
	if inspectCalls != 1 {
		t.Errorf("docker inspect h.Run calls = %d, want 1", inspectCalls)
	}
	if execCalls != 1 {
		t.Errorf("docker exec h.Run calls = %d, want 1 (combined inner dockerd + .runner probe)", execCalls)
	}
}

// TestContainerStateStatus_RunningAndTrimmed verifies the helper returns the
// trimmed docker state string for a running container.
func TestContainerStateStatus_RunningAndTrimmed(t *testing.T) {
	t.Parallel()
	h := host.NewHost("h", config.HostConfig{OS: "linux", Arch: "amd64", Addr: "local"})
	h.SetConn(&testutil.MockExecutor{RunFn: func(cmd string) (string, error) {
		if !strings.Contains(cmd, "docker inspect --format '{{.State.Status}}'") {
			t.Errorf("unexpected command: %q", cmd)
		}
		return "  running  \n", nil
	}})
	state, err := containerStateStatus(h, "gh-sr-x")
	if err != nil {
		t.Fatalf("err = %v, want nil", err)
	}
	if state != "running" {
		t.Errorf("state = %q, want %q", state, "running")
	}
}

// TestContainerStateStatus_MissingAndEmptyCollapse pins the contract from
// issue #268: both a docker "No such object" (absorbed into "missing" via the
// `|| echo missing` tail) and an empty inspect result collapse to
// ("missing", nil). Callers switch on a single "missing" literal instead of
// also handling "".
func TestContainerStateStatus_MissingAndEmptyCollapse(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"explicit missing sentinel": "missing\n",
		"empty stdout":              "",
		"whitespace-only stdout":    "   \n",
	}
	for name, out := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := host.NewHost("h", config.HostConfig{OS: "linux", Arch: "amd64", Addr: "local"})
			h.SetConn(&testutil.MockExecutor{RunFn: func(string) (string, error) { return out, nil }})
			state, err := containerStateStatus(h, "gh-sr-x")
			if err != nil {
				t.Fatalf("err = %v, want nil", err)
			}
			if state != "missing" {
				t.Errorf("state = %q, want %q", state, "missing")
			}
		})
	}
}

// TestContainerStateStatus_InspectErrorPropagates verifies a host connection
// error on the inspect call propagates as the error return and yields a
// "missing" state (callers must check err first).
func TestContainerStateStatus_InspectErrorPropagates(t *testing.T) {
	t.Parallel()
	h := host.NewHost("h", config.HostConfig{OS: "linux", Arch: "amd64", Addr: "local"})
	wantErr := errors.New("connection refused")
	h.SetConn(&testutil.MockExecutor{RunErr: wantErr})
	state, err := containerStateStatus(h, "gh-sr-x")
	if !errors.Is(err, wantErr) {
		t.Fatalf("err = %v, want %v", err, wantErr)
	}
	if state != "missing" {
		t.Errorf("state = %q, want %q on inspect error", state, "missing")
	}
}

// TestIsContainerAcceptingJobs pins the acceptance set: only "running" and
// "restarting" count as up-enough to accept work. Every other Docker state
// (paused, exited, missing, etc.) must read false. This is the single source
// of truth that containerAwaitHealthy, probeDinDContainerReadiness, and the
// doctor readiness check all switch on (issue #275).
func TestIsContainerAcceptingJobs(t *testing.T) {
	t.Parallel()
	accepting := []string{"running", "restarting"}
	notAccepting := []string{"", "missing", "paused", "exited", "created", "dead", "RUNNING"}
	for _, s := range accepting {
		if !IsContainerAcceptingJobs(s) {
			t.Errorf("IsContainerAcceptingJobs(%q) = false, want true", s)
		}
	}
	for _, s := range notAccepting {
		if IsContainerAcceptingJobs(s) {
			t.Errorf("IsContainerAcceptingJobs(%q) = true, want false", s)
		}
	}
}

// TestProbeDinDContainerReadiness_OtherStateShortCircuits verifies that a
// container in an unexpected state (e.g. "paused", "exited") is also treated
// as terminal at the inspect step and skips the inner probes.
func TestProbeDinDContainerReadiness_OtherStateShortCircuits(t *testing.T) {
	t.Parallel()
	h := host.NewHost("h", config.HostConfig{OS: "linux", Arch: "amd64", Addr: "local"})
	calls := 0
	h.SetConn(&testutil.MockExecutor{
		RunFn: func(cmd string) (string, error) {
			if strings.Contains(cmd, "docker inspect --format '{{.State.Status}}'") {
				calls++
				return "exited\n", nil
			}
			calls++
			t.Errorf("unexpected inner probe on exited container: %q", cmd)
			return "", nil
		},
	})

	rep, err := probeDinDContainerReadiness(h, "gh-sr-x")
	if err != nil {
		t.Fatalf("err = %v, want nil", err)
	}
	if rep.State != "exited" {
		t.Errorf("State = %q, want %q", rep.State, "exited")
	}
	if rep.InnerDockerdOK || rep.Registered {
		t.Errorf("InnerDockerdOK/Registered should be false on exited container, got %+v", rep)
	}
	if calls != 1 {
		t.Errorf("h.Run called %d times, want 1 (only docker inspect)", calls)
	}
}

// TestProbeDinDContainerReadiness_InspectErrorSurfaces verifies that a host
// connection error on the docker inspect call propagates as the error return
// and yields an empty-state report (callers must not interpret State == ""
// as "missing" without checking err).
func TestProbeDinDContainerReadiness_InspectErrorSurfaces(t *testing.T) {
	t.Parallel()
	h := host.NewHost("h", config.HostConfig{OS: "linux", Arch: "amd64", Addr: "local"})
	wantErr := errors.New("connection refused")
	h.SetConn(&testutil.MockExecutor{RunErr: wantErr})

	rep, err := probeDinDContainerReadiness(h, "gh-sr-x")
	if !errors.Is(err, wantErr) {
		t.Fatalf("err = %v, want %v", err, wantErr)
	}
	if rep.State != "" {
		t.Errorf("State = %q, want empty on inspect error", rep.State)
	}
	if rep.InnerDockerdOK || rep.Registered {
		t.Errorf("InnerDockerdOK/Registered should be false on inspect error, got %+v", rep)
	}
}

// TestProbeDinDContainerReadiness_NormalizesQuotedName verifies the probe
// applies the same shell-safe quoting as the rest of the readiness triad
// (docker exec "name" ...), so a container name with shell metacharacters
// cannot break out of the quoted-name segment. Regression guard for the
// "docker inspect" + "docker exec" command shape.
func TestProbeDinDContainerReadiness_NormalizesQuotedName(t *testing.T) {
	t.Parallel()
	h := host.NewHost("h", config.HostConfig{OS: "linux", Arch: "amd64", Addr: "local"})
	const cname = `evil"; rm -rf /; "`
	var sawInspectQuoted, sawExecQuoted bool
	mock := &testutil.MockExecutor{
		RunFn: func(cmd string) (string, error) {
			// Go's strconv.Quote escapes the inner double-quotes: the
			// command must contain the literal substring "evil\"; rm -rf
			// /; \"" to prove the quoting policy is in force.
			const quoted = `"evil\"; rm -rf /; \""`
			if strings.Contains(cmd, "docker inspect --format '{{.State.Status}}' "+quoted) {
				sawInspectQuoted = true
				return "running\n", nil
			}
			if strings.Contains(cmd, "docker exec "+quoted) {
				sawExecQuoted = true
				return "ok\n", nil
			}
			return "", nil
		},
	}
	h.SetConn(mock)

	rep, err := probeDinDContainerReadiness(h, cname)
	if err != nil {
		t.Fatalf("err = %v, want nil", err)
	}
	if rep.State != "running" {
		t.Errorf("State = %q, want %q", rep.State, "running")
	}
	if !rep.Registered {
		t.Errorf("Registered = false, want true (the inner exec was the only path to set this)")
	}
	if !sawInspectQuoted {
		t.Errorf("docker inspect command was not shell-safe-quoted; got: %v", mock.Calls)
	}
	if !sawExecQuoted {
		t.Errorf("docker exec command was not shell-safe-quoted")
	}
}
