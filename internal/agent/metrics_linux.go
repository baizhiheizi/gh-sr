//go:build linux

package agent

import (
	"os"
	"runtime"
	"syscall"
)

// CollectMetrics gathers live Linux host metrics from /proc and statfs.
func CollectMetrics(workRoot string) MetricsPayload {
	m := MetricsPayload{
		CPUCores:   runtime.NumCPU(),
		GUISession: os.Getenv("DISPLAY") != "" || os.Getenv("WAYLAND_DISPLAY") != "",
	}

	if raw, err := os.ReadFile("/proc/loadavg"); err == nil {
		m.Load1m = parseProcLoad1m(string(raw))
	}
	if raw, err := os.ReadFile("/proc/meminfo"); err == nil {
		m.MemTotalMB, m.MemAvailMB = parseProcMeminfoMB(string(raw))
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

	return m
}
