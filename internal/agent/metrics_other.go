//go:build !linux && !darwin && !windows

package agent

import "runtime"

// CollectMetrics provides a minimal portable fallback on non-primary OSes.
func CollectMetrics(_ string) MetricsPayload {
	return MetricsPayload{
		CPUCores: runtime.NumCPU(),
	}
}
