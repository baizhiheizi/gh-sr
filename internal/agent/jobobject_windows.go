//go:build windows

package agent

import (
	"fmt"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"unsafe"
)

const (
	jobObjectExtendedLimitInformationClass = 9
	jobObjectLimitKillOnJobClose           = 0x00002000
	processSetQuota                        = 0x0100
	processTerminate                       = 0x0001
	createNewProcessGroup                  = 0x00000200
)

var (
	kernel32DLL                 = syscall.NewLazyDLL("kernel32.dll")
	procCreateJobObjectW        = kernel32DLL.NewProc("CreateJobObjectW")
	procSetInformationJobObject = kernel32DLL.NewProc("SetInformationJobObject")
	procAssignProcessToJobObj   = kernel32DLL.NewProc("AssignProcessToJobObject")
	procTerminateJobObject      = kernel32DLL.NewProc("TerminateJobObject")
	procOpenProcess             = kernel32DLL.NewProc("OpenProcess")
)

type ioCounters struct {
	ReadOperationCount  uint64
	WriteOperationCount uint64
	OtherOperationCount uint64
	ReadTransferCount   uint64
	WriteTransferCount  uint64
	OtherTransferCount  uint64
}

type jobObjectExtendedLimitInformation struct {
	BasicLimitInformation jobObjectBasicLimitInformation
	IoInfo                ioCounters
	ProcessMemoryLimit    uintptr
	JobMemoryLimit        uintptr
	PeakProcessMemoryUsed uintptr
	PeakJobMemoryUsed     uintptr
}

type windowsJobGuard struct {
	mu     sync.Mutex
	handle syscall.Handle
	closed bool
}

// newProcessGuard creates a Win32 Job Object configured with
// JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE so every descendant process (dart, chrome,
// gradle, msbuild, flutter, etc.) is guaranteed to terminate when the JIT job
// finishes or the agent exits.
func newProcessGuard() (processGuard, error) {
	h, _, err := procCreateJobObjectW.Call(0, 0)
	if h == 0 {
		return nil, fmt.Errorf("CreateJobObjectW: %w", err)
	}
	handle := syscall.Handle(h)

	var info jobObjectExtendedLimitInformation
	info.BasicLimitInformation.LimitFlags = jobObjectLimitKillOnJobClose

	r, _, serr := procSetInformationJobObject.Call(
		uintptr(handle),
		uintptr(jobObjectExtendedLimitInformationClass),
		uintptr(unsafe.Pointer(&info)),
		unsafe.Sizeof(info),
	)
	if r == 0 {
		_ = syscall.CloseHandle(handle)
		return nil, fmt.Errorf("SetInformationJobObject(KILL_ON_JOB_CLOSE): %w", serr)
	}

	return &windowsJobGuard{handle: handle}, nil
}

func (g *windowsJobGuard) Configure(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= createNewProcessGroup
}

func (g *windowsJobGuard) Attach(proc *os.Process) error {
	if proc == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed || g.handle == 0 {
		return nil
	}

	ph, _, err := procOpenProcess.Call(
		uintptr(processSetQuota|processTerminate),
		0,
		uintptr(proc.Pid),
	)
	if ph == 0 {
		return fmt.Errorf("OpenProcess(pid=%d): %w", proc.Pid, err)
	}
	defer syscall.CloseHandle(syscall.Handle(ph))

	r, _, aerr := procAssignProcessToJobObj.Call(uintptr(g.handle), ph)
	if r == 0 {
		return fmt.Errorf("AssignProcessToJobObject(pid=%d): %w", proc.Pid, aerr)
	}
	return nil
}

func (g *windowsJobGuard) Terminate() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed || g.handle == 0 {
		return nil
	}
	r, _, err := procTerminateJobObject.Call(uintptr(g.handle), 1)
	if r == 0 {
		return fmt.Errorf("TerminateJobObject: %w", err)
	}
	return nil
}

func (g *windowsJobGuard) Close() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed || g.handle == 0 {
		return nil
	}
	g.closed = true
	// Explicitly terminate any surviving orphan children in the Job Object
	// before closing the handle (belt-and-suspenders alongside KILL_ON_JOB_CLOSE).
	_, _, _ = procTerminateJobObject.Call(uintptr(g.handle), 1)
	err := syscall.CloseHandle(g.handle)
	g.handle = 0
	return err
}
