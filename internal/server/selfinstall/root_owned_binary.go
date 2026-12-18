package selfinstall

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/securefile"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/pkg/pathtrust"
)

// ensureRootOwnedBinaries keeps the installed server binary and database helper
// (when present) owned by root with mode 0755. Any binary that was previously
// owned by a non-root account or writable beyond root is copied to a fresh
// root-owned inode and renamed into place instead of chowned in place, so any
// open write file descriptor held by the service account cannot modify the
// program root later runs.
func (i *Installer) ensureRootOwnedBinaries(ctx context.Context) error {
	for _, path := range []string{i.layout.Binary(), i.layout.helperPath()} {
		if err := i.ensureRootOwnedBinary(ctx, path); err != nil {
			return err
		}
	}
	return nil
}

func (i *Installer) ensureRootOwnedBinary(ctx context.Context, path string) error {
	info, err := lstatOwned(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		detail := fmt.Sprintf("installed binary %s must be a regular file", path)
		i.recordLayoutCheck(LayoutCheckResult{
			ID: CheckIDInstallBinaryOwnership, Status: proto.CheckFail,
			Code:   messages.CheckInstallBinaryUntrusted,
			Params: map[string]any{"path": path, "reason": "not_regular"}, Message: detail,
		})
		return binaryUntrustedError(path, "not_regular", detail)
	}
	if pathtrust.LinkCount(info) > 1 {
		detail := fmt.Sprintf("installed binary %s must be a regular file with a single link (found %d hard links)", path, pathtrust.LinkCount(info))
		i.recordLayoutCheck(LayoutCheckResult{
			ID: CheckIDInstallBinaryOwnership, Status: proto.CheckFail,
			Code:   messages.CheckInstallBinaryUntrusted,
			Params: map[string]any{"path": path, "reason": "hard_links"}, Message: detail,
		})
		return binaryUntrustedError(path, "hard_links", detail)
	}
	if err := securefile.CheckFileACL(path); err != nil {
		detail := fmt.Sprintf("installed binary %s has unexpected ACL: %v", path, err)
		i.recordLayoutCheck(LayoutCheckResult{
			ID: CheckIDInstallBinaryOwnership, Status: proto.CheckFail,
			Code:   messages.CheckInstallBinaryUntrusted,
			Params: map[string]any{"path": path, "reason": "acl"}, Message: detail,
		})
		return binaryUntrustedError(path, "acl", detail)
	}
	needsNewInode := !trustedWriteOwner(info) || info.Mode().Perm()&0o022 != 0 || info.Mode()&(os.ModeSetuid|os.ModeSetgid) != 0
	if needsNewInode {
		if err := i.replaceBinaryWithNewRootInode(ctx, path, info); err != nil {
			return err
		}
		stat, _ := info.Sys().(*syscall.Stat_t)
		fromMode := octalMode(info.Mode())
		i.layoutChanges = append(i.layoutChanges, LayoutChange{
			Kind: LayoutChangeBinaryOwner, Path: path,
			FromUID: ptr(stat.Uid), FromGID: ptr(stat.Gid), FromMode: fromMode,
			ToUID: ptr(0), ToGID: ptr(0), ToMode: fmt.Sprintf("%04o", binaryMode),
		})
		i.recordLayoutCheck(LayoutCheckResult{
			ID: CheckIDInstallBinaryOwnership, Status: proto.CheckPass,
			Code:   messages.CheckInstallBinaryOwnershipMigrated,
			Params: map[string]any{"path": path, "from_uid": stat.Uid, "from_mode": fromMode},
			Message: fmt.Sprintf("replaced writable binary %s (uid %d mode %s) with a new root-owned 0755 inode",
				path, stat.Uid, fromMode),
		})
	}
	if err := i.deps.Run.Run(ctx, Command{Path: "chown", Args: []string{"-h", "0:0", path}, Sudo: true}); err != nil {
		return err
	}
	if err := i.deps.Run.Run(ctx, Command{Path: "chmod", Args: []string{fmt.Sprintf("%04o", binaryMode), path}, Sudo: true}); err != nil {
		return err
	}
	if !needsNewInode && path == i.layout.Binary() {
		i.recordLayoutCheck(LayoutCheckResult{
			ID: CheckIDInstallBinaryOwnership, Status: proto.CheckPass,
			Code:    messages.CheckInstallBinaryRootOwned,
			Params:  map[string]any{"path": path},
			Message: fmt.Sprintf("installed binary %s is root-owned (0755) with a single link", path),
		})
	}
	return nil
}

// replaceBinaryWithNewRootInode copies path (verified regular, single-link,
// same inode as expected) to a brand-new root-owned 0755 inode in the same
// directory and atomically renames it over path.
func (i *Installer) replaceBinaryWithNewRootInode(ctx context.Context, path string, expected os.FileInfo) error {
	dir := filepath.Dir(path)
	if _, err := trustedWriteParent(dir, -1); err != nil {
		return dirUntrustedError(dir, dir, "untrusted_parent", fmt.Sprintf("refusing to replace binary %s in untrusted directory: %v", path, err))
	}
	src, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer src.Close()
	opened, err := src.Stat()
	if err != nil {
		return err
	}
	if !opened.Mode().IsRegular() || pathtrust.LinkCount(opened) > 1 || !sameInode(expected, opened) {
		return binaryUntrustedError(path, "changed", fmt.Sprintf("installed binary %s changed before replacement", path))
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".root-fix.*")
	if err != nil {
		if !i.canSudo() {
			return err
		}
		return i.writePrivileged(ctx, path, src, opened.Size(), binaryMode)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if _, err := io.Copy(tmp, src); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(binaryMode); err != nil {
		tmp.Close()
		return err
	}
	if err := syncFile(tmp); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := i.deps.Run.Run(ctx, Command{Path: "chown", Args: []string{"-h", "0:0", tmpName}, Sudo: true}); err != nil {
		return err
	}
	if err := i.deps.Run.Run(ctx, Command{Path: "chmod", Args: []string{fmt.Sprintf("%04o", binaryMode), tmpName}, Sudo: true}); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	return syncDir(dir)
}

// recordUntrustedBinaryReplaced records that an untrusted legacy installed
// binary was replaced by a verified root-owned 0755 release binary.
func (i *Installer) recordUntrustedBinaryReplaced(path string) {
	i.layoutChanges = append(i.layoutChanges, LayoutChange{
		Kind: LayoutChangeBinaryOwner, Path: path,
		ToUID: ptr(0), ToGID: ptr(0), ToMode: fmt.Sprintf("%04o", binaryMode),
	})
	i.recordLayoutCheck(LayoutCheckResult{
		ID:     CheckIDInstallBinaryOwnership,
		Status: proto.CheckPass,
		Code:   messages.CheckInstallBinaryOwnershipMigrated,
		Params: map[string]any{"path": path, "from_uid": "legacy", "from_mode": "untrusted"},
		Message: fmt.Sprintf("replaced untrusted legacy binary %s with verified root-owned 0755 release binary",
			path),
	})
}
