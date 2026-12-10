package runner

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestJobCompletedHookContentGuardsOwnership pins the 2026-12-10 incident
// fix at the content level: the between-jobs sweep must never kill by
// process name alone. Native runners share the host PID namespace, so an
// unfiltered `pkill -x ruby`/`pkill '^dart'` also matches host processes
// that merely share a comm (a user's Chrome, production Ruby services) —
// the container-era hook this was transplanted from could only see its
// own container. The hook must instead prove ownership via this runner's
// _work tree, and must still clear the current-job marker.
func TestJobCompletedHookContentGuardsOwnership(t *testing.T) {
	for _, killed := range []string{"pkill -x", "pkill '^dart'", `pkill "^dart"`} {
		if strings.Contains(jobCompletedHookContent, killed) {
			t.Errorf("job-completed hook contains unfiltered kill %q; the sweep must ownership-filter by _work before killing", killed)
		}
	}
	for _, want := range []string{
		"current-job", // marker removal retained alongside the sweep
		"_work",       // ownership root derived from the hook path
		"/proc/",      // cwd/cmdline ownership evidence
		"pgrep -x",    // name allow-list still gates candidates
		"_in_work",    // ownership check precedes every kill
	} {
		if !strings.Contains(jobCompletedHookContent, want) {
			t.Errorf("job-completed hook is missing %q:\n%s", want, jobCompletedHookContent)
		}
	}
}

// trackedProc is a spawned stand-in process; exited reports its liveness
// without consuming the Wait result (cleanup always drains it).
type trackedProc struct {
	cmd    *exec.Cmd
	done   chan error
	exited atomic.Bool
}

func spawnTracked(t *testing.T, name, dir string, args ...string) *trackedProc {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	if err := cmd.Start(); err != nil {
		t.Fatalf("spawn %s (dir %s): %v", name, dir, err)
	}
	p := &trackedProc{cmd: cmd, done: make(chan error, 1)}
	go func() {
		err := cmd.Wait()
		p.exited.Store(true)
		p.done <- err
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-p.done
	})
	return p
}

func (p *trackedProc) hasExited() bool { return p.exited.Load() }

func copyBinaryNamed(t *testing.T, src, dir, name string) string {
	t.Helper()
	in, err := os.Open(src)
	if err != nil {
		t.Fatalf("open %s: %v", src, err)
	}
	defer in.Close()
	dst := filepath.Join(dir, name)
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		t.Fatalf("create %s: %v", dst, err)
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		t.Fatalf("copy %s -> %s: %v", src, dst, err)
	}
	if err := out.Close(); err != nil {
		t.Fatalf("close %s: %v", dst, err)
	}
	return dst
}

// TestJobCompletedHookSweepsOnlyOwnedProcesses is the functional half of
// the incident regression: a leftover named ruby/chrome whose cwd is in
// this runner's _work dies, while same-named processes outside _work
// (host services, the user's browser, a sibling runner's job) survive,
// and the current-job marker is removed. Linux-only: the hook's
// ownership evidence is /proc-based by design.
func TestJobCompletedHookSweepsOnlyOwnedProcesses(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skipf("job-completed ownership sweep is /proc-based; skipping on %s", runtime.GOOS)
	}
	for _, tool := range []string{"bash", "sleep", "pgrep"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("required tool %q not on PATH: %v", tool, err)
		}
	}
	sleepBin, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip(err)
	}

	root := t.TempDir()
	runnerRoot := filepath.Join(root, "runner")
	hooksDir := filepath.Join(runnerRoot, "hooks")
	workWS := filepath.Join(runnerRoot, "_work", "ws")
	outside := filepath.Join(root, "outside")
	siblingWS := filepath.Join(root, "runner2", "_work", "ws")
	for _, d := range []string{hooksDir, workWS, outside, siblingWS} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	hookPath := filepath.Join(hooksDir, "job-completed.sh")
	if err := os.WriteFile(hookPath, []byte(jobCompletedHookContent), 0o755); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(runnerRoot, "current-job")
	if err := os.WriteFile(marker, []byte("owner/repo · CI\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Copies of sleep under the comm names the sweep targets: a job
	// leftover (cwd in _work) must die, a same-named host process
	// (cwd elsewhere, incl. a sibling runner's _work) must live.
	rubyBin := copyBinaryNamed(t, sleepBin, root, "ruby")
	chromeBin := copyBinaryNamed(t, sleepBin, root, "chrome")

	insideRuby := spawnTracked(t, rubyBin, workWS, "300")
	outsideRuby := spawnTracked(t, rubyBin, outside, "300")
	insideChrome := spawnTracked(t, chromeBin, workWS, "300")
	outsideChrome := spawnTracked(t, chromeBin, outside, "300")
	siblingRuby := spawnTracked(t, rubyBin, siblingWS, "300")

	// Ownership via cmdline: cwd outside _work but argv names a file
	// inside it (tail -f), comm=ruby via the copied binary name.
	var cmdlineRuby *trackedProc
	if tailBin, terr := exec.LookPath("tail"); terr == nil {
		// comm follows the executable basename; use a dir entry named
		// exactly "ruby" in its own subdir to keep comm=ruby.
		sub := filepath.Join(root, "tailbin")
		if err := os.MkdirAll(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		tailRuby := copyBinaryNamed(t, tailBin, sub, "ruby")
		target := filepath.Join(workWS, "watched.log")
		if err := os.WriteFile(target, []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		cmdlineRuby = spawnTracked(t, tailRuby, outside, "-f", target)
	}

	// Run the hook the way the runner does: bash -e <abs path>, cwd in
	// the job's workspace.
	hook := exec.Command("bash", "-e", hookPath)
	hook.Dir = workWS
	out, err := hook.CombinedOutput()
	if err != nil {
		t.Fatalf("hook failed: %v\n%s", err, out)
	}

	for name, p := range map[string]*trackedProc{
		"ruby in _work":    insideRuby,
		"chrome in _work":  insideChrome,
		"ruby cmdline-own": cmdlineRuby, // nil when tail unavailable
	} {
		if p == nil {
			continue
		}
		deadline := time.Now().Add(3 * time.Second)
		for !p.hasExited() && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}
		if !p.hasExited() {
			t.Errorf("%s survived the sweep; want killed", name)
		}
	}
	// Give the hook's kills a beat to land, then assert survivors live.
	time.Sleep(200 * time.Millisecond)
	for name, p := range map[string]*trackedProc{
		"ruby outside _work":    outsideRuby,
		"chrome outside _work":  outsideChrome,
		"ruby in sibling _work": siblingRuby,
	} {
		if p.hasExited() {
			t.Errorf("%s was killed by another runner's hook; want alive", name)
		}
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Errorf("current-job marker not removed (stat err=%v)", err)
	}
}
