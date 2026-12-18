//go:build linux

package agent

import (
	"os/exec"
	"syscall"
)

const btrfsSuperMagic = 0x9123683e

// applyNoDataCow marks dir with `chattr +C` (nodatacow) when it resides on a
// btrfs filesystem. Best-effort and silent on other filesystems or when chattr
// is unavailable.
func applyNoDataCow(dir string) {
	if dir == "" {
		return
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return
	}
	if uint64(st.Type) != btrfsSuperMagic {
		return
	}
	chattrPath, err := exec.LookPath("chattr")
	if err != nil {
		return
	}
	_ = exec.Command(chattrPath, "+C", dir).Run()
}
