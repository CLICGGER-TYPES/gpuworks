//go:build linux && (amd64 || arm64)

package materialdigest

import "syscall"

// posix_fadvise advice values (linux/fadvise.h).
const (
	fadviseSequential = 2
	fadviseWillNeed   = 3
)

// fadvise is posix_fadvise(fd, 0, 0, advice): offset 0, length 0 means to
// the end of the file. On these 64-bit platforms the call takes its
// arguments in order.
func fadvise(fd, advice int) {
	_, _, _ = syscall.Syscall6(syscall.SYS_FADVISE64, uintptr(fd), 0, 0, uintptr(advice), 0, 0)
}
