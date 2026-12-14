//go:build unix

package app

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// When a backup is written into <data>/cluster-backups by another account
// (such as root running via sudo), both the backup directory and the 0600
// archive must take the data directory's owner and group so the non-root
// server process can still list and inspect them.
func TestClusterBackupDefaultDirectoryMatchesDataDirOwner(t *testing.T) {
	dataDir, manifest, entries := backupFixture(t)
	uid, gid := os.Getuid(), os.Getgid()
	if os.Geteuid() == 0 {
		uid, gid = 4242, 4343
	} else if groups, err := os.Getgroups(); err == nil {
		for _, group := range groups {
			if group != gid {
				gid = group
				break
			}
		}
	}
	if err := os.Chown(dataDir, uid, gid); err != nil {
		t.Fatal(err)
	}

	backupDir := filepath.Join(dataDir, "cluster-backups")
	owner, err := clusterBackupTargetOwner(dataDir, backupDir)
	if err != nil {
		t.Fatal(err)
	}
	if !owner.set || owner.uid != uid || owner.gid != gid {
		t.Fatalf("owner = %+v, want set=true uid=%d gid=%d", owner, uid, gid)
	}
	if err := os.MkdirAll(backupDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := owner.applyToDir(backupDir); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(backupDir, clusterBackupArchiveName(manifest.CreatedAt))
	if _, err := writeClusterBackupArchiveOwned(dest, manifest, entries, owner); err != nil {
		t.Fatal(err)
	}

	dirInfo, err := os.Stat(backupDir)
	if err != nil {
		t.Fatal(err)
	}
	dirSt := dirInfo.Sys().(*syscall.Stat_t)
	if int(dirSt.Uid) != uid || int(dirSt.Gid) != gid || dirInfo.Mode().Perm() != 0700 {
		t.Fatalf("backup dir = uid %d gid %d mode %#o, want uid %d gid %d mode 0700", dirSt.Uid, dirSt.Gid, dirInfo.Mode().Perm(), uid, gid)
	}
	fileInfo, err := os.Stat(dest)
	if err != nil {
		t.Fatal(err)
	}
	fileSt := fileInfo.Sys().(*syscall.Stat_t)
	if int(fileSt.Uid) != uid || int(fileSt.Gid) != gid || fileInfo.Mode().Perm() != 0600 {
		t.Fatalf("archive = uid %d gid %d mode %#o, want uid %d gid %d mode 0600", fileSt.Uid, fileSt.Gid, fileInfo.Mode().Perm(), uid, gid)
	}
	listed, err := ListClusterBackups(backupDir)
	if err != nil || len(listed) != 1 || listed[0].Path != dest {
		t.Fatalf("ListClusterBackups = %+v, %v", listed, err)
	}

	// A custom --dir outside <data>/cluster-backups must not inherit dataDir ownership.
	customOwner, err := clusterBackupTargetOwner(dataDir, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if customOwner.set {
		t.Fatalf("custom dir owner = %+v, want unset", customOwner)
	}
}
