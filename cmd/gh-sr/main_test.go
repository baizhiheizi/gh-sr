package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/an-lee/gh-sr/internal/config"
	"github.com/spf13/cobra"
)

// The per-host service command groups (cache server, registry mirrors) are
// built from one spec, so they must expose the same subcommands — the only
// documented difference is that the cache server has a management API to
// prune, which the registry has no counterpart for.
func TestHostServiceCmdGroups(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		cmd  *cobra.Command
		want []string
	}{
		{name: "cache", cmd: cacheCmd(), want: []string{"deploy", "prune", "remove", "status"}},
		{name: "registry", cmd: registryCmd(), want: []string{"deploy", "remove", "status"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var got []string
			for _, sub := range tc.cmd.Commands() {
				got = append(got, sub.Name())
			}
			sort.Strings(got)

			if len(got) != len(tc.want) {
				t.Fatalf("subcommands = %v, want %v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("subcommands = %v, want %v", got, tc.want)
				}
			}
		})
	}
}

// The remove subcommand carries the --purge-data flag in both groups.
func TestHostServiceRemoveCmd_hasPurgeDataFlag(t *testing.T) {
	t.Parallel()

	for _, cmd := range []*cobra.Command{cacheCmd(), registryCmd()} {
		remove, _, err := cmd.Find([]string{"remove"})
		if err != nil {
			t.Fatalf("%s remove: %v", cmd.Name(), err)
		}
		flag := remove.Flags().Lookup("purge-data")
		if flag == nil {
			t.Errorf("%s remove: missing --purge-data flag", cmd.Name())
			continue
		}
		if flag.DefValue != "false" {
			t.Errorf("%s remove: --purge-data default = %q, want false", cmd.Name(), flag.DefValue)
		}
	}
}

// The shared builder must not leak one service's wording into the other.
func TestHostServiceCmdGroups_keepOwnWording(t *testing.T) {
	t.Parallel()

	cache := cacheCmd()
	registry := registryCmd()

	if cache.Name() != "cache" {
		t.Errorf("cache group name = %q", cache.Name())
	}
	if registry.Name() != "registry" {
		t.Errorf("registry group name = %q", registry.Name())
	}
	if cache.Short == registry.Short {
		t.Error("the two groups share the same short description")
	}
	if cache.Long == registry.Long {
		t.Error("the two groups share the same long description")
	}

	cacheRemove, _, err := cache.Find([]string{"remove"})
	if err != nil {
		t.Fatalf("cache remove: %v", err)
	}
	registryRemove, _, err := registry.Find([]string{"remove"})
	if err != nil {
		t.Fatalf("registry remove: %v", err)
	}
	if cacheRemove.Long == registryRemove.Long {
		t.Error("the two remove subcommands share the same long description")
	}
}

const editTestValidConfigYAML = "hosts:\n  h1:\n    addr: user@10.0.0.1\nrunners:\n  - name: r1\n    repo: o/r\n    host: h1\n"

// isolateEditEnv points HOME at a temp dir (so session.Load's BootstrapEnv
// sees no ~/.gh-sr/env) and clears GH_SR_CONFIG, then aims the package-level
// cfgFile flag at path. t.Setenv forbids parallel tests, so the tests using
// this run serially.
func isolateEditEnv(t *testing.T, cfgPath string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GH_SR_CONFIG", "")
	old := cfgFile
	cfgFile = cfgPath
	t.Cleanup(func() { cfgFile = old })
}

// writeEditTestConfig writes content to a temp runners.yml and returns its path.
func writeEditTestConfig(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "runners.yml")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// setEditScript sets VISUAL to a temp shell script so editor.Open launches
// it with the opened file as $1; the script is the stand-in for the user's
// editor session.
func setEditScript(t *testing.T, body string) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "fake-editor.sh")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("VISUAL", p)
}

// captureStdout mirrors internal/tui's captureStdout: runConfigEditor writes
// directly to os.Stdout via fmt.Println, so the test swaps it with a pipe
// (drained on a goroutine before fn writes) to observe the report line.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	orig := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	os.Stdout = w

	var buf bytes.Buffer
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(&buf, r)
		close(done)
	}()

	fn()
	_ = w.Close()
	<-done
	_ = r.Close()
	os.Stdout = orig
	return buf.String()
}

// TestRunConfigEditor_pinsReportAndWording pins the shared edit-validate
// spine: a successful edit reloads the session and reports "Config is
// valid." on stdout, while a corrupting edit surfaces the reload failure
// with the command-specific wording intact ("after edit" vs "after editing
// env") — the exact strings the two commands must keep distinct.
func TestRunConfigEditor_pinsReportAndWording(t *testing.T) {
	t.Run("valid edit reports Config is valid", func(t *testing.T) {
		cfgPath := writeEditTestConfig(t, editTestValidConfigYAML)
		isolateEditEnv(t, cfgPath)
		setEditScript(t, "exit 0\n")

		var err error
		out := captureStdout(t, func() { err = runConfigEditor(cfgPath, "edit") })
		if err != nil {
			t.Fatalf("runConfigEditor = %v, want nil", err)
		}
		if out != "Config is valid.\n" {
			t.Errorf("stdout = %q, want %q", out, "Config is valid.\n")
		}
	})

	t.Run("corrupting edit fails with edit wording", func(t *testing.T) {
		cfgPath := writeEditTestConfig(t, editTestValidConfigYAML)
		isolateEditEnv(t, cfgPath)
		setEditScript(t, "printf '\tbogus: [\n' >> \"$1\"\n")

		err := runConfigEditor(cfgPath, "edit")
		if err == nil {
			t.Fatal("runConfigEditor = nil, want config-invalid error")
		}
		if !strings.HasPrefix(err.Error(), "config invalid after edit: ") {
			t.Errorf("error = %q, want prefix %q", err.Error(), "config invalid after edit: ")
		}
	})

	t.Run("corrupting edit fails with editing-env wording", func(t *testing.T) {
		// The env edit validates the whole session via cfgFile, so a config
		// that is broken independently of the env file (here: missing) must
		// surface with the env-specific wording.
		isolateEditEnv(t, filepath.Join(t.TempDir(), "missing.yml"))
		setEditScript(t, "exit 0\n")

		err := runConfigEditor("/irrelevant/env/path", "editing env")
		if err == nil {
			t.Fatal("runConfigEditor = nil, want config-invalid error")
		}
		if !strings.HasPrefix(err.Error(), "config invalid after editing env: ") {
			t.Errorf("error = %q, want prefix %q", err.Error(), "config invalid after editing env: ")
		}
	})
}

// TestConfigEditCmd_reportsInvalidAfterEdit pins the end-to-end contract of
// `gh sr config edit`: the editor runs on the resolved config file and a bad
// edit still reports "config invalid after edit" (issue #696 acceptance).
func TestConfigEditCmd_reportsInvalidAfterEdit(t *testing.T) {
	cfgPath := writeEditTestConfig(t, editTestValidConfigYAML)
	isolateEditEnv(t, cfgPath)
	setEditScript(t, "printf '\tbogus: [\n' >> \"$1\"\n")

	var err error
	captureStdout(t, func() { err = configEditCmd().Execute() })
	if err == nil {
		t.Fatal("config edit = nil, want config-invalid error")
	}
	if !strings.HasPrefix(err.Error(), "config invalid after edit: ") {
		t.Errorf("error = %q, want prefix %q", err.Error(), "config invalid after edit: ")
	}
}

// TestConfigEditEnvCmd_createsEnvFileBeforeEdit pins the command's distinct
// front half: when ~/.gh-sr/env is missing, EnsureEnvFile creates it from the
// template before the editor opens it, and a clean edit still validates and
// reports "Config is valid." (issue #696 acceptance).
func TestConfigEditEnvCmd_createsEnvFileBeforeEdit(t *testing.T) {
	cfgPath := writeEditTestConfig(t, editTestValidConfigYAML)
	isolateEditEnv(t, cfgPath)
	setEditScript(t, "exit 0\n")

	envPath, err := config.EnvFilePath()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(envPath); !os.IsNotExist(err) {
		t.Fatalf("env file %s should not exist before the command", envPath)
	}

	var cmdErr error
	out := captureStdout(t, func() { cmdErr = configEditEnvCmd().Execute() })
	if cmdErr != nil {
		t.Fatalf("config edit-env = %v, want nil", cmdErr)
	}
	if _, err := os.Stat(envPath); err != nil {
		t.Errorf("env file %s must exist after edit-env: %v", envPath, err)
	}
	if out != "Config is valid.\n" {
		t.Errorf("stdout = %q, want %q", out, "Config is valid.\n")
	}
}

// TestConfigEditEnvCmd_reportsInvalidAfterEditingEnv pins the env command's
// end-to-end wording: a broken session after the edit reports "config invalid
// after editing env", not the plain "after edit" wording of config edit.
func TestConfigEditEnvCmd_reportsInvalidAfterEditingEnv(t *testing.T) {
	// A missing config file makes loadSession fail regardless of the env edit.
	cfgPath := filepath.Join(t.TempDir(), "missing.yml")
	isolateEditEnv(t, cfgPath)
	setEditScript(t, "exit 0\n")

	var err error
	captureStdout(t, func() { err = configEditEnvCmd().Execute() })
	if err == nil {
		t.Fatal("config edit-env = nil, want config-invalid error")
	}
	if !strings.HasPrefix(err.Error(), "config invalid after editing env: ") {
		t.Errorf("error = %q, want prefix %q", err.Error(), "config invalid after editing env: ")
	}
}
