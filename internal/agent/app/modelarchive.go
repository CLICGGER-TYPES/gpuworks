package app

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

func (n *NodeRuntime) StreamModelArchive(ctx context.Context, path string, w io.Writer) error {
	return n.modelWork().streamModelArchive(ctx, path, w)
}

func (m *nodeModels) streamModelArchive(ctx context.Context, path string, w io.Writer) error {
	root := m.resolveModelPath(path)
	if _, err := validateModelDir(root); err != nil {
		return err
	}
	tw := tar.NewWriter(w)
	walkErr := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if walkErr != nil {
			return walkErr
		}
		if path == root {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		openPath := path
		if entry.Type()&os.ModeSymlink != 0 {
			openPath, err = filepath.EvalSymlinks(path)
			if err != nil {
				return err
			}
			info, err = os.Stat(openPath)
			if err != nil {
				return err
			}
			if info.IsDir() {
				return fmt.Errorf("model archive does not support symlinked directories: %s", rel)
			}
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			return fmt.Errorf("model archive contains unsupported file type: %s", rel)
		}
		hdr, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		hdr.Name = filepath.ToSlash(rel)
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		f, err := os.Open(openPath)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(tw, f)
		closeErr := f.Close()
		if copyErr != nil {
			return copyErr
		}
		return closeErr
	})
	closeErr := tw.Close()
	if walkErr != nil {
		return walkErr
	}
	return closeErr
}

// ReceiveModelArchive installs an archive streamed by a peer at path, relative
// to the default models root (or absolute).
func (n *NodeRuntime) ReceiveModelArchive(ctx context.Context, path string, r io.Reader) error {
	return n.modelWork().receiveModelArchive(ctx, path, r)
}

func (m *nodeModels) receiveModelArchive(ctx context.Context, path string, r io.Reader) error {
	root, err := resolveStorageTarget(m.deps.modelsRoot(), singlePathTarget(path))
	if err != nil {
		return err
	}
	_, err = m.receiveModelArchiveAtomic(ctx, root, r)
	return err
}

// receiveModelArchiveAtomic extracts the archive next to root and renames it
// into place. root is the final, absolute directory: the caller resolves it
// against the right storage (see resolveStorageTarget). kept is true when
// root already held the completed copy the archive carries and was left in
// place, the archive discarded.
func (*nodeModels) receiveModelArchiveAtomic(ctx context.Context, root string, r io.Reader) (kept bool, err error) {
	parent := filepath.Dir(root)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return false, err
	}
	stage, err := os.MkdirTemp(parent, "."+filepath.Base(root)+".gpuworks-sync-")
	if err != nil {
		return false, err
	}
	keepStage := false
	defer func() {
		if !keepStage {
			_ = os.RemoveAll(stage)
		}
	}()
	if err := extractModelArchive(ctx, stage, r); err != nil {
		return false, err
	}
	// The tar end marker is not the end of the transfer: a sender whose walk
	// fails still closes its tar writer, so a well-formed archive can precede
	// an aborted stream. Only reading the stream to its own end proves the
	// whole archive arrived, and that must hold before root is replaced.
	if _, err := io.Copy(io.Discard, r); err != nil {
		return false, fmt.Errorf("model archive stream: %w", err)
	}
	if _, err := validateModelDir(stage); err != nil {
		return false, invalidCopy(err)
	}
	// MkdirTemp creates the stage 0700 and the rename keeps it: a model
	// directory synced from a peer would then be unreadable to an engine
	// that does not run as root, unlike one downloaded here (found on a
	// multi-node rank whose follower's /model could not be read).
	if err := os.Chmod(stage, 0o755); err != nil {
		return false, err
	}
	// The copy another transfer finished meanwhile is left alone: an engine
	// may already read it. Only a completion marker that names what the
	// archive carries says "that copy" (sameCompletedCopy): a leftover partial
	// directory, or a completed one of another model or version at the same
	// path, is exactly what this swap replaces.
	if sameCompletedCopy(root, stage) {
		if _, err := validateModelDir(root); err == nil {
			return true, nil
		}
	}
	backup := ""
	if _, err := os.Lstat(root); err == nil {
		backup, err = unusedSiblingPath(parent, "."+filepath.Base(root)+".gpuworks-old-")
		if err != nil {
			return false, err
		}
		if err := os.Rename(root, backup); err != nil {
			return false, err
		}
	}
	if err := os.Rename(stage, root); err != nil {
		if backup != "" {
			_ = os.Rename(backup, root)
		}
		return false, err
	}
	keepStage = true
	if backup != "" {
		_ = os.RemoveAll(backup)
	}
	return false, nil
}

func extractModelArchive(ctx context.Context, root string, r io.Reader) error {
	tr := tar.NewReader(r)
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		// The stream's own failure is told apart by the receiver
		// (ErrReceiveInterrupted); any other failure to read the next entry
		// is an archive that does not unpack.
		if err != nil {
			return invalidCopy(err)
		}
		dst, err := safeTarPath(root, hdr.Name)
		if err != nil {
			return invalidCopy(err)
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(dst, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				return err
			}
			f, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_EXCL, os.FileMode(hdr.Mode)&0o777)
			if err != nil {
				return err
			}
			_, copyErr := io.Copy(f, tr)
			closeErr := f.Close()
			if errors.Is(copyErr, io.ErrUnexpectedEOF) {
				// The entry is shorter than its header says.
				return invalidCopy(copyErr)
			}
			if copyErr != nil {
				return copyErr
			}
			if closeErr != nil {
				return closeErr
			}
		default:
			return invalidCopy(fmt.Errorf("model archive contains unsupported entry type %d: %s", hdr.Typeflag, hdr.Name))
		}
	}
	return nil
}

func unusedSiblingPath(parent, pattern string) (string, error) {
	f, err := os.CreateTemp(parent, pattern)
	if err != nil {
		return "", err
	}
	name := f.Name()
	if err := f.Close(); err != nil {
		_ = os.Remove(name)
		return "", err
	}
	if err := os.Remove(name); err != nil {
		return "", err
	}
	return name, nil
}

func safeTarPath(root, name string) (string, error) {
	if name == "" || filepath.IsAbs(name) {
		return "", fmt.Errorf("invalid tar path: %s", name)
	}
	clean := filepath.Clean(filepath.FromSlash(name))
	if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("invalid tar path: %s", name)
	}
	return filepath.Join(root, clean), nil
}
