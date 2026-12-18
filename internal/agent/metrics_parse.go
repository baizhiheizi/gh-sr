package agent

import (
	"strconv"
	"strings"
)

func parseProcLoad1m(raw string) float64 {
	fields := strings.Fields(raw)
	if len(fields) == 0 {
		return 0
	}
	v, err := strconv.ParseFloat(fields[0], 64)
	if err != nil {
		return 0
	}
	return v
}

func parseProcMeminfoMB(raw string) (totalMB, availMB int64) {
	var totalKB, availKB, freeKB int64
	for line := range strings.SplitSeq(raw, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		val, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil {
			continue
		}
		switch fields[0] {
		case "MemTotal:":
			totalKB = val
		case "MemAvailable:":
			availKB = val
		case "MemFree:":
			freeKB = val
		}
	}
	if availKB == 0 {
		availKB = freeKB
	}
	return totalKB / 1024, availKB / 1024
}

func parseDarwinLoad1m(raw string) float64 {
	cleaned := strings.Trim(strings.TrimSpace(raw), "{}")
	return parseProcLoad1m(cleaned)
}

func parseDarwinVMStatAvailMB(raw string, pageSize int64) int64 {
	if pageSize <= 0 {
		pageSize = 4096
	}
	var freePages, inactivePages, speculativePages, purgeablePages int64
	for line := range strings.SplitSeq(raw, "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		numStr := strings.TrimSuffix(strings.TrimSpace(v), ".")
		n, err := strconv.ParseInt(numStr, 10, 64)
		if err != nil {
			continue
		}
		switch strings.TrimSpace(k) {
		case "Pages free":
			freePages = n
		case "Pages inactive":
			inactivePages = n
		case "Pages speculative":
			speculativePages = n
		case "Pages purgeable":
			purgeablePages = n
		}
	}
	availBytes := (freePages + inactivePages + speculativePages + purgeablePages) * pageSize
	return availBytes / (1024 * 1024)
}

func isDarwinAquaSession(managerName string) bool {
	return strings.EqualFold(strings.TrimSpace(managerName), "Aqua")
}
