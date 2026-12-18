//go:build !windows

package agent

import (
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

type unixProcessGroupGuard struct {
	mu   sync.Mutex
	pgid int
}

func newProcessGuard() (processGuard, error) {
	return &unixProcessGroupGuard{}, nil
}

func (g *unixProcessGroupGuard) Configure(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
}

func (g *unixProcessGroupGuard) Attach(proc *os.Process) error {
	if proc == nil {
		return nil
	}
	g.mu.Lock()
	g.pgid = proc.Pid
	g.mu.Unlock()
	return nil
}

func (g *unixProcessGroupGuard) Terminate() error {
	g.mu.Lock()
	pgid := g.pgid
	g.mu.Unlock()
	if pgid <= 0 {
		return nil
	}
	_ = syscall.Kill(-pgid, syscall.SIGTERM)
	time.Sleep(250 * time.Millisecond)
	_ = syscall.Kill(-pgid, syscall.SIGKILL)
	return nil
}

func (g *unixProcessGroupGuard) Close() error {
	g.mu.Lock()
	pgid := g.pgid
	g.pgid = 0
	g.mu.Unlock()
	if pgid <= 0 {
		return nil
	}
	// Cleanly terminate any stray process still in this job's dedicated
	// process group (never affects processes outside this job's pgid).
	_ = syscall.Kill(-pgid, syscall.SIGTERM)
	return nil
}
