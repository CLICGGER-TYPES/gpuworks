//go:build linux && !386 && !arm

package procgroup

import "golang.org/x/sys/unix"

// setThreadUID sets the real, effective and saved uid of the calling thread
// only. It is a raw syscall: the syscall package's Setresuid applies to every
// thread.
func setThreadUID(uid int) error {
	if _, _, errno := unix.RawSyscall(unix.SYS_SETRESUID, uintptr(uid), uintptr(uid), uintptr(uid)); errno != 0 {
		return errno
	}
	return nil
}
