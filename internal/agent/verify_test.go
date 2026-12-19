package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
)

func TestVerifyConfig_DefaultsAndValidation(t *testing.T) {
	t.Run("defaults disabled with safe Unix work_dir and 64KB cap", func(t *testing.T) {
		t.Setenv(EnvVarAgentToken, "tok-123")
		cfg, err := ParseConfig([]byte("control_plane_url: https://x1.tailnet.ts.net\n"))
		if err != nil {
			t.Fatalf("ParseConfig: %v", err)
		}
		if cfg.Verify.Enabled {
			t.Errorf("Verify.Enabled = true, want false by default (opt-in)")
		}
		if cfg.Verify.MaxOutputBytes != DefaultVerifyMaxOutputBytes {
			t.Errorf("Verify.MaxOutputBytes = %d, want %d", cfg.Verify.MaxOutputBytes, DefaultVerifyMaxOutputBytes)
		}
		if runtime.GOOS == "windows" {
			if cfg.Verify.WorkDir != DefaultVerifyWindowsWorkDir {
				t.Errorf("Verify.WorkDir = %q, want %q", cfg.Verify.WorkDir, DefaultVerifyWindowsWorkDir)
			}
		} else {
			wantDir := filepath.Join(cfg.WorkRoot, "verify")
			if cfg.Verify.WorkDir != wantDir {
				t.Errorf("Verify.WorkDir = %q, want %q", cfg.Verify.WorkDir, wantDir)
			}
		}
		gotPresets := cfg.Verify.SupportedPresets()
		wantPresets := []string{"check", "build", "test"}
		if !slices.Equal(gotPresets, wantPresets) {
			t.Errorf("SupportedPresets() = %v, want %v", gotPresets, wantPresets)
		}
	})

	t.Run("Windows defaults to short C:\\ry-verify\\agent path and bin\\ci.ps1", func(t *testing.T) {
		cfg := &Config{
			ControlPlaneURL: "https://x1.tailnet.ts.net",
			TokenFile:       "token.txt",
			OS:              "windows",
			Arch:            "amd64",
		}
		if err := cfg.ApplyDefaults(); err != nil {
			t.Fatalf("ApplyDefaults: %v", err)
		}
		if err := cfg.Validate(); err != nil {
			t.Fatalf("Validate: %v", err)
		}
		if cfg.Verify.WorkDir != DefaultVerifyWindowsWorkDir {
			t.Errorf("Windows Verify.WorkDir = %q, want %q", cfg.Verify.WorkDir, DefaultVerifyWindowsWorkDir)
		}
		argv := cfg.Verify.Presets["test"]
		if len(argv) == 0 || argv[0] != "powershell.exe" || argv[len(argv)-1] != `bin\ci.ps1` {
			t.Errorf("Windows default test preset = %v, want powershell.exe ... bin\\ci.ps1", argv)
		}
	})

	t.Run("rejects max_output_bytes above 64KB", func(t *testing.T) {
		t.Setenv(EnvVarAgentToken, "tok-123")
		_, err := ParseConfig([]byte(`
control_plane_url: https://x1.tailnet.ts.net
verify:
  enabled: true
  max_output_bytes: 131072
`))
		if err == nil || !strings.Contains(err.Error(), "verify.max_output_bytes") {
			t.Fatalf("expected max_output_bytes error, got: %v", err)
		}
	})

	t.Run("rejects unsafe preset name and traversal command", func(t *testing.T) {
		t.Setenv(EnvVarAgentToken, "tok-123")
		_, err := ParseConfig([]byte(`
control_plane_url: https://x1.tailnet.ts.net
verify:
  enabled: true
  presets:
    "bad;name": ["./bin/ci"]
`))
		if err == nil || !strings.Contains(err.Error(), "invalid preset name") {
			t.Fatalf("expected invalid preset name error, got: %v", err)
		}

		_, err = ParseConfig([]byte(`
control_plane_url: https://x1.tailnet.ts.net
verify:
  enabled: true
  presets:
    test: ["../../bin/evil"]
`))
		if err == nil || !strings.Contains(err.Error(), "path traversal") {
			t.Fatalf("expected path traversal error, got: %v", err)
		}
	})
}

func TestValidateRepoNameAndBaseRef(t *testing.T) {
	validNames := []string{"reticle", "ohmyxin", "gh-sr", "repo_1.0", "A-Z_0.9"}
	for _, name := range validNames {
		if err := ValidateRepoName(name); err != nil {
			t.Errorf("ValidateRepoName(%q) unexpected error: %v", name, err)
		}
	}

	invalidNames := []string{
		"", ".", "..", ".tmp", ".git", ".hidden", "../reticle", "reticle/../other", "owner/repo",
		`owner\repo`, "repo..name", "repo;rm", "repo name", "/etc/passwd",
	}
	for _, name := range invalidNames {
		if err := ValidateRepoName(name); err == nil {
			t.Errorf("ValidateRepoName(%q) succeeded, expected rejection", name)
		}
	}

	validRefs := []string{"", "HEAD", "refs/heads/main", "v1.2.3", "feature/foo_bar"}
	for _, ref := range validRefs {
		got, err := ValidateBaseRef(ref)
		if err != nil {
			t.Errorf("ValidateBaseRef(%q) unexpected error: %v", ref, err)
		}
		if ref == "" && got != "HEAD" {
			t.Errorf("ValidateBaseRef(\"\") = %q, want HEAD", got)
		}
	}

	invalidRefs := []string{"--upload-pack=evil", "-n", "main..evil", "refs/heads/a b", "main;id"}
	for _, ref := range invalidRefs {
		if _, err := ValidateBaseRef(ref); err == nil {
			t.Errorf("ValidateBaseRef(%q) succeeded, expected rejection", ref)
		}
	}
}

func TestBuildVerifyEnv_StripsSecretsAndForcesMacOSNoSigning(t *testing.T) {
	placeholder := "test-fixture-value"
	envKV := func(k string) string { return k + "=" + placeholder }

	baseEnv := []string{
		"PATH=/usr/bin:/bin",
		"HOME=/Users/builder",
		envKV("GITHUB_TOKEN"),
		envKV("GH_TOKEN"),
		envKV("GH_SR_AGENT_TOKEN"),
		envKV("INTERNAL_API_TOKEN"),
		envKV("RAILYARD_SECRET"),
		envKV("RAILYARD_INTERNAL_TOKEN"),
		"APPLE_ID=dev@example.com",
		"APPLE_TEAM_ID=ABCDE12345",
		envKV("APPLE_APP_SPECIFIC_PASSWORD"),
		envKV("KEYCHAIN_PASSWORD"),
		"NOTARY_PROFILE=prod-notary",
		envKV("MATCH_PASSWORD"),
		"FASTLANE_USER=fastlane@example.com",
		"CODE_SIGNING_ALLOWED=YES",
		"CODE_SIGNING_REQUIRED=YES",
		"EXPANDED_CODE_SIGN_IDENTITY=Apple Distribution: Acme",
		"SAFE_VAR=keep-me",
	}
	cfgEnv := map[string]string{
		"CARGO_NET_RETRY":             "5",
		"APPLE_INJECTED":              "must-not-leak",
		"RAILYARD_INJECTED":           "must-not-leak",
		"GITHUB_TOKEN":                "must-not-leak",
		"CODE_SIGNING_ALLOWED":        "YES",
		"CODE_SIGNING_REQUIRED":       "YES",
		"EXPANDED_CODE_SIGN_IDENTITY": "Developer ID Application",
	}

	macEnv := envSliceToMap(BuildVerifyEnv(baseEnv, "darwin", "/Users/builder", "/Users/builder/toolcache", "test", cfgEnv))

	for _, forbidden := range []string{
		"GITHUB_TOKEN", "GH_TOKEN", "GH_SR_AGENT_TOKEN", "INTERNAL_API_TOKEN",
		"RAILYARD_SECRET", "RAILYARD_INTERNAL_TOKEN", "RAILYARD_INJECTED",
		"APPLE_ID", "APPLE_TEAM_ID", "APPLE_APP_SPECIFIC_PASSWORD", "APPLE_INJECTED",
		"KEYCHAIN_PASSWORD", "NOTARY_PROFILE", "MATCH_PASSWORD", "FASTLANE_USER",
	} {
		if _, leaked := macEnv[forbidden]; leaked {
			t.Errorf("sensitive env %s leaked into macOS verify env!", forbidden)
		}
	}

	if macEnv["CODE_SIGNING_ALLOWED"] != "NO" {
		t.Errorf("CODE_SIGNING_ALLOWED = %q, want NO", macEnv["CODE_SIGNING_ALLOWED"])
	}
	if macEnv["CODE_SIGNING_REQUIRED"] != "NO" {
		t.Errorf("CODE_SIGNING_REQUIRED = %q, want NO", macEnv["CODE_SIGNING_REQUIRED"])
	}
	if v, ok := macEnv["EXPANDED_CODE_SIGN_IDENTITY"]; !ok || v != "" {
		t.Errorf("EXPANDED_CODE_SIGN_IDENTITY = %q (present=%v), want empty string", v, ok)
	}
	if macEnv["CARGO_PROFILE_DEV_DEBUG"] != "0" {
		t.Errorf("CARGO_PROFILE_DEV_DEBUG = %q, want 0", macEnv["CARGO_PROFILE_DEV_DEBUG"])
	}
	if macEnv["CARGO_PROFILE_TEST_DEBUG"] != "0" {
		t.Errorf("CARGO_PROFILE_TEST_DEBUG = %q, want 0", macEnv["CARGO_PROFILE_TEST_DEBUG"])
	}
	if macEnv["SAFE_VAR"] != "keep-me" || macEnv["CARGO_NET_RETRY"] != "5" {
		t.Errorf("safe env vars missing: SAFE_VAR=%q CARGO_NET_RETRY=%q", macEnv["SAFE_VAR"], macEnv["CARGO_NET_RETRY"])
	}
	if macEnv["VERIFY_PRESET"] != "test" {
		t.Errorf("VERIFY_PRESET = %q, want test", macEnv["VERIFY_PRESET"])
	}
	if _, hasTarget := macEnv["CARGO_TARGET_DIR"]; hasTarget {
		t.Errorf("CARGO_TARGET_DIR should not be forced in verify env so repo target/ cache is reused")
	}

	// Verify Linux also strips all signing/token secrets without injecting macOS-only debug vars.
	linuxEnv := envSliceToMap(BuildVerifyEnv(baseEnv, "linux", "/home/builder", "/home/builder/toolcache", "check", cfgEnv))
	for _, forbidden := range []string{"APPLE_ID", "KEYCHAIN_PASSWORD", "NOTARY_PROFILE", "FASTLANE_USER", "GITHUB_TOKEN", "RAILYARD_SECRET"} {
		if _, leaked := linuxEnv[forbidden]; leaked {
			t.Errorf("sensitive env %s leaked into Linux verify env!", forbidden)
		}
	}
}

func TestTailBuffer_CapsAt64KBAndPreservesValidUTF8(t *testing.T) {
	t.Run("truncates large ASCII stream to last 64KB", func(t *testing.T) {
		tb := newTailBuffer(DefaultVerifyMaxOutputBytes)
		chunk := strings.Repeat("a", 4096)
		for range 40 {
			_, _ = tb.Write([]byte(chunk))
		}
		sentinel := "FINAL-SENTINEL-LINE\n"
		_, _ = tb.Write([]byte(sentinel))

		got := tb.String()
		if len(got) != DefaultVerifyMaxOutputBytes {
			t.Fatalf("len(got) = %d, want %d", len(got), DefaultVerifyMaxOutputBytes)
		}
		if !strings.HasSuffix(got, sentinel) {
			t.Errorf("output tail missing sentinel suffix")
		}
		if !utf8.ValidString(got) {
			t.Errorf("output tail is not valid UTF-8")
		}
	})

	t.Run("handles multi-byte UTF-8 runes straddling ring boundary cleanly", func(t *testing.T) {
		// 3-byte Chinese runes ("中") + 4-byte emoji ("🚀") crossing a 64-byte ring boundary.
		tb := newTailBuffer(64)
		payload := strings.Repeat("中文🚀", 30) // 30 * 10 = 300 bytes
		_, _ = tb.Write([]byte(payload))

		got := tb.String()
		if len(got) > 64 {
			t.Fatalf("len(got) = %d, exceeds cap 64", len(got))
		}
		if !utf8.ValidString(got) {
			t.Fatalf("output tail is not valid UTF-8: %x", []byte(got))
		}
		if strings.ContainsRune(got, utf8.RuneError) {
			t.Errorf("expected clean rune-boundary trim without replacement char, got %q", got)
		}
		if !strings.HasSuffix(got, "中文🚀") {
			t.Errorf("tail lost final UTF-8 runes: %q", got)
		}
	})

	t.Run("sanitizes invalid binary bytes without exceeding maxBytes", func(t *testing.T) {
		tb := newTailBuffer(32)
		raw := append(bytes.Repeat([]byte{0xff, 0xfe}, 20), []byte("ok")...)
		_, _ = tb.Write(raw)

		got := tb.String()
		if len(got) > 32 {
			t.Fatalf("len(got) = %d, exceeds cap 32", len(got))
		}
		if !utf8.ValidString(got) {
			t.Fatalf("invalid UTF-8 returned from tailBuffer")
		}
		if !strings.HasSuffix(got, "ok") {
			t.Errorf("tail = %q, want suffix ok", got)
		}
	})

	t.Run("concurrent writers are race-free", func(t *testing.T) {
		tb := newTailBuffer(1024)
		var wg sync.WaitGroup
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for range 200 {
					_, _ = tb.Write([]byte("line-日志-🚀\n"))
				}
			}()
		}
		wg.Wait()
		got := tb.String()
		if len(got) > 1024 || !utf8.ValidString(got) {
			t.Fatalf("invalid tail after concurrent writes: len=%d valid=%v", len(got), utf8.ValidString(got))
		}
	})
}

func TestResolveVerifyCommand_AllowlistAndCargoFallback(t *testing.T) {
	t.Run("rejects preset outside allowlist", func(t *testing.T) {
		cfg := VerifyConfig{
			Presets: map[string][]string{"test": {"./bin/ci"}},
		}
		if _, err := resolveVerifyCommand("linux", t.TempDir(), "sh -c whoami", cfg); err == nil {
			t.Fatal("expected unknown preset to be rejected")
		}
	})

	t.Run("default preset falls back to cargo when ./bin/ci absent and Cargo.toml present", func(t *testing.T) {
		repoDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(repoDir, "Cargo.toml"), []byte("[package]\nname = \"demo\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg := VerifyConfig{
			Presets:        DefaultVerifyPresets("linux"),
			defaultPresets: true,
		}
		argv, err := resolveVerifyCommand("linux", repoDir, "check", cfg)
		if err != nil {
			t.Fatalf("resolveVerifyCommand: %v", err)
		}
		if !slices.Equal(argv, []string{"cargo", "check"}) {
			t.Errorf("argv = %v, want [cargo check]", argv)
		}
	})

	t.Run("default preset prefers ./bin/ci over Cargo.toml", func(t *testing.T) {
		repoDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(repoDir, "Cargo.toml"), []byte("[package]\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(repoDir, "bin"), 0o755); err != nil {
			t.Fatal(err)
		}
		ciPath := filepath.Join(repoDir, "bin", "ci")
		if err := os.WriteFile(ciPath, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		cfg := VerifyConfig{
			Presets:        DefaultVerifyPresets("linux"),
			defaultPresets: true,
		}
		argv, err := resolveVerifyCommand("linux", repoDir, "test", cfg)
		if err != nil {
			t.Fatalf("resolveVerifyCommand: %v", err)
		}
		if !slices.Equal(argv, []string{ciPath}) {
			t.Errorf("argv = %v, want [%s]", argv, ciPath)
		}
	})
}

func TestDownloadVerificationBundle_SecurityAndSizeCap(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer node-tok" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/nodes/api/v1/verifications/1/bundle":
			_, _ = w.Write([]byte("bundle-bytes-ok"))
		case "/nodes/api/v1/verifications/2/bundle":
			_, _ = w.Write(bytes.Repeat([]byte("X"), 2048))
		case "/nodes/api/v1/verifications/3/redirect":
			http.Redirect(w, r, "https://evil.example.com/steal-token", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := NewClient(srv.URL, "node-tok", "test", srv.Client())
	client.MaxBundleBytes = 1024
	tmpDir := t.TempDir()

	t.Run("downloads relative bundle_url to temp file", func(t *testing.T) {
		p, err := client.DownloadVerificationBundle(context.Background(), "/nodes/api/v1/verifications/1/bundle", tmpDir)
		if err != nil {
			t.Fatalf("DownloadVerificationBundle: %v", err)
		}
		defer os.Remove(p)
		data, err := os.ReadFile(p)
		if err != nil || string(data) != "bundle-bytes-ok" {
			t.Fatalf("downloaded content = %q err=%v", data, err)
		}
	})

	t.Run("rejects bundle exceeding size cap and cleans up temp file", func(t *testing.T) {
		capDir := t.TempDir()
		_, err := client.DownloadVerificationBundle(context.Background(), "/nodes/api/v1/verifications/2/bundle", capDir)
		if err == nil || !strings.Contains(err.Error(), "exceeds maximum allowed") {
			t.Fatalf("expected size cap error, got: %v", err)
		}
		entries, _ := os.ReadDir(capDir)
		if len(entries) != 0 {
			t.Errorf("temp file left behind after size-cap rejection: %v", entries)
		}
	})

	t.Run("rejects cross-origin bundle_url and cross-origin redirects", func(t *testing.T) {
		if _, err := client.DownloadVerificationBundle(context.Background(), "https://evil.example.com/bundle", tmpDir); err == nil || !strings.Contains(err.Error(), "outside control_plane_url origin") {
			t.Fatalf("expected cross-origin rejection, got: %v", err)
		}
		if _, err := client.DownloadVerificationBundle(context.Background(), "/nodes/api/v1/verifications/3/redirect", tmpDir); err == nil || !strings.Contains(err.Error(), "cross-origin redirect") {
			t.Fatalf("expected cross-origin redirect rejection, got: %v", err)
		}
	})
}

// makeTestGitBundle creates a real local git repository with an initial commit
// containing `.gitignore`, `hello.txt`, and `bin/ci`, exports a git bundle of
// HEAD, and returns the bundle bytes plus a valid unified diff patch that
// modifies `hello.txt`.
func makeTestGitBundle(t *testing.T, ciScript string) (bundleBytes []byte, diffPatch string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not found in PATH")
	}

	srcDir := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = srcDir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
		return string(out)
	}

	run("init", "--quiet")
	if err := os.WriteFile(filepath.Join(srcDir, ".gitignore"), []byte("target/\n.dart_tool/\n.nsh/\nnode_modules/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "hello.txt"), []byte("version=base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(srcDir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "bin", "ci"), []byte(ciScript), 0o755); err != nil {
		t.Fatal(err)
	}
	run("add", ".")
	run("commit", "-m", "initial commit", "--quiet")

	bundlePath := filepath.Join(t.TempDir(), "repo.bundle")
	run("bundle", "create", bundlePath, "HEAD")

	var err error
	bundleBytes, err = os.ReadFile(bundlePath)
	if err != nil {
		t.Fatal(err)
	}

	// Produce a real tracked modification patch against HEAD.
	if err := os.WriteFile(filepath.Join(srcDir, "hello.txt"), []byte("version=patched-by-verify\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	diffPatch = run("diff")
	return bundleBytes, diffPatch
}

func TestAgent_EndToEndRemoteVerifyBundleDiffCacheAndCleanup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX ./bin/ci E2E test runs on Unix")
	}

	ciScript := `#!/bin/sh
set -e
echo "HELLO=$(cat hello.txt)"
echo "PRESET=$VERIFY_PRESET"
echo "LEAK_TOKEN=${GH_SR_AGENT_TOKEN:-none}"
echo "LEAK_GH=${GITHUB_TOKEN:-none}"
echo "LEAK_APPLE=${APPLE_ID:-none}"
echo "LEAK_RY=${RAILYARD_SECRET:-none}"
echo "CACHE_TARGET=$(cat target/cached.rlib)"
echo "CACHE_DART=$(cat .dart_tool/package_config.json)"
echo "CACHE_NSH=$(cat .nsh/state)"
echo "CACHE_NODE=$(cat node_modules/pkg/index.js)"
if [ -f stray-untracked.tmp ]; then
  echo "ERROR: stray untracked file survived!" >&2
  exit 2
fi
`
	bundleBytes, diffPatch := makeTestGitBundle(t, ciScript)

	tmp := t.TempDir()
	verifyWorkDir := filepath.Join(tmp, "verify")
	if err := os.MkdirAll(verifyWorkDir, 0o755); err != nil {
		t.Fatal(err)
	}
	repoDir := filepath.Join(verifyWorkDir, "reticle")

	// Simulate an already-initialized agent-managed checkout with warm ignored
	// build caches AND a stray untracked file to prove incremental cache
	// preservation + non-ignored cleanup.
	if err := ensureManagedVerifyRepo(context.Background(), repoDir, os.Environ(), nil); err != nil {
		t.Fatalf("ensureManagedVerifyRepo: %v", err)
	}
	cacheFiles := map[string]string{
		filepath.Join(repoDir, "target", "cached.rlib"):             "rust-cache-ok",
		filepath.Join(repoDir, ".dart_tool", "package_config.json"): "dart-cache-ok",
		filepath.Join(repoDir, ".nsh", "state"):                     "nsh-cache-ok",
		filepath.Join(repoDir, "node_modules", "pkg", "index.js"):   "node-cache-ok",
		filepath.Join(repoDir, "stray-untracked.tmp"):               "should-be-cleaned",
	}
	for p, content := range cacheFiles {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	var (
		mu             sync.Mutex
		verifyLeaseReq *VerificationLeaseRequest
		verifyIssued   bool
		verifyUpdates  []VerificationUpdateRequest
		doneCh         = make(chan struct{})
		doneOnce       sync.Once
	)

	cpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-verify-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/nodes/api/v1/heartbeats":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(HeartbeatResponse{
				NodeID:              9,
				Status:              "online",
				PollIntervalSeconds: 1,
			})

		case r.Method == http.MethodPost && r.URL.Path == "/nodes/api/v1/leases":
			// No CI jobs queued -> 204 allows verification polling.
			w.WriteHeader(http.StatusNoContent)

		case r.Method == http.MethodPost && r.URL.Path == "/nodes/api/v1/verifications/lease":
			var req VerificationLeaseRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			mu.Lock()
			if verifyLeaseReq == nil {
				copied := req
				verifyLeaseReq = &copied
			}
			if verifyIssued {
				mu.Unlock()
				w.WriteHeader(http.StatusNoContent)
				return
			}
			verifyIssued = true
			mu.Unlock()

			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(VerificationLease{
				VerificationID: 12,
				RepoKey:        "baizhiheizi/reticle",
				RepoName:       "reticle",
				Preset:         "test",
				BaseRef:        "HEAD",
				BundleURL:      "/nodes/api/v1/verifications/12/bundle",
				DiffPatch:      diffPatch,
				TimeoutSeconds: 60,
			})

		case r.Method == http.MethodGet && r.URL.Path == "/nodes/api/v1/verifications/12/bundle":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(bundleBytes)

		case r.Method == http.MethodPatch && r.URL.Path == "/nodes/api/v1/verifications/12":
			var upd VerificationUpdateRequest
			if err := json.NewDecoder(r.Body).Decode(&upd); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			mu.Lock()
			verifyUpdates = append(verifyUpdates, upd)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(VerificationUpdateResponse{
				VerificationID: 12,
				Status:         upd.Status,
			})
			if upd.Status != "running" {
				doneOnce.Do(func() { close(doneCh) })
			}

		default:
			http.NotFound(w, r)
		}
	}))
	defer cpSrv.Close()

	// Populate sensitive host env vars to prove none leak to ./bin/ci.
	t.Setenv(EnvVarAgentToken, "test-verify-token")
	t.Setenv("GITHUB_TOKEN", "dummy-gh-val")
	t.Setenv("APPLE_ID", "apple-fixture@example.com")
	t.Setenv("RAILYARD_SECRET", "dummy-ry-val")

	cfg := &Config{
		ControlPlaneURL:     cpSrv.URL,
		MaxSlots:            2,
		PollIntervalSeconds: 1,
		WorkRoot:            filepath.Join(tmp, "agent"),
		RunnerCacheDir:      filepath.Join(tmp, "runner-cache"),
		ToolCacheDir:        filepath.Join(tmp, "toolcache"),
		OS:                  runtime.GOOS,
		Arch:                runtime.GOARCH,
		Verify: VerifyConfig{
			Enabled:        true,
			WorkDir:        verifyWorkDir,
			MaxOutputBytes: DefaultVerifyMaxOutputBytes,
		},
	}
	if err := cfg.ApplyDefaults(); err != nil {
		t.Fatal(err)
	}

	client := NewClient(cfg.ControlPlaneURL, "test-verify-token", "1.0.0-test", cpSrv.Client())
	ag, err := New(Options{
		Config:       cfg,
		Client:       client,
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		AgentVersion: "1.0.0-test",
		BaseBackoff:  10 * time.Millisecond,
		MaxBackoff:   50 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- ag.Run(ctx) }()

	select {
	case <-doneCh:
		cancel()
	case <-time.After(15 * time.Second):
		cancel()
		t.Fatal("timed out waiting for remote verification completion")
	}
	if err := <-runDone; err != nil {
		t.Fatalf("ag.Run: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if verifyLeaseReq == nil {
		t.Fatal("expected verification lease request")
	}
	if verifyLeaseReq.AvailableSlots != 2 || !slices.Equal(verifyLeaseReq.SupportedPresets, []string{"check", "build", "test"}) {
		t.Errorf("unexpected verification lease request: %+v", *verifyLeaseReq)
	}

	if len(verifyUpdates) != 2 {
		t.Fatalf("expected 2 verification updates (running, completed), got %d: %+v", len(verifyUpdates), verifyUpdates)
	}
	if verifyUpdates[0].Status != "running" || verifyUpdates[0].Error != nil {
		t.Errorf("first update = %+v, want status=running error=nil", verifyUpdates[0])
	}
	final := verifyUpdates[1]
	if final.Status != "completed" || final.ExitCode == nil || *final.ExitCode != 0 || final.Error != nil {
		t.Fatalf("final update unexpected: status=%q exit=%v err=%v tail=%q",
			final.Status, final.ExitCode, final.Error, ptrStr(final.OutputTail))
	}
	if final.DurationSeconds == nil || *final.DurationSeconds < 0 {
		t.Errorf("duration_seconds = %v, want >= 0", final.DurationSeconds)
	}

	tail := ptrStr(final.OutputTail)
	for _, want := range []string{
		"HELLO=version=patched-by-verify",
		"PRESET=test",
		"LEAK_TOKEN=none",
		"LEAK_GH=none",
		"LEAK_APPLE=none",
		"LEAK_RY=none",
		"CACHE_TARGET=rust-cache-ok",
		"CACHE_DART=dart-cache-ok",
		"CACHE_NSH=nsh-cache-ok",
		"CACHE_NODE=node-cache-ok",
	} {
		if !strings.Contains(tail, want) {
			t.Errorf("output_tail missing %q:\n%s", want, tail)
		}
	}

	// Verify temporary bundle and patch files were cleaned up post-run.
	tmpEntries, _ := os.ReadDir(filepath.Join(verifyWorkDir, ".tmp"))
	if len(tmpEntries) != 0 {
		t.Errorf("temp verify files leaked in .tmp: %v", tmpEntries)
	}
}

func TestVerificationRunner_TimeoutAndRejections(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX timeout script test runs on Unix")
	}

	bundleBytes, _ := makeTestGitBundle(t, "#!/bin/sh\necho 'starting slow build'\nsleep 30\n")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/nodes/api/v1/verifications/77/bundle" {
			_, _ = w.Write(bundleBytes)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	cfg := &Config{
		ControlPlaneURL: srv.URL,
		OS:              runtime.GOOS,
		Arch:            runtime.GOARCH,
		Verify: VerifyConfig{
			Enabled:        true,
			WorkDir:        filepath.Join(t.TempDir(), "verify"),
			MaxOutputBytes: DefaultVerifyMaxOutputBytes,
		},
	}
	_ = cfg.ApplyDefaults()

	client := NewClient(srv.URL, "tok", "test", srv.Client())
	runner := NewVerificationRunner(cfg, client, slog.New(slog.NewTextHandler(io.Discard, nil)))

	t.Run("enforces timeout_seconds and terminates child process tree", func(t *testing.T) {
		start := time.Now()
		res := runner.ExecuteVerification(context.Background(), 1, &VerificationLease{
			VerificationID: 77,
			RepoKey:        "baizhiheizi/reticle",
			RepoName:       "reticle",
			Preset:         "test",
			BaseRef:        "HEAD",
			BundleURL:      "/nodes/api/v1/verifications/77/bundle",
			TimeoutSeconds: 1,
		})
		elapsed := time.Since(start)
		if !res.TimedOut {
			t.Fatalf("expected TimedOut=true, got %+v", res)
		}
		if elapsed > 8*time.Second {
			t.Errorf("timeout took too long (%v); child process tree may not have been terminated", elapsed)
		}
		if !strings.Contains(res.OutputTail, "starting slow build") {
			t.Errorf("expected partial output before timeout, got %q", res.OutputTail)
		}
	})

	t.Run("rejects unallowlisted preset before downloading bundle", func(t *testing.T) {
		res := runner.ExecuteVerification(context.Background(), 1, &VerificationLease{
			VerificationID: 78,
			RepoName:       "reticle",
			Preset:         "sh -c rm -rf /",
			BundleURL:      "/nodes/api/v1/verifications/77/bundle",
		})
		if res.Err == nil || !strings.Contains(res.Err.Error(), "not in local allowlist") {
			t.Fatalf("expected preset allowlist rejection, got %+v", res)
		}
	})

	t.Run("rejects path-traversal repo_name", func(t *testing.T) {
		res := runner.ExecuteVerification(context.Background(), 1, &VerificationLease{
			VerificationID: 79,
			RepoName:       "../../etc",
			Preset:         "test",
			BundleURL:      "/nodes/api/v1/verifications/77/bundle",
		})
		if res.Err == nil || !strings.Contains(res.Err.Error(), "path traversal") {
			t.Fatalf("expected repo_name traversal rejection, got %+v", res)
		}
	})
}

func TestAgent_CILeasesPreemptRemoteVerifyPolling(t *testing.T) {
	var (
		ciLeasesPolled     atomic.Int32
		verifyLeasesPolled atomic.Int32
		ciJobRunning       = make(chan struct{})
		releaseCIJob       = make(chan struct{})
		ciOnce             sync.Once
		verifyStarted      = make(chan struct{})
		verifyOnce         sync.Once
	)

	cpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/nodes/api/v1/heartbeats":
			_ = json.NewEncoder(w).Encode(HeartbeatResponse{
				NodeID:              1,
				Status:              "online",
				PollIntervalSeconds: 1,
			})

		case r.Method == http.MethodPost && r.URL.Path == "/nodes/api/v1/leases":
			n := ciLeasesPolled.Add(1)
			if n == 1 {
				// First poll: return a CI job filling the only slot (max_slots=1).
				_ = json.NewEncoder(w).Encode(Lease{
					LeaseID:          101,
					RepoKey:          "baizhiheizi/reticle",
					EncodedJITConfig: "fake-jit",
					SlotIndex:        1,
				})
				return
			}
			// Subsequent polls: no CI jobs -> 204.
			w.WriteHeader(http.StatusNoContent)

		case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/nodes/api/v1/leases/"):
			_ = json.NewEncoder(w).Encode(LeaseUpdateResponse{LeaseID: 101, Status: "completed"})

		case r.Method == http.MethodPost && r.URL.Path == "/nodes/api/v1/verifications/lease":
			k := verifyLeasesPolled.Add(1)
			if k == 1 {
				_ = json.NewEncoder(w).Encode(VerificationLease{
					VerificationID: 202,
					RepoName:       "reticle",
					Preset:         "check",
					BundleURL:      "/nodes/api/v1/verifications/202/bundle",
					TimeoutSeconds: 30,
				})
				return
			}
			w.WriteHeader(http.StatusNoContent)

		case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/nodes/api/v1/verifications/"):
			_ = json.NewEncoder(w).Encode(VerificationUpdateResponse{VerificationID: 202, Status: "completed"})

		default:
			http.NotFound(w, r)
		}
	}))
	defer cpSrv.Close()

	cfg := &Config{
		ControlPlaneURL:     cpSrv.URL,
		MaxSlots:            1,
		PollIntervalSeconds: 1,
		WorkRoot:            filepath.Join(t.TempDir(), "agent"),
		OS:                  runtime.GOOS,
		Arch:                runtime.GOARCH,
		Verify: VerifyConfig{
			Enabled: true,
			WorkDir: filepath.Join(t.TempDir(), "verify"),
		},
	}
	_ = cfg.ApplyDefaults()

	ag, err := New(Options{
		Config: cfg,
		Client: NewClient(cfg.ControlPlaneURL, "tok", "test", cpSrv.Client()),
		Executor: fakeExecutorFunc(func(ctx context.Context, _ int, _ *Lease, _ string) ExecResult {
			ciOnce.Do(func() { close(ciJobRunning) })
			<-releaseCIJob
			return ExecResult{ExitCode: 0}
		}),
		Verifier: fakeVerifierFunc(func(ctx context.Context, _ int, _ *VerificationLease) VerifyResult {
			verifyOnce.Do(func() { close(verifyStarted) })
			return VerifyResult{ExitCode: 0}
		}),
		Metrics: func(string) MetricsPayload { return MetricsPayload{CPUCores: 4} },
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- ag.Run(ctx) }()

	// Wait for CI job to occupy the single slot.
	<-ciJobRunning
	time.Sleep(150 * time.Millisecond)

	// While CI job occupies the slot, verification lease MUST NOT have been polled!
	if got := verifyLeasesPolled.Load(); got != 0 {
		cancel()
		t.Fatalf("verify leases polled %d times while CI job occupied slot; CI MUST preempt verify!", got)
	}

	// Finish CI job; on next cycle /leases returns 204 so verify is now polled.
	close(releaseCIJob)

	select {
	case <-verifyStarted:
		cancel()
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("expected verification lease to be polled once CI job finished and /leases returned 204")
	}

	if err := <-done; err != nil {
		t.Fatalf("ag.Run: %v", err)
	}
}

func TestAgent_VerifyDisabledAndDrainingNeverPollsVerify(t *testing.T) {
	t.Run("verify.enabled=false never polls verifications", func(t *testing.T) {
		var leasesPolled, verifyPolled atomic.Int32
		cpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/nodes/api/v1/heartbeats":
				_ = json.NewEncoder(w).Encode(HeartbeatResponse{NodeID: 1, Status: "online", PollIntervalSeconds: 1})
			case "/nodes/api/v1/leases":
				leasesPolled.Add(1)
				w.WriteHeader(http.StatusNoContent)
			case "/nodes/api/v1/verifications/lease":
				verifyPolled.Add(1)
				w.WriteHeader(http.StatusNoContent)
			}
		}))
		defer cpSrv.Close()

		cfg := &Config{
			ControlPlaneURL:     cpSrv.URL,
			MaxSlots:            1,
			PollIntervalSeconds: 1,
			WorkRoot:            t.TempDir(),
			Verify:              VerifyConfig{Enabled: false},
		}
		_ = cfg.ApplyDefaults()

		ag, _ := New(Options{
			Config:  cfg,
			Client:  NewClient(cfg.ControlPlaneURL, "tok", "test", cpSrv.Client()),
			Metrics: func(string) MetricsPayload { return MetricsPayload{CPUCores: 2} },
			Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		_ = ag.Run(ctx)

		if leasesPolled.Load() < 1 {
			t.Errorf("expected at least one CI lease poll")
		}
		if verifyPolled.Load() != 0 {
			t.Errorf("verify endpoint polled %d times when verify.enabled=false", verifyPolled.Load())
		}
	})

	t.Run("graceful drain waits for in-flight verification to complete", func(t *testing.T) {
		var (
			started     = make(chan struct{})
			allowFinish = make(chan struct{})
			startOnce   sync.Once
			mu          sync.Mutex
			finalStatus string
			issued      bool
		)
		cpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == "/nodes/api/v1/heartbeats":
				_ = json.NewEncoder(w).Encode(HeartbeatResponse{NodeID: 1, Status: "online", PollIntervalSeconds: 1})
			case r.URL.Path == "/nodes/api/v1/leases":
				w.WriteHeader(http.StatusNoContent)
			case r.URL.Path == "/nodes/api/v1/verifications/lease":
				mu.Lock()
				if issued {
					mu.Unlock()
					w.WriteHeader(http.StatusNoContent)
					return
				}
				issued = true
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(VerificationLease{
					VerificationID: 303,
					RepoName:       "reticle",
					Preset:         "test",
					BundleURL:      "/nodes/api/v1/verifications/303/bundle",
					TimeoutSeconds: 60,
				})
			case r.URL.Path == "/nodes/api/v1/verifications/303":
				var upd VerificationUpdateRequest
				_ = json.NewDecoder(r.Body).Decode(&upd)
				mu.Lock()
				finalStatus = upd.Status
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(VerificationUpdateResponse{VerificationID: 303, Status: upd.Status})
			}
		}))
		defer cpSrv.Close()

		cfg := &Config{
			ControlPlaneURL:     cpSrv.URL,
			MaxSlots:            1,
			PollIntervalSeconds: 1,
			WorkRoot:            t.TempDir(),
			Verify:              VerifyConfig{Enabled: true, WorkDir: t.TempDir()},
		}
		_ = cfg.ApplyDefaults()

		ag, _ := New(Options{
			Config: cfg,
			Client: NewClient(cfg.ControlPlaneURL, "tok", "test", cpSrv.Client()),
			Verifier: fakeVerifierFunc(func(ctx context.Context, _ int, _ *VerificationLease) VerifyResult {
				startOnce.Do(func() { close(started) })
				select {
				case <-allowFinish:
					return VerifyResult{ExitCode: 0, OutputTail: "clean finish"}
				case <-ctx.Done():
					return VerifyResult{ExitCode: 130, Cancelled: true, Err: ctx.Err()}
				}
			}),
			Metrics: func(string) MetricsPayload { return MetricsPayload{CPUCores: 2} },
			Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
		})

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- ag.Run(ctx) }()

		<-started
		// Simulate SIGTERM (graceful drain).
		cancel()

		select {
		case err := <-done:
			t.Fatalf("agent exited early during graceful drain of in-flight verification (err=%v)", err)
		case <-time.After(100 * time.Millisecond):
		}

		close(allowFinish)
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("ag.Run returned error: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("agent did not exit after verification finished")
		}

		mu.Lock()
		defer mu.Unlock()
		if finalStatus != "completed" {
			t.Errorf("final verification status = %q, want completed", finalStatus)
		}
	})

	t.Run("draining status from control plane never polls verifications", func(t *testing.T) {
		var verifyPolled atomic.Int32
		cpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/nodes/api/v1/heartbeats":
				_ = json.NewEncoder(w).Encode(HeartbeatResponse{NodeID: 1, Status: "draining", PollIntervalSeconds: 1})
			case "/nodes/api/v1/leases":
				w.WriteHeader(http.StatusNoContent)
			case "/nodes/api/v1/verifications/lease":
				verifyPolled.Add(1)
				w.WriteHeader(http.StatusNoContent)
			}
		}))
		defer cpSrv.Close()

		cfg := &Config{
			ControlPlaneURL:     cpSrv.URL,
			MaxSlots:            2,
			PollIntervalSeconds: 1,
			WorkRoot:            t.TempDir(),
			Verify:              VerifyConfig{Enabled: true, WorkDir: t.TempDir()},
		}
		_ = cfg.ApplyDefaults()

		ag, _ := New(Options{
			Config:  cfg,
			Client:  NewClient(cfg.ControlPlaneURL, "tok", "test", cpSrv.Client()),
			Metrics: func(string) MetricsPayload { return MetricsPayload{CPUCores: 2} },
			Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		_ = ag.Run(ctx)

		if verifyPolled.Load() != 0 {
			t.Errorf("verify endpoint polled %d times while node status=draining", verifyPolled.Load())
		}
	})
}

func TestVerificationRunner_IncrementalSecondRunResetsTrackedChangesAndPreservesCache(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX ./bin/ci test runs on Unix")
	}

	ciScript := `#!/bin/sh
set -e
echo "HELLO=$(cat hello.txt)"
mkdir -p target
if [ ! -f target/incremental.bin ]; then
  echo "built-in-run-1" > target/incremental.bin
fi
echo "CACHE=$(cat target/incremental.bin)"
`
	bundleBytes, diffPatch := makeTestGitBundle(t, ciScript)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/nodes/api/v1/verifications/bundle" {
			_, _ = w.Write(bundleBytes)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	cfg := &Config{
		ControlPlaneURL: srv.URL,
		OS:              runtime.GOOS,
		Arch:            runtime.GOARCH,
		Verify: VerifyConfig{
			Enabled:        true,
			WorkDir:        filepath.Join(t.TempDir(), "verify"),
			MaxOutputBytes: DefaultVerifyMaxOutputBytes,
		},
	}
	_ = cfg.ApplyDefaults()
	runner := NewVerificationRunner(cfg, NewClient(srv.URL, "tok", "test", srv.Client()), slog.New(slog.NewTextHandler(io.Discard, nil)))

	// Run 1: applies diff_patch modifying hello.txt and creates target/incremental.bin.
	res1 := runner.ExecuteVerification(context.Background(), 1, &VerificationLease{
		VerificationID: 1,
		RepoName:       "reticle",
		Preset:         "test",
		BaseRef:        "HEAD",
		BundleURL:      "/nodes/api/v1/verifications/bundle",
		DiffPatch:      diffPatch,
		TimeoutSeconds: 30,
	})
	if res1.Err != nil || res1.ExitCode != 0 {
		t.Fatalf("run 1 failed: %+v", res1)
	}
	if !strings.Contains(res1.OutputTail, "HELLO=version=patched-by-verify") || !strings.Contains(res1.OutputTail, "CACHE=built-in-run-1") {
		t.Fatalf("unexpected run 1 output:\n%s", res1.OutputTail)
	}

	// Run 2: NO diff_patch -> tracked hello.txt must reset cleanly back to base,
	// while target/incremental.bin from Run 1 MUST still be preserved!
	res2 := runner.ExecuteVerification(context.Background(), 1, &VerificationLease{
		VerificationID: 2,
		RepoName:       "reticle",
		Preset:         "test",
		BaseRef:        "HEAD",
		BundleURL:      "/nodes/api/v1/verifications/bundle",
		DiffPatch:      "",
		TimeoutSeconds: 30,
	})
	if res2.Err != nil || res2.ExitCode != 0 {
		t.Fatalf("run 2 failed: %+v", res2)
	}
	if !strings.Contains(res2.OutputTail, "HELLO=version=base") {
		t.Errorf("run 2 did not reset tracked modification from run 1:\n%s", res2.OutputTail)
	}
	if !strings.Contains(res2.OutputTail, "CACHE=built-in-run-1") {
		t.Errorf("run 2 wiped incremental target/ cache from run 1:\n%s", res2.OutputTail)
	}
}

type fakeExecutorFunc func(ctx context.Context, slotIndex int, lease *Lease, targetRunnerVersion string) ExecResult

func (f fakeExecutorFunc) Execute(ctx context.Context, slotIndex int, lease *Lease, targetRunnerVersion string) ExecResult {
	return f(ctx, slotIndex, lease, targetRunnerVersion)
}

type fakeVerifierFunc func(ctx context.Context, slotIndex int, lease *VerificationLease) VerifyResult

func (f fakeVerifierFunc) ExecuteVerification(ctx context.Context, slotIndex int, lease *VerificationLease) VerifyResult {
	return f(ctx, slotIndex, lease)
}

func ptrStr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func TestPrepareVerifyCheckout_RejectsUnmanagedAndSymlinkDirsAndCleansStaleLock(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not found in PATH")
	}

	bundleBytes, _ := makeTestGitBundle(t, "#!/bin/sh\necho ok\n")
	bundlePath := filepath.Join(t.TempDir(), "test.bundle")
	if err := os.WriteFile(bundlePath, bundleBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	tmpDir := t.TempDir()

	t.Run("refuses to adopt unmanaged pre-existing directory", func(t *testing.T) {
		workDir := t.TempDir()
		existing := filepath.Join(workDir, "reticle")
		if err := os.MkdirAll(existing, 0o755); err != nil {
			t.Fatal(err)
		}
		precious := filepath.Join(existing, "precious.txt")
		if err := os.WriteFile(precious, []byte("do-not-delete"), 0o644); err != nil {
			t.Fatal(err)
		}

		err := prepareVerifyCheckout(context.Background(), existing, bundlePath, "HEAD", "", tmpDir, os.Environ(), nil)
		if err == nil || !strings.Contains(err.Error(), "unmanaged") {
			t.Fatalf("expected unmanaged directory rejection, got: %v", err)
		}
		got, rerr := os.ReadFile(precious)
		if rerr != nil || string(got) != "do-not-delete" {
			t.Fatalf("unmanaged file was damaged: got=%q err=%v", got, rerr)
		}
	})

	t.Run("refuses to adopt unmanaged git repository lacking marker", func(t *testing.T) {
		workDir := t.TempDir()
		existing := filepath.Join(workDir, "reticle")
		if err := os.MkdirAll(existing, 0o755); err != nil {
			t.Fatal(err)
		}
		initCmd := exec.Command("git", "init", "--quiet")
		initCmd.Dir = existing
		if out, err := initCmd.CombinedOutput(); err != nil {
			t.Fatalf("git init: %v\n%s", err, out)
		}
		untracked := filepath.Join(existing, "wip.txt")
		if err := os.WriteFile(untracked, []byte("keep-wip"), 0o644); err != nil {
			t.Fatal(err)
		}

		err := prepareVerifyCheckout(context.Background(), existing, bundlePath, "HEAD", "", tmpDir, os.Environ(), nil)
		if err == nil || !strings.Contains(err.Error(), verifyManagedMarkerName) {
			t.Fatalf("expected missing marker rejection, got: %v", err)
		}
		got, rerr := os.ReadFile(untracked)
		if rerr != nil || string(got) != "keep-wip" {
			t.Fatalf("unmanaged git repo file was damaged: got=%q err=%v", got, rerr)
		}
	})

	t.Run("refuses symlinked repoDir and leaves target untouched", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlink creation may require elevated privileges on Windows")
		}
		targetDir := t.TempDir()
		if err := ensureManagedVerifyRepo(context.Background(), filepath.Join(targetDir, "real"), os.Environ(), nil); err != nil {
			t.Fatal(err)
		}
		realRepo := filepath.Join(targetDir, "real")
		sentinel := filepath.Join(realRepo, "keep.txt")
		if err := os.WriteFile(sentinel, []byte("untouched"), 0o644); err != nil {
			t.Fatal(err)
		}

		workDir := t.TempDir()
		linkPath := filepath.Join(workDir, "reticle")
		if err := os.Symlink(realRepo, linkPath); err != nil {
			t.Fatal(err)
		}

		err := prepareVerifyCheckout(context.Background(), linkPath, bundlePath, "HEAD", "", tmpDir, os.Environ(), nil)
		if err == nil || !strings.Contains(err.Error(), "symlinked") {
			t.Fatalf("expected symlink rejection, got: %v", err)
		}
		if _, statErr := os.Stat(sentinel); statErr != nil {
			t.Fatalf("symlink target was modified: %v", statErr)
		}
	})

	t.Run("recovers from stale index.lock and disables git hooks", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("POSIX hook test runs on Unix")
		}
		workDir := t.TempDir()
		repoDir := filepath.Join(workDir, "reticle")
		if err := prepareVerifyCheckout(context.Background(), repoDir, bundlePath, "HEAD", "", tmpDir, os.Environ(), nil); err != nil {
			t.Fatalf("initial prepareVerifyCheckout: %v", err)
		}

		// Plant a stale index.lock and a post-checkout hook that would create a marker file if executed.
		lockPath := filepath.Join(repoDir, ".git", "index.lock")
		if err := os.WriteFile(lockPath, []byte("stale"), 0o644); err != nil {
			t.Fatal(err)
		}
		hookFired := filepath.Join(workDir, "hook-fired")
		hookPath := filepath.Join(repoDir, ".git", "hooks", "post-checkout")
		if err := os.MkdirAll(filepath.Dir(hookPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(hookPath, []byte("#!/bin/sh\ntouch "+hookFired+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}

		if err := prepareVerifyCheckout(context.Background(), repoDir, bundlePath, "HEAD", "", tmpDir, os.Environ(), nil); err != nil {
			t.Fatalf("second prepareVerifyCheckout with stale index.lock failed: %v", err)
		}
		if _, err := os.Stat(hookFired); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("git post-checkout hook executed despite core.hooksPath=/dev/null")
		}
	})
}

func TestClampVerifyTimeoutAndRepoLockBudget(t *testing.T) {
	if got := clampVerifyTimeout(0); got != DefaultVerifyTimeoutSeconds {
		t.Errorf("clampVerifyTimeout(0) = %d, want %d", got, DefaultVerifyTimeoutSeconds)
	}
	if got := clampVerifyTimeout(-10); got != DefaultVerifyTimeoutSeconds {
		t.Errorf("clampVerifyTimeout(-10) = %d, want %d", got, DefaultVerifyTimeoutSeconds)
	}
	if got := clampVerifyTimeout(120); got != 120 {
		t.Errorf("clampVerifyTimeout(120) = %d, want 120", got)
	}
	if got := clampVerifyTimeout(2_000_000_000); got != MaxVerifyTimeoutSeconds {
		t.Errorf("clampVerifyTimeout(2e9) = %d, want %d", got, MaxVerifyTimeoutSeconds)
	}

	if runtime.GOOS == "windows" {
		t.Skip("POSIX ./bin/ci test runs on Unix")
	}

	bundleBytes, _ := makeTestGitBundle(t, "#!/bin/sh\necho lock-budget-ok\n")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(bundleBytes)
	}))
	defer srv.Close()

	cfg := &Config{
		ControlPlaneURL: srv.URL,
		OS:              runtime.GOOS,
		Arch:            runtime.GOARCH,
		Verify: VerifyConfig{
			Enabled:        true,
			WorkDir:        filepath.Join(t.TempDir(), "verify"),
			MaxOutputBytes: DefaultVerifyMaxOutputBytes,
		},
	}
	_ = cfg.ApplyDefaults()
	runner := NewVerificationRunner(cfg, NewClient(srv.URL, "tok", "test", srv.Client()), slog.New(slog.NewTextHandler(io.Discard, nil)))

	// Hold the repo lock longer than the queued verification's 1s timeout budget.
	release, err := runner.acquireRepoLock(context.Background(), "reticle")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(1200 * time.Millisecond)
		release()
	}()

	res := runner.ExecuteVerification(context.Background(), 1, &VerificationLease{
		VerificationID: 99,
		RepoName:       "reticle",
		Preset:         "test",
		BaseRef:        "HEAD",
		BundleURL:      "/nodes/api/v1/verifications/99/bundle",
		TimeoutSeconds: 1,
	})
	if res.TimedOut || res.Err != nil || res.ExitCode != 0 {
		t.Fatalf("queued verification should not burn timeout waiting for repo lock: %+v", res)
	}
	if !strings.Contains(res.OutputTail, "lock-budget-ok") {
		t.Errorf("unexpected output tail: %q", res.OutputTail)
	}
}
