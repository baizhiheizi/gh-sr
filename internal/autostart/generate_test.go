package autostart

import (
	"strings"
	"testing"
)

func TestSystemdUserUnit(t *testing.T) {
	t.Parallel()
	u := systemdUserUnit("ci-1", "/home/u/.gh-sr/runners/ci-1", "")
	if !strings.Contains(u, "WorkingDirectory=/home/u/.gh-sr/runners/ci-1") {
		t.Fatal("missing WorkingDirectory")
	}
	if !strings.Contains(u, "ExecStart=/home/u/.gh-sr/runners/ci-1/run.sh") {
		t.Fatal("missing ExecStart")
	}
	if !strings.Contains(u, "Restart=always") {
		t.Fatal("missing Restart")
	}
	if !strings.Contains(u, "StartLimitIntervalSec=60") {
		t.Fatal("missing StartLimitIntervalSec")
	}
	if !strings.Contains(u, "StartLimitBurst=5") {
		t.Fatal("missing StartLimitBurst")
	}
	if !strings.Contains(u, "RestartPreventExitStatus=203") {
		t.Fatal("missing RestartPreventExitStatus")
	}
}

func TestSystemdSystemUnit(t *testing.T) {
	t.Parallel()
	u := systemdSystemUnit("ci-1", "/home/u/.gh-sr/runners/ci-1", "u", "u", "")
	if !strings.Contains(u, "User=u") || !strings.Contains(u, "Group=u") {
		t.Fatal("missing User/Group")
	}
	if !strings.Contains(u, "RestartPreventExitStatus=203") {
		t.Fatal("missing RestartPreventExitStatus")
	}
}

func TestLaunchdPlist(t *testing.T) {
	t.Parallel()
	p := launchdPlist("ci-1", "/Users/u/.gh-sr/runners/ci-1")
	if !strings.Contains(p, "com.github.ghsr.runner.ci-1") {
		t.Fatal("missing label")
	}
	if !strings.Contains(p, "/Users/u/.gh-sr/runners/ci-1/run.sh") {
		t.Fatal("missing run.sh path")
	}
	if !strings.Contains(p, "<key>KeepAlive</key>") {
		t.Fatal("missing KeepAlive")
	}
}

func TestWindowsTaskName(t *testing.T) {
	t.Parallel()
	if windowsTaskName("ci-1") != "ghsr-runner-ci-1" {
		t.Fatal(windowsTaskName("ci-1"))
	}
}

func TestQuotaLines(t *testing.T) {
	t.Parallel()
	got, err := QuotaLines("", "")
	if err != nil || got != "" {
		t.Fatalf("empty quotas: got %q err %v", got, err)
	}
	got, err = QuotaLines("1.5", "512Mi")
	if err != nil {
		t.Fatalf("QuotaLines err: %v", err)
	}
	if !strings.Contains(got, "CPUQuota=150%") || !strings.Contains(got, "MemoryMax=536870912") {
		t.Fatalf("unexpected quotas: %q", got)
	}
	got, err = QuotaLines("4", "12g")
	if err != nil || !strings.Contains(got, "CPUQuota=400%") || !strings.Contains(got, "MemoryMax=12884901888") {
		t.Fatalf("unexpected quotas: %q err %v", got, err)
	}
	if _, err := QuotaLines("nope", ""); err == nil {
		t.Fatal("expected error for invalid cpus")
	}
	if _, err := QuotaLines("", "12xb"); err == nil {
		t.Fatal("expected error for invalid memory")
	}
	u := systemdUserUnit("ci-1", "/home/u/.gh-sr/runners/ci-1", "CPUQuota=200%\nMemoryMax=4294967296\n")
	if !strings.Contains(u, "CPUQuota=200%") || !strings.Contains(u, "MemoryMax=4294967296") {
		t.Fatalf("unit missing quotas:\n%s", u)
	}
}
