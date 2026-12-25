package store

import (
	"strings"
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

// openTestSQLiteFile opens the SQLite file at path for a test.
//
// The file keeps its on-disk schema and data, so a later Open of the same
// path finds what the test built. Only durability is dropped: every
// connection the pool opens runs with synchronous=OFF, because a test that
// migrates a file through a few hundred schema versions otherwise waits on
// a disk flush at every commit, and on a slow CI disk that alone took the
// package past its timeout. Rollback still goes through the journal, so a
// test of a migration that fails midway still sees it undone. The database
// is closed when the test ends; closing it earlier is fine, since Close on a
// closed *sql.DB returns nil.
func openTestSQLiteFile(t testing.TB, path string, cfg *gorm.Config) *gorm.DB {
	t.Helper()
	if cfg == nil {
		cfg = &gorm.Config{}
	}
	db, err := gorm.Open(sqlite.Open(testSQLiteFileDSN(path)), cfg)
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	return db
}

// testSQLiteFileDSN is path with synchronous=OFF applied to each connection
// the pool opens, not just the first one.
func testSQLiteFileDSN(path string) string {
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	return path + sep + "_pragma=synchronous(OFF)"
}

// A database that a test builds on disk with databaseThrough skips the
// per-commit flush on every connection of its pool, and is closed when the
// test that opened it ends. Before openTestSQLiteFile, the file ran at the
// default synchronous=FULL and the pool outlived the test, so the package
// piled up open databases while waiting on hundreds of disk flushes per
// test.
func TestTestFileDatabasesAreUnsyncedAndClosedWithTheirTest(t *testing.T) {
	var opened *gorm.DB
	t.Run("build", func(t *testing.T) {
		_, db := databaseThrough(t, 1)
		opened = db
		sqlDB, err := db.DB()
		if err != nil {
			t.Fatal(err)
		}
		sqlDB.SetMaxOpenConns(2)
		ctx := t.Context()
		// Hold two connections at once, so the second is a new one and not
		// the first handed back: a pragma run once with Exec would set only
		// whichever connection ran it.
		for i := range 2 {
			conn, err := sqlDB.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			var synchronous int
			if err := conn.QueryRowContext(ctx, "PRAGMA synchronous").Scan(&synchronous); err != nil {
				t.Fatal(err)
			}
			if synchronous != 0 {
				t.Fatalf("connection %d: synchronous = %d, want 0 (OFF)", i, synchronous)
			}
		}
	})
	sqlDB, err := opened.DB()
	if err != nil {
		t.Fatal(err)
	}
	if err := sqlDB.Ping(); err == nil {
		t.Fatal("the database databaseThrough opened is still open after its test ended")
	}
}

func TestTestSQLiteFileDSNKeepsExistingParameters(t *testing.T) {
	for path, want := range map[string]string{
		"/tmp/a.db":                         "/tmp/a.db?_pragma=synchronous(OFF)",
		"/tmp/a.db?_pragma=busy_timeout(0)": "/tmp/a.db?_pragma=busy_timeout(0)&_pragma=synchronous(OFF)",
	} {
		if got := testSQLiteFileDSN(path); got != want {
			t.Errorf("testSQLiteFileDSN(%q) = %q, want %q", path, got, want)
		}
	}
}
