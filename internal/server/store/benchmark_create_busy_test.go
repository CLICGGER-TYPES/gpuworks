package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"testing"

	sqlite "github.com/glebarez/go-sqlite"
	"gorm.io/gorm"
	sqlite3 "modernc.org/sqlite/lib"

	"gpuworks.ai/gpuworks/internal/proto"
)

// sqliteBusy returns the error SQLite's driver gives a writer that finds the
// database's write lock taken once its busy timeout has run out: two
// connections to one file both BEGIN IMMEDIATE, the second with no timeout.
func sqliteBusy(t *testing.T) error {
	t.Helper()
	ctx := context.Background()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "busy.db")+"?_pragma=busy_timeout(0)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	holder, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	if _, err := holder.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = holder.ExecContext(ctx, "ROLLBACK") }()
	waiter, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer waiter.Close()
	_, busy := waiter.ExecContext(ctx, "BEGIN IMMEDIATE")
	var coded *sqlite.Error
	if !errors.As(busy, &coded) || coded.Code()&0xff != sqlite3.SQLITE_BUSY {
		t.Fatalf("second writer got %v, want SQLITE_BUSY", busy)
	}
	return busy
}

// createHooks stand in, inside a create's own transaction, for what other
// writers do to it. Each step of a test installs its own and removes them
// when the step ends.
type createHooks struct {
	s     *Store
	names []string
	// inserts counts the create's inserts of a benchmark run.
	inserts int
}

func hookCreates(t *testing.T, s *Store) *createHooks {
	t.Helper()
	h := &createHooks{s: s}
	t.Cleanup(h.remove)
	return h
}

func (h *createHooks) remove() {
	for _, name := range h.names {
		_ = h.s.DB().Callback().Create().Remove(name)
		_ = h.s.DB().Callback().Query().Remove(name)
	}
	h.names = nil
}

func (h *createHooks) name() string {
	name := fmt.Sprintf("test:create-hook:%p:%d", h, len(h.names))
	h.names = append(h.names, name)
	return name
}

// lateHolderKey marks the insert takeOriginBeforeRetry makes, which is not
// one of the create's own.
type lateHolderKey struct{}

// failInserts makes the first n inserts of the create fail with err after
// the row is written, as a writer that lost the database's lock at that
// point would.
func (h *createHooks) failInserts(t *testing.T, n int, err error) {
	t.Helper()
	if registerErr := h.s.DB().Callback().Create().After("gorm:create").Register(h.name(), func(db *gorm.DB) {
		if db.Statement.Table != "benchmark_runs" || db.Statement.Context.Value(lateHolderKey{}) != nil {
			return
		}
		h.inserts++
		if h.inserts <= n {
			_ = db.AddError(err)
		}
	}); registerErr != nil {
		t.Fatal(registerErr)
	}
}

// takeOriginBeforeRetry starts a run from origin as the retry's transaction
// begins to read the open runs: it stands for a create another writer
// committed between the busy attempt and the retry.
func (h *createHooks) takeOriginBeforeRetry(t *testing.T, origin string) {
	t.Helper()
	done := false
	if err := h.s.DB().Callback().Query().Before("gorm:query").Register(h.name(), func(db *gorm.DB) {
		if done || h.inserts == 0 || db.Statement.Table != "benchmark_runs" {
			return
		}
		done = true
		holder := BenchmarkRun{TenantID: DefaultTenantID, Name: "late holder", LoadOrigin: origin, State: "running", DetailCapMB: 1}
		late := db.Session(&gorm.Session{NewDB: true, Context: context.WithValue(db.Statement.Context, lateHolderKey{}, true)})
		if err := late.Create(&holder).Error; err != nil {
			_ = db.AddError(err)
		}
	}); err != nil {
		t.Fatal(err)
	}
}

func countRuns(t *testing.T, s *Store) int {
	t.Helper()
	runs, _, err := s.InTenant(DefaultTenantID).BenchmarkRunPage(BenchmarkRunFilter{}, 0, 200)
	if err != nil {
		t.Fatal(err)
	}
	return len(runs)
}

// A create whose write finds the writer busy is retried as a whole and not
// returned to the user (ADR 0124 decision 4), here with the error SQLite
// gives.
func TestCreateBenchmarkRunRetriesABusyWriter(t *testing.T) {
	checkCreateRetriesABusyWriter(t, newTestStore(t), sqliteBusy(t))
}

func checkCreateRetriesABusyWriter(t *testing.T, s *Store, busy error) {
	t.Helper()
	holder := createRun(t, s, BenchmarkRun{Name: "holder", LoadOrigin: "node-a"}, BenchmarkConflictStart)

	t.Run("retried until it commits", func(t *testing.T) {
		hooks := hookCreates(t, s)
		hooks.failInserts(t, 2, busy)
		started, err := s.InTenant(DefaultTenantID).CreateBenchmarkRun(&BenchmarkRun{Name: "started", LoadOrigin: "node-a"}, BenchmarkConflictStart)
		if err != nil {
			t.Fatalf("busy create returned %v, want it retried", err)
		}
		if hooks.inserts != 3 {
			t.Fatalf("%d insert attempts, want 3 (two busy, then one that commits)", hooks.inserts)
		}
		// The rows the busy attempts inserted were rolled back: one run, one
		// override warning.
		if n := countRuns(t, s); n != 2 {
			t.Fatalf("%d runs stored, want the holder and one retried create", n)
		}
		if started.State != "pending" || started.AdmittedAt == nil || started.ID == holder.ID {
			t.Fatalf("retried create: %+v", started)
		}
		if got := runWarnings(t, s, started.ID); !reflect.DeepEqual(got, []string{proto.BenchmarkWarningConflictOverridden}) {
			t.Fatalf("retried create warnings %v, want the override once", got)
		}
	})

	// Each attempt reads the open runs again and decides from the run as it
	// was passed: the first attempt admitted the create, a run that took
	// the origin before the retry holds it back, so it is queued with no
	// admission left from the attempt that did not commit.
	t.Run("the retry decides again", func(t *testing.T) {
		before := countRuns(t, s)
		hooks := hookCreates(t, s)
		hooks.failInserts(t, 1, busy)
		hooks.takeOriginBeforeRetry(t, "node-q")
		retried, err := s.InTenant(DefaultTenantID).CreateBenchmarkRun(&BenchmarkRun{Name: "requeued", LoadOrigin: "node-q"}, BenchmarkConflictQueue)
		if err != nil {
			t.Fatal(err)
		}
		if hooks.inserts != 2 {
			t.Fatalf("%d insert attempts, want 2", hooks.inserts)
		}
		if retried.State != "queued" || retried.AdmittedAt != nil {
			t.Fatalf("create retried behind a new holder: state %q admitted %v, want queued and not admitted", retried.State, retried.AdmittedAt)
		}
		if stored, err := s.GetBenchmarkRun(retried.ID); err != nil || stored.State != "queued" || stored.AdmittedAt != nil {
			t.Fatalf("stored retried create %+v, %v", stored, err)
		}
		if n := countRuns(t, s); n != before+2 {
			t.Fatalf("%d runs, want %d: the late holder and the queued create", n, before+2)
		}
	})

	t.Run("busy past the bound is returned", func(t *testing.T) {
		before := countRuns(t, s)
		hooks := hookCreates(t, s)
		hooks.failInserts(t, 1000, busy)
		run := BenchmarkRun{Name: "gave-up", LoadOrigin: "node-b"}
		if _, err := s.InTenant(DefaultTenantID).CreateBenchmarkRun(&run, BenchmarkConflictQueue); !errors.Is(err, busy) {
			t.Fatalf("create busy on every attempt returned %v, want the busy error", err)
		}
		if hooks.inserts != benchmarkCreateAttempts {
			t.Fatalf("%d attempts, want %d", hooks.inserts, benchmarkCreateAttempts)
		}
		if n := countRuns(t, s); n != before {
			t.Fatalf("%d runs after a create that gave up, want %d", n, before)
		}
		if run.ID != 0 || run.State != "" || run.AdmittedAt != nil {
			t.Fatalf("a create that gave up left %+v on the caller's run", run)
		}
	})

	t.Run("any other failure is not retried", func(t *testing.T) {
		other := errors.New("disk on fire")
		hooks := hookCreates(t, s)
		hooks.failInserts(t, 1, other)
		if _, err := s.InTenant(DefaultTenantID).CreateBenchmarkRun(&BenchmarkRun{Name: "failed", LoadOrigin: "node-c"}, BenchmarkConflictQueue); !errors.Is(err, other) {
			t.Fatalf("create returned %v, want the failure", err)
		}
		if hooks.inserts != 1 {
			t.Fatalf("a non-busy failure was attempted %d times", hooks.inserts)
		}
	})
}
