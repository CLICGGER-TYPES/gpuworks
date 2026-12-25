package selfinstall

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"syscall"

	"gpuworks.ai/gpuworks/internal/launchd"
	"gpuworks.ai/gpuworks/pkg/pathtrust"
)

// lockMode is the mode the upgrade lock is kept at: group-writable, which is
// what every other file in the installation already is (dirMode 0o2775 on the
// directories, g+rwX from chownTree, 0o664 for server.yaml).
//
// It cannot stay 0600. The file outlives the command that creates it, and the
// two callers that take it are usually different accounts: the CLI runs as root
// (or as an operator with sudo) while the console upgrades from inside a server
// running as the service account. An account that cannot open the file cannot
// take the lock at all, and the group the installation already shares with that
// account is the mechanism meant to cover this — expose/lock.go reached the same
// conclusion for its own lock files and re-applies 0o664 for the same reason.
const (
	lockMode     = 0o664
	rootLockMode = 0o600
)

// lockUpgrade takes the installation's upgrade lock and returns the release
// function. Two upgrades at once would interleave their stops, backups and
// binary swaps, so the second one fails immediately rather than waiting.
//
// The lock file is always opened with O_NOFOLLOW and verified via fstat to be
// a single-link regular file, preventing symlink or hard-link privilege
// escalation. On root-owned Linux systemd (and shared-root) installations the
// lock stays root-owned 0600 and is never handed to the service account. On
// installations that share the tree with the service account (nohup, launchd),
// shareLock keeps it usable by that account without following symlinks.
func (i *Installer) lockUpgrade(ctx context.Context) (func(), error) {
	rootOwned := i.isRootOwnedInstall()
	parentMode := os.FileMode(dirMode)
	mode := os.FileMode(lockMode)
	if rootOwned {
		parentMode = os.FileMode(0o755)
		mode = rootLockMode
	}
	if err := mkdirAll(i.layout.Dir, parentMode); err != nil {
		return nil, err
	}
	path := i.layout.LockPath()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, mode)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, fmt.Errorf("upgrade lock %s must not be a symbolic link", path)
		}
		// A lock file this account cannot open, as opposed to a directory it
		// cannot write: the installation predates this rule, so its lock is
		// 0600 and owned by whoever ran the CLI as root, while this run is the
		// service account the console upgrades as. Neither attribute can be
		// changed by an account that is neither the owner nor root, and a sudo
		// from here would be worse than useless — an in-service upgrade has no
		// terminal to answer a password prompt — so name the command that does
		// repair it. Any run as root repairs it on its own; see shareLock.
		if os.IsPermission(err) && fileExists(path) {
			return nil, fmt.Errorf("%w (ownership and mode of the existing lock are not openable by this account; run `sudo %s upgrade %s --check` once as root to repair it)",
				err, i.layout.Binary(), i.layout.Dir)
		}
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("stat %s: %w", path, err)
	}
	if !info.Mode().IsRegular() || pathtrust.LinkCount(info) > 1 {
		f.Close()
		return nil, fmt.Errorf("upgrade lock %s must be a regular file with a single link", path)
	}
	if rootOwned {
		// On root-owned installs never share or chown the lock to the service
		// account. Only tighten permissions on the verified fd once the install
		// directory itself is already trusted root-owned.
		if i.deps.Euid() == 0 && info.Mode().Perm() != rootLockMode {
			if _, trustErr := trustedWriteParent(i.layout.Dir, -1); trustErr == nil {
				_ = f.Chmod(rootLockMode)
			}
		}
	} else {
		i.shareLock(ctx, f, path)
	}
	acquired, err := lockFile(f)
	if err != nil {
		f.Close()
		return nil, err
	}
	if !acquired {
		f.Close()
		return nil, fmt.Errorf("another gpuworks upgrade is already running (lock %s)", path)
	}
	return func() {
		_ = unlockFile(f)
		_ = f.Close()
	}, nil
}

// shareLock leaves an open lock file usable by the account the service runs as
// on installations where the service account shares the install tree (such as
// macOS launchd or nohup). Root-owned Linux systemd installations do not call
// shareLock; their upgrade lock stays root-owned 0600.
func (i *Installer) shareLock(ctx context.Context, f *os.File, path string) {
	serviceUser := i.installedServiceUser()
	if i.deps.Euid() == 0 && serviceUser != "" && serviceUser != "root" {
		group := i.serviceGroup(ctx, serviceUser)
		if err := i.deps.Run.Run(ctx, Command{Path: "chown", Args: []string{"-h", serviceUser + ":" + group, path}, Sudo: true}); err != nil {
			i.io.Warn("warning: could not give the upgrade lock %s to %s:%s: %v", path, serviceUser, group, err)
		}
	}
	if info, err := f.Stat(); err == nil && info.Mode().Perm()&0o660 != 0o660 {
		if err := f.Chmod(lockMode); err != nil {
			i.io.Warn("warning: could not widen the upgrade lock %s to %04o: %v", path, lockMode, err)
		}
	}
}

// installedServiceUser is the account the installation's service runs as, or ""
// when the installation has no separate account (root, or nothing installed
// yet). It reads the definition the installer wrote rather than asking the
// service manager, because the lock is taken before the service is consulted
// and on paths that never start it.
//
// The same guards readInstallation applies: a unit or plist counts only when it
// starts this layout's binary, so another installation on the same host — whose
// unit names another account — does not hand this lock to that account.
func (i *Installer) installedServiceUser() string {
	if unit, err := os.ReadFile(i.layout.UnitPath()); err == nil && unitRuns(unit, i.layout.Binary()) {
		if name := strings.TrimSpace(unitUser(unit)); name != "" {
			return name
		}
	}
	if plist, err := os.ReadFile(i.layout.LaunchdPath()); err == nil {
		if spec, err := launchd.ReadSpec(plist); err == nil && len(spec.Args) > 0 && spec.Args[0] == i.layout.Binary() {
			return strings.TrimSpace(spec.User)
		}
	}
	return ""
}
