package cache

import (
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/an-lee/gh-sr/internal/config"
	"github.com/an-lee/gh-sr/internal/dockerutil"
	"github.com/an-lee/gh-sr/internal/host"
	"github.com/an-lee/gh-sr/internal/testutil"
)

const gwOutput = "2: docker0    inet 172.17.0.1/16 brd 172.17.255.255 scope global docker0\\       valid_lft forever preferred_lft forever\n"

func newCacheHost(t *testing.T, mock *testutil.MockExecutor) *host.Host {
	t.Helper()
	h := host.NewHost("h", config.HostConfig{Addr: "runner@vps", OS: "linux", Arch: "amd64"})
	h.SetConn(mock)
	return h
}

// oneShotOutput composes the tag-prefixed sections inspectOneShotScript emits,
// so mocks can answer Inspect's single round trip. gwRaw is the raw `ip -o`
// line ("" drops the G section); healthBody is the raw curl body, mapped to
// K:1 only when it trims to "healthy"; the K/D sections appear only when st is
// non-empty, mirroring the script's skip.
func oneShotOutput(st, home, gwRaw, healthBody, du string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "S:%s\n", st)
	fmt.Fprintf(&b, "H:%s\n", home)
	if gwRaw != "" {
		fmt.Fprintf(&b, "G:%s\n", gwRaw)
	}
	if st != "" {
		k := "0"
		if strings.TrimSpace(healthBody) == "healthy" {
			k = "1"
		}
		fmt.Fprintf(&b, "K:%s\n", k)
		fmt.Fprintf(&b, "D:%s\n", du)
	}
	return b.String()
}

func TestWithTrailingSlash(t *testing.T) {
	t.Parallel()
	cases := []struct{ in, want string }{
		{"http://h:3000", "http://h:3000/"},
		{"http://h:3000/", "http://h:3000/"},
		{"http://h:3000///", "http://h:3000/"},
		{"", "/"},
	}
	for _, tc := range cases {
		if got := withTrailingSlash(tc.in); got != tc.want {
			t.Errorf("withTrailingSlash(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestRunnerURL_precedence(t *testing.T) {
	t.Parallel()
	h := newCacheHost(t, &testutil.MockExecutor{Output: gwOutput})

	s := Settings{Enabled: true, URLOverride: "http://override:9999/"}
	if got := s.RunnerURL(h); got != "http://override:9999/" {
		t.Errorf("override: got %q", got)
	}

	s = Settings{Enabled: true, BindAddr: "192.168.1.5", Port: 3001}
	if got := s.RunnerURL(h); got != "http://192.168.1.5:3001/" {
		t.Errorf("explicit bind: got %q", got)
	}

	// 0.0.0.0 is not injectable; fall through to the docker0 gateway.
	s = Settings{Enabled: true, BindAddr: "0.0.0.0"}
	if got := s.RunnerURL(h); got != fmt.Sprintf("http://172.17.0.1:%d/", DefaultPort) {
		t.Errorf("0.0.0.0 bind + gateway: got %q", got)
	}

	s = Settings{Enabled: true}
	if got := s.RunnerURL(h); got != fmt.Sprintf("http://172.17.0.1:%d/", DefaultPort) {
		t.Errorf("auto bind: got %q", got)
	}

	// No docker0 → no container-reachable address → skip injection.
	s = Settings{Enabled: true}
	if got := s.RunnerURL(newCacheHost(t, &testutil.MockExecutor{RunErr: io.EOF})); got != "" {
		t.Errorf("gateway failure: got %q", got)
	}
	s = Settings{Enabled: true}
	if got := s.RunnerURL(newCacheHost(t, &testutil.MockExecutor{Output: "device not found\n"})); got != "" {
		t.Errorf("no docker0: got %q", got)
	}
}

// TestRunnerURLWithGateway_precedence pins the memo variant of RunnerURL: the
// same precedence (URLOverride → explicit non-0.0.0.0 BindAddr → docker0
// gateway), with trailing slash, served from one memoized resolve. Like
// RunnerURL, the gateway resolve is unconditional — the memo is what makes it
// cheap.
func TestRunnerURLWithGateway_precedence(t *testing.T) {
	t.Parallel()

	t.Run("override wins", func(t *testing.T) {
		t.Parallel()
		g := dockerutil.NewGatewayOnce(newCacheHost(t, &testutil.MockExecutor{Output: gwOutput}))
		s := Settings{Enabled: true, URLOverride: "http://override:9999/"}
		if got := s.RunnerURLWithGateway(g); got != "http://override:9999/" {
			t.Errorf("override: got %q", got)
		}
	})

	t.Run("explicit bind wins", func(t *testing.T) {
		t.Parallel()
		g := dockerutil.NewGatewayOnce(newCacheHost(t, &testutil.MockExecutor{Output: gwOutput}))
		s := Settings{Enabled: true, BindAddr: "192.168.1.5", Port: 3001}
		if got := s.RunnerURLWithGateway(g); got != "http://192.168.1.5:3001/" {
			t.Errorf("explicit bind: got %q", got)
		}
	})

	t.Run("auto bind serves every URL from one resolve", func(t *testing.T) {
		t.Parallel()
		calls := 0
		mock := &testutil.MockExecutor{RunFn: func(cmd string) (string, error) {
			if strings.Contains(cmd, "ip -4 -o addr show docker0") {
				calls++
				return gwOutput, nil
			}
			return "", nil
		}}
		g := dockerutil.NewGatewayOnce(newCacheHost(t, mock))
		s := Settings{Enabled: true, BindAddr: "0.0.0.0"}
		if got := s.RunnerURLWithGateway(g); got != fmt.Sprintf("http://172.17.0.1:%d/", DefaultPort) {
			t.Errorf("0.0.0.0 bind + gateway: got %q", got)
		}
		if got := (Settings{Enabled: true}).RunnerURLWithGateway(g); got != fmt.Sprintf("http://172.17.0.1:%d/", DefaultPort) {
			t.Errorf("auto bind: got %q", got)
		}
		if calls != 1 {
			t.Errorf("memo must serve both URLs with one resolve, got %d", calls)
		}
	})

	t.Run("gateway failure yields empty", func(t *testing.T) {
		t.Parallel()
		g := dockerutil.NewGatewayOnce(newCacheHost(t, &testutil.MockExecutor{RunErr: io.EOF}))
		if got := (Settings{Enabled: true}).RunnerURLWithGateway(g); got != "" {
			t.Errorf("gateway failure: got %q", got)
		}
	})
}

func TestResolvedStoragePath(t *testing.T) {
	t.Parallel()
	h := newCacheHost(t, &testutil.MockExecutor{Output: "/root\n"})

	got, err := (&Settings{}).resolvedStoragePath(h)
	if err != nil || got != "/root/.gh-sr/cache" {
		t.Errorf("default: got %q err %v", got, err)
	}

	got, err = (&Settings{StoragePath: "/srv/cache"}).resolvedStoragePath(h)
	if err != nil || got != "/srv/cache" {
		t.Errorf("absolute: got %q err %v", got, err)
	}

	got, err = (&Settings{StoragePath: "$HOME/cache"}).resolvedStoragePath(h)
	if err != nil || got != "/root/cache" {
		t.Errorf("$HOME prefix: got %q err %v", got, err)
	}

	if _, err := (&Settings{}).resolvedStoragePath(newCacheHost(t, &testutil.MockExecutor{Output: "\n"})); err == nil {
		t.Error("empty $HOME should error")
	}
}

func TestEnsure_disabled(t *testing.T) {
	t.Parallel()
	mock := &testutil.MockExecutor{}
	if err := Ensure(io.Discard, newCacheHost(t, mock), Settings{}); err != nil {
		t.Fatalf("Ensure disabled: %v", err)
	}
	if len(mock.Calls) != 0 {
		t.Fatalf("disabled cache must not run commands, got %v", mock.Calls)
	}
}

func TestEnsure_runningNoop(t *testing.T) {
	t.Parallel()
	mock := &testutil.MockExecutor{RunFn: func(cmd string) (string, error) {
		if strings.Contains(cmd, "Config.Labels") {
			return cacheLayoutRev + "\n", nil
		}
		if strings.Contains(cmd, ".State.Status") {
			return "running\n", nil
		}
		return "", nil
	}}
	if err := Ensure(io.Discard, newCacheHost(t, mock), Settings{Enabled: true}); err != nil {
		t.Fatalf("Ensure running: %v", err)
	}
	for _, c := range mock.Calls {
		if strings.Contains(c, "docker start") || strings.Contains(c, "docker rm") || strings.Contains(c, "docker run") {
			t.Fatalf("running container with the current layout must be a no-op, calls: %v", mock.Calls)
		}
	}
}

func TestEnsure_existsStarts(t *testing.T) {
	t.Parallel()
	mock := &testutil.MockExecutor{RunFn: func(cmd string) (string, error) {
		switch {
		case strings.Contains(cmd, "Config.Labels"):
			return cacheLayoutRev + "\n", nil
		case strings.Contains(cmd, ".State.Status"):
			return "exited\n", nil
		default:
			return "", nil
		}
	}}
	if err := Ensure(io.Discard, newCacheHost(t, mock), Settings{Enabled: true}); err != nil {
		t.Fatalf("Ensure exists: %v", err)
	}
	last := mock.Calls[len(mock.Calls)-1]
	if !strings.Contains(last, "docker start gh-sr-cache") {
		t.Fatalf("stopped container must be started, got %q", last)
	}
}

// TestEnsure_recreatesWhenLayoutStale covers convergence from a deployment
// made by an older gh-sr layout: the stale container (env and ports are baked
// at create) must be removed and redeployed with the current arguments.
func TestEnsure_recreatesWhenLayoutStale(t *testing.T) {
	t.Parallel()
	created := false
	mock := &testutil.MockExecutor{RunFn: func(cmd string) (string, error) {
		switch {
		case strings.Contains(cmd, "Config.Labels"):
			return "<no value>\n", nil
		case strings.Contains(cmd, ".State.Status"):
			return "running\n", nil
		case strings.Contains(cmd, "docker rm -f"):
			return "", nil
		case strings.Contains(cmd, "docker run"):
			created = true
			return "", nil
		case strings.Contains(cmd, "echo $HOME"):
			return "/root\n", nil
		case strings.Contains(cmd, "ip -4 -o addr show docker0"):
			return gwOutput, nil
		default:
			return "", nil
		}
	}}
	var buf strings.Builder
	if err := Ensure(&buf, newCacheHost(t, mock), Settings{Enabled: true}); err != nil {
		t.Fatalf("Ensure stale layout: %v", err)
	}
	if !strings.Contains(buf.String(), "recreating") {
		t.Errorf("expected recreate message, got: %s", buf.String())
	}
	if !contains(mock.Calls, "docker rm -f gh-sr-cache") {
		t.Errorf("expected removal of outdated container, calls: %v", mock.Calls)
	}
	if !created {
		t.Errorf("expected redeploy, calls: %v", mock.Calls)
	}
}

// TestEnsure_prefixCollisionLabelRecreates pins the exact-label semantics at
// the cache.Ensure boundary. The old cache-layout check used a substring match
// ("|"+rev), so a container labeled "v33" counted as current under rev "v3";
// it must now be treated as stale and recreated.
func TestEnsure_prefixCollisionLabelRecreates(t *testing.T) {
	t.Parallel()
	created := false
	mock := &testutil.MockExecutor{RunFn: func(cmd string) (string, error) {
		switch {
		case strings.Contains(cmd, "Config.Labels"):
			return cacheLayoutRev + "3\n", nil // "v33" — prefix of "v3", but not equal
		case strings.Contains(cmd, ".State.Status"):
			return "running\n", nil
		case strings.Contains(cmd, "docker rm -f"):
			return "", nil
		case strings.Contains(cmd, "docker run"):
			created = true
			return "", nil
		case strings.Contains(cmd, "echo $HOME"):
			return "/root\n", nil
		case strings.Contains(cmd, "ip -4 -o addr show docker0"):
			return gwOutput, nil
		default:
			return "", nil
		}
	}}
	if err := Ensure(io.Discard, newCacheHost(t, mock), Settings{Enabled: true}); err != nil {
		t.Fatalf("Ensure prefix-collision label: %v", err)
	}
	if !contains(mock.Calls, "docker rm -f gh-sr-cache") || !created {
		t.Errorf("prefix-collision label must be recreated, calls: %v", mock.Calls)
	}
}

func TestEnsure_missingDeploys(t *testing.T) {
	t.Parallel()
	mock := &testutil.MockExecutor{RunFn: func(cmd string) (string, error) {
		switch {
		case strings.Contains(cmd, ".State.Status"):
			return "", nil
		case strings.Contains(cmd, "echo $HOME"):
			return "/root\n", nil
		case strings.Contains(cmd, "ip -4 -o addr show docker0"):
			return gwOutput, nil
		default:
			return "", nil
		}
	}}
	h := newCacheHost(t, mock)
	if err := Ensure(io.Discard, h, Settings{Enabled: true, RetentionDays: 30, MaxSizeBytes: 1024, MaxUsagePercent: 95}); err != nil {
		t.Fatalf("Ensure missing: %v", err)
	}

	var runLine string
	for _, c := range mock.Calls {
		if strings.Contains(c, "docker run") {
			runLine = c
		}
	}
	if runLine == "" {
		t.Fatalf("no docker run call: %v", mock.Calls)
	}
	for _, want := range []string{
		"docker run -d --name gh-sr-cache",
		"--restart unless-stopped",
		"--label " + LayoutLabel + "=" + cacheLayoutRev,
		fmt.Sprintf("-p 172.17.0.1:%d:%d", DefaultPort, ContainerPort),
		"-v '/root/.gh-sr/cache':/data",
		fmt.Sprintf("-e 'API_BASE_URL=http://172.17.0.1:%d/'", DefaultPort),
		"-e 'STORAGE_DRIVER=filesystem'",
		"-e 'STORAGE_FILESYSTEM_PATH=/data/cache'",
		"-e 'DB_DRIVER=sqlite'",
		"-e 'DB_SQLITE_PATH=/data/cache-server.db'",
		"-e 'CACHE_CLEANUP_OLDER_THAN_DAYS=30'",
		"-e 'CACHE_MAX_SIZE_BYTES=1024'",
		"-e 'CACHE_FILESYSTEM_MAX_USAGE_PERCENT=95'",
		"-e 'MANAGEMENT_API_KEY=",
		"'ghcr.io/falcondev-oss/github-actions-cache-server:latest'",
	} {
		if !strings.Contains(runLine, want) {
			t.Errorf("docker run missing %q:\n%s", want, runLine)
		}
	}
}

func TestDeploy_pullFailureTolerated(t *testing.T) {
	t.Parallel()
	mock := &testutil.MockExecutor{RunFn: func(cmd string) (string, error) {
		switch {
		case strings.Contains(cmd, "docker inspect"):
			return "", nil
		case strings.Contains(cmd, "echo $HOME"):
			return "/root\n", nil
		case strings.Contains(cmd, "ip -4 -o addr show docker0"):
			return gwOutput, nil
		case strings.Contains(cmd, "docker pull"):
			return "", io.EOF
		default:
			return "", nil
		}
	}}
	if err := Ensure(io.Discard, newCacheHost(t, mock), Settings{Enabled: true}); err != nil {
		t.Fatalf("pull failure must not abort deploy: %v", err)
	}
	found := false
	for _, c := range mock.Calls {
		if strings.Contains(c, "docker run") {
			found = true
		}
	}
	if !found {
		t.Fatalf("no docker run after failed pull: %v", mock.Calls)
	}
}

func TestDeploy_bindFallbackWarns(t *testing.T) {
	t.Parallel()
	mock := &testutil.MockExecutor{RunFn: func(cmd string) (string, error) {
		switch {
		case strings.Contains(cmd, "docker inspect"):
			return "", nil
		case strings.Contains(cmd, "echo $HOME"):
			return "/root\n", nil
		default:
			return "", nil
		}
	}}
	var buf strings.Builder
	if err := Ensure(&buf, newCacheHost(t, mock), Settings{Enabled: true}); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if !strings.Contains(buf.String(), "0.0.0.0") || !strings.Contains(buf.String(), "warning") {
		t.Errorf("missing gateway must warn about 0.0.0.0, got: %s", buf.String())
	}
	found := false
	for _, c := range mock.Calls {
		if strings.Contains(c, fmt.Sprintf("-p 0.0.0.0:%d:%d", DefaultPort, ContainerPort)) {
			found = true
		}
	}
	if !found {
		t.Errorf("expected 0.0.0.0 bind fallback, calls: %v", mock.Calls)
	}
}

func TestEnsureManagementKey_generateAndReuse(t *testing.T) {
	t.Parallel()
	mock := &testutil.MockExecutor{}
	h := newCacheHost(t, mock)
	key, err := ensureManagementKey(h, "/root/.gh-sr/cache")
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	if len(key) != 64 {
		t.Fatalf("key should be 32-byte hex (64 chars), got %d: %q", len(key), key)
	}
	var stored string
	for _, c := range mock.Calls {
		if strings.Contains(c, "printf") && strings.Contains(c, "management-api-key") {
			stored = c
		}
	}
	if stored == "" || !strings.Contains(stored, key) {
		t.Fatalf("generated key not persisted: %v", mock.Calls)
	}
	if !strings.Contains(stored, "umask 077") {
		t.Errorf("key file must be written with umask 077: %q", stored)
	}

	// A second call on a host that already has the key file reuses it.
	mock2 := &testutil.MockExecutor{RunFn: func(cmd string) (string, error) {
		if strings.Contains(cmd, "test -f") && strings.Contains(cmd, "cat") {
			return "existingkey\n", nil
		}
		return "", nil
	}}
	reused, err := ensureManagementKey(newCacheHost(t, mock2), "/root/.gh-sr/cache")
	if err != nil || reused != "existingkey" {
		t.Fatalf("reuse: got %q err %v", reused, err)
	}
	for _, c := range mock2.Calls {
		if strings.Contains(c, "printf") {
			t.Errorf("existing key must not be overwritten: %q", c)
		}
	}
}

func TestPrune_keyMissing(t *testing.T) {
	t.Parallel()
	mock := &testutil.MockExecutor{RunFn: func(cmd string) (string, error) {
		if strings.Contains(cmd, "echo $HOME") {
			return "/root\n", nil
		}
		return "", nil
	}}
	var buf strings.Builder
	if err := Prune(&buf, newCacheHost(t, mock), Settings{Enabled: true}); err != nil {
		t.Fatalf("Prune without key: %v", err)
	}
	if !strings.Contains(buf.String(), "management API key") {
		t.Errorf("expected hint about missing key, got: %s", buf.String())
	}
	for _, c := range mock.Calls {
		if strings.Contains(c, "management-api/cache-entries") {
			t.Fatalf("must not call the API without a key: %q", c)
		}
	}
}

func TestPrune_apiFailureTolerated(t *testing.T) {
	t.Parallel()
	mock := &testutil.MockExecutor{RunFn: func(cmd string) (string, error) {
		switch {
		case strings.Contains(cmd, "echo $HOME"):
			return "/root\n", nil
		case strings.Contains(cmd, "curl"):
			return "", io.EOF
		default:
			return "", nil
		}
	}}
	var buf strings.Builder
	s := Settings{Enabled: true, ManagementAPIKey: "k1"}
	if err := Prune(&buf, newCacheHost(t, mock), s); err != nil {
		t.Fatalf("Prune API failure must be tolerated: %v", err)
	}
	if !strings.Contains(buf.String(), "warning") {
		t.Errorf("expected failure hint, got: %s", buf.String())
	}
}

func TestPrune_success(t *testing.T) {
	t.Parallel()
	mock := &testutil.MockExecutor{RunFn: func(cmd string) (string, error) {
		switch {
		case strings.Contains(cmd, "echo $HOME"):
			return "/root\n", nil
		case strings.Contains(cmd, "ip -4 -o addr show docker0"):
			return gwOutput, nil
		default:
			return "", nil
		}
	}}
	var buf strings.Builder
	s := Settings{Enabled: true, ManagementAPIKey: "k1"}
	if err := Prune(&buf, newCacheHost(t, mock), s); err != nil {
		t.Fatalf("Prune: %v", err)
	}
	for _, c := range mock.Calls {
		if strings.Contains(c, "curl") {
			if !strings.Contains(c, "X-Api-Key: k1") || !strings.Contains(c, "-X DELETE") ||
				!strings.Contains(c, fmt.Sprintf("'http://172.17.0.1:%d'/management-api/cache-entries/", DefaultPort)) {
				t.Errorf("unexpected prune request: %q", c)
			}
		}
	}
}

func TestRemove(t *testing.T) {
	t.Parallel()
	mock := &testutil.MockExecutor{RunFn: func(cmd string) (string, error) {
		if strings.Contains(cmd, "echo $HOME") {
			return "/root\n", nil
		}
		return "", nil
	}}
	if err := Remove(io.Discard, newCacheHost(t, mock), Settings{}, false); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if !contains(mock.Calls, "docker rm -f gh-sr-cache") {
		t.Fatalf("expected docker rm -f, calls: %v", mock.Calls)
	}
	for _, c := range mock.Calls {
		if strings.Contains(c, "rm -rf") {
			t.Fatalf("purgeData=false must keep storage: %q", c)
		}
	}

	mock2 := &testutil.MockExecutor{RunFn: func(cmd string) (string, error) {
		if strings.Contains(cmd, "echo $HOME") {
			return "/root\n", nil
		}
		return "", nil
	}}
	if err := Remove(io.Discard, newCacheHost(t, mock2), Settings{}, true); err != nil {
		t.Fatalf("Remove purge: %v", err)
	}
	if !contains(mock2.Calls, "rm -rf '/root/.gh-sr/cache'") {
		t.Fatalf("expected storage purge, calls: %v", mock2.Calls)
	}
}

// The generated probe script and the parser that reads its output must agree
// on the storage-path convention: the script splices the remote $HOME, the
// parser splices the home the probe reported. They share the rule through
// internal/hostsvc; this pins the two sides to the same result.
func TestInspectOneShotScript_splicesHome(t *testing.T) {
	t.Parallel()

	script := inspectOneShotScript(Settings{StoragePath: "$HOME/cache"})
	if !strings.Contains(script, "storage=$HOME'/cache'") {
		t.Errorf("script does not splice $HOME: %q", script)
	}

	abs := inspectOneShotScript(Settings{StoragePath: "/srv/cache"})
	if !strings.Contains(abs, "storage='/srv/cache'") {
		t.Errorf("script does not quote the absolute path: %q", abs)
	}
}

func TestInspect_reportsResolvedStoragePath(t *testing.T) {
	t.Parallel()

	mock := &testutil.MockExecutor{
		Output: oneShotOutput("running|ghcr.io/falcondev/cache:latest", "/root", gwOutput, "healthy", "4096"),
	}
	info, err := Inspect(newCacheHost(t, mock), Settings{Enabled: true, StoragePath: "$HOME/cache"})
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	if info.State != "running" {
		t.Errorf("state = %q, want running", info.State)
	}
	if info.Image != "ghcr.io/falcondev/cache:latest" {
		t.Errorf("image = %q", info.Image)
	}
	if info.StoragePath != "/root/cache" {
		t.Errorf("storage path = %q, want /root/cache", info.StoragePath)
	}
	if !info.Healthy {
		t.Error("healthy = false, want true")
	}
	if info.StorageBytes != 4096 {
		t.Errorf("storage bytes = %d, want 4096", info.StorageBytes)
	}
	if want := fmt.Sprintf("http://172.17.0.1:%d/", DefaultPort); info.URL != want {
		t.Errorf("url = %q, want %q", info.URL, want)
	}
}

func TestMeasureStorage(t *testing.T) {
	t.Parallel()
	mock := &testutil.MockExecutor{RunFn: func(cmd string) (string, error) {
		switch {
		case strings.Contains(cmd, "echo $HOME"):
			return "/root\n", nil
		case strings.Contains(cmd, "du -sb"):
			return "12345\n", nil
		default:
			return "", nil
		}
	}}
	path, n, err := MeasureStorage(newCacheHost(t, mock), Settings{})
	if err != nil || path != "/root/.gh-sr/cache" || n != 12345 {
		t.Fatalf("MeasureStorage: path=%q n=%d err=%v", path, n, err)
	}

	// Missing dir: du prints nothing → 0 bytes, no error.
	mock2 := &testutil.MockExecutor{RunFn: func(cmd string) (string, error) {
		if strings.Contains(cmd, "echo $HOME") {
			return "/root\n", nil
		}
		return "", nil
	}}
	path, n, err = MeasureStorage(newCacheHost(t, mock2), Settings{})
	if err != nil || n != 0 {
		t.Fatalf("missing dir: path=%q n=%d err=%v", path, n, err)
	}
}

func contains(calls []string, substr string) bool {
	for _, c := range calls {
		if strings.Contains(c, substr) {
			return true
		}
	}
	return false
}
