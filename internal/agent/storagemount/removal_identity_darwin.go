package storagemount

import (
	"fmt"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

func mountFileIdentity(f *os.File) (string, error) {
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	st := info.Sys().(*syscall.Stat_t)
	return fmt.Sprintf("%d:%d", st.Dev, st.Ino), nil
}

func removalDirectoryIdentity(f *os.File) (string, error) {
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	st := info.Sys().(*syscall.Stat_t)
	return fmt.Sprintf("%d:%d:%d:%d:%d", st.Dev, st.Ino, st.Gen, st.Birthtimespec.Sec, st.Birthtimespec.Nsec), nil
}

func renameRemovalNoReplace(src int, from string, dst int, to string) error {
	return unix.RenameatxNp(src, from, dst, to, unix.RENAME_EXCL)
}
