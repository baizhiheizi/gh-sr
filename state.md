---
name: efficiency-improver-state
description: Efficiency Improver persistent state — last run, work in progress, discovered commands, validated optimization patterns, and the energy-efficiency backlog for baizhiheizi/gh-sr.
metadata:
  type: project
---

## Last Run

- Date: 2026-12-03
- Run ID: 47187440318
- Round-robin slot: **Task 3 (doctor gateway hoist) + Task 4 verification + Task 7 (new-month rollover)**.

## Work This Run

- **Task 4 verification**: PRs **#661** (RT fixture) + **#662** (sudo fold) both closed 2026-11-20 and **absorbed to main** (verified: `roundtrip_bench_test.go` + `linuxSudoProbeScript` on main; benchmarks hold). No open `[efficiency-improver]` PRs remain.
- **Gateway hoist implemented** (top backlog item): `dockerutil.GatewayOnce` memoized resolver (`IP()` lazy-once; `EffectiveBind(bind)` short-circuits explicit binds without resolving). New variants `cache.Settings.RunnerURLWithGateway(g)`, `registry.Settings.RunnerURLWithGateway(g)`, `registry.InspectWithGateway(h,s,g)` — resolve conditions stay inside each package; URL precedence untouched; non-doctor paths untouched. `runHostChecks` creates one memo per pass, threads into cache/registry checks + failMsg closures. Fixture pins updated 27→23 (test comment "down is progress").
- **PR created**: branch `efficiency/doctor-gateway-hoist` (single commit), draft, temporary id `#699` (real number not visible during run — find via search title "share one docker0 gateway resolve").
- **Task 7 rollover**: `[efficiency-improver] Monthly Activity 2026-12` created (temp id `#700`); **#602 (2026-11) closed** via `update_issue` status:closed + append note (target:'*' confirmed working — issue_number honored).
- Task 5: no comments — no open efficiency-labeled issues other than monthly tracker (anti-spam).

## Measurements

| Benchmark | Before | After (this run) |
| --------- | ------ | ---------------- |
| DoctorHostRoundTripsMixed5 | 27.00 RT, 40288 B/op, 388 allocs | **23.00 RT, 38945 B/op, 380 allocs** |
| DoctorHostRoundTripsNativeOnly1 | 8.000 RT | 8.000 RT (gateway never touched) |
| ManagerStatusRoundTrips Native1/4/16, Container4 | — | 1.000 each (held) |
| ManagerStatusRoundTripsNative4Fallback | — | 5.000 RT (absorbed main) |

Doctor RT anatomy of the 23: DNS 1, native tools 1, native install 2, sudo 1, prereqs 1, container install 1, inner hygiene 2, cache 3 (Inspect-one-shot + exec probe + EffectiveBind), registry 7 (Inspect 2 [gw shared + $HOME + batch → wait: Inspect batch+home+shared-gw = still 3 lines… exact: Inspect 3−1 shared-gw], probe 3−1, docker ps -a 1, EffectiveBind 1−1 shared), extras 2, orphans 2, disk 2. Gateway now resolved **once per pass** (was 5×).

KEY follow-up: cache Inspect one-shot still embeds its own shell-side gateway probe (folded RT, cannot share the memo) — irrelevant unless the full single-probe redesign lands.

## Tooling limits (unchanged, important)

- safeoutputs-created issues/PRs unreadable via MCP (integrity filter). `update_issue` on arbitrary issues WORKS (target:'*'): status close + append verified this run. PR/issue numbers not visible during run — reference by branch/title or temp-id in bodies (auto-replaced).
- search_pull_requests fields: `head`/`merged` invalid.
- Maintainer pattern: agent PRs closed unmerged, changes squashed onto main. Check git log/file presence before assuming rejection.

## Open Items

- PR `efficiency/doctor-gateway-hoist` (#699) awaiting review (Task 4 next run: check closed/absorbed per pattern).
- `[efficiency-improver] Monthly Activity 2026-12` = new issue (number unknown; title-searchable). #602 closed.

## Discovered Commands (validated, unchanged)

```bash
GOTOOLCHAIN=auto go build ./... ; GOTOOLCHAIN=auto go vet ./... ; gofmt -l .   # all clean
GOTOOLCHAIN=auto go test ./... -race -count=1
make bench / make bench-save / make ci
GOTOOLCHAIN=auto go test ./internal/doctor/ -run='^$' -bench='DoctorHostRoundTrips' -benchmem -count=3 -benchtime=300ms
GOTOOLCHAIN=auto go test ./internal/runner/ -run='^$' -bench='RoundTrips' -benchmem
```

## Validated Optimization Patterns

- **Memoized remote-value resolver** (this run): lazy struct + condition-stays-with-owner variants — explicit-bind hosts stay 0-RT; thread through checks AND their failMsg closures; update fixture pins in same change.
- Fork-assisted fixture building; route order: tagged batch scripts (`@@begin:`, `@@m:`, cache one-shot) MUST route before plain-probe substrings they embed.
- Real-sh scenario test for any new remote state machine; one-shot token contract pattern (distinct tokens per outcome).
- `internal/probe` wire format (tags `@@tag:i|tail`, probe.Writer.Echo, probe.Lines parse).
- Benchmarks FLAT-named; exact-count RT assertions double as regression gates.
- `GOTOOLCHAIN=auto` everywhere; go.mod needs go 1.26.

## Backlog (re-scanned 2026-12-03, post-hoist)

- **MEDIUM — Network/IO:** doctor native-install check batch (checkNativeRunnerInstall doctor.go:526, `NativeRunnerConfigPresent` 1 RT/instance → probe batch like ProbeContainersBatch; 2→1 per pass).
- **MEDIUM — Network/IO:** doctor D1: checkOrphanRunners re-lists dirs already fetched by checkRunnerDiskUsage inventory — pass through, −1-2 RT. D3: runnerContainerHasEnv + curl probe fold per container (−2 RT).
- **MEDIUM — Network/IO:** ops/service.go per-instance loops: ServiceStatus 2N RT (autostart.Status = Detect + active), ServiceInstall ~3-4N (ConfigPresent + remoteHome host-invariant per instance + install), ServiceUninstall 2N. Batch via internal/probe; minimal first step: hoist remoteHome per host. Lower priority (admin ops, not hot loops).
- **LOW-MEDIUM:** doctor full single-probe redesign (~23→~4 RT) — needs D-items first.
- **LOW:** dashboard.View() TUI allocations; cache TTL/expiry policies; cache Prune gateway resolve re-verify (cache.go:424 Prune still resolves its own gateway — could take GatewayOnce too, only worth it with other folds).
- RESOLVED: gateway hoist (PR this run); #595 benchstat sub-benchmarks (absorbed #580); doctor RT measurement (#661); sudo fold (#662); Manager.Status batch (absorbed #633); cache.Inspect fold (absorbed).

## Last-Run Task Rotation

| Task | Last run | Status |
| ---- | -------- | ------ |
| 1 — discover/validate commands | 2026-12-03 | re-validated (build/vet/fmt/race/RT benches all green) |
| 2 — identify opportunities | 2026-11-19 | backlog re-scanned 2026-12-03 during hoist implementation |
| 3 — implement improvements | 2026-12-03 | gateway hoist → PR (draft) |
| 4 — maintain PRs | 2026-12-03 | #661/#662 confirmed absorbed; hoist PR now pending |
| 5 — comment on efficiency issues | 2026-12-03 | no candidates — no comment by design |
| 6 — measurement infrastructure | 2026-11-19 | fixture on main; reused this run |
| 7 — monthly activity summary | 2026-12-03 | 2026-12 issue created; #602 closed |
