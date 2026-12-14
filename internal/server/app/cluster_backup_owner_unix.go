//go:build unix

package app

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// clusterBackupOwner is the uid/gid a member's backup directory and archives
// must belong to so the server account can list and read them when a backup
// command is run under another account (for example via sudo).
type clusterBackupOwner struct {
	set bool
	uid int
	gid int
}

// clusterBackupTargetOwner resolves the owner of dataDir when targetDir is the
// member's default backup directory (<data>/cluster-backups). Custom --dir
// targets outside that directory keep the caller's ownership.
func clusterBackupTargetOwner(dataDir, targetDir string) (clusterBackupOwner, error) {
	if dataDir == "" || !sameBackupDirectory(filepath.Join(dataDir, "cluster-backups"), targetDir) {
		return clusterBackupOwner{}, nil
	}
	info, err := os.Stat(dataDir)
	if err != nil {
		return clusterBackupOwner{}, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return clusterBackupOwner{}, nil
	}
	return clusterBackupOwner{set: true, uid: int(st.Uid), gid: int(st.Gid)}, nil
}

func sameBackupDirectory(defaultDir, targetDir string) bool {
	if targetDir == "" {
		return true
	}
	a, b := filepath.Clean(defaultDir), filepath.Clean(targetDir)
	if a == b {
		return true
	}
	// Resolve symlinks on the parent when the leaf does not exist yet so
	// /var/... vs /private/var/... (or symlinked data dirs) match reliably.
	resolve := func(p string) string {
		if resolved, err := filepath.EvalSymlinks(p); err == nil {
			return resolved
		}
		if parent, err := filepath.EvalSymlinks(filepath.Dir(p)); err == nil {
			return filepath.Join(parent, filepath.Base(p))
		}
		return p
	}
	return resolve(a) == resolve(b)
}

func (o clusterBackupOwner) applyToDir(dir string) error {
	if !o.set {
		return nil
	}
	info, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if have, ok := info.Sys().(*syscall.Stat_t); ok && int(have.Uid) == o.uid && int(have.Gid) == o.gid {
		return nil
	}
	if err := os.Chown(dir, o.uid, o.gid); err != nil {
		return fmt.Errorf("cluster backup: data directory belongs to uid %d gid %d and this account cannot set ownership on %s; run the command as the account the server runs under: %w", o.uid, o.gid, dir, err)
	}
	return nil
}

func (o clusterBackupOwner) applyToFile(file *os.File) error {
	if !o.set {
		return nil
	}
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if have, ok := info.Sys().(*syscall.Stat_t); ok && int(have.Uid) == o.uid && int(have.Gid) == o.gid {
		return nil
	}
	if err := file.Chown(o.uid, o.gid); err != nil {
		return fmt.Errorf("cluster backup: data directory belongs to uid %d gid %d and this account cannot write an archive owned by that account; run the command as the account the server runs under: %w", o.uid, o.gid, err)
	}
	return nil
}
