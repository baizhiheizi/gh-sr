package agent

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestParseConfig_RejectsPlaintextToken(t *testing.T) {
	yamlData := `
control_plane_url: https://x1.tailnet.ts.net
token: super-secret-plaintext
`
	_, err := ParseConfig([]byte(yamlData))
	if err == nil {
		t.Fatal("expected plaintext token in YAML to be rejected")
	}
	if !strings.Contains(err.Error(), "plaintext token") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestParseConfig_ValidationAndDefaults(t *testing.T) {
	t.Run("requires control_plane_url", func(t *testing.T) {
		t.Setenv(EnvVarAgentToken, "tok-123")
		_, err := ParseConfig([]byte("max_slots: 2\n"))
		if err == nil || !strings.Contains(err.Error(), "control_plane_url") {
			t.Fatalf("expected control_plane_url error, got: %v", err)
		}
	})

	t.Run("rejects invalid scheme", func(t *testing.T) {
		t.Setenv(EnvVarAgentToken, "tok-123")
		_, err := ParseConfig([]byte("control_plane_url: ftp://x1.local\n"))
		if err == nil || !strings.Contains(err.Error(), "http:// or https://") {
			t.Fatalf("expected scheme error, got: %v", err)
		}
	})

	t.Run("requires token_file or env var", func(t *testing.T) {
		t.Setenv(EnvVarAgentToken, "")
		_, err := ParseConfig([]byte("control_plane_url: https://x1.local\n"))
		if err == nil || !strings.Contains(err.Error(), "token_file") {
			t.Fatalf("expected missing token error, got: %v", err)
		}
	})

	t.Run("applies sensible defaults", func(t *testing.T) {
		t.Setenv(EnvVarAgentToken, "tok-env")
		cfg, err := ParseConfig([]byte("control_plane_url: https://x1.tailnet.ts.net/\n"))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.ControlPlaneURL != "https://x1.tailnet.ts.net" {
			t.Errorf("trailing slash not trimmed: %q", cfg.ControlPlaneURL)
		}
		if cfg.MaxSlots != 1 {
			t.Errorf("MaxSlots = %d, want 1", cfg.MaxSlots)
		}
		if cfg.PollIntervalSeconds != DefaultPollIntervalSeconds {
			t.Errorf("PollIntervalSeconds = %d, want %d", cfg.PollIntervalSeconds, DefaultPollIntervalSeconds)
		}
		if len(cfg.Labels) < 3 || cfg.Labels[0] != "self-hosted" {
			t.Errorf("Labels = %v, want default self-hosted labels", cfg.Labels)
		}
		if cfg.Slice != DefaultLinuxSlice {
			t.Errorf("Slice = %q, want %q", cfg.Slice, DefaultLinuxSlice)
		}
	})

	t.Run("example config parses cleanly", func(t *testing.T) {
		examplePath := filepath.Join("..", "..", "config", "agent.example.yml")
		cfg, err := LoadConfig(examplePath)
		if err != nil {
			t.Fatalf("LoadConfig(%s): %v", examplePath, err)
		}
		if cfg.MaxSlots != 4 || cfg.Slice != "ghsr.slice" || cfg.IOWeight != 50 {
			t.Errorf("unexpected example config values: %+v", cfg)
		}
	})
}

func TestResolveToken_PermissionsAndEnv(t *testing.T) {
	t.Run("env var takes precedence", func(t *testing.T) {
		t.Setenv(EnvVarAgentToken, "  env-secret-token\n")
		cfg := &Config{ControlPlaneURL: "https://x1.local", OS: "linux"}
		tok, err := cfg.ResolveToken()
		if err != nil {
			t.Fatalf("ResolveToken: %v", err)
		}
		if tok != "env-secret-token" {
			t.Errorf("got %q, want env-secret-token", tok)
		}
	})

	t.Run("accepts 0600 token_file", func(t *testing.T) {
		t.Setenv(EnvVarAgentToken, "")
		tokPath := filepath.Join(t.TempDir(), "agent.token")
		if err := os.WriteFile(tokPath, []byte("file-token-xyz\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg := &Config{ControlPlaneURL: "https://x1.local", TokenFile: tokPath, OS: runtime.GOOS}
		tok, err := cfg.ResolveToken()
		if err != nil {
			t.Fatalf("ResolveToken: %v", err)
		}
		if tok != "file-token-xyz" {
			t.Errorf("got %q, want file-token-xyz", tok)
		}
	})

	if runtime.GOOS != "windows" {
		t.Run("rejects 0644 token_file on Unix", func(t *testing.T) {
			t.Setenv(EnvVarAgentToken, "")
			tokPath := filepath.Join(t.TempDir(), "agent.token")
			if err := os.WriteFile(tokPath, []byte("file-token-xyz\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			cfg := &Config{ControlPlaneURL: "https://x1.local", TokenFile: tokPath, OS: "linux"}
			_, err := cfg.ResolveToken()
			if err == nil || !strings.Contains(err.Error(), "chmod 600") {
				t.Fatalf("expected 0600 permission error, got: %v", err)
			}
		})
	}

	t.Run("rejects empty token_file", func(t *testing.T) {
		t.Setenv(EnvVarAgentToken, "")
		tokPath := filepath.Join(t.TempDir(), "agent.token")
		if err := os.WriteFile(tokPath, []byte("   \n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg := &Config{ControlPlaneURL: "https://x1.local", TokenFile: tokPath, OS: runtime.GOOS}
		if _, err := cfg.ResolveToken(); err == nil {
			t.Fatal("expected error on empty token file")
		}
	})
}

func TestWireOSArchAndDefaultLabels(t *testing.T) {
	if got := WireOS("darwin"); got != "macos" {
		t.Errorf("WireOS(darwin) = %q, want macos", got)
	}
	if got := WireOS("linux"); got != "linux" {
		t.Errorf("WireOS(linux) = %q, want linux", got)
	}
	if got := WireOS("windows"); got != "windows" {
		t.Errorf("WireOS(windows) = %q, want windows", got)
	}
	if got := WireArch("amd64"); got != "x64" {
		t.Errorf("WireArch(amd64) = %q, want x64", got)
	}
	if got := WireArch("arm64"); got != "arm64" {
		t.Errorf("WireArch(arm64) = %q, want arm64", got)
	}

	gotLabels := DefaultLabels("darwin", "arm64")
	want := "self-hosted,macOS,ARM64"
	if strings.Join(gotLabels, ",") != want {
		t.Errorf("DefaultLabels(darwin, arm64) = %v, want %s", gotLabels, want)
	}
}

func TestBuildSlotEnv_IsolatesCachesAndStripsSecrets(t *testing.T) {
	tmp := t.TempDir()
	workRoot := filepath.Join(tmp, "agent")
	toolCache := filepath.Join(tmp, "toolcache")
	homeDir := filepath.Join(tmp, "home")

	slot1 := PathsForSlot(workRoot, 1)
	slot2 := PathsForSlot(workRoot, 2)

	baseEnv := []string{
		"PATH=/usr/bin:/bin",
		"HOME=" + homeDir,
		EnvVarAgentToken + "=SUPER_SECRET_AGENT_TOKEN",
		"INTERNAL_API_TOKEN=SUPER_SECRET_INTERNAL",
		"GH_TOKEN=ghp_should_not_leak",
	}

	env1 := envSliceToMap(BuildSlotEnv(baseEnv, "linux", homeDir, slot1, toolCache,
		map[string]string{"STATIC_FLAG": "from-cfg", "OVERRIDE_ME": "cfg"},
		map[string]string{"OVERRIDE_ME": "lease", EnvVarAgentToken: "injected-secret"},
	))
	env2 := envSliceToMap(BuildSlotEnv(baseEnv, "linux", homeDir, slot2, toolCache, nil, nil))

	// Secrets must NEVER leak to CI jobs.
	for _, secretKey := range []string{EnvVarAgentToken, "INTERNAL_API_TOKEN", "GH_TOKEN"} {
		if _, leaked := env1[secretKey]; leaked {
			t.Errorf("secret %s leaked into slot env!", secretKey)
		}
	}

	// Concurrency-unsafe caches MUST be isolated per slot.
	for _, key := range []string{"GOCACHE", "PIP_CACHE_DIR", "CARGO_TARGET_DIR", "BUNDLE_PATH"} {
		if env1[key] == "" || env2[key] == "" {
			t.Errorf("slot cache %s must be set (slot1=%q slot2=%q)", key, env1[key], env2[key])
		}
		if env1[key] == env2[key] {
			t.Errorf("slot cache %s must differ across slots (both=%q)", key, env1[key])
		}
	}

	// Concurrency-safe host caches MUST be shared across slots.
	for _, key := range []string{"RUNNER_TOOL_CACHE", "PUB_CACHE", "GRADLE_USER_HOME", "npm_config_cache"} {
		if env1[key] == "" {
			t.Errorf("shared cache %s is empty", key)
		}
		if env1[key] != env2[key] {
			t.Errorf("shared cache %s should match across slots (%q vs %q)", key, env1[key], env2[key])
		}
	}
	if env1["RUNNER_TOOL_CACHE"] != toolCache {
		t.Errorf("RUNNER_TOOL_CACHE = %q, want %q", env1["RUNNER_TOOL_CACHE"], toolCache)
	}

	// Hooks wired on Linux.
	if !strings.HasSuffix(env1["ACTIONS_RUNNER_HOOK_JOB_COMPLETED"], "job-completed.sh") {
		t.Errorf("ACTIONS_RUNNER_HOOK_JOB_COMPLETED = %q", env1["ACTIONS_RUNNER_HOOK_JOB_COMPLETED"])
	}

	// Precedence: lease env overrides cfg env.
	if env1["STATIC_FLAG"] != "from-cfg" {
		t.Errorf("STATIC_FLAG = %q, want from-cfg", env1["STATIC_FLAG"])
	}
	if env1["OVERRIDE_ME"] != "lease" {
		t.Errorf("OVERRIDE_ME = %q, want lease", env1["OVERRIDE_ME"])
	}

	// Windows omits POSIX hook env vars.
	winEnv := envSliceToMap(BuildSlotEnv([]string{"LOCALAPPDATA=C:\\Users\\ally\\AppData\\Local"}, "windows", `C:\Users\ally`, slot1, toolCache, nil, nil))
	if _, ok := winEnv["ACTIONS_RUNNER_HOOK_JOB_COMPLETED"]; ok {
		t.Errorf("Windows slot env must not wire POSIX job-completed.sh hook")
	}
	if winEnv["CARGO_TARGET_DIR"] != slot1.CargoTargetDir {
		t.Errorf("Windows CARGO_TARGET_DIR = %q, want %q", winEnv["CARGO_TARGET_DIR"], slot1.CargoTargetDir)
	}
}

func envSliceToMap(env []string) map[string]string {
	m := make(map[string]string, len(env))
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			m[k] = v
		}
	}
	return m
}
