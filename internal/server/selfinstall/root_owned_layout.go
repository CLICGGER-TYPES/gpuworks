package selfinstall

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/securefile"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/pkg/pathtrust"
)

// Check IDs for root-owned installation layout verification and migration
// (ADR 0067).
const (
	CheckIDInstallDirChain        = "install_dir_chain"
	CheckIDInstallDirOwnership    = "install_dir_ownership"
	CheckIDInstallBinaryOwnership = "install_binary_ownership"
	CheckIDInstallConfigIsolation = "install_config_isolation"
)

// Additional layout change kinds recorded in install-history.jsonl alongside
// shared_root_migrate.go's constants.
const (
	// LayoutChangeInstallRootOwner is a dedicated install directory moving
	// from service-account ownership to root:root 0755.
	LayoutChangeInstallRootOwner = "install_root_owner"
	// LayoutChangeBinaryOwner is a legacy service-writable installed binary
	// replaced via a fresh root:root 0755 inode.
	LayoutChangeBinaryOwner = "binary_owner"
)

// LayoutCheckResult is one coded, parameterized check result from inspecting
// or migrating the installation's root-ownership trust boundary (ADR 0067).
type LayoutCheckResult struct {
	ID      string         `json:"id"`
	Status  string         `json:"status"`
	Code    string         `json:"code"`
	Params  map[string]any `json:"params,omitempty"`
	Message string         `json:"message,omitempty"`
}

// requiresRootOwnedLayout reports whether this installation keeps its install
// directory and installed binaries owned by root (0755) while handing only
// service-writable subdirectories to the unprivileged service account.
//
// That applies to every Linux systemd installation with a non-root service
// account (the default) as well as the historical shared application root
// (/opt/gpuworks). Detached (nohup), root-service and macOS launchd installs
// have no separate unprivileged system service account boundary.
func (i *Installer) requiresRootOwnedLayout(mode, serviceUser string) bool {
	if i.layout.InSharedRoot() {
		return true
	}
	if runtime.GOOS != "linux" || i.deps.launchdRunning() {
		return false
	}
	serviceUser = strings.TrimSpace(serviceUser)
	return mode == ModeSystemd && serviceUser != "" && serviceUser != "root"
}

// usesRootOwnedPermissions reports whether chownTree must keep the install
// directory and its binaries owned by root rather than handing them to name.
func (i *Installer) usesRootOwnedPermissions(name string) bool {
	if i.layout.InSharedRoot() {
		return true
	}
	if runtime.GOOS != "linux" || i.deps.launchdRunning() {
		return false
	}
	name = strings.TrimSpace(name)
	return name != "" && name != "root"
}

// isRootOwnedInstall reports whether this installation follows the root-owned
// Linux systemd (or shared-root) boundary, even before readInstallation has
// loaded the full service state (for example when lockUpgrade runs).
func (i *Installer) isRootOwnedInstall() bool {
	if i.layout.InSharedRoot() || i.stagePrivate {
		return true
	}
	if runtime.GOOS != "linux" || i.deps.launchdRunning() {
		return false
	}
	unit, err := os.ReadFile(i.layout.UnitPath())
	if err != nil || !unitRuns(unit, i.layout.Binary()) {
		return false
	}
	name := strings.TrimSpace(unitUser(unit))
	return name != "" && name != "root"
}

func (i *Installer) recordLayoutCheck(res LayoutCheckResult) {
	if res.ID == "" || res.Code == "" {
		return
	}
	for idx := range i.layoutChecks {
		if i.layoutChecks[idx].ID == res.ID {
			cur := i.layoutChecks[idx].Code
			if (cur == messages.CheckInstallDirOwnershipMigrated && res.Code == messages.CheckInstallDirRootOwned) ||
				(cur == messages.CheckInstallBinaryOwnershipMigrated && res.Code == messages.CheckInstallBinaryRootOwned) {
				return
			}
			i.layoutChecks[idx] = res
			return
		}
	}
	i.layoutChecks = append(i.layoutChecks, res)
}

func (i *Installer) copyLayoutChecks() []LayoutCheckResult {
	if len(i.layoutChecks) == 0 {
		return nil
	}
	out := make([]LayoutCheckResult, len(i.layoutChecks))
	copy(out, i.layoutChecks)
	return out
}

func firstNonEmptyServiceUser(users []string) string {
	for _, u := range users {
		u = strings.TrimSpace(u)
		if u != "" && u != "root" {
			return u
		}
	}
	return ""
}

// checkInstalledBinaryTrust verifies that i.layout.Binary() and every
// directory above it up to / cannot be written by the service account or any
// other untrusted account before a root-run command executes it.
//
// For installations without a root-vs-service-account boundary it returns
// trusted=true with an empty check result.
func (i *Installer) checkInstalledBinaryTrust(mode, serviceUser string) (bool, LayoutCheckResult) {
	if !i.requiresRootOwnedLayout(mode, serviceUser) {
		return true, LayoutCheckResult{}
	}
	bin := i.layout.Binary()
	binInfo, err := lstatOwned(bin)
	if errors.Is(err, os.ErrNotExist) {
		return false, LayoutCheckResult{}
	}
	if err != nil {
		return false, untrustedBinaryCheck(bin, "stat_failed", err.Error())
	}
	dir := filepath.Clean(i.layout.Dir)
	resolved, err := resolveUninstallPath(dir)
	if err != nil {
		return false, untrustedBinaryCheck(bin, "dir_unreadable", err.Error())
	}
	if resolved != dir {
		return false, untrustedBinaryCheck(bin, "dir_symlink", fmt.Sprintf("install directory %s resolves through a symlink to %s", dir, resolved))
	}
	trust := writeTrust(-1)
	for current := dir; ; current = filepath.Dir(current) {
		info, err := lstatOwned(current)
		if err != nil {
			return false, untrustedBinaryCheck(bin, "dir_unreadable", err.Error())
		}
		if kind := trust.Directory(info, current == dir); kind != pathtrust.Trusted {
			return false, untrustedBinaryCheck(bin, "dir_"+kind.String(),
				fmt.Sprintf("directory %s in the binary path failed trust check (%s)", current, kind))
		}
		if current == dir && (info.Mode()&os.ModeSetgid != 0 || info.Mode().Perm()&0o022 != 0) {
			return false, untrustedBinaryCheck(bin, "dir_writable",
				fmt.Sprintf("install directory %s has mode %s, writable beyond root", dir, octalMode(info.Mode())))
		}
		if err := checkDirACL(current); err != nil {
			return false, untrustedBinaryCheck(bin, "dir_acl", err.Error())
		}
		if current == filepath.Dir(current) {
			break
		}
	}
	switch {
	case binInfo.Mode()&os.ModeSymlink != 0:
		return false, untrustedBinaryCheck(bin, "symlink", fmt.Sprintf("%s is a symbolic link", bin))
	case !binInfo.Mode().IsRegular():
		return false, untrustedBinaryCheck(bin, "not_regular", fmt.Sprintf("%s is not a regular file", bin))
	case pathtrust.LinkCount(binInfo) > 1:
		return false, untrustedBinaryCheck(bin, "hard_links", fmt.Sprintf("%s has %d hard links", bin, pathtrust.LinkCount(binInfo)))
	case !trustedWriteOwner(binInfo):
		return false, untrustedBinaryCheck(bin, "not_owned", fmt.Sprintf("%s is not owned by root", bin))
	case binInfo.Mode().Perm()&0o022 != 0:
		return false, untrustedBinaryCheck(bin, "writable", fmt.Sprintf("%s has mode %s, writable beyond root", bin, octalMode(binInfo.Mode())))
	case binInfo.Mode()&(os.ModeSetuid|os.ModeSetgid) != 0:
		return false, untrustedBinaryCheck(bin, "special_mode", fmt.Sprintf("%s has special mode %s", bin, octalMode(binInfo.Mode())))
	}
	if err := securefile.CheckFileACL(bin); err != nil {
		return false, untrustedBinaryCheck(bin, "acl", err.Error())
	}
	return true, LayoutCheckResult{
		ID:      CheckIDInstallBinaryOwnership,
		Status:  proto.CheckPass,
		Code:    messages.CheckInstallBinaryRootOwned,
		Params:  map[string]any{"path": bin},
		Message: fmt.Sprintf("installed binary %s is root-owned (0755) with a single link", bin),
	}
}

func untrustedBinaryCheck(path, reason, detail string) LayoutCheckResult {
	return LayoutCheckResult{
		ID:      CheckIDInstallBinaryOwnership,
		Status:  proto.CheckWarn,
		Code:    messages.CheckInstallBinaryUntrusted,
		Params:  map[string]any{"path": path, "reason": reason},
		Message: detail,
	}
}

func dirUntrustedError(dir, path, reason, detail string) error {
	return messages.NewProductError(messages.CheckInstallDirUntrusted, detail,
		map[string]any{"dir": dir, "path": path, "reason": reason})
}

func binaryUntrustedError(path, reason, detail string) error {
	return messages.NewProductError(messages.CheckInstallBinaryUntrusted, detail,
		map[string]any{"path": path, "reason": reason})
}

func layoutNeedsPrivilegeError(dir, binary, detail string) error {
	return messages.NewProductError(messages.CheckInstallLayoutNeedsPrivilege, detail,
		map[string]any{"dir": dir, "binary": binary})
}

// existingAncestor walks up from dir until it finds a directory that exists on
// disk, so a fresh install can still verify its ancestor chain before creating
// the leaf install directory.
func existingAncestor(dir string) string {
	for current := filepath.Clean(dir); ; current = filepath.Dir(current) {
		if _, err := lstatOwned(current); err == nil {
			return current
		}
		parent := filepath.Dir(current)
		if parent == current {
			return current
		}
	}
}

// migrateLegacyInstallRoot moves a dedicated Linux systemd install directory
// left in the older installer's service-owned shape (gpuworks:gpuworks 2775)
// to root:root 0755, verifying the ancestor chain and emitting coded,
// parameterized check results. For the shared application root (/opt/gpuworks)
// it delegates to migrateLegacySharedRoot.
//
// compat: until v26.12 installations whose dedicated install directory an older installer handed to the service account
func (i *Installer) migrateLegacyInstallRoot(ctx context.Context, mode string, serviceUsers ...string) error {
	if i.layout.InSharedRoot() {
		return i.migrateLegacySharedRoot(ctx, serviceUsers...)
	}
	serviceUser := firstNonEmptyServiceUser(serviceUsers)
	if !i.requiresRootOwnedLayout(mode, serviceUser) {
		return nil
	}
	dir := filepath.Clean(i.layout.Dir)
	before, err := lstatOwned(dir)
	if errors.Is(err, os.ErrNotExist) {
		ancestor := existingAncestor(filepath.Dir(dir))
		if _, err := trustedWriteParent(ancestor, -1); err != nil {
			detail := fmt.Sprintf("refusing root-owned install at %s: %v", dir, err)
			i.recordLayoutCheck(LayoutCheckResult{
				ID: CheckIDInstallDirChain, Status: proto.CheckFail,
				Code:   messages.CheckInstallDirUntrusted,
				Params: map[string]any{"dir": dir, "path": ancestor, "reason": "untrusted_ancestor"}, Message: detail,
			})
			return dirUntrustedError(dir, ancestor, "untrusted_ancestor", detail)
		}
		return nil
	}
	if err != nil {
		return err
	}
	resolved, err := resolveUninstallPath(dir)
	if err != nil {
		return err
	}
	if resolved != dir {
		detail := fmt.Sprintf("refusing root-owned layout at %s: install directory resolves through a symlink to %s", dir, resolved)
		i.recordLayoutCheck(LayoutCheckResult{
			ID: CheckIDInstallDirChain, Status: proto.CheckFail,
			Code:   messages.CheckInstallDirUntrusted,
			Params: map[string]any{"dir": dir, "path": dir, "reason": "symlink"}, Message: detail,
		})
		return dirUntrustedError(dir, dir, "symlink", detail)
	}
	if _, err := trustedWriteParent(filepath.Dir(dir), -1); err != nil {
		detail := fmt.Sprintf("refusing root-owned layout at %s: %v", dir, err)
		i.recordLayoutCheck(LayoutCheckResult{
			ID: CheckIDInstallDirChain, Status: proto.CheckFail,
			Code:   messages.CheckInstallDirUntrusted,
			Params: map[string]any{"dir": dir, "path": filepath.Dir(dir), "reason": "untrusted_ancestor"}, Message: detail,
		})
		return dirUntrustedError(dir, filepath.Dir(dir), "untrusted_ancestor", detail)
	}
	// Re-stat dir after verifying its parent chain so a symlink or directory
	// swap between the initial lstat and parent verification cannot slip past.
	rechecked, err := lstatOwned(dir)
	if err != nil {
		return err
	}
	if !sameInode(before, rechecked) {
		detail := fmt.Sprintf("refusing to migrate install directory %s: directory changed during validation", dir)
		i.recordLayoutCheck(LayoutCheckResult{
			ID: CheckIDInstallDirChain, Status: proto.CheckFail,
			Code:   messages.CheckInstallDirUntrusted,
			Params: map[string]any{"dir": dir, "path": dir, "reason": "changed"}, Message: detail,
		})
		return dirUntrustedError(dir, dir, "changed", detail)
	}
	before = rechecked
	if !before.IsDir() || before.Mode()&os.ModeSymlink != 0 {
		detail := fmt.Sprintf("refusing to migrate install directory %s: it is not a directory", dir)
		i.recordLayoutCheck(LayoutCheckResult{
			ID: CheckIDInstallDirOwnership, Status: proto.CheckFail,
			Code:   messages.CheckInstallDirUntrusted,
			Params: map[string]any{"dir": dir, "path": dir, "reason": "not_directory"}, Message: detail,
		})
		return dirUntrustedError(dir, dir, "not_directory", detail)
	}
	if before.Mode().Perm()&0o002 != 0 {
		detail := fmt.Sprintf("refusing to migrate install directory %s: world-writable mode %s", dir, octalMode(before.Mode()))
		i.recordLayoutCheck(LayoutCheckResult{
			ID: CheckIDInstallDirOwnership, Status: proto.CheckFail,
			Code:   messages.CheckInstallDirUntrusted,
			Params: map[string]any{"dir": dir, "path": dir, "reason": "other_writable"}, Message: detail,
		})
		return dirUntrustedError(dir, dir, "other_writable", detail)
	}
	if err := checkDirACL(dir); err != nil {
		detail := fmt.Sprintf("refusing to migrate install directory %s: %v", dir, err)
		i.recordLayoutCheck(LayoutCheckResult{
			ID: CheckIDInstallDirOwnership, Status: proto.CheckFail,
			Code:   messages.CheckInstallDirUntrusted,
			Params: map[string]any{"dir": dir, "path": dir, "reason": "acl"}, Message: detail,
		})
		return dirUntrustedError(dir, dir, "acl", detail)
	}
	if trustedWriteOwner(before) && before.Mode().Perm()&0o022 == 0 && before.Mode()&os.ModeSetgid == 0 {
		i.recordLayoutCheck(LayoutCheckResult{
			ID: CheckIDInstallDirOwnership, Status: proto.CheckPass,
			Code:    messages.CheckInstallDirRootOwned,
			Params:  map[string]any{"dir": dir},
			Message: fmt.Sprintf("install directory %s is owned by root (mode %s)", dir, octalMode(before.Mode())),
		})
		return nil
	}
	stat, ok := before.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("cannot read ownership of %s", dir)
	}
	if i.deps.Euid() != 0 && !i.deps.hasSudo() {
		detail := fmt.Sprintf("install directory %s still has an older installer's ownership (uid %d, gid %d, mode %s) and must become a root-owned directory that only root can write; "+
			"rerun this command with sudo to migrate it (for example `sudo %s upgrade`), or migrate it by hand with `sudo chown root:root %s && sudo chmod %s %s`",
			dir, stat.Uid, stat.Gid, octalMode(before.Mode()), i.layout.Binary(), dir, sharedRootChmod, dir)
		i.recordLayoutCheck(LayoutCheckResult{
			ID: CheckIDInstallDirOwnership, Status: proto.CheckFail,
			Code:    messages.CheckInstallLayoutNeedsPrivilege,
			Params:  map[string]any{"dir": dir, "binary": i.layout.Binary()},
			Message: detail,
		})
		return layoutNeedsPrivilegeError(dir, i.layout.Binary(), detail)
	}
	if !i.legacyRootOwner(stat.Uid, serviceUsers) {
		detail := fmt.Sprintf("refusing to migrate install directory %s: it is owned by uid %d, which is neither root nor the service account; check who changed it, then fix it with `sudo chown root:root %s && sudo chmod %s %s`",
			dir, stat.Uid, dir, sharedRootChmod, dir)
		i.recordLayoutCheck(LayoutCheckResult{
			ID: CheckIDInstallDirOwnership, Status: proto.CheckFail,
			Code:    messages.CheckInstallDirUntrusted,
			Params:  map[string]any{"dir": dir, "path": dir, "reason": "not_owned"},
			Message: detail,
		})
		return dirUntrustedError(dir, dir, "not_owned", detail)
	}
	if err := i.deps.Run.Run(ctx, Command{Path: "chown", Args: []string{"-h", "0:0", dir}, Sudo: true}); err != nil {
		return fmt.Errorf("migrate install directory %s: %w; nothing was changed, rerun the command to retry", dir, err)
	}
	if err := i.deps.Run.Run(ctx, Command{Path: "chmod", Args: []string{sharedRootChmod, dir}, Sudo: true}); err != nil {
		return fmt.Errorf("migrate install directory %s: %w; it is now owned by root but still writable by its group, rerun the command to finish", dir, err)
	}
	i.rootOwnedMigrated = true
	after, err := lstatOwned(dir)
	if err != nil {
		return err
	}
	if !sameInode(before, after) {
		return fmt.Errorf("install directory %s changed during migration", dir)
	}
	if !after.IsDir() || !trustedWriteOwner(after) || after.Mode().Perm()&0o022 != 0 || after.Mode()&os.ModeSetgid != 0 {
		detail := fmt.Sprintf("install directory %s is still not trusted after migration (mode %s)", dir, octalMode(after.Mode()))
		i.recordLayoutCheck(LayoutCheckResult{
			ID: CheckIDInstallDirOwnership, Status: proto.CheckFail,
			Code:    messages.CheckInstallDirUntrusted,
			Params:  map[string]any{"dir": dir, "path": dir, "reason": "migration_incomplete"},
			Message: detail,
		})
		return dirUntrustedError(dir, dir, "migration_incomplete", detail)
	}
	afterStat, _ := after.Sys().(*syscall.Stat_t)
	fromMode, toMode := octalMode(before.Mode()), octalMode(after.Mode())
	change := LayoutChange{
		Kind: LayoutChangeInstallRootOwner, Path: dir,
		FromUID: ptr(stat.Uid), FromGID: ptr(stat.Gid), FromMode: fromMode,
		ToUID: ptr(afterStat.Uid), ToGID: ptr(afterStat.Gid), ToMode: toMode,
	}
	i.layoutChanges = append(i.layoutChanges, change)
	i.recordLayoutCheck(LayoutCheckResult{
		ID: CheckIDInstallDirOwnership, Status: proto.CheckPass,
		Code: messages.CheckInstallDirOwnershipMigrated,
		Params: map[string]any{
			"dir":       dir,
			"from_uid":  stat.Uid,
			"from_mode": fromMode,
			"to_mode":   toMode,
		},
		Message: fmt.Sprintf("migrated %s from uid %d gid %d mode %s to uid %d gid %d mode %s",
			dir, stat.Uid, stat.Gid, fromMode, afterStat.Uid, afterStat.Gid, toMode),
	})
	i.io.Say("migrated %s from uid %d gid %d mode %s to uid %d gid %d mode %s (root-owned install layout)",
		dir, stat.Uid, stat.Gid, fromMode, afterStat.Uid, afterStat.Gid, toMode)
	return nil
}

// ensureRootOwnedInstallDir ensures a dedicated Linux systemd install
// directory is owned by root:root with mode 0755 (clearing setgid).
func (i *Installer) ensureRootOwnedInstallDir(ctx context.Context) error {
	if i.installedInSharedRoot() {
		return nil
	}
	dir := filepath.Clean(i.layout.Dir)
	info, err := lstatOwned(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return dirUntrustedError(dir, dir, "not_directory", fmt.Sprintf("install directory %s is not a directory", dir))
	}
	if _, err := trustedWriteParent(filepath.Dir(dir), -1); err != nil {
		return dirUntrustedError(dir, filepath.Dir(dir), "untrusted_ancestor", err.Error())
	}
	if err := checkDirACL(dir); err != nil {
		return dirUntrustedError(dir, dir, "acl", err.Error())
	}
	if err := i.deps.Run.Run(ctx, Command{Path: "chown", Args: []string{"-h", "0:0", dir}, Sudo: true}); err != nil {
		return err
	}
	if err := i.deps.Run.Run(ctx, Command{Path: "chmod", Args: []string{sharedRootChmod, dir}, Sudo: true}); err != nil {
		return err
	}
	if !i.rootOwnedMigrated {
		i.recordLayoutCheck(LayoutCheckResult{
			ID: CheckIDInstallDirOwnership, Status: proto.CheckPass,
			Code:    messages.CheckInstallDirRootOwned,
			Params:  map[string]any{"dir": dir},
			Message: fmt.Sprintf("install directory %s is owned by root (0755)", dir),
		})
	}
	return nil
}

// lastInstalledRelease returns the most recent successful install or upgrade
// release id from install-history.jsonl without executing the installed binary.
func lastInstalledRelease(historyPath string) string {
	entries, err := ReadHistory(historyPath)
	if err != nil {
		return ""
	}
	for idx := len(entries) - 1; idx >= 0; idx-- {
		e := entries[idx]
		if e.Result == "ok" && (e.Action == ActionInstall || e.Action == ActionUpgrade) && strings.TrimSpace(e.ReleaseID) != "" {
			return strings.TrimSpace(e.ReleaseID)
		}
	}
	return ""
}
