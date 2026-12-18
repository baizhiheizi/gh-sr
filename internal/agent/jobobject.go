package agent

import (
	"os"
	"os/exec"
)

// processGuard isolates a JIT runner process tree so all spawned child
// processes are cleanly terminated when the job ends or is cancelled.
type processGuard interface {
	Configure(cmd *exec.Cmd)
	Attach(proc *os.Process) error
	Terminate() error
	Close() error
}
