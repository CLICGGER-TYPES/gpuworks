//go:build linux

package materialdigest

import (
	"errors"
	"io/fs"
	"os"
	"strings"
	"syscall"
)

func platformOpener() opener { return linuxOpener{} }

// linuxOpener walks the path with openat, refusing a link at every component.
type linuxOpener struct{}

func (linuxOpener) open(root, rel string) (fileID, handle, error) {
	dir, err := syscall.Open(root, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return fileID{}, nil, &fs.PathError{Op: "open", Path: root, Err: err}
	}
	var st syscall.Stat_t
	if err := syscall.Fstat(dir, &st); err != nil {
		_ = syscall.Close(dir)
		return fileID{}, nil, &fs.PathError{Op: "fstat", Path: root, Err: err}
	}
	id := fileID{Dev: uint64(st.Dev), Ino: st.Ino}
	if rel == "." {
		return id, newLinuxHandle(dir, root), nil
	}
	parts := strings.Split(rel, "/")
	for i, part := range parts {
		flags := syscall.O_RDONLY | syscall.O_NOFOLLOW | syscall.O_CLOEXEC
		last := i == len(parts)-1
		if last {
			// A FIFO must not block the open; reads of a regular file
			// ignore O_NONBLOCK.
			flags |= syscall.O_NONBLOCK
		} else {
			flags |= syscall.O_DIRECTORY
		}
		next, err := syscall.Openat(dir, part, flags, 0)
		_ = syscall.Close(dir)
		if err != nil {
			if errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENOTDIR) {
				return id, nil, ErrNotRegular
			}
			return id, nil, &fs.PathError{Op: "openat", Path: rel, Err: err}
		}
		dir = next
	}
	return id, newLinuxHandle(dir, rel), nil
}

type linuxHandle struct {
	file *os.File
	fd   int
}

func newLinuxHandle(fd int, name string) *linuxHandle {
	return &linuxHandle{file: os.NewFile(uintptr(fd), name), fd: fd}
}

func (h *linuxHandle) Read(p []byte) (int, error) { return h.file.Read(p) }

func (h *linuxHandle) Close() error { return h.file.Close() }

func (h *linuxHandle) stat() (Fingerprint, error) {
	var st syscall.Stat_t
	if err := syscall.Fstat(h.fd, &st); err != nil {
		return Fingerprint{}, err
	}
	return fingerprintOf(&st), nil
}

// advise asks the kernel to read the file ahead, start to end, and to keep
// reading ahead while it is read: posix_fadvise SEQUENTIAL, then WILLNEED
// over the whole file. Best effort: a failure changes only the speed. Never
// DONTNEED: the page cache is not this reader's to drop.
func (h *linuxHandle) advise() {
	fadvise(h.fd, fadviseSequential)
	fadvise(h.fd, fadviseWillNeed)
}

func (h *linuxHandle) trusted() bool {
	var st syscall.Statfs_t
	if err := syscall.Fstatfs(h.fd, &st); err != nil {
		return false
	}
	return trustedFilesystem(int64(st.Type))
}

func fingerprintOf(st *syscall.Stat_t) Fingerprint {
	mode := fs.FileMode(st.Mode & 0o777)
	switch st.Mode & syscall.S_IFMT {
	case syscall.S_IFREG:
	case syscall.S_IFDIR:
		mode |= fs.ModeDir
	case syscall.S_IFLNK:
		mode |= fs.ModeSymlink
	default:
		mode |= fs.ModeIrregular
	}
	return Fingerprint{
		Dev: uint64(st.Dev), Ino: st.Ino, Mode: mode, Size: st.Size,
		Mtime: st.Mtim.Nano(), Ctime: st.Ctim.Nano(),
	}
}
