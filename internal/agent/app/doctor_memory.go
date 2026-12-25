package app

import (
	"os"
	"strings"
	"syscall"

	"gpuworks.ai/gpuworks/internal/proto"
)

var (
	doctorPageSize = os.Getpagesize
	doctorReadFile = os.ReadFile
	doctorStatShm  = func(path string) (totalBytes, availBytes int64, ok bool) {
		var st syscall.Statfs_t
		if err := syscall.Statfs(path, &st); err != nil {
			return 0, 0, false
		}
		bs := int64(st.Bsize)
		return int64(st.Blocks) * bs, int64(st.Bavail) * bs, true
	}
)

// doctorHostMemoryFacts fills Linux page size, transparent hugepage settings,
// and /dev/shm capacity + mount options on r.Host. Best-effort: unreadable
// sysfs files or non-Linux hosts leave the corresponding fields empty.
func doctorHostMemoryFacts(r *proto.DoctorReport) {
	if r == nil || r.Host == nil {
		return
	}
	if ps := doctorPageSize(); ps > 0 {
		r.Host.PageSizeBytes = ps
	}
	if doctorOnMac {
		return
	}
	if raw, err := doctorReadFile("/sys/kernel/mm/transparent_hugepage/enabled"); err == nil {
		r.Host.THPEnabled = parseSysfsChoice(string(raw))
	}
	if raw, err := doctorReadFile("/sys/kernel/mm/transparent_hugepage/shmem_enabled"); err == nil {
		r.Host.THPShmemEnabled = parseSysfsChoice(string(raw))
	}
	total, avail, hasStat := doctorStatShm("/dev/shm")
	opts := shmMountOptions()
	if hasStat || opts != "" {
		r.Host.Shm = &proto.DoctorShm{
			TotalBytes:   total,
			AvailBytes:   avail,
			MountOptions: opts,
		}
	}
}

// parseSysfsChoice extracts the active bracketed choice from Linux sysfs files
// like "always [madvise] never" -> "madvise". Falls back to the trimmed text.
func parseSysfsChoice(raw string) string {
	for _, field := range strings.Fields(raw) {
		if len(field) >= 2 && field[0] == '[' && field[len(field)-1] == ']' {
			return field[1 : len(field)-1]
		}
	}
	return strings.TrimSpace(raw)
}

func shmMountOptions() string {
	raw, err := doctorMountTable()
	if err != nil {
		return ""
	}
	var best *mountEntry
	for _, entry := range parseMountInfo(raw) {
		if entry.point == "/dev/shm" {
			e := entry
			best = &e
		}
	}
	if best == nil {
		return ""
	}
	seen := map[string]bool{}
	opts := make([]string, 0, len(best.mountOpts)+len(best.superOpts))
	for _, list := range [][]string{best.mountOpts, best.superOpts} {
		for _, opt := range list {
			opt = strings.TrimSpace(opt)
			if opt == "" || seen[opt] {
				continue
			}
			seen[opt] = true
			opts = append(opts, opt)
		}
	}
	return strings.Join(opts, ",")
}
