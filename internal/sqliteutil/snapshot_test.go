package sqliteutil

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
)

func TestSnapshotFileUnderConcurrentLiveWrites(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "live.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)
	for _, stmt := range []string{
		`PRAGMA journal_mode=WAL;`,
		`PRAGMA busy_timeout=5000;`,
		`PRAGMA synchronous=NORMAL;`,
		`CREATE TABLE items (id INTEGER PRIMARY KEY AUTOINCREMENT, body TEXT NOT NULL);`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	// Seed initial committed rows before concurrent writes begin.
	for i := range 100 {
		if _, err := db.Exec(`INSERT INTO items (body) VALUES (?)`, "seed-"+string(rune('a'+(i%26)))); err != nil {
			t.Fatal(err)
		}
	}

	stop := make(chan struct{})
	var writes atomic.Int64
	var writeErr atomic.Value
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				if _, err := db.Exec(`INSERT INTO items (body) VALUES ('live-write-payload')`); err != nil {
					writeErr.Store(err)
					return
				}
				writes.Add(1)
			}
		}
	}()

	// Scratch directory intentionally contains a single quote to prove safe quoting/binding.
	scratchDir := filepath.Join(dir, "o'snap-scratch")
	if err := os.MkdirAll(scratchDir, 0o700); err != nil {
		t.Fatal(err)
	}

	for attempt := range 5 {
		snapPath, size, cleanup, err := SnapshotFile(context.Background(), dbPath, scratchDir, SnapshotOptions{
			ReserveBytes: 1 << 20,
		})
		if err != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("attempt %d: SnapshotFile failed: %v", attempt, err)
		}
		if size <= 0 {
			_ = cleanup()
			t.Fatalf("attempt %d: size = %d", attempt, size)
		}
		if _, err := os.Stat(snapPath + "-wal"); !errors.Is(err, os.ErrNotExist) {
			_ = cleanup()
			t.Fatalf("attempt %d: snapshot unexpectedly created a WAL sidecar: %v", attempt, err)
		}
		checkDB, err := sql.Open("sqlite", snapPath)
		if err != nil {
			_ = cleanup()
			t.Fatal(err)
		}
		var integrity string
		if err := checkDB.QueryRow(`PRAGMA integrity_check`).Scan(&integrity); err != nil || integrity != "ok" {
			_ = checkDB.Close()
			_ = cleanup()
			t.Fatalf("attempt %d: integrity_check = %q, %v", attempt, integrity, err)
		}
		var count int64
		if err := checkDB.QueryRow(`SELECT COUNT(*) FROM items`).Scan(&count); err != nil {
			_ = checkDB.Close()
			_ = cleanup()
			t.Fatal(err)
		}
		_ = checkDB.Close()
		if count < 100 {
			_ = cleanup()
			t.Fatalf("attempt %d: snapshot count = %d, want >= 100", attempt, count)
		}
		snapDir := filepath.Dir(snapPath)
		if err := cleanup(); err != nil {
			t.Fatalf("attempt %d: cleanup failed: %v", attempt, err)
		}
		if _, err := os.Stat(snapDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("attempt %d: scratch dir %s still exists after cleanup", attempt, snapDir)
		}
	}

	close(stop)
	wg.Wait()
	if err, ok := writeErr.Load().(error); ok && err != nil {
		t.Fatalf("concurrent writer failed during VACUUM INTO: %v", err)
	}
	if writes.Load() == 0 {
		t.Fatal("expected concurrent live writes to make progress")
	}
}

func TestSnapshotFileHeadroomAndCapAndCleanup(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "sample.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE t (x TEXT); INSERT INTO t VALUES ('hello');`); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	// Insufficient headroom fails before creating any scratch directory.
	scratch := filepath.Join(dir, "scratch")
	if err := os.MkdirAll(scratch, 0o700); err != nil {
		t.Fatal(err)
	}
	_, _, _, err = SnapshotFile(context.Background(), dbPath, scratch, SnapshotOptions{
		ReserveBytes: 10 << 20,
		AvailableBytes: func(string) (uint64, error) {
			return 5 << 20, nil
		},
	})
	if !errors.Is(err, ErrInsufficientHeadroom) {
		t.Fatalf("low headroom err = %v, want ErrInsufficientHeadroom", err)
	}
	if entries, _ := os.ReadDir(scratch); len(entries) != 0 {
		t.Fatalf("low headroom left scratch entries: %v", entries)
	}

	// Exceeding MaxBytes cleans up its scratch directory.
	_, _, _, err = SnapshotFile(context.Background(), dbPath, scratch, SnapshotOptions{
		ReserveBytes: 1 << 10,
		MaxBytes:     16,
		AvailableBytes: func(string) (uint64, error) {
			return 1 << 30, nil
		},
	})
	if !errors.Is(err, ErrSnapshotTooLarge) {
		t.Fatalf("over max bytes err = %v, want ErrSnapshotTooLarge", err)
	}
	if entries, _ := os.ReadDir(scratch); len(entries) != 0 {
		t.Fatalf("over max bytes left scratch entries: %v", entries)
	}

	// Missing source returns os.ErrNotExist.
	_, _, _, err = SnapshotFile(context.Background(), filepath.Join(dir, "missing.db"), scratch, SnapshotOptions{})
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing source err = %v, want os.ErrNotExist", err)
	}
}
