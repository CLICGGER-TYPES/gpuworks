package cluster

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"
)

type singleNodeInfo struct {
	ID      uint64 `yaml:"ID"`
	Address string `yaml:"Address"`
	Role    int    `yaml:"Role"`
}

// OpenSingleDatabase preserves the embedded node's private address on restart,
// except that a loopback single-member database whose saved port lies inside
// the host's ephemeral port range is moved to a port outside that range before
// starting the database process so outbound connections cannot claim it first.
// It deliberately refuses a multi-member directory: cluster startup needs its
// own identity, transport and admission configuration, not a single-node
// fallback that silently bootstraps a replacement database.
func OpenSingleDatabase(ctx context.Context, dir, name string) (*Database, error) {
	return openSingleDatabase(ctx, dir, name, nil, true)
}

// OpenSingleDatabaseAs is OpenSingleDatabase with the database process run as
// as (DatabaseConfig.RunAs); nil is OpenSingleDatabase. When as is non-nil
// (root running a maintenance command for the directory owner, ADR 0107),
// ephemeral port migration is skipped so this process never writes files into
// the directory or dials an isolated helper owned by another account.
func OpenSingleDatabaseAs(ctx context.Context, dir, name string, as *HelperAccount) (*Database, error) {
	return openSingleDatabase(ctx, dir, name, as, as == nil)
}

// OpenSingleDatabaseForRead opens an existing single-member database without
// migrating a saved ephemeral loopback port, so read-only maintenance
// inspection never rewrites Raft membership or info.yaml.
func OpenSingleDatabaseForRead(ctx context.Context, dir, name string, as *HelperAccount) (*Database, error) {
	return openSingleDatabase(ctx, dir, name, as, false)
}

func openSingleDatabase(ctx context.Context, dir, name string, as *HelperAccount, migrateEphemeral bool) (*Database, error) {
	var info singleNodeInfo
	raw, err := os.ReadFile(filepath.Join(dir, "info.yaml"))
	switch {
	case err == nil:
		if err := yaml.Unmarshal(raw, &info); err != nil {
			return nil, fmt.Errorf("read database identity: %w", err)
		}
		membersRaw, err := os.ReadFile(filepath.Join(dir, "cluster.yaml"))
		if err != nil {
			return nil, fmt.Errorf("read database membership: %w", err)
		}
		var members []singleNodeInfo
		if err := yaml.Unmarshal(membersRaw, &members); err != nil {
			return nil, err
		}
		sameMember := info.ID != 0 && len(members) == 1 && (members[0].ID == 0 || members[0].ID == info.ID)
		// writeSingleMemberIdentityFiles renames cluster.yaml before info.yaml,
		// so a crash between the two renames leaves info.yaml on the old
		// ephemeral loopback port and cluster.yaml on the new loopback port
		// with the same ID. Allowing migration recovery for that split state
		// keeps both files crash-recoverable while verifyIsolatedSingleVoter
		// verifies persisted Raft membership before rewriting anything.
		splitMigration := migrateEphemeral && as == nil && sameMember && info.Role == 0 &&
			isEphemeralLoopbackAddress(info.Address) && isLoopbackAddress(members[0].Address)
		if !sameMember || (members[0].Address != info.Address && !splitMigration) {
			return nil, errors.New("database directory is not an established single-member cluster; use explicit cluster startup or recovery")
		}
		if migrateEphemeral && as == nil && info.Role == 0 && isEphemeralLoopbackAddress(info.Address) {
			canMigrate, err := canMigrateSingleDatabasePort(dir)
			if err != nil {
				return nil, err
			}
			if canMigrate {
				address, release, err := migrateSingleDatabaseAddress(ctx, dir, info.ID, info.Address)
				if err != nil {
					return nil, err
				}
				defer release()
				info.Address = address
			} else if members[0].Address != info.Address {
				return nil, errors.New("database directory is not an established single-member cluster; use explicit cluster startup or recovery")
			}
		}
	case errors.Is(err, os.ErrNotExist):
		entries, err := os.ReadDir(dir)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		if len(entries) != 0 {
			return nil, errors.New("database identity is missing from a nonempty directory; explicit recovery is required")
		}
		// The database process binds the address after it starts; it is
		// held for it until then (database_port.go).
		address, release, err := reserveDatabaseAddress()
		if err != nil {
			return nil, err
		}
		defer release()
		info.Address = address
	default:
		return nil, err
	}
	db, err := OpenDatabase(ctx, singleDatabaseConfig(dir, info.Address, name, as))
	if err != nil {
		return nil, err
	}
	// cluster.yaml is only a discovery cache, and can initially contain a
	// zero ID. Validate live membership before admitting any application work.
	members, err := db.Members(ctx)
	if err != nil || len(members) != 1 || members[0].ID != db.ID {
		_ = db.Close()
		if err != nil {
			return nil, fmt.Errorf("verify single-member database: %w", err)
		}
		return nil, errors.New("database has multiple members; use explicit cluster startup")
	}
	return db, nil
}

// canMigrateSingleDatabasePort checks that dir is an initialized plain
// single-member directory (non-symlink directory, regular identity and Raft
// metadata files, and no cluster transport or join markers) before rewriting
// its loopback port.
func canMigrateSingleDatabasePort(dir string) (bool, error) {
	dirStat, err := os.Lstat(dir)
	if err != nil {
		return false, err
	}
	if !dirStat.IsDir() || dirStat.Mode()&os.ModeSymlink != 0 {
		return false, nil
	}
	for _, name := range []string{"info.yaml", "cluster.yaml"} {
		stat, err := os.Lstat(filepath.Join(dir, name))
		if err != nil {
			return false, err
		}
		if !stat.Mode().IsRegular() {
			return false, nil
		}
	}
	for _, marker := range []string{".transport-required", ".transport", "join"} {
		_, err := os.Lstat(filepath.Join(dir, marker))
		if err == nil {
			return false, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
	}
	hasMetadata := false
	for _, meta := range []string{"metadata1", "metadata2"} {
		stat, err := os.Lstat(filepath.Join(dir, meta))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return false, err
		}
		if !stat.Mode().IsRegular() {
			return false, nil
		}
		if stat.Size() > 0 {
			hasMetadata = true
		}
	}
	return hasMetadata, nil
}

// singleDatabaseConfig returns the DatabaseConfig for an uninitialized
// single-member database: its storage stall warning window is disabled because
// a single member has no peers to lose leadership to or roll tiers across.
func singleDatabaseConfig(dir, address, name string, as *HelperAccount) DatabaseConfig {
	return DatabaseConfig{Dir: dir, Address: address, Name: name, RunAs: as, disableStalls: true}
}
