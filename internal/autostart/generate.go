package autostart

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/an-lee/gh-sr/internal/hostshell"
)

// systemdUserUnit returns a systemd user unit for the GitHub Actions runner listener.
func systemdUserUnit(instanceSanitized, absRunnerDir, quotas string) string {
	execPath := absRunnerDir + "/run.sh"
	return fmt.Sprintf(`[Unit]
Description=GitHub Actions runner (gh sr) %s
After=network-online.target
Wants=network-online.target
StartLimitIntervalSec=60
StartLimitBurst=5

[Service]
Type=simple
WorkingDirectory=%s
ExecStart=%s
Restart=always
RestartSec=10
RestartPreventExitStatus=203
%s
[Install]
WantedBy=default.target
`, instanceSanitized, absRunnerDir, execPath, quotas)
}

// systemdSystemUnit returns a systemd system unit running the listener as a specific user.
func systemdSystemUnit(instanceSanitized, absRunnerDir, user, group, quotas string) string {
	execPath := absRunnerDir + "/run.sh"
	return fmt.Sprintf(`[Unit]
Description=GitHub Actions runner (gh sr) %s
After=network-online.target
Wants=network-online.target
StartLimitIntervalSec=60
StartLimitBurst=5

[Service]
Type=simple
User=%s
Group=%s
WorkingDirectory=%s
ExecStart=%s
Restart=always
RestartSec=10
RestartPreventExitStatus=203
%s
[Install]
WantedBy=multi-user.target
`, instanceSanitized, user, group, absRunnerDir, execPath, quotas)
}

// launchdLabel returns the launchd job label for an instance.
func launchdLabel(instanceSanitized string) string {
	return "com.github.ghsr.runner." + instanceSanitized
}

// launchdPlist returns a LaunchAgent plist that runs run.sh in the runner directory.
func launchdPlist(instanceSanitized, absRunnerDir string) string {
	label := launchdLabel(instanceSanitized)
	script := absRunnerDir + "/run.sh"
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>%s</string>
	<key>ProgramArguments</key>
	<array>
		<string>%s</string>
	</array>
	<key>WorkingDirectory</key>
	<string>%s</string>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<true/>
</dict>
</plist>
`, hostshell.PlistEscape(label), hostshell.PlistEscape(script), hostshell.PlistEscape(absRunnerDir))
}

// windowsTaskName returns the scheduled task name for an instance.
func windowsTaskName(instanceSanitized string) string {
	return "ghsr-runner-" + instanceSanitized
}

// QuotaLines renders systemd resource-limit lines ([Service] keys, no
// header) from the runners[].cpus / runners[].memory config values.
// Empty values produce no line for that dimension; both empty yields "".
// cpus is an optionally-fractional core count ("4", "1.5") mapped to
// CPUQuota percent; memory uses the docker RAMInBytes grammar ("12g",
// "512Mi") mapped to a byte count for MemoryMax. Config validation has
// already checked both grammars; an error here means a caller bypassed it.
func QuotaLines(cpus, memory string) (string, error) {
	var b strings.Builder
	if strings.TrimSpace(cpus) != "" {
		pct, err := cpuQuotaPercent(cpus)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&b, "CPUQuota=%d%%\n", pct)
	}
	if strings.TrimSpace(memory) != "" {
		n, err := memoryQuotaBytes(memory)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&b, "MemoryMax=%d\n", n)
	}
	return b.String(), nil
}

func cpuQuotaPercent(cpus string) (int, error) {
	f, err := strconv.ParseFloat(strings.TrimSpace(cpus), 64)
	if err != nil || f <= 0 {
		return 0, fmt.Errorf("invalid cpus quota %q", cpus)
	}
	return int(math.Round(f * 100)), nil
}

var memoryQuotaFactor = map[byte]float64{
	'b': 1,
	'k': 1 << 10,
	'm': 1 << 20,
	'g': 1 << 30,
	't': 1 << 40,
	'p': 1 << 50,
}

// memoryQuotaBytes parses the docker RAMInBytes grammar config validation
// accepts: decimal mantissa, optional k/m/g/t/p suffix (1024-based), with
// optional trailing i/b ("12g", "1.5g", "512Mi", "1073741824").
func memoryQuotaBytes(memory string) (int64, error) {
	s := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(memory), " ", ""))
	i := 0
	for i < len(s) && (s[i] == '.' || (s[i] >= '0' && s[i] <= '9')) {
		i++
	}
	if i == 0 || i > len(s) {
		return 0, fmt.Errorf("invalid memory quota %q", memory)
	}
	num, err := strconv.ParseFloat(s[:i], 64)
	if err != nil {
		return 0, fmt.Errorf("invalid memory quota %q", memory)
	}
	rest := s[i:]
	factor := float64(1)
	if rest != "" {
		f, ok := memoryQuotaFactor[rest[0]]
		if !ok {
			return 0, fmt.Errorf("invalid memory quota %q", memory)
		}
		factor = f
		rest = rest[1:]
	}
	// optional trailing i and/or b, in that order — anything else is junk.
	rest = strings.TrimPrefix(rest, "i")
	rest = strings.TrimPrefix(rest, "b")
	if rest != "" {
		return 0, fmt.Errorf("invalid memory quota %q", memory)
	}
	return int64(num * factor), nil
}
