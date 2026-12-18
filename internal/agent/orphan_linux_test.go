//go:build linux

package agent

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestFindWorkOrphansInProc_StrictlyScopedToWorkDir(t *testing.T) {
	tmp := t.TempDir()
	procRoot := filepath.Join(tmp, "proc")
	workDir := filepath.Join(tmp, "slots", "slot-1", "runner", "_work")
	otherDir := filepath.Join(tmp, "railyard", "prod")
	if err := os.MkdirAll(filepath.Join(workDir, "ohmyxin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(otherDir, 0o755); err != nil {
		t.Fatal(err)
	}

	makeProc := func(pid, comm, cwd, cmdline string) {
		pdir := filepath.Join(procRoot, pid)
		if err := os.MkdirAll(pdir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(pdir, "comm"), []byte(comm+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if cwd != "" {
			if err := os.Symlink(cwd, filepath.Join(pdir, "cwd")); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(pdir, "cmdline"), []byte(cmdline), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// 1001: ruby inside _work -> MUST match
	makeProc("1001", "ruby", filepath.Join(workDir, "ohmyxin"), "ruby\x00test.rb")
	// 1002: dart:* prefix with cwd outside _work, but cmdline inside _work -> MUST match
	makeProc("1002", "dart:io", "/", "/opt/flutter/bin/dart\x00"+filepath.Join(workDir, "ohmyxin", "main.dart"))
	// 1003: Railyard production ruby service outside _work -> MUST NOT match!
	makeProc("1003", "ruby", otherDir, "bundle\x00exec\x00puma")
	// 1004: User's desktop Chrome outside _work -> MUST NOT match!
	makeProc("1004", "chrome", otherDir, "/usr/bin/google-chrome")
	// 1005: Runner.Worker inside _work -> MUST NOT match (not in allowlist)!
	makeProc("1005", "Runner.Worker", workDir, "Runner.Worker")
	// 1006: Self PID inside _work -> MUST NOT match!
	makeProc("1006", "ruby", workDir, "ruby")
	// 1007: Sibling prefix trap (_work-other) -> MUST NOT match!
	siblingDir := workDir + "-other"
	_ = os.MkdirAll(siblingDir, 0o755)
	makeProc("1007", "ruby", siblingDir, "ruby\x00"+siblingDir+"/a.rb")
	// 1008: Flag sibling prefix trap (--dir=<workDir>-other/file) -> MUST NOT match!
	makeProc("1008", "ruby", otherDir, "ruby\x00--dir="+siblingDir+"/file")
	// 1009: Flag sibling exact prefix trap (--dir=<workDir>-other) -> MUST NOT match!
	makeProc("1009", "ruby", otherDir, "ruby\x00--dir="+siblingDir)
	// 1010: Exact flag match (--dir=<workDir>) -> MUST match!
	makeProc("1010", "ruby", otherDir, "ruby\x00--dir="+workDir)

	got := findWorkOrphansInProc(procRoot, workDir, 1006)
	slices.Sort(got)
	want := []int{1001, 1002, 1010}
	if !slices.Equal(got, want) {
		t.Fatalf("findWorkOrphansInProc() = %v, want %v", got, want)
	}
}
