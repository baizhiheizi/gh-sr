package doctor

import (
	"fmt"
	"strings"
	"testing"

	"github.com/an-lee/gh-sr/internal/config"
	"github.com/an-lee/gh-sr/internal/host"
	"github.com/an-lee/gh-sr/internal/testutil"
)

// The benchmarks in this file measure the SSH round trips one full doctor
// host pass costs. The mock answers every command the healthy native path
// issues with the reply its parser consumes — batch scripts get one row per
// instance, plain probes get their OK token. The companion test pins the
// exact counts and asserts every check reached its healthy OK line (no
// short-circuit from a mock gap), which is what makes the counts meaningful:
// a check that bailed early would print a WARN and drop its round trips
// from the total.
//
// Scope: the counts cover the runHostChecks pass only, excluding the
// pre-pass OS detection (ensureDoctorHostOS). The fixture pins OS on the
// host config, so that round trip is not in the numbers below.

// batchScriptInstances extracts the instance names a batch script walks:
// the word list between `for <var> in` and the closing `; do`.
func batchScriptInstances(cmd, forToken string) []string {
	start := strings.Index(cmd, forToken)
	if start < 0 {
		return nil
	}
	rest := cmd[start+len(forToken):]
	end := strings.Index(rest, "; do")
	if end < 0 {
		return nil
	}
	fields := strings.Fields(rest[:end])
	for i, f := range fields {
		fields[i] = strings.Trim(f, `"`)
	}
	return fields
}

// doctorRunFn answers every remote command one full healthy doctor host
// pass issues for a host with the given configured instance names (the
// on-disk listings must mirror runners.yml or the orphan check warns).
func doctorRunFn(instances []string) func(cmd string) (string, error) {
	onDisk := strings.Join(instances, "\n")
	return func(cmd string) (string, error) {
		switch {
		case strings.Contains(cmd, "# ghsr-batch-disk-v3"):
			var b strings.Builder
			for _, inst := range batchScriptInstances(cmd, "for inst in") {
				fmt.Fprintf(&b, "%s\t4096\t1024\t512\t-1\n", inst)
			}
			return b.String(), nil
		case strings.Contains(cmd, "nproc"):
			return "8\n16777216\n", nil
		case strings.Contains(cmd, "getent hosts api.github.com"):
			return "ok", nil
		case strings.Contains(cmd, "command -v curl"):
			return "ok", nil
		case strings.Contains(cmd, "sudo -n true"):
			// checkLinuxSudo one-shot: uid gate + sudo probe in a single
			// round trip; "ok" means non-root with passwordless sudo.
			return "ok", nil
		case strings.Contains(cmd, "ghsr-runner-"):
			return onDisk + "\n", nil
		case strings.Contains(cmd, `ls -1 "$HOME/.gh-sr/runners"`):
			return onDisk + "\n", nil
		case strings.Contains(cmd, "echo yes || echo no"):
			return "yes", nil
		case strings.Contains(cmd, "echo $HOME"):
			return "/home/runner\n", nil
		}
		return "", nil
	}
}

// doctorRoundTripScenario is one runHostChecks configuration under
// measurement.
type doctorRoundTripScenario struct {
	runners []config.RunnerConfig
}

// runDoctorRoundTrips drives one full host pass through runHostChecks and
// returns the round-trip count, the rendered output, and the result
// counters.
func runDoctorRoundTrips(sc doctorRoundTripScenario) (int, string, Result) {
	var instances []string
	for i := range sc.runners {
		if sc.runners[i].Host == "h" {
			instances = append(instances, sc.runners[i].InstanceNames()...)
		}
	}
	mock := &testutil.RoundTripCounter{RunFn: doctorRunFn(instances)}
	h := host.NewHost("h", config.HostConfig{OS: "linux", Arch: "amd64", Addr: "local"})
	h.SetConn(mock)
	cfg := &config.Config{
		Hosts:   map[string]config.HostConfig{"h": {Addr: "local", OS: "linux", Arch: "amd64"}},
		Runners: sc.runners,
	}
	var buf strings.Builder
	var res Result
	runHostChecks(&buf, "h", h, sc.runners, cfg, &res)
	return mock.RoundTrips, buf.String(), res
}

// busyDoctorScenario is the busy-host shape: three native pools, five
// instances total, on one Linux host.
func busyDoctorScenario() doctorRoundTripScenario {
	return doctorRoundTripScenario{
		runners: []config.RunnerConfig{
			{Name: "n", Host: "h", Repo: "o/r", Count: 2},
			{Name: "c", Host: "h", Repo: "o/r", Count: 2},
			{Name: "aw", Host: "h", Repo: "o/r", Count: 1},
		},
	}
}

// nativeOnlyDoctorScenario is the quiet-host shape: one native runner on one
// instance.
func nativeOnlyDoctorScenario() doctorRoundTripScenario {
	return doctorRoundTripScenario{
		runners: []config.RunnerConfig{
			{Name: "n", Host: "h", Repo: "o/r", Count: 1},
		},
	}
}

// BenchmarkDoctorHostRoundTripsMixed5 measures one full doctor host pass on
// the busy-host shape (2+2+1 native instances on one host). The count covers
// the runHostChecks pass only — see the scope note at the top of this file.
func BenchmarkDoctorHostRoundTripsMixed5(b *testing.B) {
	sc := busyDoctorScenario()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rt, _, res := runDoctorRoundTrips(sc)
		if res.Warn != 0 || res.Fail != 0 {
			b.Fatalf("unhealthy pass: %+v", res)
		}
		b.StopTimer()
		b.ReportMetric(float64(rt), "round-trips/op")
		b.StartTimer()
	}
}

// BenchmarkDoctorHostRoundTripsNativeOnly1 measures one full doctor host
// pass for a single native runner. The count covers the runHostChecks pass
// only — see the scope note at the top of this file.
func BenchmarkDoctorHostRoundTripsNativeOnly1(b *testing.B) {
	sc := nativeOnlyDoctorScenario()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rt, _, res := runDoctorRoundTrips(sc)
		if res.Warn != 0 || res.Fail != 0 {
			b.Fatalf("unhealthy pass: %+v", res)
		}
		b.StopTimer()
		b.ReportMetric(float64(rt), "round-trips/op")
		b.StartTimer()
	}
}

// TestDoctorHostRoundTripsExact pins the healthy-pass round-trip counts and
// the integrity condition behind them: every check reaches its OK line, no
// check short-circuits into a WARN/FAIL (which would silently drop its
// round trips from the total), and the silent-healthy checks (orphans, disk)
// stay silent. These counts are the baseline the round-trip folds target.
func TestDoctorHostRoundTripsExact(t *testing.T) {
	t.Run("Mixed5", func(t *testing.T) {
		rt, out, res := runDoctorRoundTrips(busyDoctorScenario())
		if res.Warn != 0 || res.Fail != 0 {
			t.Fatalf("unhealthy pass: %+v\noutput:\n%s", res, out)
		}
		for _, want := range []string{
			"dns: resolves api.github.com",
			"native: curl and tar present",
			"native: instance n-1 installed",
			"native: instance n-2 installed",
			"native: instance c-1 installed",
			"native: instance c-2 installed",
			"native: instance aw-1 installed",
			"linux: non-root user has passwordless sudo",
			"capacity: 5 slot(s) on 8 core(s)",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("missing %q in output:\n%s", want, out)
			}
		}
		for _, unwanted := range []string{
			"[WARN]",
			"[FAIL]",
			"orphan runners:",
			"disk: instance",
		} {
			if strings.Contains(out, unwanted) {
				t.Errorf("unexpected %q in output:\n%s", unwanted, out)
			}
		}
		if rt != mixedRoundTrips {
			t.Errorf("round trips = %d, want %d (update the benchmark comment and fold baselines when this moves — down is progress)", rt, mixedRoundTrips)
		}
	})

	t.Run("NativeOnly1", func(t *testing.T) {
		rt, out, res := runDoctorRoundTrips(nativeOnlyDoctorScenario())
		if res.Warn != 0 || res.Fail != 0 {
			t.Fatalf("unhealthy pass: %+v\noutput:\n%s", res, out)
		}
		for _, want := range []string{
			"dns: resolves api.github.com",
			"native: curl and tar present",
			"native: instance n-1 installed",
			"linux: non-root user has passwordless sudo",
			"capacity: 1 slot(s) on 8 core(s)",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("missing %q in output:\n%s", want, out)
			}
		}
		for _, unwanted := range []string{
			"[WARN]",
			"[FAIL]",
			"orphan runners:",
			"disk: instance",
			"container:",
		} {
			if strings.Contains(out, unwanted) {
				t.Errorf("unexpected %q in output:\n%s", unwanted, out)
			}
		}
		if rt != nativeOnlyRoundTrips {
			t.Errorf("round trips = %d, want %d (update the benchmark comment and fold baselines when this moves — down is progress)", rt, nativeOnlyRoundTrips)
		}
	})
}

// Pinned healthy-pass round-trip counts (runHostChecks scope only). Updated
// when a fold lands or a check is added/removed.
const (
	mixedRoundTrips      = 13
	nativeOnlyRoundTrips = 9
)
