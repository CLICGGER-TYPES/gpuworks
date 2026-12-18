//go:build linux && dqlite

package cluster

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/canonical/go-dqlite/v3/client"
	"gopkg.in/yaml.v3"

	"gpuworks.ai/gpuworks/internal/filelock"
)

// A new single-member database listens on a port above the kernel's
// ephemeral range, so no outbound connection or port-0 listener on the host
// can take it between the server choosing it and the database process
// binding it ("failed to set bind address"), and its reservation is released
// once the process listens.
//
//	GPUWORKS_DQLITE_BIN=<helper> GPUWORKS_TEST_STRICT=1 GPUWORKS_DQLITE_CLIENT=upstream CGO_ENABLED=0 go test -tags dqlite,nosqlite3 -run '^TestANewSingleDatabaseListensOutsideTheEphemeralRange$' ./internal/server/cluster/
func TestANewSingleDatabaseListensOutsideTheEphemeralRange(t *testing.T) {
	requireDatabaseHelper(t)
	locks := t.TempDir()
	oldDir := databasePortLockDir
	databasePortLockDir = func() string { return locks }
	t.Cleanup(func() { databasePortLockDir = oldDir })
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	db, err := OpenSingleDatabase(ctx, t.TempDir(), "gpuworks.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	port := portOf(t, db.Address)
	low, high := ephemeralPorts()
	if port <= high || port < databasePortFloor {
		t.Fatalf("the database listens on %s, not above the ephemeral range %d-%d and the floor %d", db.Address, low, high, databasePortFloor)
	}
	// Two facts, checked apart: the reservation was released once the
	// process listened (its lock file can be taken), and the process holds
	// the port (the listen check refuses it, which a held lock would hide).
	unlock, err := filelock.Acquire(databasePortLock(port))
	if err != nil {
		t.Fatalf("the reservation of %s is still held after the database opened: %v", db.Address, err)
	}
	if err := unlock(); err != nil {
		t.Fatal(err)
	}
	if address, release, err := tryDatabasePort("127.0.0.1", port); err == nil {
		release()
		t.Fatalf("reserved %s again, on which the database should listen", address)
	} else if !errors.Is(err, syscall.EADDRINUSE) {
		t.Fatalf("%s was refused for another reason than being in use: %v", db.Address, err)
	}
}

// pickFreeEphemeralAddress obtains a free loopback address inside the host's
// current ephemeral port range, reproducing what pre-GWKS-1082 installations
// wrote into info.yaml.
func pickFreeEphemeralAddress(t *testing.T) string {
	t.Helper()
	low, high := ephemeralPorts()
	for range 32 {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := ln.Addr().String()
		_ = ln.Close()
		if p := portOf(t, addr); p >= low && p <= high {
			return addr
		}
	}
	t.Fatalf("could not obtain a free port inside ephemeral range %d-%d", low, high)
	return ""
}

// createLegacyEphemeralSingleDatabase creates a real single-member dqlite
// directory on an ephemeral loopback port, writes persisted rows, and closes
// it.
func createLegacyEphemeralSingleDatabase(t *testing.T, ctx context.Context) (dir string, id uint64, oldAddr string) {
	t.Helper()
	dir = t.TempDir()
	oldAddr = pickFreeEphemeralAddress(t)
	db, err := OpenDatabase(ctx, DatabaseConfig{Dir: dir, Address: oldAddr, Name: "gpuworks.db"})
	if err != nil {
		t.Fatalf("seed legacy ephemeral database on %s: %v", oldAddr, err)
	}
	for _, stmt := range []string{
		`CREATE TABLE items (id INTEGER PRIMARY KEY, name TEXT, payload BLOB)`,
		`INSERT INTO items VALUES (1, 'alpha', X'DEADBEEF')`,
		`INSERT INTO items VALUES (2, 'beta', X'01020304')`,
	} {
		if _, err := db.SQL.ExecContext(ctx, stmt); err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
	}
	id = db.ID
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	return dir, id, oldAddr
}

func readPersistedIdentityFiles(t *testing.T, dir string) (singleNodeInfo, []singleNodeInfo) {
	t.Helper()
	infoRaw, err := os.ReadFile(filepath.Join(dir, "info.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var info singleNodeInfo
	if err := yaml.Unmarshal(infoRaw, &info); err != nil {
		t.Fatal(err)
	}
	clusterRaw, err := os.ReadFile(filepath.Join(dir, "cluster.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var members []singleNodeInfo
	if err := yaml.Unmarshal(clusterRaw, &members); err != nil {
		t.Fatal(err)
	}
	return info, members
}

func checkLegacySingleDatabaseRows(t *testing.T, ctx context.Context, db *Database) {
	t.Helper()
	var name string
	var payload []byte
	if err := db.SQL.QueryRowContext(ctx, `SELECT name, payload FROM items WHERE id = 1`).Scan(&name, &payload); err != nil {
		t.Fatal(err)
	}
	if name != "alpha" || !bytes.Equal(payload, []byte{0xDE, 0xAD, 0xBE, 0xEF}) {
		t.Fatalf("row 1 = (%q, %x), want (alpha, deadbeef)", name, payload)
	}
	if err := db.SQL.QueryRowContext(ctx, `SELECT name, payload FROM items WHERE id = 2`).Scan(&name, &payload); err != nil {
		t.Fatal(err)
	}
	if name != "beta" || !bytes.Equal(payload, []byte{0x01, 0x02, 0x03, 0x04}) {
		t.Fatalf("row 2 = (%q, %x), want (beta, 01020304)", name, payload)
	}
	var integrity string
	if err := db.SQL.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&integrity); err != nil || integrity != "ok" {
		t.Fatalf("PRAGMA integrity_check = %q, %v", integrity, err)
	}
}

// An existing single-member database whose saved loopback port lies inside
// the kernel's ephemeral range migrates on restart to a reserved port outside
// that range even when the old ephemeral port is actively occupied by another
// TCP socket, preserves all rows and Raft identity, persists the new address,
// and keeps the exact same non-ephemeral port on subsequent restarts.
func TestExistingSingleDatabaseOnEphemeralPortMigratesOnRestart(t *testing.T) {
	requireDatabaseHelper(t)
	locks := t.TempDir()
	oldDir := databasePortLockDir
	databasePortLockDir = func() string { return locks }
	t.Cleanup(func() { databasePortLockDir = oldDir })

	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()

	dir, originalID, oldAddr := createLegacyEphemeralSingleDatabase(t, ctx)
	if !isEphemeralLoopbackAddress(oldAddr) {
		t.Fatalf("expected seeded address %s to be ephemeral loopback", oldAddr)
	}

	// Actively occupy the old ephemeral port with an established outbound TCP
	// connection from oldAddr, reproducing the exact failure mode where an
	// outbound connection steals the saved port before helper bind.
	peer, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	go func() {
		conn, err := peer.Accept()
		if err == nil {
			defer conn.Close()
			<-ctx.Done()
		}
	}()
	localTCP, err := net.ResolveTCPAddr("tcp", oldAddr)
	if err != nil {
		t.Fatal(err)
	}
	occupant, err := (&net.Dialer{LocalAddr: localTCP}).Dial("tcp", peer.Addr().String())
	if err != nil {
		t.Fatalf("occupy old ephemeral port %s: %v", oldAddr, err)
	}
	defer occupant.Close()

	// Restart via OpenSingleDatabase: must migrate off oldAddr without trying
	// to bind oldAddr.
	db, err := OpenSingleDatabase(ctx, dir, "gpuworks.db")
	if err != nil {
		t.Fatalf("restart migrated single-member database while %s is occupied: %v", oldAddr, err)
	}
	migratedAddr := db.Address
	if db.ID != originalID {
		_ = db.Close()
		t.Fatalf("member ID changed: got %d, want %d", db.ID, originalID)
	}
	if migratedAddr == oldAddr || isEphemeralLoopbackAddress(migratedAddr) || !isLoopbackAddress(migratedAddr) {
		_ = db.Close()
		t.Fatalf("migrated address %s is not a non-ephemeral loopback port (old %s)", migratedAddr, oldAddr)
	}
	port := portOf(t, migratedAddr)
	low, high := ephemeralPorts()
	if port <= high || port < databasePortFloor {
		_ = db.Close()
		t.Fatalf("migrated port %d is not above ephemeral range %d-%d and floor %d", port, low, high, databasePortFloor)
	}

	// Verify port reservation was released while helper actively listens on it.
	unlock, err := filelock.Acquire(databasePortLock(port))
	if err != nil {
		_ = db.Close()
		t.Fatalf("reservation lock for %s still held after open: %v", migratedAddr, err)
	}
	if err := unlock(); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if addr, release, err := tryDatabasePort("127.0.0.1", port); err == nil {
		release()
		_ = db.Close()
		t.Fatalf("port %s was not bound by helper", addr)
	} else if !errors.Is(err, syscall.EADDRINUSE) {
		_ = db.Close()
		t.Fatalf("port %s refused with %v, want EADDRINUSE", migratedAddr, err)
	}

	// Verify persisted YAML files, live Raft membership, existing rows, and new writes.
	info, members := readPersistedIdentityFiles(t, dir)
	if info.ID != originalID || info.Address != migratedAddr || info.Role != 0 {
		_ = db.Close()
		t.Fatalf("persisted info.yaml = %+v, want ID=%d Address=%s Role=0", info, originalID, migratedAddr)
	}
	if len(members) != 1 || members[0].ID != originalID || members[0].Address != migratedAddr || members[0].Role != 0 {
		_ = db.Close()
		t.Fatalf("persisted cluster.yaml = %+v, want single voter at %s", members, migratedAddr)
	}
	live, err := db.Members(ctx)
	if err != nil || len(live) != 1 || live[0].ID != originalID || live[0].Address != migratedAddr || live[0].Role != "voter" {
		_ = db.Close()
		t.Fatalf("live members = %+v, %v", live, err)
	}
	checkLegacySingleDatabaseRows(t, ctx, db)
	if _, err := db.SQL.ExecContext(ctx, `INSERT INTO items VALUES (3, 'gamma', X'AABB')`); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	_ = occupant.Close()

	// Subsequent restart must keep the exact same non-ephemeral port unchanged
	// and preserve both original and post-migration rows.
	restarted, err := OpenSingleDatabase(ctx, dir, "gpuworks.db")
	if err != nil {
		t.Fatalf("second restart after migration: %v", err)
	}
	defer restarted.Close()
	if restarted.ID != originalID || restarted.Address != migratedAddr {
		t.Fatalf("second restart identity = (%d, %s), want (%d, %s)", restarted.ID, restarted.Address, originalID, migratedAddr)
	}
	checkLegacySingleDatabaseRows(t, ctx, restarted)
	var gamma string
	if err := restarted.SQL.QueryRowContext(ctx, `SELECT name FROM items WHERE id = 3`).Scan(&gamma); err != nil || gamma != "gamma" {
		t.Fatalf("post-migration row = (%q, %v), want gamma", gamma, err)
	}
}

// An existing single-member database already on a non-ephemeral loopback port
// keeps its exact port unchanged on restart.
func TestExistingSingleDatabaseOnNonEphemeralPortKeepsItsPort(t *testing.T) {
	requireDatabaseHelper(t)
	locks := t.TempDir()
	oldDir := databasePortLockDir
	databasePortLockDir = func() string { return locks }
	t.Cleanup(func() { databasePortLockDir = oldDir })

	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()

	dir := t.TempDir()
	db, err := OpenSingleDatabase(ctx, dir, "gpuworks.db")
	if err != nil {
		t.Fatal(err)
	}
	originalID, originalAddr := db.ID, db.Address
	if _, err := db.SQL.ExecContext(ctx, `CREATE TABLE t (v TEXT); INSERT INTO t VALUES ('kept')`); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	infoBefore, err := os.ReadFile(filepath.Join(dir, "info.yaml"))
	if err != nil {
		t.Fatal(err)
	}

	restarted, err := OpenSingleDatabase(ctx, dir, "gpuworks.db")
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	if restarted.ID != originalID || restarted.Address != originalAddr {
		t.Fatalf("restarted = (%d, %s), want (%d, %s)", restarted.ID, restarted.Address, originalID, originalAddr)
	}
	infoAfter, err := os.ReadFile(filepath.Join(dir, "info.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(infoBefore, infoAfter) {
		t.Fatalf("info.yaml changed for non-ephemeral port:\nbefore:\n%s\nafter:\n%s", infoBefore, infoAfter)
	}
	var got string
	if err := restarted.SQL.QueryRowContext(ctx, `SELECT v FROM t`).Scan(&got); err != nil || got != "kept" {
		t.Fatalf("row = (%q, %v), want kept", got, err)
	}
}

// Even if cluster.yaml only lists one member on an ephemeral loopback port,
// migration inspects persisted Raft membership before calling reconfigure and
// refuses a multi-member Raft log without rewriting info.yaml or cluster.yaml.
func TestExistingSingleDatabaseMigrationRefusesMultiMemberRaftLog(t *testing.T) {
	requireDatabaseHelper(t)
	locks := t.TempDir()
	oldDir := databasePortLockDir
	databasePortLockDir = func() string { return locks }
	t.Cleanup(func() { databasePortLockDir = oldDir })

	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()

	dir, id, oldAddr := createLegacyEphemeralSingleDatabase(t, ctx)
	if _, err := runHelper(ctx, "reconfigure", "--dir", dir,
		"--member", strconv.FormatUint(id, 10)+","+oldAddr+",voter",
		"--member", strconv.FormatUint(id+1, 10)+",127.0.0.1:61999,voter"); err != nil {
		t.Fatalf("seed multi-member Raft log: %v", err)
	}
	infoBefore, err := os.ReadFile(filepath.Join(dir, "info.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	clusterBefore, err := os.ReadFile(filepath.Join(dir, "cluster.yaml"))
	if err != nil {
		t.Fatal(err)
	}

	if db, err := OpenSingleDatabase(ctx, dir, "gpuworks.db"); err == nil {
		_ = db.Close()
		t.Fatal("expected OpenSingleDatabase to refuse multi-member Raft log")
	} else if !strings.Contains(err.Error(), "multiple members") {
		t.Fatalf("unexpected error = %v, want multiple members refusal", err)
	}
	infoAfter, _ := os.ReadFile(filepath.Join(dir, "info.yaml"))
	clusterAfter, _ := os.ReadFile(filepath.Join(dir, "cluster.yaml"))
	if !bytes.Equal(infoBefore, infoAfter) || !bytes.Equal(clusterBefore, clusterAfter) {
		t.Fatal("multi-member Raft log refusal modified info.yaml or cluster.yaml")
	}
}

// If a previous restart crashed after Raft reconfigure succeeded but before
// info.yaml and cluster.yaml were updated, the next restart self-heals: it
// re-migrates to a fresh non-ephemeral port, updates both YAML files, and
// preserves all persisted rows.
func TestExistingSingleDatabaseMigrationRecoversAfterReconfigureCrash(t *testing.T) {
	requireDatabaseHelper(t)
	locks := t.TempDir()
	oldDir := databasePortLockDir
	databasePortLockDir = func() string { return locks }
	t.Cleanup(func() { databasePortLockDir = oldDir })

	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()

	dir, id, oldAddr := createLegacyEphemeralSingleDatabase(t, ctx)
	// Simulate crash right after reconfigure: Raft has an intermediate
	// non-ephemeral loopback address while info.yaml and cluster.yaml still
	// hold oldAddr.
	intermediate, release, err := reserveDatabaseAddress()
	if err != nil {
		t.Fatal(err)
	}
	release()
	if err := reconfigureSingleVoter(ctx, dir, client.NodeInfo{ID: id, Address: intermediate, Role: client.Voter}); err != nil {
		t.Fatal(err)
	}

	db, err := OpenSingleDatabase(ctx, dir, "gpuworks.db")
	if err != nil {
		t.Fatalf("recovery restart failed: %v", err)
	}
	defer db.Close()
	if db.ID != id || db.Address == oldAddr || isEphemeralLoopbackAddress(db.Address) {
		t.Fatalf("recovered identity = (%d, %s), old = %s", db.ID, db.Address, oldAddr)
	}
	info, members := readPersistedIdentityFiles(t, dir)
	if info.Address != db.Address || len(members) != 1 || members[0].Address != db.Address {
		t.Fatalf("persisted YAML mismatch after recovery: info=%+v members=%+v", info, members)
	}
	checkLegacySingleDatabaseRows(t, ctx, db)
}

// When no port outside the ephemeral range is available, migration fails
// cleanly naming net.ipv4.ip_local_port_range without modifying info.yaml or
// cluster.yaml.
func TestExistingSingleDatabaseMigrationRefusesWhenNoPortOutsideEphemeralRange(t *testing.T) {
	requireDatabaseHelper(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()

	dir, _, _ := createLegacyEphemeralSingleDatabase(t, ctx)
	infoBefore, err := os.ReadFile(filepath.Join(dir, "info.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	clusterBefore, err := os.ReadFile(filepath.Join(dir, "cluster.yaml"))
	if err != nil {
		t.Fatal(err)
	}

	withEphemeralRange(t, "10000 65535\n")
	if db, err := OpenSingleDatabase(ctx, dir, "gpuworks.db"); err == nil {
		_ = db.Close()
		t.Fatal("expected migration to fail when no port lies outside ephemeral range")
	} else if !strings.Contains(err.Error(), "net.ipv4.ip_local_port_range") {
		t.Fatalf("expected error naming net.ipv4.ip_local_port_range, got %v", err)
	}
	infoAfter, _ := os.ReadFile(filepath.Join(dir, "info.yaml"))
	clusterAfter, _ := os.ReadFile(filepath.Join(dir, "cluster.yaml"))
	if !bytes.Equal(infoBefore, infoAfter) || !bytes.Equal(clusterBefore, clusterAfter) {
		t.Fatal("failed port reservation modified info.yaml or cluster.yaml")
	}
}

// A directory marked for configured cluster transport is never migrated by
// OpenSingleDatabase, even if its saved address is on loopback inside the
// ephemeral range.
func TestExistingSingleDatabaseMigrationSkipsTransportConfiguredDirectory(t *testing.T) {
	requireDatabaseHelper(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()

	dir, _, oldAddr := createLegacyEphemeralSingleDatabase(t, ctx)
	if err := os.WriteFile(filepath.Join(dir, ".transport-required"), []byte("marker\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	infoBefore, err := os.ReadFile(filepath.Join(dir, "info.yaml"))
	if err != nil {
		t.Fatal(err)
	}

	db, err := OpenSingleDatabase(ctx, dir, "gpuworks.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if db.Address != oldAddr {
		t.Fatalf("transport-marked directory migrated from %s to %s", oldAddr, db.Address)
	}
	infoAfter, _ := os.ReadFile(filepath.Join(dir, "info.yaml"))
	if !bytes.Equal(infoBefore, infoAfter) {
		t.Fatal("transport-marked directory modified info.yaml")
	}
}

// If a previous restart crashed after Raft reconfigure AND after cluster.yaml
// was renamed to the new loopback address, but before info.yaml was renamed
// away from the old ephemeral address, the next restart must still recover,
// finish migrating both YAML files consistently, and preserve all rows.
func TestExistingSingleDatabaseMigrationRecoversAfterSplitRenameCrash(t *testing.T) {
	requireDatabaseHelper(t)
	locks := t.TempDir()
	oldDir := databasePortLockDir
	databasePortLockDir = func() string { return locks }
	t.Cleanup(func() { databasePortLockDir = oldDir })

	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()

	dir, id, oldAddr := createLegacyEphemeralSingleDatabase(t, ctx)
	intermediate, release, err := reserveDatabaseAddress()
	if err != nil {
		t.Fatal(err)
	}
	release()
	if err := reconfigureSingleVoter(ctx, dir, client.NodeInfo{ID: id, Address: intermediate, Role: client.Voter}); err != nil {
		t.Fatal(err)
	}
	// Simulate crash right after renaming cluster.yaml and before renaming info.yaml.
	clusterBytes, err := yaml.Marshal([]singleNodeInfo{{ID: id, Address: intermediate, Role: 0}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cluster.yaml"), clusterBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	db, err := OpenSingleDatabase(ctx, dir, "gpuworks.db")
	if err != nil {
		t.Fatalf("split-rename recovery restart failed: %v", err)
	}
	defer db.Close()
	if db.ID != id || db.Address == oldAddr || isEphemeralLoopbackAddress(db.Address) {
		t.Fatalf("recovered identity = (%d, %s), old = %s", db.ID, db.Address, oldAddr)
	}
	info, members := readPersistedIdentityFiles(t, dir)
	if info.ID != id || info.Address != db.Address || len(members) != 1 || members[0].ID != id || members[0].Address != db.Address {
		t.Fatalf("persisted YAML mismatch after split-rename recovery: info=%+v members=%+v", info, members)
	}
	checkLegacySingleDatabaseRows(t, ctx, db)
}

// OpenSingleDatabaseAs with a non-nil HelperAccount (root running a
// maintenance command for the directory owner, ADR 0107) must skip ephemeral
// port migration entirely without touching disk or invoking isolated/reconfigure.
func TestOpenSingleDatabaseAsSkipsMigrationWhenRunAsSet(t *testing.T) {
	requireDatabaseHelper(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()

	dir, _, _ := createLegacyEphemeralSingleDatabase(t, ctx)
	infoBefore, err := os.ReadFile(filepath.Join(dir, "info.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	clusterBefore, err := os.ReadFile(filepath.Join(dir, "cluster.yaml"))
	if err != nil {
		t.Fatal(err)
	}

	// If migration were attempted, reserveDatabaseAddressForHost would fail
	// naming net.ipv4.ip_local_port_range before spawning the helper.
	withEphemeralRange(t, "10000 65535\n")
	argsLog := filepath.Join(t.TempDir(), "helper.args")
	fakeHelper(t, `echo "$@" >> "`+argsLog+`"; exit 1`)

	db, err := OpenSingleDatabaseAs(ctx, dir, "gpuworks.db", &HelperAccount{
		UID: uint32(os.Geteuid()) + 1,
		GID: uint32(os.Getegid()) + 1,
	})
	if err == nil {
		_ = db.Close()
		t.Fatal("expected fakeHelper/RunAs open to fail")
	}
	if strings.Contains(err.Error(), "net.ipv4.ip_local_port_range") {
		t.Fatalf("OpenSingleDatabaseAs with RunAs attempted port migration: %v", err)
	}
	if logged, readErr := os.ReadFile(argsLog); readErr == nil {
		if strings.Contains(string(logged), "isolated") || strings.Contains(string(logged), "reconfigure") {
			t.Fatalf("OpenSingleDatabaseAs with RunAs invoked migration helper commands:\n%s", logged)
		}
	}
	infoAfter, _ := os.ReadFile(filepath.Join(dir, "info.yaml"))
	clusterAfter, _ := os.ReadFile(filepath.Join(dir, "cluster.yaml"))
	if !bytes.Equal(infoBefore, infoAfter) || !bytes.Equal(clusterBefore, clusterAfter) {
		t.Fatal("OpenSingleDatabaseAs with RunAs modified info.yaml or cluster.yaml")
	}
}

// OpenSingleDatabaseForRead opens an existing single-member database on its
// saved ephemeral loopback port without migrating or rewriting identity files.
func TestOpenSingleDatabaseForReadSkipsMigration(t *testing.T) {
	requireDatabaseHelper(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()

	dir, id, oldAddr := createLegacyEphemeralSingleDatabase(t, ctx)
	infoBefore, err := os.ReadFile(filepath.Join(dir, "info.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	clusterBefore, err := os.ReadFile(filepath.Join(dir, "cluster.yaml"))
	if err != nil {
		t.Fatal(err)
	}

	db, err := OpenSingleDatabaseForRead(ctx, dir, "gpuworks.db", nil)
	if err != nil {
		t.Fatalf("OpenSingleDatabaseForRead failed: %v", err)
	}
	defer db.Close()
	if db.ID != id || db.Address != oldAddr {
		t.Fatalf("OpenSingleDatabaseForRead = (%d, %s), want (%d, %s)", db.ID, db.Address, id, oldAddr)
	}
	checkLegacySingleDatabaseRows(t, ctx, db)
	infoAfter, _ := os.ReadFile(filepath.Join(dir, "info.yaml"))
	clusterAfter, _ := os.ReadFile(filepath.Join(dir, "cluster.yaml"))
	if !bytes.Equal(infoBefore, infoAfter) || !bytes.Equal(clusterBefore, clusterAfter) {
		t.Fatal("OpenSingleDatabaseForRead modified info.yaml or cluster.yaml")
	}
}
