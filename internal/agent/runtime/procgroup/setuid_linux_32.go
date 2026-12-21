//go:build linux && (386 || arm)

package procgroup

import "golang.org/x/sys/unix"

// setThreadUID is the 32-bit-uid variant of the per-thread setresuid(2) for
// the 32-bit ABIs, where SYS_SETRESUID is the legacy 16-bit call.
func setThreadUID(uid int) error {
	if _, _, errno := unix.RawSyscall(unix.SYS_SETRESUID32, uintptr(uid), uintptr(uid), uintptr(uid)); errno != 0 {
		return errno
	}
	return nil
}
