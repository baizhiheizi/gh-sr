package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// secretEnvPrefixes lists environment variable prefixes/names that belong to
// the node agent or control plane and must NEVER leak into CI job processes.
var strippedSecretEnvKeys = map[string]bool{
	EnvVarAgentToken:                 true,
	"INTERNAL_API_TOKEN":             true,
	"RAILYARD_INTERNAL_TOKEN":        true,
	"RAILYARD_NODE_AGENT_TOKEN":      true,
	"GH_TOKEN":                       true,
	"GITHUB_TOKEN":                   true,
	"ACTIONS_RUNNER_INPUT_JITCONFIG": true,
}

// SlotPaths describes the directory layout for one execution slot.
type SlotPaths struct {
	RootDir        string // <work_root>/slots/slot-<N>
	RunnerDir      string // <work_root>/slots/slot-<N>/runner
	CacheDir       string // <work_root>/slots/slot-<N>/cache
	GoCacheDir     string // <cache>/go-build
	PipCacheDir    string // <cache>/pip
	CargoTargetDir string // <cache>/cargo-target
	BundlePathDir  string // <cache>/bundle
	HooksDir       string // <runner>/hooks
	TempDir        string // <runner>/_work/_temp (actions/runner WellKnownDirectory.Temp)
	WorkDir        string // <runner>/_work
}

// PathsForSlot computes the isolated filesystem layout for a 1-based slot index.
func PathsForSlot(workRoot string, slotIndex int) SlotPaths {
	root := filepath.Join(workRoot, "slots", fmt.Sprintf("slot-%d", slotIndex))
	runnerDir := filepath.Join(root, "runner")
	cacheDir := filepath.Join(root, "cache")
	workDir := filepath.Join(runnerDir, "_work")
	return SlotPaths{
		RootDir:        root,
		RunnerDir:      runnerDir,
		CacheDir:       cacheDir,
		GoCacheDir:     filepath.Join(cacheDir, "go-build"),
		PipCacheDir:    filepath.Join(cacheDir, "pip"),
		CargoTargetDir: filepath.Join(cacheDir, "cargo-target"),
		BundlePathDir:  filepath.Join(cacheDir, "bundle"),
		HooksDir:       filepath.Join(runnerDir, "hooks"),
		TempDir:        filepath.Join(workDir, "_temp"),
		WorkDir:        workDir,
	}
}

// EnsureSlotCacheDirs creates all per-slot isolated cache directories and the
// shared host toolcache directory, marking them nodatacow on Linux btrfs.
func EnsureSlotCacheDirs(paths SlotPaths, toolCacheDir string) error {
	dirs := []string{
		paths.RootDir,
		paths.CacheDir,
		paths.GoCacheDir,
		paths.PipCacheDir,
		paths.CargoTargetDir,
		paths.BundlePathDir,
	}
	if toolCacheDir != "" {
		dirs = append(dirs, toolCacheDir)
	}
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return fmt.Errorf("creating slot directory %s: %w", d, err)
		}
		applyNoDataCow(d)
	}
	return nil
}

// BuildSlotEnv builds the process environment for a JIT runner slot:
//   - Starts from baseEnv (with agent/control-plane secret vars stripped).
//   - Isolates concurrency-unsafe caches per slot: GOCACHE, PIP_CACHE_DIR,
//     CARGO_TARGET_DIR, BUNDLE_PATH.
//   - Preserves/sets concurrency-safe shared host caches on local NVMe:
//     RUNNER_TOOL_CACHE, PUB_CACHE, GRADLE_USER_HOME, npm_config_cache.
//   - Wires POSIX job-started / job-completed hooks on non-Windows hosts.
//   - Overlays config static env and per-lease env (lease env wins, except
//     stripped agent token keys are never re-injected from host env).
func BuildSlotEnv(baseEnv []string, goOS, homeDir string, paths SlotPaths, toolCacheDir string, cfgEnv, leaseEnv map[string]string) []string {
	envMap := make(map[string]string, len(baseEnv)+16)
	// On Windows env keys are case-insensitive; normalize lookup map for dedup
	// while keeping canonical casing.
	canonicalKey := make(map[string]string, len(baseEnv)+16)
	setKey := func(k, v string) {
		if goOS == "windows" {
			upper := strings.ToUpper(k)
			if existing, ok := canonicalKey[upper]; ok && existing != k {
				delete(envMap, existing)
			}
			canonicalKey[upper] = k
		}
		envMap[k] = v
	}
	hasKey := func(k string) bool {
		if goOS == "windows" {
			_, ok := canonicalKey[strings.ToUpper(k)]
			return ok
		}
		v, ok := envMap[k]
		return ok && v != ""
	}

	for _, entry := range baseEnv {
		k, v, ok := strings.Cut(entry, "=")
		if !ok || k == "" {
			continue
		}
		if strippedSecretEnvKeys[strings.ToUpper(k)] || strippedSecretEnvKeys[k] {
			continue
		}
		setKey(k, v)
	}

	// Shared concurrency-safe host caches on local NVMe.
	if toolCacheDir != "" {
		setKey("RUNNER_TOOL_CACHE", toolCacheDir)
	}
	if homeDir != "" {
		if !hasKey("PUB_CACHE") {
			if goOS == "windows" {
				if localAppData := envMap[canonicalKey["LOCALAPPDATA"]]; localAppData != "" {
					setKey("PUB_CACHE", filepath.Join(localAppData, "Pub", "Cache"))
				} else {
					setKey("PUB_CACHE", filepath.Join(homeDir, "AppData", "Local", "Pub", "Cache"))
				}
			} else {
				setKey("PUB_CACHE", filepath.Join(homeDir, ".pub-cache"))
			}
		}
		if !hasKey("GRADLE_USER_HOME") {
			setKey("GRADLE_USER_HOME", filepath.Join(homeDir, ".gradle"))
		}
		if !hasKey("npm_config_cache") {
			setKey("npm_config_cache", filepath.Join(homeDir, ".npm"))
		}
	}

	// Auto-detect well-known Android SDK locations on Unix if unset.
	if goOS != "windows" && !hasKey("ANDROID_SDK_ROOT") && !hasKey("ANDROID_HOME") {
		if sdk := detectAndroidSDK(homeDir); sdk != "" {
			setKey("ANDROID_SDK_ROOT", sdk)
			setKey("ANDROID_HOME", sdk)
		}
	}

	// Per-slot isolated caches for concurrency-unsafe toolchains.
	setKey("GOCACHE", paths.GoCacheDir)
	setKey("PIP_CACHE_DIR", paths.PipCacheDir)
	setKey("CARGO_TARGET_DIR", paths.CargoTargetDir)
	setKey("BUNDLE_PATH", paths.BundlePathDir)

	// Wire POSIX hooks on Linux/macOS (includes safe _work-scoped /proc cleanup on Linux).
	if goOS != "windows" {
		setKey("ACTIONS_RUNNER_HOOK_JOB_STARTED", filepath.Join(paths.HooksDir, "job-started.sh"))
		setKey("ACTIONS_RUNNER_HOOK_JOB_COMPLETED", filepath.Join(paths.HooksDir, "job-completed.sh"))
	}

	// Static config env overrides defaults.
	for k, v := range cfgEnv {
		if strippedSecretEnvKeys[strings.ToUpper(k)] || strippedSecretEnvKeys[k] {
			continue
		}
		setKey(k, v)
	}

	// Lease-provided env has highest precedence (still never leaks agent token).
	for k, v := range leaseEnv {
		if strippedSecretEnvKeys[strings.ToUpper(k)] || strippedSecretEnvKeys[k] {
			continue
		}
		setKey(k, v)
	}

	keys := make([]string, 0, len(envMap))
	for k := range envMap {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+envMap[k])
	}
	return out
}

func detectAndroidSDK(homeDir string) string {
	candidates := []string{"/opt/android-sdk"}
	if homeDir != "" {
		candidates = append(candidates,
			filepath.Join(homeDir, ".android", "sdk"),
			filepath.Join(homeDir, ".local", "share", "android-sdk"),
			filepath.Join(homeDir, "Library", "Android", "sdk"),
		)
	}
	for _, dir := range candidates {
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			return dir
		}
	}
	return ""
}
