package agent

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/an-lee/gh-sr/internal/runner"
)

const (
	defaultRunnerDownloadTimeout = 10 * time.Minute
	runnerVersionStampFile       = ".runner-version"
)

// RunnerCache manages atomic download/caching of official actions/runner
// archives under ~/.gh-sr/runner-cache and atomic per-slot runtime extraction.
type RunnerCache struct {
	CacheDir       string
	OS             string
	Arch           string
	HTTPClient     *http.Client
	ReleaseAPIBase string                                  // defaults to "https://api.github.com"
	ArchiveURLFunc func(version, goOS, arch string) string // defaults to runner.RunnerArchiveURL

	mu            sync.Mutex
	versionLocks  map[string]*sync.Mutex
	latestVersion string
}

// NewRunnerCache creates a RunnerCache for the local machine.
func NewRunnerCache(cacheDir, goOS, goArch string) *RunnerCache {
	if goOS == "" {
		goOS = runtime.GOOS
	}
	if goArch == "" {
		goArch = runtime.GOARCH
	}
	return &RunnerCache{
		CacheDir:       cacheDir,
		OS:             goOS,
		Arch:           goArch,
		HTTPClient:     &http.Client{Timeout: defaultRunnerDownloadTimeout},
		ReleaseAPIBase: "https://api.github.com",
		ArchiveURLFunc: runner.RunnerArchiveURL,
		versionLocks:   make(map[string]*sync.Mutex),
	}
}

func (rc *RunnerCache) lockForVersion(version string) *sync.Mutex {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	if rc.versionLocks == nil {
		rc.versionLocks = make(map[string]*sync.Mutex)
	}
	m, ok := rc.versionLocks[version]
	if !ok {
		m = &sync.Mutex{}
		rc.versionLocks[version] = m
	}
	return m
}

// ArchivePath returns the canonical cached archive path for version.
func (rc *RunnerCache) ArchivePath(version string) string {
	ghArch := runner.ArchForGitHub(rc.Arch)
	switch rc.OS {
	case "darwin":
		return filepath.Join(rc.CacheDir, fmt.Sprintf("actions-runner-osx-%s-%s.tar.gz", ghArch, version))
	case "windows":
		return filepath.Join(rc.CacheDir, fmt.Sprintf("actions-runner-win-%s-%s.zip", ghArch, version))
	default:
		return filepath.Join(rc.CacheDir, fmt.Sprintf("actions-runner-linux-%s-%s.tar.gz", ghArch, version))
	}
}

// CachedVersions lists runner versions already present in CacheDir (sorted ascending).
func (rc *RunnerCache) CachedVersions() []string {
	entries, err := os.ReadDir(rc.CacheDir)
	if err != nil {
		return nil
	}
	ghArch := runner.ArchForGitHub(rc.Arch)
	var prefix, suffix string
	switch rc.OS {
	case "darwin":
		prefix = fmt.Sprintf("actions-runner-osx-%s-", ghArch)
		suffix = ".tar.gz"
	case "windows":
		prefix = fmt.Sprintf("actions-runner-win-%s-", ghArch)
		suffix = ".zip"
	default:
		prefix = fmt.Sprintf("actions-runner-linux-%s-", ghArch)
		suffix = ".tar.gz"
	}
	var versions []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if strings.HasPrefix(name, prefix) && strings.HasSuffix(name, suffix) {
			v := strings.TrimSuffix(strings.TrimPrefix(name, prefix), suffix)
			if v != "" && !strings.Contains(v, ".tmp") {
				versions = append(versions, v)
			}
		}
	}
	sort.Strings(versions)
	return versions
}

// ResolveVersion picks the runner version to use: explicit preferred version,
// else cached latest resolved version, else GitHub releases API (unauthenticated),
// falling back to the latest already-cached archive on disk if offline.
func (rc *RunnerCache) ResolveVersion(ctx context.Context, preferred string) (string, error) {
	if v := strings.TrimPrefix(strings.TrimSpace(preferred), "v"); v != "" {
		return v, nil
	}
	rc.mu.Lock()
	cached := rc.latestVersion
	rc.mu.Unlock()
	if cached != "" {
		return cached, nil
	}

	v, err := rc.fetchLatestReleaseVersion(ctx)
	if err == nil && v != "" {
		rc.mu.Lock()
		rc.latestVersion = v
		rc.mu.Unlock()
		return v, nil
	}

	// Offline fallback: use newest locally cached archive if available.
	if local := rc.CachedVersions(); len(local) > 0 {
		return local[len(local)-1], nil
	}
	if err != nil {
		return "", fmt.Errorf("resolving latest actions/runner version: %w", err)
	}
	return "", fmt.Errorf("no runner version configured, fetched, or cached")
}

func (rc *RunnerCache) fetchLatestReleaseVersion(ctx context.Context) (string, error) {
	apiBase := strings.TrimRight(rc.ReleaseAPIBase, "/")
	if apiBase == "" {
		apiBase = "https://api.github.com"
	}
	client := rc.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiBase+"/repos/actions/runner/releases/latest", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "gh-sr-agent")

	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return "", fmt.Errorf("GitHub releases API HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var payload struct {
		TagName string `json:"tag_name"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&payload); err != nil {
		return "", err
	}
	return strings.TrimPrefix(strings.TrimSpace(payload.TagName), "v"), nil
}

// EnsureArchive ensures the official actions/runner archive for version exists
// in CacheDir, downloading it atomically (.tmp -> rename) if missing.
func (rc *RunnerCache) EnsureArchive(ctx context.Context, version string) (string, error) {
	version = strings.TrimPrefix(strings.TrimSpace(version), "v")
	if version == "" {
		return "", fmt.Errorf("empty runner version")
	}
	if err := os.MkdirAll(rc.CacheDir, 0o755); err != nil {
		return "", fmt.Errorf("creating runner cache dir %s: %w", rc.CacheDir, err)
	}
	applyNoDataCow(rc.CacheDir)

	archivePath := rc.ArchivePath(version)
	if info, err := os.Stat(archivePath); err == nil && !info.IsDir() && info.Size() > 0 {
		return archivePath, nil
	}

	vLock := rc.lockForVersion(version)
	vLock.Lock()
	defer vLock.Unlock()

	// Double-check after acquiring per-version lock.
	if info, err := os.Stat(archivePath); err == nil && !info.IsDir() && info.Size() > 0 {
		return archivePath, nil
	}

	urlFn := rc.ArchiveURLFunc
	if urlFn == nil {
		urlFn = runner.RunnerArchiveURL
	}
	downloadURL := urlFn(version, rc.OS, rc.Arch)
	if downloadURL == "" {
		return "", fmt.Errorf("unsupported runner OS/arch: %s/%s", rc.OS, rc.Arch)
	}

	client := rc.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: defaultRunnerDownloadTimeout}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
	if err != nil {
		return "", fmt.Errorf("building runner download request: %w", err)
	}
	req.Header.Set("User-Agent", "gh-sr-agent")

	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("downloading actions/runner v%s: %w", version, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return "", fmt.Errorf("downloading actions/runner v%s: HTTP %d: %s", version, resp.StatusCode, strings.TrimSpace(string(body)))
	}

	tmpFile, err := os.CreateTemp(rc.CacheDir, ".download-*.tmp")
	if err != nil {
		return "", fmt.Errorf("creating temp download file: %w", err)
	}
	tmpPath := tmpFile.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := io.Copy(tmpFile, resp.Body); err != nil {
		_ = tmpFile.Close()
		return "", fmt.Errorf("writing actions/runner v%s archive: %w", version, err)
	}
	if err := tmpFile.Close(); err != nil {
		return "", fmt.Errorf("closing actions/runner v%s archive: %w", version, err)
	}
	if err := os.Rename(tmpPath, archivePath); err != nil {
		return "", fmt.Errorf("committing runner archive %s: %w", archivePath, err)
	}
	cleanupTmp = false
	return archivePath, nil
}

// PrepareSlotRuntime ensures the slot's runner directory contains the requested
// runner version, extracting atomically when missing or outdated, deploying
// POSIX hooks, and clearing stale single-use credentials/_temp state.
func (rc *RunnerCache) PrepareSlotRuntime(ctx context.Context, paths SlotPaths, version string) (string, error) {
	resolved, err := rc.ResolveVersion(ctx, version)
	if err != nil {
		return "", err
	}

	entryScript := "run.sh"
	listenerBin := filepath.Join("bin", "Runner.Listener")
	if rc.OS == "windows" {
		entryScript = "run.cmd"
		listenerBin = filepath.Join("bin", "Runner.Listener.exe")
	}

	needsExtract := true
	if stampBytes, err := os.ReadFile(filepath.Join(paths.RunnerDir, runnerVersionStampFile)); err == nil {
		if strings.TrimSpace(string(stampBytes)) == resolved {
			hasEntry := false
			for _, candidate := range []string{listenerBin, entryScript} {
				if info, serr := os.Stat(filepath.Join(paths.RunnerDir, candidate)); serr == nil && !info.IsDir() {
					hasEntry = true
					break
				}
			}
			if hasEntry {
				needsExtract = false
			}
		}
	}

	if needsExtract {
		archivePath, err := rc.EnsureArchive(ctx, resolved)
		if err != nil {
			return "", err
		}
		if err := rc.atomicExtractSlot(archivePath, paths, resolved); err != nil {
			return "", err
		}
	}

	// Always deploy fresh POSIX hooks on Unix hosts so job-completed _work sweep
	// stays up to date even on reused runtime dirs.
	if rc.OS != "windows" {
		if err := deploySlotHooks(paths); err != nil {
			return "", err
		}
	}

	// Clean any stale registration credentials or _temp left by an interrupted job
	// so --jitconfig starts completely clean.
	cleanStaleJITState(paths)
	return resolved, nil
}

func (rc *RunnerCache) atomicExtractSlot(archivePath string, paths SlotPaths, version string) error {
	if err := os.MkdirAll(paths.RootDir, 0o755); err != nil {
		return fmt.Errorf("creating slot root %s: %w", paths.RootDir, err)
	}
	applyNoDataCow(paths.RootDir)

	stageDir, err := os.MkdirTemp(paths.RootDir, "runner-stage-*")
	if err != nil {
		return fmt.Errorf("creating runner staging dir: %w", err)
	}
	applyNoDataCow(stageDir)
	cleanupStage := true
	defer func() {
		if cleanupStage {
			_ = os.RemoveAll(stageDir)
		}
	}()

	if strings.HasSuffix(archivePath, ".zip") {
		if err := extractZip(archivePath, stageDir); err != nil {
			return fmt.Errorf("extracting %s: %w", archivePath, err)
		}
	} else {
		if err := extractTarGz(archivePath, stageDir); err != nil {
			return fmt.Errorf("extracting %s: %w", archivePath, err)
		}
	}

	if err := os.WriteFile(filepath.Join(stageDir, runnerVersionStampFile), []byte(version+"\n"), 0o644); err != nil {
		return fmt.Errorf("writing %s: %w", runnerVersionStampFile, err)
	}

	// Preserve existing _work checkout directory across runner binary upgrades
	// to retain local git repositories, while swapping runner binaries atomically.
	oldWork := filepath.Join(paths.RunnerDir, "_work")
	stagedWork := filepath.Join(stageDir, "_work")
	backupDir := fmt.Sprintf("%s.old.%d", paths.RunnerDir, time.Now().UnixNano())

	hasExisting := false
	if _, err := os.Stat(paths.RunnerDir); err == nil {
		hasExisting = true
		if info, werr := os.Stat(oldWork); werr == nil && info.IsDir() {
			_ = os.RemoveAll(stagedWork)
			if merr := os.Rename(oldWork, stagedWork); merr != nil {
				// Non-fatal: continue with fresh _work if rename fails.
				_ = os.MkdirAll(stagedWork, 0o755)
			}
		}
		if err := os.Rename(paths.RunnerDir, backupDir); err != nil {
			return fmt.Errorf("rotating previous runner dir: %w", err)
		}
	}

	if err := os.Rename(stageDir, paths.RunnerDir); err != nil {
		if hasExisting {
			// Roll back on swap failure.
			_ = os.Rename(backupDir, paths.RunnerDir)
		}
		return fmt.Errorf("activating runner dir %s: %w", paths.RunnerDir, err)
	}
	cleanupStage = false
	if hasExisting {
		_ = os.RemoveAll(backupDir)
	}
	return nil
}

func deploySlotHooks(paths SlotPaths) error {
	if err := os.MkdirAll(paths.HooksDir, 0o755); err != nil {
		return fmt.Errorf("creating hooks dir %s: %w", paths.HooksDir, err)
	}
	startedPath := filepath.Join(paths.HooksDir, "job-started.sh")
	completedPath := filepath.Join(paths.HooksDir, "job-completed.sh")
	if err := os.WriteFile(startedPath, []byte(runner.JobStartedHookScript()), 0o755); err != nil {
		return fmt.Errorf("writing job-started hook: %w", err)
	}
	if err := os.WriteFile(completedPath, []byte(runner.JobCompletedHookScript()), 0o755); err != nil {
		return fmt.Errorf("writing job-completed hook: %w", err)
	}
	return nil
}

func cleanStaleJITState(paths SlotPaths) {
	for _, name := range []string{".runner", ".credentials", ".credentials_rsaparams", "current-job"} {
		_ = os.Remove(filepath.Join(paths.RunnerDir, name))
	}
	cleanTempDir(paths.TempDir)
}

func cleanTempDir(tempDir string) {
	entries, err := os.ReadDir(tempDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		_ = os.RemoveAll(filepath.Join(tempDir, e.Name()))
	}
}

func safeExtractPath(destDir, entryName string) (string, error) {
	cleanDest := filepath.Clean(destDir)
	target := filepath.Join(cleanDest, filepath.FromSlash(entryName))
	rel, err := filepath.Rel(cleanDest, target)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("archive entry %q escapes target directory", entryName)
	}
	return target, nil
}

func extractTarGz(archivePath, destDir string) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer f.Close()

	gzr, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gzr.Close()

	tr := tar.NewReader(gzr)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if hdr.Name == "" || hdr.Name == "." || hdr.Name == "./" {
			continue
		}
		target, err := safeExtractPath(destDir, hdr.Name)
		if err != nil {
			return err
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, os.FileMode(hdr.Mode)&0o777|0o700); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			mode := os.FileMode(hdr.Mode) & 0o777
			if mode == 0 {
				mode = 0o644
			}
			out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
			if err != nil {
				return err
			}
			if _, err := io.Copy(out, tr); err != nil {
				_ = out.Close()
				return err
			}
			if err := out.Close(); err != nil {
				return err
			}
		case tar.TypeSymlink:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			// Reject absolute or escaping symlink targets.
			if filepath.IsAbs(hdr.Linkname) {
				return fmt.Errorf("archive symlink %q points to absolute path %q", hdr.Name, hdr.Linkname)
			}
			resolvedLink := filepath.Join(filepath.Dir(target), hdr.Linkname)
			if _, err := safeExtractPath(destDir, mustRel(destDir, resolvedLink)); err != nil {
				return fmt.Errorf("archive symlink %q -> %q escapes target directory", hdr.Name, hdr.Linkname)
			}
			_ = os.Remove(target)
			if err := os.Symlink(hdr.Linkname, target); err != nil {
				return err
			}
		}
	}
	return nil
}

func mustRel(base, target string) string {
	rel, err := filepath.Rel(filepath.Clean(base), filepath.Clean(target))
	if err != nil {
		return ".."
	}
	return rel
}

func extractZip(archivePath, destDir string) error {
	zr, err := zip.OpenReader(archivePath)
	if err != nil {
		return err
	}
	defer zr.Close()

	for _, f := range zr.File {
		target, err := safeExtractPath(destDir, f.Name)
		if err != nil {
			return err
		}
		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		mode := f.Mode().Perm()
		if mode == 0 {
			mode = 0o644
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
		if err != nil {
			_ = rc.Close()
			return err
		}
		if _, err := io.Copy(out, rc); err != nil {
			_ = out.Close()
			_ = rc.Close()
			return err
		}
		_ = rc.Close()
		if err := out.Close(); err != nil {
			return err
		}
	}
	return nil
}
