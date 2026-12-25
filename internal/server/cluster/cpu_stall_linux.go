//go:build linux

package cluster

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

type cgroupCPUReader struct {
	mu           sync.Mutex
	resolved     bool
	statPath     string
	pressurePath string
	isV1         bool
}

func newCgroupCPUReader() *cgroupCPUReader { return &cgroupCPUReader{} }

func (r *cgroupCPUReader) read() cpuStallSample {
	r.mu.Lock()
	if !r.resolved {
		r.resolveLocked()
	}
	statPath, pressurePath, isV1 := r.statPath, r.pressurePath, r.isV1
	r.mu.Unlock()

	var out cpuStallSample
	var missing bool
	if statPath != "" {
		if data, err := os.ReadFile(statPath); err == nil {
			out.throttled, out.hasThrottled = parseCgroupCPUStat(string(data), isV1)
		} else {
			missing = true
		}
	}
	if pressurePath != "" {
		if data, err := os.ReadFile(pressurePath); err == nil {
			out.fullPSI, out.hasFullPSI = parseCgroupCPUPressureFull(string(data))
		} else {
			missing = true
		}
	}
	if missing {
		// The process may have been moved between cgroups at runtime; re-resolve
		// on the next tick.
		r.mu.Lock()
		r.resolved = false
		r.mu.Unlock()
	}
	return out
}

func (r *cgroupCPUReader) resolveLocked() {
	r.resolved = true
	r.statPath, r.pressurePath, r.isV1 = "", "", false
	data, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return
	}
	r.statPath, r.pressurePath, r.isV1 = resolveCgroupCPUFiles(string(data), "/sys/fs/cgroup")
}

func resolveCgroupCPUFiles(procCgroup, sysRoot string) (statPath, pressurePath string, isV1 bool) {
	v2Rel, v1Rel := parseProcSelfCgroup(procCgroup)
	if v2Rel != "" {
		for _, dir := range cgroupCandidateDirs(sysRoot, v2Rel) {
			stat := filepath.Join(dir, "cpu.stat")
			pressure := filepath.Join(dir, "cpu.pressure")
			hasStat := fileReadable(stat)
			hasPressure := fileReadable(pressure)
			if hasStat || hasPressure {
				if hasStat {
					statPath = stat
				}
				if hasPressure {
					pressurePath = pressure
				}
				return statPath, pressurePath, false
			}
		}
	}
	if v1Rel != "" {
		for _, ctrl := range []string{"cpu", "cpu,cpuacct"} {
			for _, dir := range cgroupCandidateDirs(filepath.Join(sysRoot, ctrl), v1Rel) {
				stat := filepath.Join(dir, "cpu.stat")
				if fileReadable(stat) {
					return stat, "", true
				}
			}
		}
	}
	return "", "", false
}

func cgroupCandidateDirs(root, rel string) []string {
	trimmed := strings.TrimPrefix(strings.TrimSpace(rel), "/")
	if trimmed == "" {
		return []string{root}
	}
	return []string{filepath.Join(root, trimmed), root}
}

func fileReadable(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	_ = f.Close()
	return true
}

// parseProcSelfCgroup extracts the unified cgroup v2 relative path (hierarchy 0)
// and any legacy cgroup v1 cpu controller path from /proc/self/cgroup.
func parseProcSelfCgroup(content string) (v2Rel, v1CPURel string) {
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, ":", 3)
		if len(parts) != 3 {
			continue
		}
		hierarchy, controllers, rel := parts[0], parts[1], parts[2]
		if hierarchy == "0" && controllers == "" && v2Rel == "" {
			v2Rel = rel
			continue
		}
		if v1CPURel == "" {
			for _, ctrl := range strings.Split(controllers, ",") {
				if ctrl == "cpu" {
					v1CPURel = rel
					break
				}
			}
		}
	}
	return v2Rel, v1CPURel
}

// parseCgroupCPUStat reads cumulative CFS throttling duration from cpu.stat:
// throttled_usec (microseconds) on cgroup v2, throttled_time (nanoseconds) on v1.
func parseCgroupCPUStat(content string, isV1 bool) (time.Duration, bool) {
	wantKey := "throttled_usec"
	unit := time.Microsecond
	if isV1 {
		wantKey = "throttled_time"
		unit = time.Nanosecond
	}
	for _, line := range strings.Split(content, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == wantKey {
			v, err := strconv.ParseUint(fields[1], 10, 64)
			if err != nil {
				return 0, false
			}
			return time.Duration(v) * unit, true
		}
	}
	return 0, false
}

// parseCgroupCPUPressureFull reads the cumulative "full total=<usec>" counter
// from cgroup v2 cpu.pressure (time during which every runnable task in the
// cgroup was stalled waiting for CPU).
func parseCgroupCPUPressureFull(content string) (time.Duration, bool) {
	for _, line := range strings.Split(content, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "full" {
			continue
		}
		for _, field := range fields[1:] {
			if raw, ok := strings.CutPrefix(field, "total="); ok {
				v, err := strconv.ParseUint(raw, 10, 64)
				if err != nil {
					return 0, false
				}
				return time.Duration(v) * time.Microsecond, true
			}
		}
	}
	return 0, false
}
