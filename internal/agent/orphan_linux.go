//go:build linux

package agent

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// allowlistedOrphanComms lists process comm names that CI jobs are known to
// leak directly on the host. Matching by comm is NEVER sufficient on its own:
// a process is only signalled when its /proc/<pid>/cwd or /proc/<pid>/cmdline
// proves ownership by this slot's _work directory (never unconditional pkill).
var allowlistedOrphanComms = map[string]bool{
	"chrome":          true,
	"chrome_crashpad": true,
	"chromedriver":    true,
	"ruby":            true,
	"rspec":           true,
	"rake":            true,
	"bundle":          true,
	"flutter":         true,
	"gradle":          true,
	"java":            true,
	"node":            true,
	"cargo":           true,
	"rustc":           true,
	"go":              true,
}

func sweepWorkOrphans(workDir string, logger *slog.Logger) int {
	pids := findWorkOrphansInProc("/proc", workDir, os.Getpid())
	killed := 0
	for _, pid := range pids {
		if err := syscall.Kill(pid, syscall.SIGTERM); err == nil {
			killed++
		} else if logger != nil {
			logger.Debug("skipping orphan signal", "pid", pid, "err", err)
		}
	}
	return killed
}

// findWorkOrphansInProc scans procRoot (/proc) and returns PIDs of allowlisted
// processes whose cwd or cmdline proves ownership by workDir. It fails closed
// (returns nil) when workDir is empty or missing.
func findWorkOrphansInProc(procRoot, workDir string, selfPID int) []int {
	if strings.TrimSpace(workDir) == "" {
		return nil
	}
	resolvedWork, err := filepath.EvalSymlinks(workDir)
	if err != nil {
		resolvedWork, err = filepath.Abs(workDir)
		if err != nil {
			return nil
		}
	}
	info, err := os.Stat(resolvedWork)
	if err != nil || !info.IsDir() {
		return nil
	}
	resolvedWork = filepath.Clean(resolvedWork)

	entries, err := os.ReadDir(procRoot)
	if err != nil {
		return nil
	}

	var matched []int
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 1 || pid == selfPID {
			continue
		}
		pidDir := filepath.Join(procRoot, entry.Name())
		commBytes, err := os.ReadFile(filepath.Join(pidDir, "comm"))
		if err != nil {
			continue
		}
		comm := strings.TrimSpace(string(commBytes))
		if !isAllowlistedOrphanComm(comm) {
			continue
		}
		if procOwnedByWorkDir(pidDir, resolvedWork) {
			matched = append(matched, pid)
		}
	}
	return matched
}

func isAllowlistedOrphanComm(comm string) bool {
	if allowlistedOrphanComms[comm] {
		return true
	}
	return strings.HasPrefix(comm, "dart")
}

func procOwnedByWorkDir(pidDir, resolvedWork string) bool {
	workPrefix := resolvedWork + string(os.PathSeparator)

	if cwd, err := os.Readlink(filepath.Join(pidDir, "cwd")); err == nil {
		cwd = strings.TrimSuffix(cwd, " (deleted)")
		cwd = filepath.Clean(cwd)
		if cwd == resolvedWork || strings.HasPrefix(cwd, workPrefix) {
			return true
		}
	}

	cmdlineBytes, err := os.ReadFile(filepath.Join(pidDir, "cmdline"))
	if err != nil || len(cmdlineBytes) == 0 {
		return false
	}
	for _, argBytes := range bytes.Split(cmdlineBytes, []byte{0}) {
		if len(argBytes) == 0 {
			continue
		}
		arg := string(argBytes)
		if arg == resolvedWork || strings.HasPrefix(arg, workPrefix) || strings.HasSuffix(arg, "="+resolvedWork) || strings.Contains(arg, workPrefix) {
			return true
		}
	}
	return false
}
