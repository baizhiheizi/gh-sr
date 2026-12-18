//go:build !linux

package agent

import "log/slog"

// sweepWorkOrphans is a no-op on non-Linux systems (Windows uses Win32 Job
// Objects with JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE; macOS uses process-group
// teardown and runner hooks).
func sweepWorkOrphans(_ string, _ *slog.Logger) int {
	return 0
}
