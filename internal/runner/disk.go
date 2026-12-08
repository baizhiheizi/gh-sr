package runner

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/an-lee/gh-sr/internal/autostart"
	"github.com/an-lee/gh-sr/internal/config"
	"github.com/an-lee/gh-sr/internal/host"
	"github.com/an-lee/gh-sr/internal/hostshell"
)

// diskWarnThresholdGiB is the doctor warning threshold for runner state directories.
const diskWarnThresholdGiB = 50

// danglingVolumeWarnThreshold is the number of dangling anonymous volumes in a
// container-mode runner's inner Docker above which doctor warns. A workflow
// that runs VOLUME-declaring service images (postgres, redis) and removes them
// without `docker rm -v` leaks one volume per job; a healthy runner that gets
// its daily prune stays near zero, so triple digits mean the sweep is not
// running (or the leak is faster than once an hour).
const danglingVolumeWarnThreshold = 100

// DiskUsageEntry reports disk consumption for one runner instance directory.
type DiskUsageEntry struct {
	Instance        string
	Host            string
	Path            string
	Orphan          bool
	Mode            string // "native" or "container"
	Busy            bool
	Remote          string // GitHub status when known
	TotalBytes      int64
	WorkBytes       int64
	TempBytes       int64
	DockerDataBytes int64
	OtherBytes      int64
	// DanglingVolumes counts anonymous volumes in a container-mode runner's
	// inner Docker that no container (running or stopped) references any more.
	// They are pure garbage: `disk prune` removes them by default. 0 for
	// native runners and when the container could not be queried.
	DanglingVolumes int64
	// NoDataCow reports whether the instance dir and its docker-data subdir
	// carry btrfs nodatacow (chattr +C), which keeps the inner Docker's
	// synced metadata writes off the COW + compression path. NoDataCowKnown
	// is false off btrfs (and when lsattr/stat could not tell).
	NoDataCow      bool
	NoDataCowKnown bool
	Err            error
}

// PruneOptions configures PruneInstance.
type PruneOptions struct {
	DryRun         bool
	PruneCache     bool // also prune inner Docker cache (docker-data); default keeps cache
	IncludeOrphans bool
	// KeepVolumes disables the default garbage sweep inside container-mode
	// runners (dangling anonymous volumes + untagged images). The sweep is on
	// by default because nothing can reference those objects any more, so it
	// never costs a re-pull — unlike --prune-cache.
	KeepVolumes bool
}

// PruneResult summarizes one prune attempt.
type PruneResult struct {
	Instance string
	Host     string
	Skipped  bool
	Reason   string
	Actions  []string
	Err      error
}

// DiskWarnThresholdBytes is diskWarnThresholdGiB as bytes.
func DiskWarnThresholdBytes() int64 {
	return int64(diskWarnThresholdGiB) * 1024 * 1024 * 1024
}

// DanglingVolumeWarnThreshold is danglingVolumeWarnThreshold as int64.
func DanglingVolumeWarnThreshold() int64 {
	return danglingVolumeWarnThreshold
}

// SafeRunnerInstanceName reports whether name is safe to embed in remote shell paths.
func SafeRunnerInstanceName(name string) error {
	if name == "" || name == "." || name == ".." {
		return fmt.Errorf("invalid instance name %q", name)
	}
	if strings.ContainsAny(name, "/\\\x00\n\r") {
		return fmt.Errorf("invalid instance name %q", name)
	}
	if strings.ContainsAny(name, `;"|&<>$`+"`") {
		return fmt.Errorf("invalid instance name %q", name)
	}
	return nil
}

// posixInstanceEscaper escapes an instance name for embedding inside a POSIX
// double-quoted shell string. The replacement set is the same one that the
// earlier per-call strings.NewReplacer used; promoting it to a package-level
// value lets posixRunnerDirVar (called by posixScriptHeader, which is invoked
// from clearWorkTempPOSIX and removeDirTreePOSIX) skip
// the per-call Replacer allocation. Replacer.Replace is safe for concurrent
// use, so a single shared instance is fine.
var posixInstanceEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "$", `\$`, "`", "\\`")

func posixRunnerDirVar(instance string) string {
	// Hand-rolled `dir="$HOME/.gh-sr/runners/<escaped>"` avoids the
	// fmt.Sprintf allocation chain; the literal prefix is constant so we just
	// concatenate and return. Worst-case output length is the prefix length
	// (27) plus 2× the input length (every input rune is escaped) — well under
	// any reasonable cap.
	const prefix = `dir="$HOME/.gh-sr/runners/`
	var buf strings.Builder
	buf.Grow(len(prefix) + 2*len(instance) + 2)
	buf.WriteString(prefix)
	buf.WriteString(posixInstanceEscaper.Replace(instance))
	buf.WriteString(`"`)
	return buf.String()
}

func posixScriptHeader(instance string) string {
	return "set -e\n" + posixRunnerDirVar(instance) + "\n"
}

// containerEscalation returns the "docker inspect → start if down → exec if up"
// shell snippet. shellCmd is run via `sh -c` inside the container, so callers
// can pass compound commands like `for sub in ...; do ...; done` without
// re-quoting. When the docker CLI is unavailable or the container cannot be
// started, the snippet is a no-op; the surrounding script must still degrade
// gracefully when the inner command never runs.
func containerEscalation(containerName, shellCmd string) string {
	q := QuoteContainerName(containerName)
	execCmd := dockerExecCommand(containerName, "sh -c "+hostshell.PosixSingleQuote(shellCmd))
	return fmt.Sprintf(`
if command -v docker >/dev/null 2>&1; then
  if ! docker inspect --format='{{.State.Running}}' %s 2>/dev/null | grep -q true; then
    docker start %s >/dev/null 2>&1 || true
  fi
  if docker inspect --format='{{.State.Running}}' %s 2>/dev/null | grep -q true; then
    %s || true
  fi
fi
`, q, q, q, execCmd)
}

// passwordlessSudo returns the hostshell.LinuxElevatePreludeSoft fragment used
// by disk-prune scripts that need non-interactive root or passwordless sudo
// over SSH. The soft variant is required because these scripts run several
// elevated commands sequentially (clearWorkTempPOSIX, removeDirTreePOSIX) and
// must keep going when one fails so the user sees each per-command outcome.
// Callers gate usage of "$SUDO" with `if [ -n "$SUDO" ] || [ "$(id -u)" -eq 0 ]`
// (or similar) so the empty-string case falls through to a non-elevated attempt
// that surfaces the real permission error.
//
// This thin wrapper exists for symmetry with internal/runner/sudo.go and so the
// test can call a package-local name.
func passwordlessSudo() string {
	return hostshell.LinuxElevatePreludeSoft()
}

// ListRunnerInstanceDirs returns subdirectory names under ~/.gh-sr/runners on the host.
// Names that fail SafeRunnerInstanceName are omitted.
func ListRunnerInstanceDirs(h *host.Host) ([]string, error) {
	raw, err := runOnHostOS(h,
		func() ([]string, error) {
			ps := `$base = Join-Path $env:USERPROFILE '.gh-sr\runners'; if (Test-Path $base) { Get-ChildItem -Path $base -Directory -ErrorAction SilentlyContinue | ForEach-Object { $_.Name } }`
			out, err := h.RunShell(ps)
			if err != nil {
				return nil, err
			}
			return splitNonEmptyLines(out), nil
		},
		func() ([]string, error) {
			out, err := h.Run(`ls -1 "$HOME/.gh-sr/runners" 2>/dev/null || true`)
			if err != nil {
				return nil, err
			}
			return splitNonEmptyLines(out), nil
		},
	)
	if err != nil {
		return nil, err
	}
	var safe []string
	for _, name := range raw {
		if SafeRunnerInstanceName(name) == nil {
			safe = append(safe, name)
		}
	}
	return safe, nil
}

func splitNonEmptyLines(s string) []string {
	// SplitSeq avoids the upfront []string allocation that strings.Split makes
	// for the full output of the per-host `ls -1 ~/.gh-sr/runners` (or PowerShell
	// Get-ChildItem) command. The returned slice is what callers consume, so the
	// caller-side allocation is unchanged; only the intermediate slice is removed.
	var out []string
	for line := range strings.SplitSeq(s, "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			out = append(out, line)
		}
	}
	return out
}

// dirSizesResult bundles the size buckets the remote sizing scripts
// collect on the host so they can flow through runOnHostOS's generic dispatch
// (the helper returns a single value, and the sizing helpers need to ship
// these values back).
type dirSizesResult struct {
	total, work, temp, dockerData int64
	dangling                      int64
	// nocow: 1 = instance dir and docker-data are nodatacow, 0 = btrfs without
	// the flag, -1 = unknown (not btrfs, or lsattr/stat unavailable).
	nocow int64
}

// buildDirSizesBatchPOSIXScript returns the shell script that
// `dirSizesBatchPOSIX` runs on the remote host. It walks each instance's
// `du` tree with a single depth-1 pass and emits one tab-separated
// "instance total work temp docker dangling" line per instance over a single
// SSH round-trip. The `du --max-depth`/`du -d` probe preserves the GNU/BSD
// portability contract.
//
// Container-mode runners additionally get docker-data and the dangling
// anonymous volume count measured from INSIDE the container (one
// `docker exec` per instance, see containerMeasureBlock). The inner dockerd
// creates docker-data as root:root 0700, so the host user's `du` gets EACCES
// and silently skips it — which is how `gh sr disk` used to report ~100 GiB
// for runners that actually held 2.3 TiB of leaked volumes.
//
// Instance names are emitted via `printf %q` so embedded spaces, tabs, and
// quote-metacharacters still in the safe-set (e.g. `'`, `*`) are passed
// verbatim to POSIX shell. `SafeRunnerInstanceName` already rejects the
// shell-dangerous set (`; " | & < > $ \` / \\`); the printf %q layer is
// defense-in-depth for the remaining characters.
func buildDirSizesBatchPOSIXScript(instances []string, containers map[string]bool) string {
	var b strings.Builder
	b.WriteString("# ghsr-batch-disk-v3\n")
	b.WriteString("set -e\n")
	b.WriteString(`base="$HOME/.gh-sr/runners"` + "\n")
	b.WriteString("for inst in")
	for _, inst := range instances {
		b.WriteByte(' ')
		b.WriteString(strconv.Quote(inst))
	}
	b.WriteString("; do\n")
	b.WriteString(`  dir="$base/$inst"` + "\n")
	b.WriteString(`  if [ ! -d "$dir" ]; then printf '%s\t0\t0\t0\t0\t0\t-1\n' "$inst"; continue; fi` + "\n")
	b.WriteString(`  if du --max-depth=0 "$dir" >/dev/null 2>&1; then` + "\n")
	b.WriteString(`    out=$(du --max-depth=1 -k "$dir" 2>/dev/null || true)` + "\n")
	b.WriteString("  else\n")
	b.WriteString(`    out=$(du -d 1 -k "$dir" 2>/dev/null || true)` + "\n")
	b.WriteString("  fi\n")
	b.WriteString(`  if [ -z "$out" ]; then printf '%s\t0\t0\t0\t0\t0\t-1\n' "$inst"; continue; fi` + "\n")
	// docker_du is what the host user's du could see of docker-data (0 when
	// the directory is root-only); docker is the authoritative figure.
	b.WriteString("  total=0; work=0; temp=0; docker=0; docker_du=0; dangling=0; nocow=-1\n")
	b.WriteString(`  total_name=$(basename "$dir")` + "\n")
	b.WriteString(`  while read -r size path; do` + "\n")
	b.WriteString(`    [ -z "$path" ] && continue` + "\n")
	b.WriteString(`    case "$(basename "$path")" in` + "\n")
	b.WriteString(`      "$total_name") total=$((size * 1024)) ;;` + "\n")
	b.WriteString(`      _work)         work=$((size * 1024)) ;;` + "\n")
	b.WriteString(`      _temp)         temp=$((size * 1024)) ;;` + "\n")
	b.WriteString(`      docker-data)   docker_du=$((size * 1024)) ;;` + "\n")
	b.WriteString("    esac\n")
	b.WriteString(`  done <<< "$out"` + "\n")
	b.WriteString("  docker=$docker_du\n")
	b.WriteString("  cdock=\"\"\n")
	b.WriteString(containerMeasureBlock(containers))
	b.WriteString(noDataCowMeasureBlock())
	b.WriteString(`  printf '%s\t%s\t%s\t%s\t%s\t%s\t%s\n' "$inst" "$total" "$work" "$temp" "$docker" "$dangling" "$nocow"` + "\n")
	b.WriteString("done\n")
	return b.String()
}

// containerMeasureBlock returns the per-instance shell block that measures
// docker-data and the dangling anonymous volume count from inside the runner
// container with ONE `docker exec`. Only the container-mode instances in
// containers take the exec path; the block is a no-op for the others so a
// native fleet pays no extra round-trips. The container name is derived from
// the instance name (`gh-sr-<instance>`, see ContainerDockerName) instead of
// being spliced into the script, and instance matching uses `[ = ]` string
// comparison rather than a `case` pattern so a `*` in a safe-set name cannot
// glob-match another instance.
//
// The inner command prints three lines: `du -sk` of docker-data (the instance
// dir is mounted at /runner-state in the container), the count of dangling
// anonymous volumes (64-hex names, i.e. never a named volume), and whether
// docker-data carries nodatacow (1/0). A missing container or a down inner
// dockerd yields no parseable numbers, and the du-derived figures stand.
func containerMeasureBlock(containers map[string]bool) string {
	var b strings.Builder
	b.WriteString("  cname=\"\"\n")
	if len(containers) == 0 {
		return b.String()
	}
	names := make([]string, 0, len(containers))
	for inst := range containers {
		names = append(names, inst)
	}
	sort.Strings(names)
	b.WriteString("  if")
	for i, inst := range names {
		if i > 0 {
			b.WriteString(" ||")
		}
		b.WriteString(` [ "$inst" = ` + strconv.Quote(inst) + ` ]`)
	}
	b.WriteString(`; then cname="gh-sr-$inst"; fi` + "\n")
	b.WriteString(`  if [ -n "$cname" ] && command -v docker >/dev/null 2>&1; then` + "\n")
	b.WriteString("    cout=$(docker exec \"$cname\" sh -c 'du -sk /runner-state/docker-data 2>/dev/null | cut -f1; docker volume ls -qf dangling=true 2>/dev/null | grep -cE \"^[0-9a-f]{64}$\"; lsattr -d /runner-state/docker-data 2>/dev/null | cut -c1-20 | grep -q C && echo 1 || echo 0' 2>/dev/null || true)\n")
	b.WriteString(`    csize=$(printf '%s\n' "$cout" | sed -n 1p | tr -d '[:space:]')` + "\n")
	b.WriteString(`    cdang=$(printf '%s\n' "$cout" | sed -n 2p | tr -d '[:space:]')` + "\n")
	// Third line: whether docker-data (root-owned 0700, so only readable from
	// inside the container) carries nodatacow; consumed by noDataCowMeasureBlock.
	b.WriteString(`    cdock=$(printf '%s\n' "$cout" | sed -n 3p | tr -d '[:space:]')` + "\n")
	// Replace the host-side docker-data figure with the in-container one and
	// fold it into the total (du's total excluded an unreadable docker-data).
	b.WriteString(`    case "$csize" in ''|*[!0-9]*) ;; *) docker=$((csize * 1024)); total=$((total - docker_du + docker)); if [ "$total" -lt 0 ]; then total=0; fi ;; esac` + "\n")
	b.WriteString(`    case "$cdang" in ''|*[!0-9]*) ;; *) dangling=$cdang ;; esac` + "\n")
	b.WriteString("  fi\n")
	return b.String()
}

// noDataCowMeasureBlock returns the per-instance shell block that reports
// whether the instance dir and its docker-data subdir are nodatacow on btrfs
// (the flag gh-sr sets at instance creation and rebuild, see
// hostshell.PosixNoDataCow). Off btrfs, or without lsattr, the field stays
// -1 ("unknown") so doctor never warns on hosts where the flag is moot. The
// instance dir is checked here as the host user; docker-data is root-owned
// 0700 (the inner dockerd creates it), so its flag is read from inside the
// container by containerMeasureBlock ($cdock: "1"/"0", or "" when there is
// no container to ask — then it does not weigh in). Directories only: files
// inherit the flag from their directory, so docker-data is what decides
// whether the inner Docker's synced writes (containerd bolt DB, overlayfs
// upper dirs) still pay COW + compression.
func noDataCowMeasureBlock() string {
	return `  nocow=-1
  if [ "$(stat -f -c %T "$dir" 2>/dev/null)" = "btrfs" ] && command -v lsattr >/dev/null 2>&1; then
    case "$(lsattr -d "$dir" 2>/dev/null | cut -c1-20)" in
      *C*) nocow=1 ;;
      "")   nocow=-1 ;;
      *)    nocow=0 ;;
    esac
    if [ "$nocow" = "1" ] && [ "$cdock" = "0" ]; then nocow=0; fi
  fi
`
}

// dirSizesBatchPOSIX runs one SSH round-trip that returns the per-instance
// size summary for every requested instance, keyed by instance name. The
// returned map only contains entries for instances the script emitted a
// line for (always every requested instance on the happy path); callers
// can rely on `len(result) == len(instances)` unless the host-side script
// truncated the output, which surfaces as a parse error.
func dirSizesBatchPOSIX(h *host.Host, instances []string, containers map[string]bool) (map[string]dirSizesResult, error) {
	if len(instances) == 0 {
		return map[string]dirSizesResult{}, nil
	}
	out, err := h.Run(buildDirSizesBatchPOSIXScript(instances, containers))
	if err != nil {
		return nil, err
	}
	return parseDirSizesBatch(out, instances)
}

// parseDirSizesBatch parses the tab-separated output of dirSizesBatchPOSIX
// into a per-instance map. Each line has the shape
//
//	<instance>\t<total>\t<work>\t<temp>\t<docker>\t<dangling>\t<nocow>\n
//
// Trailing fields are optional: lines with only the first five fields are
// accepted with dangling=0 / nocow=-1 so older hosts and tests can keep the
// short shape. Missing instances (instances requested but no line emitted) are
// returned as an explicit error so the caller can surface a host-side
// truncation rather than silently dropping data. Stale newlines / blank
// lines are skipped.
func parseDirSizesBatch(out string, expected []string) (map[string]dirSizesResult, error) {
	res := make(map[string]dirSizesResult, len(expected))
	// Manual scan — strings.Split on potentially large output would
	// allocate an intermediate []string we don't need.
	i := 0
	for i < len(out) {
		// Skip blank lines / trailing whitespace.
		for i < len(out) && (out[i] == '\n' || out[i] == '\r') {
			i++
		}
		if i >= len(out) {
			break
		}
		// Read one line.
		start := i
		for i < len(out) && out[i] != '\n' {
			i++
		}
		line := out[start:i]
		// Trim trailing \r.
		if len(line) > 0 && line[len(line)-1] == '\r' {
			line = line[:len(line)-1]
		}
		// Manual field split (up to 7 fields, tab-separated).
		const maxFields = 7
		var fields [maxFields]string
		nf := 0
		pos := 0
		for pos < len(line) && nf < maxFields {
			fs := pos
			for pos < len(line) && line[pos] != '\t' {
				pos++
			}
			fields[nf] = line[fs:pos]
			nf++
			if pos < len(line) {
				pos++ // skip tab
			}
		}
		if pos < len(line) {
			// extra fields → caller's contract is violated.
			return nil, fmt.Errorf("batch disk sizes line %q: too many fields", line)
		}
		if nf < 5 {
			return nil, fmt.Errorf("batch disk sizes line %q: too few fields", line)
		}
		var vals [4]int64
		for k := 0; k < 4; k++ {
			v, perr := strconv.ParseInt(fields[k+1], 10, 64)
			if perr != nil {
				return nil, fmt.Errorf("batch disk sizes line %q: parsing %q: %w", line, fields[k+1], perr)
			}
			vals[k] = v
		}
		var dangling int64
		if nf > 5 {
			v, perr := strconv.ParseInt(fields[5], 10, 64)
			if perr != nil {
				return nil, fmt.Errorf("batch disk sizes line %q: parsing %q: %w", line, fields[5], perr)
			}
			dangling = v
		}
		nocow := int64(-1)
		if nf > 6 {
			v, perr := strconv.ParseInt(fields[6], 10, 64)
			if perr != nil {
				return nil, fmt.Errorf("batch disk sizes line %q: parsing %q: %w", line, fields[6], perr)
			}
			nocow = v
		}
		res[fields[0]] = dirSizesResult{
			total:      vals[0],
			work:       vals[1],
			temp:       vals[2],
			dockerData: vals[3],
			dangling:   dangling,
			nocow:      nocow,
		}
	}
	for _, want := range expected {
		if _, ok := res[want]; !ok {
			return nil, fmt.Errorf("batch disk sizes: missing instance %q in output", want)
		}
	}
	return res, nil
}

// buildDirSizesBatchWindowsScript returns the wrapped PowerShell script
// that emits one tab-separated "instance total work temp docker dangling"
// line per requested instance. The script and output shape mirror
// dirSizesBatchPOSIX so the Go-side parser is shared; the dangling column is
// always 0 because Windows runners have no inner Docker.
func buildDirSizesBatchWindowsScript(instances []string) string {
	if len(instances) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("# ghsr-batch-disk-v3\n")
	b.WriteString(`
function Ghsr-DirSize([string]$p) {
  if (-not (Test-Path -LiteralPath $p)) { return 0 }
  $sum = (Get-ChildItem -LiteralPath $p -Recurse -Force -ErrorAction SilentlyContinue | Measure-Object -Property Length -Sum).Sum
  if ($null -eq $sum) { return 0 }
  return [int64]$sum
}
function Ghsr-OtherDirSize([string]$root) {
  if (-not (Test-Path -LiteralPath $root)) { return 0 }
  $skip = @('_work','_temp','docker-data')
  $sum = [int64]0
  Get-ChildItem -LiteralPath $root -Force -ErrorAction SilentlyContinue | ForEach-Object {
    if ($skip -contains $_.Name) { return }
    if ($_.PSIsContainer) { $sum += Ghsr-DirSize $_.FullName } else { $sum += [int64]$_.Length }
  }
  return $sum
}
$base = Join-Path $env:USERPROFILE '.gh-sr\runners'
`)
	for _, inst := range instances {
		// Use single-quoted PowerShell literal so embedded spaces survive
		// the round-trip; single quotes inside the name are doubled, which
		// is the canonical PowerShell escape for single-quoted strings.
		// SafeRunnerInstanceName already rejects the truly shell-dangerous
		// set; this is defence-in-depth.
		escaped := strings.ReplaceAll(inst, "'", "''")
		b.WriteString(fmt.Sprintf("$inst = '%s'\n", escaped))
		b.WriteString(`$d = Join-Path $base $inst` + "\n")
		b.WriteString("if (-not (Test-Path -LiteralPath $d)) { Write-Output ($inst + \"\t0\t0\t0\t0\t0\t-1\"); continue }\n")
		b.WriteString(`$w = Ghsr-DirSize (Join-Path $d '_work')` + "\n")
		b.WriteString(`$te = Ghsr-DirSize (Join-Path $d '_temp')` + "\n")
		b.WriteString(`$dk = Ghsr-DirSize (Join-Path $d 'docker-data')` + "\n")
		b.WriteString(`$other = Ghsr-OtherDirSize $d` + "\n")
		b.WriteString(`$t = $w + $te + $dk + $other` + "\n")
		b.WriteString(`Write-Output ("$inst	$t	$w	$te	$dk	0	-1")` + "\n")
	}
	return b.String()
}

// dirSizesBatchWindows is the Windows counterpart of dirSizesBatchPOSIX.
// Returns the same per-instance map.
func dirSizesBatchWindows(h *host.Host, instances []string) (map[string]dirSizesResult, error) {
	if len(instances) == 0 {
		return map[string]dirSizesResult{}, nil
	}
	out, err := h.RunShell(buildDirSizesBatchWindowsScript(instances))
	if err != nil {
		return nil, err
	}
	return parseDirSizesBatch(out, instances)
}

// dirSizesBatch runs one SSH round-trip per host that returns the size
// buckets for every requested instance. Caller passes the full set of
// instances to measure plus the subset that runs in container mode (those
// get the in-container docker-data measurement); the `Mode`/`Orphan` fields
// on the entries MeasureDiskUsageBatch returns are populated by that caller
// from its rcByInstance map.
func dirSizesBatch(h *host.Host, instances []string, containers map[string]bool) (map[string]dirSizesResult, error) {
	return runOnHostOS(h,
		func() (map[string]dirSizesResult, error) {
			return dirSizesBatchWindows(h, instances)
		},
		func() (map[string]dirSizesResult, error) {
			return dirSizesBatchPOSIX(h, instances, containers)
		},
	)
}

// MeasureDiskUsageBatch measures disk usage for every supplied instance in
// a single SSH round-trip per host. The result map is keyed by instance
// name and contains exactly `len(instances)` entries on the happy path.
// Entries with an unsafe instance name are returned with `Err` set and
// zero-valued size buckets.
//
// Container-mode instances (and orphans, which may be former container
// runners) get docker-data measured from inside the container and the
// dangling anonymous volume count in its inner Docker; see
// buildDirSizesBatchPOSIXScript for why the host-side `du` alone under-reports.
func MeasureDiskUsageBatch(h *host.Host, hostName string, instances []string, rcByInstance map[string]*config.RunnerConfig) map[string]DiskUsageEntry {
	out := make(map[string]DiskUsageEntry, len(instances))
	if len(instances) == 0 {
		return out
	}

	// Filter to safe names — the per-instance path validates `SafeRunnerInstanceName`
	// before shipping the script and returns an Err-typed entry rather than
	// embedding the unsafe name in shell. The batch script cites every
	// instance via `printf %q` / PowerShell single-quote, so unsafe names
	// would still parse cleanly (single character isn't a shell metachar),
	// but the per-instance API's contract is to reject them outright. We
	// preserve that contract here so callers see the same surface.
	safeInstances := make([]string, 0, len(instances))
	containers := make(map[string]bool)
	for _, inst := range instances {
		entry := DiskUsageEntry{
			Instance: inst,
			Host:     hostName,
			Path:     h.RunnerDir(inst),
		}
		if err := SafeRunnerInstanceName(inst); err != nil {
			entry.Err = err
			out[inst] = entry
			continue
		}
		if rc, ok := rcByInstance[inst]; ok && rc != nil {
			entry.Mode = rc.EffectiveRunnerMode()
			if rc.IsContainerMode() {
				containers[inst] = true
			}
		} else {
			entry.Orphan = true
			entry.Mode = "unknown"
			// The container is usually gone for an orphan; the exec then
			// degrades to a no-op and the du figures stand.
			containers[inst] = true
		}
		out[inst] = entry
		safeInstances = append(safeInstances, inst)
	}

	if len(safeInstances) == 0 {
		return out
	}

	sizes, err := dirSizesBatch(h, safeInstances, containers)
	if err != nil {
		// Surface the batch error on every safe entry so the caller can
		// still render an entry per instance (mirrors the per-instance
		// API's "Err set, other fields zero" contract).
		for _, inst := range safeInstances {
			e := out[inst]
			e.Err = err
			out[inst] = e
		}
		return out
	}

	for _, inst := range safeInstances {
		s := sizes[inst]
		e := out[inst]
		e.TotalBytes = s.total
		e.WorkBytes = s.work
		e.TempBytes = s.temp
		e.DockerDataBytes = s.dockerData
		e.DanglingVolumes = s.dangling
		e.NoDataCowKnown = s.nocow >= 0
		e.NoDataCow = s.nocow == 1
		other := s.total - s.work - s.temp - s.dockerData
		if other < 0 {
			other = 0
		}
		e.OtherBytes = other
		out[inst] = e
	}
	return out
}

// PruneInstance reclaims disk for one runner instance.
//
// A busy runner only gets the inner-Docker garbage sweep (dangling anonymous
// volumes + untagged images, see SweepInnerDockerGarbage): those objects are
// not referenced by any container, running or stopped, so removing them
// mid-job is safe, and a busy stretch is exactly when leaked volumes pile
// up. The _work/_temp clear keeps waiting for an idle runner.
func (m *Manager) PruneInstance(h *host.Host, hostName, instance string, rc *config.RunnerConfig, busy bool, opts PruneOptions) PruneResult {
	res := PruneResult{Instance: instance, Host: hostName}
	if err := SafeRunnerInstanceName(instance); err != nil {
		res.Err = err
		return res
	}
	if busy {
		if action, err := m.SweepInnerDockerGarbage(h, rc, instance, opts); err != nil {
			res.Err = err
		} else if action != "" {
			res.Actions = append(res.Actions, action)
		}
		res.Skipped = true
		res.Reason = "busy"
		return res
	}

	dir := h.RunnerDir(instance)

	isOrphan := rc == nil
	if isOrphan && !opts.IncludeOrphans {
		res.Skipped = true
		res.Reason = "orphan (use --include-orphans)"
		return res
	}

	if isOrphan && opts.IncludeOrphans {
		action := fmt.Sprintf("remove orphan directory %s", dir)
		res.Actions = append(res.Actions, action)
		if !opts.DryRun {
			if kind, err := autostart.Detect(h, instance); err == nil && kind != autostart.KindNone {
				_ = autostart.Uninstall(h, instance)
			}
			if err := removeDirTree(h, instance); err != nil {
				res.Err = err
			}
		}
		return res
	}

	workAction := fmt.Sprintf("clear %s/_work and %s/_temp", dir, dir)
	res.Actions = append(res.Actions, workAction)

	containerMode := containerPruneMode(rc)
	cname := ContainerDockerName(instance)
	sweep := containerMode && !opts.KeepVolumes
	if sweep && opts.DryRun {
		res.Actions = append(res.Actions, garbageSweepPlannedAction(cname))
	}
	if containerMode && opts.PruneCache {
		cacheAction := fmt.Sprintf("inner docker cache prune in %s", cname)
		res.Actions = append(res.Actions, cacheAction)
	}

	if !opts.DryRun {
		// PruneCache and the garbage sweep are folded into clearWorkTemp so
		// they run inside the same SSH round-trip as the clear (see
		// clearWorkTempPOSIX). Clear failure still short-circuits both.
		out, err := clearWorkTemp(h, instance, containerMode, opts.PruneCache, sweep)
		if err != nil {
			res.Err = err
			return res
		}
		if sweep {
			res.Actions = append(res.Actions, describeGarbageSweep(out, cname))
		}
	}

	return res
}

// SweepInnerDockerGarbage prunes the garbage nothing can reference any more
// inside a container-mode runner's inner Docker — dangling anonymous volumes
// and untagged images (see innerDockerGarbageSweepScript) — and returns the
// action line describing the outcome. It returns "" when the sweep does not
// apply (native runner, or KeepVolumes). Under DryRun it returns the planned
// action without touching the host. The sweep never needs an idle runner, so
// callers may run it on busy runners and on runners whose GitHub status is
// unknown.
//
// Unlike the --prune-cache block, a non-responsive inner dockerd is reported
// in the action line rather than as an error: the sweep is a default-on
// hygiene step, not something the user asked for by name.
func (m *Manager) SweepInnerDockerGarbage(h *host.Host, rc *config.RunnerConfig, instance string, opts PruneOptions) (string, error) {
	if !containerPruneMode(rc) || opts.KeepVolumes {
		return "", nil
	}
	if err := SafeRunnerInstanceName(instance); err != nil {
		return "", err
	}
	cname := ContainerDockerName(instance)
	if opts.DryRun {
		return garbageSweepPlannedAction(cname), nil
	}
	out, err := h.Run(pruneInnerDockerGarbageExec(cname))
	if err != nil {
		return "", err
	}
	return describeGarbageSweep(out, cname), nil
}

// garbageSweepPlannedAction is the dry-run / pre-execution description of
// the inner-Docker garbage sweep.
func garbageSweepPlannedAction(cname string) string {
	return "sweep dangling anonymous volumes and untagged images in " + cname
}

// containerPruneMode reports whether disk prune should use container escalation paths.
func containerPruneMode(rc *config.RunnerConfig) bool {
	return rc != nil && rc.IsContainerMode()
}

// clearWorkTemp removes _work/_temp and, when asked, runs the inner-Docker
// garbage sweep and cache prune in the same round-trip. It returns the
// script's stdout so the caller can describe the sweep outcome.
func clearWorkTemp(h *host.Host, instance string, containerMode, pruneCache, sweepGarbage bool) (string, error) {
	return runOnHostOS(h,
		func() (string, error) {
			dirExpr := h.RunnerDirPS(instance)
			ps := fmt.Sprintf(`
foreach ($sub in @('_work','_temp')) {
  $p = Join-Path (%s) $sub
  if (Test-Path -LiteralPath $p) {
    Get-ChildItem -LiteralPath $p -Force -ErrorAction SilentlyContinue | Remove-Item -Recurse -Force -ErrorAction SilentlyContinue
  }
}
`, dirExpr)
			return h.RunShell(ps)
		},
		func() (string, error) {
			return h.Run(clearWorkTempPOSIX(instance, containerMode, pruneCache, sweepGarbage))
		},
	)
}

// clearWorkTempPOSIX removes job scratch under _work and _temp. CI jobs often leave
// root-owned files on the host bind mount; we escalate via docker exec (container
// runners) or passwordless host sudo when a plain rm is not enough.
//
// When containerMode is true and sweepGarbage is set (the default prune path),
// the script ALSO runs the inner-Docker garbage sweep (dangling anonymous
// volumes + untagged images) inside the container via `docker exec`; when
// containerMode and pruneCache are both true it additionally runs the inner
// docker cache prune (probe + `docker system prune -af --volumes`). Folding
// these into the same SSH round-trip as the clear saves one SSH per block
// per container-mode instance, and the sweep's `ghsr-swept-volumes=<n>` line
// reaches the caller through clearWorkTemp's returned stdout.
//
// Both blocks sit AFTER the final-check that confirms _work and _temp are
// empty. If the clear step fails (the final check exits 1 with "cannot remove
// files"), neither runs — preserving the pre-fold behaviour where
// PruneInstance returned immediately on clear failure.
func clearWorkTempPOSIX(instance string, containerMode, pruneCache, sweepGarbage bool) string {
	cname := ContainerDockerName(instance)
	var containerBlock, sweepBlock, pruneBlock string
	if containerMode {
		containerBlock = containerEscalation(
			cname,
			`for sub in _work _temp; do p="/runner-state/$sub"; if [ -d "$p" ]; then find "$p" -mindepth 1 -maxdepth 1 -exec rm -rf {} +; fi; done`,
		)
		if sweepGarbage {
			sweepBlock = pruneInnerDockerGarbageExec(cname)
		}
		if pruneCache {
			pruneBlock = pruneInnerDockerCacheExec(cname)
		}
	}
	return fmt.Sprintf(`
%s
clear_one() {
  p="$1"
  if [ ! -d "$p" ]; then return 0; fi
  find "$p" -mindepth 1 -maxdepth 1 -exec rm -rf {} + 2>/dev/null || true
  if [ -n "$(ls -A "$p" 2>/dev/null)" ]; then return 1; fi
  return 0
}
need_elev=0
for sub in _work _temp; do
  clear_one "$dir/$sub" || need_elev=1
done
if [ "$need_elev" -ne 0 ]; then
%s
%s
  if [ -n "$SUDO" ] || [ "$(id -u)" -eq 0 ]; then
    for sub in _work _temp; do
      p="$dir/$sub"
      if [ -d "$p" ] && [ -n "$(ls -A "$p" 2>/dev/null)" ]; then
        find "$p" -mindepth 1 -maxdepth 1 -exec $SUDO rm -rf {} + 2>/dev/null || true
      fi
    done
  fi
  for sub in _work _temp; do
    p="$dir/$sub"
    if [ -d "$p" ] && [ -n "$(ls -A "$p" 2>/dev/null)" ]; then
      echo "disk prune: cannot remove files in $p (permission denied); for container runners ensure the container is running or use passwordless sudo on the host" >&2
      exit 1
    fi
  done
fi
%s
%s
`, posixScriptHeader(instance), containerBlock, passwordlessSudo(), sweepBlock, pruneBlock)
}

// innerDockerGarbageSweepScript returns the script that runs INSIDE a
// container-mode runner (via docker exec) to delete what nothing can
// reference any more:
//
//   - dangling ANONYMOUS volumes: 64-hex names not attached to any container.
//     Every `docker run` of an image with a VOLUME (postgres, redis, ...) that
//     is later removed without `docker rm -v` leaks one, so workflows that
//     start service containers leak one per job and the inner dockerd never
//     collects them (one such fleet accumulated 11,189 volumes / 2.3 TiB
//     logical). The explicit 64-hex filter never touches named volumes and
//     keeps that true on Docker < 23, where `docker volume prune` would also
//     remove unused named volumes; `volume rm` in batches also skips prune's
//     per-volume size accounting, which was orders of magnitude slower than
//     the removal itself on that fleet.
//   - untagged images (`docker image prune -f`): left behind when a workflow
//     rebuilds under the same tag. Tagged images are kept so the next job
//     does not re-pull gh-aw images.
//
// The script prints exactly one machine-readable line for describeGarbageSweep:
//
//	ghsr-swept-volumes=<n>       n = dangling anonymous volumes removed
//	ghsr-sweep-skipped=<reason>  inner dockerd not answering; nothing done
func innerDockerGarbageSweepScript() string {
	return `
if ! docker info >/dev/null 2>&1; then
  echo "ghsr-sweep-skipped=inner dockerd not responding"
  exit 0
fi
list_dangling() { docker volume ls -qf dangling=true 2>/dev/null | grep -E '^[0-9a-f]{64}$' || true; }
n=$(list_dangling | wc -l | tr -d '[:space:]')
if [ "$n" -gt 0 ]; then
  list_dangling | xargs -r -n 100 docker volume rm >/dev/null 2>&1 || true
fi
docker image prune -f >/dev/null 2>&1 || true
echo "ghsr-swept-volumes=$n"
`
}

// pruneInnerDockerGarbageExec returns the host-side command that runs the
// garbage sweep inside the container via `docker exec`, starting the
// container first when it is down (containerEscalation). The sweep's stdout
// flows to the surrounding script's stdout.
func pruneInnerDockerGarbageExec(cname string) string {
	return containerEscalation(cname, innerDockerGarbageSweepScript())
}

// describeGarbageSweep turns the stdout of a garbage sweep into the
// user-facing action line. See innerDockerGarbageSweepScript for the marker
// contract; no marker at all means the docker exec never ran (container down
// and could not be started, or no docker on the host).
func describeGarbageSweep(out, cname string) string {
	for line := range strings.SplitSeq(out, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "ghsr-swept-volumes="):
			n, err := strconv.ParseInt(strings.TrimPrefix(line, "ghsr-swept-volumes="), 10, 64)
			if err != nil || n < 0 {
				break
			}
			if n == 0 {
				return "sweep untagged images in " + cname + " (no dangling anonymous volumes)"
			}
			return fmt.Sprintf("sweep %d dangling anonymous volume(s) and untagged images in %s", n, cname)
		case strings.HasPrefix(line, "ghsr-sweep-skipped="):
			return "dangling-volume sweep skipped in " + cname + " (" + strings.TrimPrefix(line, "ghsr-sweep-skipped=") + ")"
		}
	}
	return "dangling-volume sweep unavailable in " + cname + " (container not running)"
}

// pruneInnerDockerCacheExec returns the host-side command that runs the
// prune script (probe + destructive prune) inside the container via
// `docker exec`. The `|| { ... exit 1; }` wrapper preserves the "Err set when
// the cache is not pruned" contract: if the inner docker exec fails for any
// reason (SSH flake, inner dockerd down, prune failure), the outer shell
// aborts with exit 1 and the captured stderr — which carries the inner
// script's descriptive "inner dockerd not responding" message — reaches
// the caller via h.Run. The wrapper's own "inner docker cache prune in
// <name>: failed" line keeps the pre-fold wrapper prefix reachable to
// callers and tests that pattern-match on it.
//
// The inner script is wrapped in `sh -c '<script>'` because dockerExecCommand
// only concatenates `docker exec <name> ` — it does not wrap raw multi-line
// shell scripts. Without the sh -c boundary the host-side shell (which is
// parsing the surrounding clearWorkTempPOSIX script) would consume the
// if/then/fi branches and the `docker system prune` line itself, running
// them against the host's dockerd instead of the container's. See PR #412
// for the same fix applied to the pre-fold standalone pruneInnerDockerCache.
//
// Folded into clearWorkTempPOSIX so the disk-prune orchestrator spends
// only one SSH per container-mode prune-with-cache instance.
func pruneInnerDockerCacheExec(containerName string) string {
	q := QuoteContainerName(containerName)
	innerCmd := "sh -c " + hostshell.PosixSingleQuote(pruneInnerDockerCacheScript(containerName))
	return fmt.Sprintf(`%s || { echo "inner docker cache prune in %s: failed" >&2; exit 1; }`,
		dockerExecCommand(containerName, innerCmd), q)
}

func removeDirTree(h *host.Host, instance string) error {
	_, err := runOnHostOS(h,
		func() (struct{}, error) {
			dirExpr := h.RunnerDirPS(instance)
			ps := fmt.Sprintf(`if (Test-Path -LiteralPath (%s)) { Remove-Item -LiteralPath (%s) -Recurse -Force }`, dirExpr, dirExpr)
			_, ierr := h.RunShell(ps)
			return struct{}{}, ierr
		},
		func() (struct{}, error) {
			_, ierr := h.Run(removeDirTreePOSIX(instance))
			return struct{}{}, ierr
		},
	)
	return err
}

func removeDirTreePOSIX(instance string) string {
	containerBlock := containerEscalation(
		ContainerDockerName(instance),
		`rm -rf /runner-state`,
	)
	return fmt.Sprintf(`
%s
if [ -d "$dir" ]; then
  rm -rf "$dir" 2>/dev/null || true
fi
if [ -d "$dir" ]; then
  %s
  %s
  if [ -n "$SUDO" ] || [ "$(id -u)" -eq 0 ]; then
    $SUDO rm -rf "$dir" 2>/dev/null || true
  fi
fi
if [ -d "$dir" ]; then
  echo "disk prune: cannot remove orphan directory $dir (permission denied); ensure the runner container is running or use passwordless sudo on the host" >&2
  exit 1
fi
`, posixScriptHeader(instance), containerBlock, passwordlessSudo())
}

// pruneInnerDockerCacheScript returns the shell snippet that probes the
// inner dockerd and, when responsive, runs the destructive cache prune —
// all in one SSH round-trip. The previous implementation issued a separate
// probe + prune call (2 round-trips per container-mode prune-with-cache);
// folding them into one script saves 1 SSH round-trip per instance without
// weakening the "must not run the destructive prune when the inner dockerd
// is down" invariant. The probe-down branch writes the same descriptive
// "inner dockerd not responding" message to stderr and exits non-zero so
// the caller's error-string contract is preserved.
func pruneInnerDockerCacheScript(containerName string) string {
	q := QuoteContainerName(containerName)
	return fmt.Sprintf(`
if ! docker info >/dev/null 2>&1; then
  echo "inner dockerd not responding in %s; skipped cache prune" >&2
  exit 1
fi
docker system prune -af --volumes
`, q)
}

// FormatBytesHuman formats bytes as GiB/MiB/KiB/B for display.
//
// strconv.AppendFloat + stack-allocated byte buffer + inline unit-suffix
// bytes avoids the two allocations the previous `string(AppendFloat(...)) +
// " GiB"` chain dragged in (one for the string coercion, one for the concat).
// The default B branch mirrors the same pattern with strconv.AppendInt instead
// of `strconv.FormatInt(b, 10) + " B"`, dropping its 2-allocs to 1.
//
// Called 5× per row by ops.PrintDiskUsage and once per host by doctor
// DiskEntry rendering, so the per-call alloc drop compounds across listings
// with many instances.
//
// The largest realistic output is "9999.9 GiB" (10 chars); [24]byte holds
// AppendFloat's worst case (~24 chars) plus the 4-char unit suffix. The B
// branch needs at most ~3 bytes for a 0-999 value plus " B", comfortably under
// [16]byte.
func FormatBytesHuman(b int64) string {
	var buf [24]byte
	return string(appendFormatBytesHuman(buf[:0], b))
}

// appendFormatBytesHuman appends the human-readable representation of b to
// dst and returns the resulting slice. The caller can use it when building
// output in an existing buffer and avoid the string conversion performed by
// FormatBytesHuman.
func appendFormatBytesHuman(dst []byte, b int64) []byte {
	if b < 0 {
		b = 0
	}
	const gib = 1024 * 1024 * 1024
	const mib = 1024 * 1024
	switch {
	case b >= gib:
		dst = strconv.AppendFloat(dst, float64(b)/float64(gib), 'f', 1, 64)
		dst = append(dst, ' ', 'G', 'i', 'B')
	case b >= mib:
		dst = strconv.AppendFloat(dst, float64(b)/float64(mib), 'f', 1, 64)
		dst = append(dst, ' ', 'M', 'i', 'B')
	case b >= 1024:
		dst = strconv.AppendFloat(dst, float64(b)/1024, 'f', 1, 64)
		dst = append(dst, ' ', 'K', 'i', 'B')
	default:
		dst = strconv.AppendInt(dst, b, 10)
		dst = append(dst, ' ', 'B')
	}
	return dst
}
