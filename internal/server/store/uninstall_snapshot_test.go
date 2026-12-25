package store

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/uninstallcheck"
)

// changingInventoryDatabase is a WAL database with one node, whose WAL keeps
// every write (no checkpoint), and a second connection that writes to it the
// way a running server would.
func changingInventoryDatabase(t *testing.T) (string, *sql.DB) {
	t.Helper()
	_, path := migratedInventoryStore(t)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(1)
	for _, query := range []string{`PRAGMA journal_mode=WAL`, `PRAGMA wal_autocheckpoint=0`, `INSERT INTO nodes (id, uuid, name, state, token) VALUES (1,'node','changing','online','secret')`} {
		if _, err := db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	return path, db
}

// useSnapshotCopied runs hook between the snapshot's copy and its second read
// for this test.
func useSnapshotCopied(t *testing.T, hook func()) {
	t.Helper()
	prev := uninstallSnapshotCopied
	uninstallSnapshotCopied = hook
	t.Cleanup(func() { uninstallSnapshotCopied = prev })
}

// quickLimits are the uninstall limits with the waits between attempts
// taken out, for a test of what the attempts do.
func quickLimits() uninstallSnapshotLimits {
	limits := uninstallLimits()
	limits.pause = time.Millisecond
	return limits
}

// onlyDatabaseUnknown is the one item of a database the inventory refused,
// which must carry code, exactly the params the code declares, the reason in
// its details and an action.
func onlyDatabaseUnknown(t *testing.T, items []uninstallcheck.Item, code string) uninstallcheck.Item {
	t.Helper()
	if len(items) != 1 || items[0].ID != "server.database" || items[0].Status != uninstallcheck.Unknown {
		t.Fatalf("items = %+v, want only server.database unknown", items)
	}
	if items[0].Code != code || len(items[0].Details) != 1 || items[0].Details[0] == "" || items[0].Action == "" {
		t.Fatalf("server.database = %+v, want code %s with the reason in its details and an action", items[0], code)
	}
	declared, known := messages.UninstallDatabaseCodes()[code]
	if !known || len(items[0].Params) != len(declared) {
		t.Fatalf("params of %s = %v, want exactly %v", code, items[0].Params, declared)
	}
	for _, name := range declared {
		if _, ok := items[0].Params[name]; !ok {
			t.Fatalf("params of %s = %v, want %q among them", code, items[0].Params, name)
		}
	}
	return items[0]
}

// A database that changes after every copy and before the second read
// compares it is unknown, never a stale copy's inventory: the snapshot is
// tried as many times as the limits say and no more, the item says the
// database kept changing and how often it was tried, and no private copy is
// left. The change is made at that moment every attempt; a writer racing the
// snapshot from outside only sometimes lands there (GWKS-701).
func TestUninstallInventoryOfADatabaseChangedWhileSnapshottingIsUnknown(t *testing.T) {
	path, db := changingInventoryDatabase(t)
	snapshots := t.TempDir()
	t.Setenv("TMPDIR", snapshots)
	changed := 0
	useSnapshotCopied(t, func() {
		changed++
		if _, err := db.Exec(`UPDATE nodes SET name=? WHERE id=1`, fmt.Sprintf("changed-mid-snapshot-%d", changed)); err != nil {
			t.Errorf("change the database mid-snapshot: %v", err)
		}
	})
	limits := quickLimits()
	items := readUninstallInventory(context.Background(), path, limits)
	if changed != limits.attempts || limits.attempts != 5 {
		t.Fatalf("the database was changed %d times mid-snapshot, want one per attempt (%d, 5 for uninstall)", changed, limits.attempts)
	}
	item := onlyDatabaseUnknown(t, items, messages.ErrorUninstallDatabaseChanging)
	if item.Params["attempts"] != 5 || !strings.Contains(item.Action, "gpuworks stop") {
		t.Fatalf("item = %+v, want the attempts and the advice to stop the server", item)
	}
	entries, err := os.ReadDir(snapshots)
	if err != nil || len(entries) != 0 {
		t.Fatalf("the failed snapshots leaked: entries=%v err=%v", entries, err)
	}
}

// Every other refusal names its own reason, with the advice that fits it,
// and is not tried again: nothing about it changes by waiting.
func TestUninstallInventoryRefusalsNameTheirReason(t *testing.T) {
	attempts := func(t *testing.T) *int {
		n := 0
		useSnapshotCopied(t, func() { n++ })
		return &n
	}
	t.Run("a rollback journal", func(t *testing.T) {
		path, _ := changingInventoryDatabase(t)
		if err := os.WriteFile(path+"-journal", []byte("hot"), 0o600); err != nil {
			t.Fatal(err)
		}
		copied := attempts(t)
		onlyDatabaseUnknown(t, ReadUninstallInventory(context.Background(), path), messages.ErrorUninstallDatabaseRollbackJournal)
		if *copied != 0 {
			t.Fatalf("a database beside a rollback journal was copied %d times", *copied)
		}
	})
	t.Run("a database file over the size limit", func(t *testing.T) {
		path, _ := changingInventoryDatabase(t)
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		limits := quickLimits()
		limits.fileBytes = 3 << 20
		if err := os.Truncate(path, info.Size()+5<<20); err != nil {
			t.Fatal(err)
		}
		copied := attempts(t)
		item := onlyDatabaseUnknown(t, readUninstallInventory(context.Background(), path, limits), messages.ErrorUninstallDatabaseTooLarge)
		// Stopping the server does not shrink the database: the advice is
		// to list the resources another way.
		if *copied != 0 || item.Params["limit_mib"] != int64(3) || item.Params["size_mib"].(int64) < 5 || strings.Contains(item.Action, "gpuworks stop") ||
			!strings.Contains(item.Action, "then run uninstall with --keep-resources") || strings.Contains(item.Action, " Or ") {
			t.Fatalf("copied %d times, item %+v", *copied, item)
		}
	})
	t.Run("a write-ahead log over the size limit", func(t *testing.T) {
		path, _ := changingInventoryDatabase(t)
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		wal, err := os.Stat(path + "-wal")
		if err != nil || wal.Size() == 0 {
			t.Fatalf("the fixture has no write-ahead log: %v", err)
		}
		limits := quickLimits()
		// Room for the database, not for the log beside it.
		limits.fileBytes = info.Size() + 1<<20
		if err := os.Truncate(path+"-wal", limits.fileBytes+2<<20); err != nil {
			t.Fatal(err)
		}
		item := onlyDatabaseUnknown(t, readUninstallInventory(context.Background(), path, limits), messages.ErrorUninstallDatabaseWALTooLarge)
		if !strings.Contains(item.Action, "gpuworks stop") || !strings.Contains(item.Details[0], "-wal") {
			t.Fatalf("item %+v, want the log named and the advice to stop the server", item)
		}
	})
	t.Run("the time limit", func(t *testing.T) {
		path, _ := changingInventoryDatabase(t)
		limits := quickLimits()
		limits.timeout = time.Nanosecond
		item := onlyDatabaseUnknown(t, readUninstallInventory(context.Background(), path, limits), messages.ErrorUninstallDatabaseSnapshotTimeout)
		// Under a second is 1, not 0: the seconds are rounded up.
		if item.Params["seconds"] != int64(1) {
			t.Fatalf("params = %v", item.Params)
		}
		// Uninstall's own limit is what its item names.
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()
		onlyDatabaseUnknown(t, ReadUninstallInventory(ctx, path), messages.ErrorUninstallDatabaseSnapshotTimeout)
	})
	t.Run("the time limit reached between attempts", func(t *testing.T) {
		path, db := changingInventoryDatabase(t)
		limits := uninstallLimits()
		limits.pause, limits.timeout = time.Hour, 2*time.Second
		changed := 0
		useSnapshotCopied(t, func() {
			changed++
			if _, err := db.Exec(`UPDATE nodes SET name='changed' || ? WHERE id=1`, changed); err != nil {
				t.Errorf("change the database mid-snapshot: %v", err)
			}
		})
		start := time.Now()
		item := onlyDatabaseUnknown(t, readUninstallInventory(context.Background(), path, limits), messages.ErrorUninstallDatabaseSnapshotTimeout)
		// On a slow machine the deadline can pass during the first copy; it
		// is never followed by a second attempt, and the hour is not waited.
		if changed > 1 || time.Since(start) > time.Minute || item.Params["seconds"] != int64(2) {
			t.Fatalf("%d attempts in %s, params %v; want the wait for a second one cut off at the 2 s limit", changed, time.Since(start), item.Params)
		}
	})
	t.Run("a caller's deadline shorter than the limit", func(t *testing.T) {
		path, db := changingInventoryDatabase(t)
		limits := uninstallLimits()
		limits.pause = time.Hour
		useSnapshotCopied(t, func() {
			if _, err := db.Exec(`UPDATE nodes SET name='changed' WHERE id=1`); err != nil {
				t.Errorf("change the database mid-snapshot: %v", err)
			}
		})
		ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
		defer cancel()
		item := onlyDatabaseUnknown(t, readUninstallInventory(ctx, path, limits), messages.ErrorUninstallDatabaseSnapshotTimeout)
		if item.Params["seconds"] != int64(2) {
			t.Fatalf("params = %v, want the caller's shorter deadline, in whole seconds rounded up", item.Params)
		}
	})
	t.Run("a caller that gave up", func(t *testing.T) {
		path, _ := changingInventoryDatabase(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		onlyDatabaseUnknown(t, ReadUninstallInventory(ctx, path), messages.ErrorUninstallDatabaseNotRead)
	})
	t.Run("no database file", func(t *testing.T) {
		onlyDatabaseUnknown(t, ReadUninstallInventory(context.Background(), filepath.Join(t.TempDir(), "gpuworks.db")), messages.ErrorUninstallDatabaseNotRead)
	})
	t.Run("a directory", func(t *testing.T) {
		onlyDatabaseUnknown(t, ReadUninstallInventory(context.Background(), t.TempDir()), messages.ErrorUninstallDatabaseNotRead)
	})
	t.Run("a database that cannot be opened for reading", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root reads a file of any mode")
		}
		path, _ := changingInventoryDatabase(t)
		if err := os.Chmod(path, 0o200); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
		onlyDatabaseUnknown(t, ReadUninstallInventory(context.Background(), path), messages.ErrorUninstallDatabaseNotRead)
	})
}

// The same database, written before the snapshot and not during it, is read:
// the unknown above comes from the change mid-snapshot, not from the fixture.
func TestUninstallInventoryOfADatabaseWrittenBeforeTheSnapshotIsRead(t *testing.T) {
	path, db := changingInventoryDatabase(t)
	if _, err := db.Exec(`UPDATE nodes SET name='changed-before' WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	snapshots := t.TempDir()
	t.Setenv("TMPDIR", snapshots)
	copied := false
	useSnapshotCopied(t, func() { copied = true })
	items := inventoryByID(ReadUninstallInventory(context.Background(), path))
	if !copied {
		t.Fatal("the snapshot never reached its second read")
	}
	// Every persisted node is unknown (its live status is unverified), so
	// the read shows in the details: the snapshot holds the write made before
	// it, which is still only in the WAL.
	node, ok := items["server.nodes"]
	if !ok || len(node.Details) != 1 || !strings.Contains(node.Details[0], `name="changed-before"`) {
		t.Fatalf("server.nodes = %+v (present %v), want the node as written before the snapshot", node, ok)
	}
	if _, unknown := items["server.database"]; unknown {
		t.Fatalf("an unchanged database was unknown: %+v", items["server.database"])
	}
	entries, err := os.ReadDir(snapshots)
	if err != nil || len(entries) != 0 {
		t.Fatalf("the snapshot leaked after the read: entries=%v err=%v", entries, err)
	}
}

// One write landing between the copy and the second read, as a running
// server's heartbeat or checkpoint does, is not a database that cannot be
// read: the snapshot is taken again and the inventory is the database as it
// is after that write, never the first copy's (GWKS-1056).
func TestUninstallInventoryIsTakenAgainAfterOneWriteMidSnapshot(t *testing.T) {
	path, db := changingInventoryDatabase(t)
	snapshots := t.TempDir()
	t.Setenv("TMPDIR", snapshots)
	copies := 0
	useSnapshotCopied(t, func() {
		copies++
		if copies > 1 {
			return
		}
		if _, err := db.Exec(`UPDATE nodes SET name='changed-mid-snapshot' WHERE id=1`); err != nil {
			t.Errorf("change the database mid-snapshot: %v", err)
		}
	})
	items := inventoryByID(ReadUninstallInventory(context.Background(), path))
	if copies != 2 {
		t.Fatalf("the snapshot was copied %d times, want a second attempt after the one write", copies)
	}
	if database, unknown := items["server.database"]; unknown {
		t.Fatalf("one write mid-snapshot left the database unknown: %+v", database)
	}
	node, ok := items["server.nodes"]
	if !ok || len(node.Details) != 1 || !strings.Contains(node.Details[0], `name="changed-mid-snapshot"`) {
		t.Fatalf("server.nodes = %+v (present %v), want the node as the write left it, not the first copy", node, ok)
	}
	entries, err := os.ReadDir(snapshots)
	if err != nil || len(entries) != 0 {
		t.Fatalf("the snapshots leaked: entries=%v err=%v", entries, err)
	}
}
