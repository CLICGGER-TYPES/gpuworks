package storagemount

import (
	"fmt"
	"os"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

func mountFileIdentity(f *os.File) (string, error) {
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	st := info.Sys().(*syscall.Stat_t)
	// fdinfo exposes the mount ID on kernels older than statx(STATX_MNT_ID).
	data, err := os.ReadFile(fmt.Sprintf("/proc/self/fdinfo/%d", f.Fd()))
	if err != nil {
		return "", err
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		if value, ok := strings.CutPrefix(line, "mnt_id:"); ok {
			return fmt.Sprintf("%d:%d:%s", st.Dev, st.Ino, strings.TrimSpace(value)), nil
		}
	}
	return "", fmt.Errorf("mount ID unavailable")
}

func removalDirectoryIdentity(f *os.File) (string, error) {
	return removalDirectoryIdentityWith(
		f,
		func(fdPath string) (int32, []byte, error) {
			handle, _, err := unix.NameToHandleAt(unix.AT_FDCWD, fdPath, unix.AT_SYMLINK_FOLLOW)
			if err != nil {
				return 0, nil, err
			}
			return handle.Type(), handle.Bytes(), nil
		},
		func(fd int) (int64, uint32, bool) {
			var stat unix.Statx_t
			if err := unix.Statx(fd, "", unix.AT_EMPTY_PATH, unix.STATX_BTIME, &stat); err == nil && stat.Mask&unix.STATX_BTIME != 0 {
				return stat.Btime.Sec, stat.Btime.Nsec, true
			}
			return 0, 0, false
		},
	)
}

func removalDirectoryIdentityWith(
	f *os.File,
	handleOf func(fdPath string) (int32, []byte, error),
	birthOf func(fd int) (int64, uint32, bool),
) (string, error) {
	mount, err := mountFileIdentity(f)
	if err != nil {
		return "", err
	}
	fdPath := fmt.Sprintf("/proc/self/fd/%d", f.Fd())
	// A filesystem handle includes its stale-handle discriminator. Follow
	// the descriptor, so another entry at the live path cannot supply it.
	if handleType, handleBytes, err := handleOf(fdPath); err == nil {
		return fmt.Sprintf("%s:handle:%d:%x", mount, handleType, handleBytes), nil
	}
	if sec, nsec, ok := birthOf(int(f.Fd())); ok {
		// Birth time survives download cleanup and the detach rename.
		return fmt.Sprintf("%s:birth:%d:%d", mount, sec, nsec), nil
	}
	// Filesystems such as NFSv3, FUSE, tmpfs, and overlayfs may expose neither
	// file handles nor birth time. Fall back to the mount+device+inode identity
	// already captured in mount, which survives both cleanup and same-mount
	// detach renames.
	return mount + ":inode", nil
}

func renameRemovalNoReplace(src int, from string, dst int, to string) error {
	return unix.Renameat2(src, from, dst, to, unix.RENAME_NOREPLACE)
}
