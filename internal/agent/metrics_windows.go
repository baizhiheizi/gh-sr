//go:build windows

package agent

import (
	"runtime"
	"strings"
	"syscall"
	"unsafe"
)

const (
	uoiName            = 2
	desktopReadObjects = 0x0001
	invalidSessionID   = 0xFFFFFFFF
)

var (
	procGlobalMemoryStatusEx         = kernel32DLL.NewProc("GlobalMemoryStatusEx")
	procGetDiskFreeSpaceExW          = kernel32DLL.NewProc("GetDiskFreeSpaceExW")
	procGetCurrentProcessId          = kernel32DLL.NewProc("GetCurrentProcessId")
	procProcessIdToSessionId         = kernel32DLL.NewProc("ProcessIdToSessionId")
	procWTSGetActiveConsoleSessionId = kernel32DLL.NewProc("WTSGetActiveConsoleSessionId")

	user32DLL                     = syscall.NewLazyDLL("user32.dll")
	procGetProcessWindowStation   = user32DLL.NewProc("GetProcessWindowStation")
	procGetUserObjectInformationW = user32DLL.NewProc("GetUserObjectInformationW")
	procOpenInputDesktop          = user32DLL.NewProc("OpenInputDesktop")
	procCloseDesktop              = user32DLL.NewProc("CloseDesktop")
)

type memoryStatusEx struct {
	Length               uint32
	MemoryLoad           uint32
	TotalPhys            uint64
	AvailPhys            uint64
	TotalPageFile        uint64
	AvailPageFile        uint64
	TotalVirtual         uint64
	AvailVirtual         uint64
	AvailExtendedVirtual uint64
}

// CollectMetrics gathers live Windows host metrics and detects whether the
// agent is running in an interactive desktop session (Session >= 1 on WinSta0
// with an openable input desktop) vs headless Session 0 (Windows Service / S4U).
func CollectMetrics(workRoot string) MetricsPayload {
	m := MetricsPayload{
		CPUCores:   runtime.NumCPU(),
		GUISession: detectWindowsGUISession(),
	}

	var mem memoryStatusEx
	mem.Length = uint32(unsafe.Sizeof(mem))
	if r, _, _ := procGlobalMemoryStatusEx.Call(uintptr(unsafe.Pointer(&mem))); r != 0 {
		m.MemTotalMB = int64(mem.TotalPhys / (1024 * 1024))
		m.MemAvailMB = int64(mem.AvailPhys / (1024 * 1024))
	}

	target := workRoot
	if target == "" {
		target = `C:\`
	}
	if freeMB, ok := windowsDiskFreeMB(target); ok {
		m.DiskFreeMB = freeMB
	} else if target != `C:\` {
		if freeMB, ok := windowsDiskFreeMB(`C:\`); ok {
			m.DiskFreeMB = freeMB
		}
	}

	return m
}

func windowsDiskFreeMB(path string) (int64, bool) {
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return 0, false
	}
	var freeAvail, totalBytes, totalFree uint64
	r, _, _ := procGetDiskFreeSpaceExW.Call(
		uintptr(unsafe.Pointer(p)),
		uintptr(unsafe.Pointer(&freeAvail)),
		uintptr(unsafe.Pointer(&totalBytes)),
		uintptr(unsafe.Pointer(&totalFree)),
	)
	if r == 0 {
		return 0, false
	}
	return int64(freeAvail / (1024 * 1024)), true
}

// detectWindowsGUISession verifies via pure Win32 APIs (no query.exe/qwinsta.exe,
// which are absent on Windows 11 Home) that this process runs in an interactive
// desktop session capable of GUI/D3D11/WebView2/screen-capture automation:
//  1. ProcessIdToSessionId > 0 (not Session 0)
//  2. WTSGetActiveConsoleSessionId != 0xFFFFFFFF (or current non-zero session active)
//  3. Process window station name == "WinSta0"
//  4. OpenInputDesktop succeeds (desktop is attached and accessible)
func detectWindowsGUISession() bool {
	pid, _, _ := procGetCurrentProcessId.Call()
	if pid == 0 {
		return false
	}
	var sessionID uint32
	r, _, _ := procProcessIdToSessionId.Call(pid, uintptr(unsafe.Pointer(&sessionID)))
	if r == 0 || sessionID == 0 || sessionID == invalidSessionID {
		return false
	}

	// Confirm an active console session is attached (0xFFFFFFFF means no
	// interactive console desktop is active).
	activeConsole, _, _ := procWTSGetActiveConsoleSessionId.Call()
	if uint32(activeConsole) == invalidSessionID {
		return false
	}

	// Verify the process is attached to interactive window station WinSta0
	// (Session 0 / S4U uses Service-0x... / WinDisc instead).
	hwinsta, _, _ := procGetProcessWindowStation.Call()
	if hwinsta == 0 {
		return false
	}
	var nameBuf [128]uint16
	var needed uint32
	ok, _, _ := procGetUserObjectInformationW.Call(
		hwinsta,
		uintptr(uoiName),
		uintptr(unsafe.Pointer(&nameBuf[0])),
		uintptr(len(nameBuf)*2),
		uintptr(unsafe.Pointer(&needed)),
	)
	if ok == 0 {
		return false
	}
	stationName := syscall.UTF16ToString(nameBuf[:])
	if !strings.EqualFold(stationName, "WinSta0") {
		return false
	}

	// Verify input desktop can be opened (fails when headless/disconnected).
	hdesk, _, _ := procOpenInputDesktop.Call(0, 0, uintptr(desktopReadObjects))
	if hdesk == 0 {
		return false
	}
	_, _, _ = procCloseDesktop.Call(hdesk)
	return true
}
