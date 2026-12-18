//go:build darwin

package agent

import (
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"syscall"
)

// CollectMetrics gathers live macOS host metrics and Aqua GUI session status.
func CollectMetrics(workRoot string) MetricsPayload {
	m := MetricsPayload{
		CPUCores: runtime.NumCPU(),
	}

	if out, err := exec.Command("/usr/sbin/sysctl", "-n", "vm.loadavg").Output(); err == nil {
		m.Load1m = parseDarwinLoad1m(string(out))
	}

	var pageSize int64 = 4096
	if out, err := exec.Command("/usr/sbin/sysctl", "-n", "hw.pagesize").Output(); err == nil {
		if ps, perr := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64); perr == nil && ps > 0 {
			pageSize = ps
		}
	}
	if out, err := exec.Command("/usr/sbin/sysctl", "-n", "hw.memsize").Output(); err == nil {
		if totalBytes, perr := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64); perr == nil && totalBytes > 0 {
			m.MemTotalMB = totalBytes / (1024 * 1024)
		}
	}
	if out, err := exec.Command("/usr/bin/vm_stat").Output(); err == nil {
		m.MemAvailMB = parseDarwinVMStatAvailMB(string(out), pageSize)
	}

	target := workRoot
	if target == "" {
		target = "/"
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(target, &st); err != nil && target != "/" {
		_ = syscall.Statfs("/", &st)
	}
	if st.Bsize > 0 {
		m.DiskFreeMB = int64(uint64(st.Bavail) * uint64(st.Bsize) / (1024 * 1024))
	}

	// launchctl managername returns "Aqua" inside a macOS GUI LaunchAgent
	// session (preserving login Keychain / Xcode GUI access) and "Background"
	// in headless SSH or LaunchDaemon sessions.
	if out, err := exec.Command("/bin/launchctl", "managername").Output(); err == nil {
		m.GUISession = isDarwinAquaSession(string(out))
	}

	return m
}
