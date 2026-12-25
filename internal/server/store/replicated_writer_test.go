package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"math/bits"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/bus"
)

// replicatedOnSQLite is a replicated Store over two SQLite pools on one file:
// the same pool wrappers and guard as on a cluster member, without the
// cluster's database process.
func replicatedOnSQLite(t *testing.T) *Store {
	t.Helper()
	st := replicatedOver(t, filepath.Join(t.TempDir(), "guard.db"))
	if err := st.db.Exec("CREATE TABLE cluster_admissions (key_fingerprint TEXT PRIMARY KEY, revoked_at DATETIME)").Error; err != nil {
		t.Fatal(err)
	}
	if err := st.db.Exec("CREATE TABLE things (id INTEGER PRIMARY KEY, n INTEGER)").Error; err != nil {
		t.Fatal(err)
	}
	return st
}

// replicatedOver is a replicated Store over two SQLite pools on the file at
// path, whatever it holds.
func replicatedOver(t *testing.T, path string) *Store {
	t.Helper()
	open := func() *sql.DB {
		db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(1)
		t.Cleanup(func() { _ = db.Close() })
		return db
	}
	st, err := OpenReplicated(t.Context(), open(), open(), bus.New(), RuntimeBackend{})
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func guardedPool(t *testing.T, db *gorm.DB) *replicatedWriterPool {
	t.Helper()
	watched, ok := db.Statement.ConnPool.(*watchedPool)
	if !ok {
		t.Fatalf("pool is %T, not the watched pool", db.Statement.ConnPool)
	}
	pool, ok := watched.ConnPool.(*replicatedWriterPool)
	if !ok || pool.guard == nil {
		t.Fatalf("writes do not go through the guarded pool: %T", watched.ConnPool)
	}
	return pool
}

// Both pools of a replicated Store are the guarded pool and share one guard,
// so no write of a member can begin anywhere else.
func TestReplicatedStoreWritesOnlyThroughTheGuardedPool(t *testing.T) {
	st := replicatedOnSQLite(t)
	normal, local := guardedPool(t, st.db), guardedPool(t, st.schedulingDB)
	if normal.guard != local.guard || normal.guard != st.writerGuard {
		t.Fatal("the two pools do not share the Store's guard")
	}
	if !normal.queued || local.queued {
		t.Fatalf("queued: normal=%t local=%t", normal.queued, local.queued)
	}
}

// Every way a write can begin on a member carries the admission read: a
// transaction, GORM's own transaction around a create, a statement outside a
// transaction, the Store's exported handle and the scheduling pool. The
// cluster's own writes are exempt, a store without a member key is not
// checked, and the test seam turns the check off.
func TestReplicatedWriterRefusesAMemberThatIsNotAdmitted(t *testing.T) {
	st := replicatedOnSQLite(t)
	key := strings.Repeat("a", 64)
	count := func() int64 {
		var n int64
		if err := st.db.Raw("SELECT count(*) FROM things").Scan(&n).Error; err != nil {
			t.Fatal(err)
		}
		return n
	}
	writes := []struct {
		name string
		run  func() error
	}{
		{"transaction", func() error {
			return st.db.Transaction(func(tx *gorm.DB) error { return tx.Exec("INSERT INTO things (n) VALUES (1)").Error })
		}},
		{"statement outside a transaction", func() error { return st.db.Exec("INSERT INTO things (n) VALUES (1)").Error }},
		{"exported handle", func() error { return st.DB().Exec("INSERT INTO things (n) VALUES (1)").Error }},
		{"GORM create", func() error { return st.db.Table("things").Create(map[string]any{"n": 1}).Error }},
		{"scheduling pool transaction", func() error {
			return st.schedulingDB.Transaction(func(tx *gorm.DB) error { return tx.Exec("INSERT INTO things (n) VALUES (1)").Error })
		}},
		{"scheduling pool statement", func() error { return st.schedulingDB.Exec("INSERT INTO things (n) VALUES (1)").Error }},
	}
	all := func(want error, label string) {
		t.Helper()
		for _, w := range writes {
			before := count()
			err := w.run()
			if want == nil && (err != nil || count() != before+1) {
				t.Fatalf("%s, %s: err=%v rows %d -> %d", label, w.name, err, before, count())
			}
			if want != nil && (!errors.Is(err, want) || !errors.Is(err, ErrBusinessWritesClosed) || count() != before) {
				t.Fatalf("%s, %s: err=%v rows %d -> %d", label, w.name, err, before, count())
			}
		}
	}
	all(nil, "no member key bound")

	if got := st.writerGuard.refusals.Load(); got != 0 {
		t.Fatalf("admitted writes counted %d refusals", got)
	}
	var refused atomic.Int32
	var logged bytes.Buffer
	st.SetLogger(slog.New(slog.NewTextHandler(&logged, nil)))
	st.OnWriterRefused(func() { refused.Add(1) })
	st.writerGuard.key.Store(&key)
	all(ErrClusterAdmissionRejected, "member has no admission")
	// Every refusal is counted; the first, second, fourth and so on are logged.
	if got := st.writerGuard.refusals.Load(); got != uint64(len(writes)) {
		t.Fatalf("counted %d refusals, want %d", got, len(writes))
	}
	wantLines := bits.Len(uint(len(writes)))
	if got := strings.Count(logged.String(), "refused a write of this member"); got != wantLines {
		t.Fatalf("logged %d refusal lines for %d refusals, want %d:\n%s", got, len(writes), wantLines, logged.String())
	}
	if !strings.Contains(logged.String(), "level=WARN") || !strings.Contains(logged.String(), "refused_writes=1") {
		t.Fatalf("refusal line lacks its level or count:\n%s", logged.String())
	}
	deadline := time.Now().Add(10 * time.Second)
	for refused.Load() != int32(len(writes)) && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if got := refused.Load(); got != int32(len(writes)) {
		t.Fatalf("refusal reported %d times, want %d", got, len(writes))
	}
	// The cluster's own write admits the member; it cannot depend on the read.
	if err := st.membershipTransaction(t.Context(), func(tx *gorm.DB) error {
		return tx.Exec("INSERT INTO cluster_admissions (key_fingerprint) VALUES (?)", key).Error
	}); err != nil {
		t.Fatalf("cluster write of a member without admission: %v", err)
	}
	all(nil, "admitted member")
	if err := st.membershipTransaction(t.Context(), func(tx *gorm.DB) error {
		return tx.Exec("UPDATE cluster_admissions SET revoked_at = ? WHERE key_fingerprint = ?", time.Now().UTC(), key).Error
	}); err != nil {
		t.Fatal(err)
	}
	all(ErrClusterAdmissionRejected, "revoked member")
	// The cluster transaction helper itself is a member's write like any
	// other; only the membership pair is exempt.
	if err := st.clusterTransaction(t.Context(), func(tx *gorm.DB) error {
		return tx.Exec("INSERT INTO things (n) VALUES (1)").Error
	}); !errors.Is(err, ErrClusterAdmissionRejected) {
		t.Fatalf("checked cluster transaction of a revoked member: %v", err)
	}
	// A read-only transaction and a plain read are not writes.
	if err := st.db.Raw("SELECT count(*) FROM things").Scan(new(int64)).Error; err != nil {
		t.Fatalf("read of a revoked member: %v", err)
	}
	if err := st.db.Transaction(func(tx *gorm.DB) error { return tx.Raw("SELECT 1").Scan(new(int)).Error }, &sql.TxOptions{ReadOnly: true}); err != nil {
		t.Fatalf("read-only transaction of a revoked member: %v", err)
	}
	// The constructor's own startup work is not checked.
	st.writerGuard.opening.Store(true)
	all(nil, "store still opening")
	st.writerGuard.opening.Store(false)
	all(ErrClusterAdmissionRejected, "store opened")
	if _, ok := st.writerGuard.applies(withoutWriterGuard(context.Background())); ok {
		t.Fatal("an exempt context is still checked")
	}
}

// The check is in the pool, so a new Store method cannot write without it.
// What could go around the pool is a different way to reach the database.
// Each such construct under internal/server is counted here, and a new one
// fails until someone has looked at it and raised the count on purpose.
// Enterprise modules live in another repository and are not scanned: they
// reach the database through Store.DB() and ExtensionTables, which are this
// pool.
func TestStoreHasNoUnreviewedWayAroundTheGuardedPool(t *testing.T) {
	reviewed := map[string]map[string]int{
		// Exempt transactions: membership decisions and grants, and loading an
		// image or an import into an empty database.
		`withoutWriterGuard\(`: {"store/cluster_admission.go": 2, "store/replicated_writer_guard.go": 1, "store/restore_image.go": 1, "store/import_sqlite.go": 1},
		// The writes that decide membership, through the one exempt pair of
		// helpers. Any other write of a member goes through a checked one.
		`\.membership(Write)?Transaction\(`: {"store/cluster_admission.go": 3, "store/cluster_authorizations.go": 3, "store/cluster_material_grant_read.go": 1,
			"store/cluster_membership_binding.go": 2, "store/cluster_replacement_binding.go": 2, "store/cluster_transport_grant.go": 1, "store/cluster_seed.go": 2, "store/restore_image.go": 1},
		// A held connection: a consistent read of the schema for a backup, the
		// read-only discovery of a closed cluster, and the guarded pool's own
		// admission-bounded connection checkout helper (called only by
		// replicatedWriterPool and BeginBoundedWriterTransaction; never
		// bypasses writerGuard).
		`\.Conn\(ctx\)`: {"store/backup_sqlite_schema.go": 1, "store/closed_cluster_discovery_dqlite.go": 1, "cluster/quorum_snapshot.go": 1, "cluster/database_busy.go": 1},
		// GORM's held connection, which is a raw connection of the pool: one
		// helper, used by one read with its preloads.
		`\.Connection\(`:      {"store/stall_watch.go": 1},
		`watchedConnection\(`: {"store/stall_watch.go": 1, "store/node_accelerator_report.go": 1},
		// The raw pool: closing, statistics, and SQLite files opened here
		// (never a member's database).
		`\.DB\(\)\.DB\(\)|[a-z]db\.DB\(\)|\bdb\.DB\(\)|GDB\.DB\(\)`: {"store/database_files.go": 1, "store/database_open.go": 3, "store/migration_snapshot.go": 1, "store/plugin_trust.go": 1},
		// The Store's own raw pools after opening them (its definition and
		// two callers): closing them, and bounding a stopping member's leader
		// waits. Neither runs a statement.
		`rawPools\(`: {"store/database_open.go": 2, "store/replicated_stop_bound.go": 1},
		// The database behind a pool, as (*gorm.DB).DB asks for it: the
		// guarded pool's own, and the stall watch's and the term view's
		// pass-throughs (each asks the pool it wraps, the guarded one on a
		// member). What a caller does with the database is the raw pool
		// entry's business above.
		`GetDBConn\(`: {"store/replicated_writer.go": 1, "store/stall_watch.go": 3, "store/term_context.go": 2},
		// Calls on a pool object: the stall watch's and the term view's
		// pass-throughs (each calls the pool it wraps, the guarded one on a
		// member; the term view with the call's context joined with the
		// term's), and import inside its own transaction.
		`ConnPool\.(ExecContext|QueryContext|QueryRowContext|PrepareContext)\(`: {"store/import_sqlite.go": 1, "store/stall_watch.go": 4, "store/term_context.go": 4},
		// The member key is set in one place.
		`writerGuard\.key\.Store\(`: {"store/zz_ha_dqlite_only.go": 1},
		// Startup work is exempt in the one constructor that does any.
		`\.opening\.Store\(`: {"store/runtime_dqlite.go": 2},
		// A write that returns rows outside a transaction is refused by the
		// pool on a member; none exists.
		"Raw\\(\\s*[\"`]\\s*(INSERT|UPDATE|DELETE|REPLACE)": {},
		// Read-only transactions: reads of a held or raw connection, and the
		// startup classification, whose read-only transaction on the store's
		// pool is a readOnlyTx that refuses every write; and the usage file's
		// read of the ids its rows name, on that file's own reader (never a
		// member's database). And the material pass's snapshot: the rows that
		// name the files a member must hold (images, benchmark runs and
		// points, models, catalog package references, batch file digests,
		// admitted manifest pointers and holder rows), read in one
		// transaction so the wanted list and the cleanup it drives come from
		// one state and a file is never named by one read and missed by the
		// next. Every call in it is a SELECT; on a member it is a readOnlyTx,
		// which refuses every write, so it takes no writer and leaves the
		// check of writes as it is. And the session lookup behind a
		// management sign-in, a pure read on a readOnlyTx, so a route that
		// checks its sign-in again stays a read route (ADR 0147 decision 3 B).
		// And two more pure reads for the same reason: MFAChallengeAccount
		// (a Find on the tenant's MFA challenges and a First on its users),
		// so a sign-in's second step refuses before any work, and
		// SharingDeployments (a SELECT of the sharing deployments' versions
		// and a Find of their rows), so a read route that plans from it stays
		// one. And the remaining read-pool snapshots, which run on the
		// read-only replicated pool (replicatedWriterPool{readOnly: true},
		// where BeginTx requires ReadOnly: true and every statement runs in
		// readOnlyTx): LoadPushedState (Find on pstate tables), NodeFleetWork
		// and busyNodes (SELECT node/instance work and recovery versions),
		// SharingInstancesKept (SELECT sharing instance versions and rows),
		// UserPage (Count + Find on tenant users), ExtensionTables.Read (read
		// snapshot on the read pool, where readOnlyTx refuses any write), and
		// withCards (preload read of nodes and cards on the read pool). And
		// a page of the audit chain (readAuditPage): the oldest row, its
		// anchor and the rows, all Finds on the read pool, of one moment, so
		// that a prune comes before the whole page or after it.
		`sql\.TxOptions\{ReadOnly: true\}`: {
			"store/session.go": 1, "store/account_mfa_challenge.go": 1, "store/yield_policy.go": 1,
			"store/pushed_state.go": 1, "store/node_work.go": 2, "store/kept_instances.go": 1,
			"store/user_identities.go": 1, "store/extension_tables.go": 1, "store/node_accelerator_report.go": 1,
			"uxstore/named_ids.go": 1, "store/closed_cluster_discovery_dqlite.go": 1, "store/uninstall_inventory.go": 1,
			"store/backup_sqlite_schema.go": 1, "cluster/quorum_snapshot.go": 1, "store/legacy_joined_runtime_dqlite.go": 1,
			"store/material_read_tx_dqlite.go": 1, "store/audit_verify.go": 1,
		},
		// Every Store on a cluster's database. Those bound to the member's key
		// are checked: the runtime, a joined member, the legacy joined runtime
		// and the join's authorization refresher. The others are offline tools
		// on a database that is out of service (import, restore, address
		// activation), the upgrade session, which acts for the operator, and a
		// backup's read of its own database image: a closed file opened
		// read-only and immutable, never a member's database (GWKS-750).
		`OpenReplicated\(`: {"store/replicated.go": 1, "store/runtime_dqlite.go": 2, "store/cluster_join_store_dqlite.go": 2, "store/legacy_joined_runtime_dqlite.go": 1,
			"store/import_runtime_dqlite.go": 1, "store/cluster_upgrade_session_dqlite.go": 1, "app/cluster_restore_linux.go": 2, "app/address_activation_linux.go": 2,
			"store/restore_image.go": 1},
	}
	found := map[string]map[string]int{}
	matchers := map[string]*regexp.Regexp{}
	for pattern := range reviewed {
		matchers[pattern] = regexp.MustCompile(pattern)
	}
	err := filepath.WalkDir("..", func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		name := filepath.ToSlash(strings.TrimPrefix(path, "../"))
		for pattern, match := range matchers {
			var n int
			for _, line := range strings.Split(string(raw), "\n") {
				if code, _, _ := strings.Cut(line, "//"); match.MatchString(code) {
					n++
				}
			}
			if n > 0 {
				if found[pattern] == nil {
					found[pattern] = map[string]int{}
				}
				found[pattern][name] = n
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for pattern, files := range reviewed {
		for name, n := range found[pattern] {
			if files[name] != n {
				t.Errorf("%s: %d use(s) of %s, reviewed %d: a write that goes around the guarded pool is not checked for the member's admission", name, n, pattern, files[name])
			}
		}
		for name, n := range files {
			if found[pattern][name] != n {
				t.Errorf("%s: reviewed %d use(s) of %s, found %d: lower the count", name, n, pattern, found[pattern][name])
			}
		}
	}
}

// commitOnOtherPoolWaits runs inside an open scheduling-pool transaction: it
// starts a write on the normal pool and reports whether that write had to
// wait for the transaction. If it committed instead, the transaction did not
// own the writer, and a write after a read in it fails for good. The returned
// channel yields the other write's result once the transaction has ended.
func commitOnOtherPoolWaits(st *Store) (waited bool, result <-chan error) {
	other := make(chan error, 1)
	go func() { other <- st.db.Exec("INSERT INTO things (n) VALUES (7)").Error }()
	select {
	case err := <-other:
		other <- err
		return false, other
	case <-time.After(300 * time.Millisecond):
		return true, other
	}
}

// A decision on the scheduling pool must survive a commit on the other pool.
// The scheduling pool begins without the writer. If the admission read came
// before the writer was taken it would pin a snapshot, and a heartbeat
// committing before the transaction's write would fail that write for good
// ("database is locked (517)", which is what this test shows with the
// writer acquisition removed). The pool takes the writer at the begin, so
// the other commit waits, also for a transaction that reads before it writes
// (recording a notified instance, establishing the drained maintenance
// point; neither is retried).
func TestSchedulingPoolWriteSurvivesCommitsOnTheOtherPool(t *testing.T) {
	for _, readFirst := range []bool{false, true} {
		st := replicatedOnSQLite(t)
		key := strings.Repeat("a", 64)
		if err := st.db.Exec("INSERT INTO cluster_admissions (key_fingerprint) VALUES (?)", key).Error; err != nil {
			t.Fatal(err)
		}
		st.writerGuard.key.Store(&key)
		var waited bool
		var other <-chan error
		err := st.schedulingDB.Transaction(func(tx *gorm.DB) error {
			if readFirst {
				if err := tx.Raw("SELECT count(*) FROM things").Scan(new(int64)).Error; err != nil {
					return err
				}
			}
			waited, other = commitOnOtherPoolWaits(st)
			return tx.Exec("INSERT INTO things (n) VALUES (8)").Error
		})
		if err != nil || !waited {
			t.Fatalf("read first=%t: the other pool waited=%t, scheduling write: %v", readFirst, waited, err)
		}
		if err := <-other; err != nil {
			t.Fatalf("read first=%t: the waiting write on the other pool: %v", readFirst, err)
		}
	}
}

// A statement of the check that fails says nothing about the member: the
// error comes back as it is, not as a refusal, and nothing is reported.
func TestWriterGuardFailureIsNotARefusal(t *testing.T) {
	st := replicatedOnSQLite(t)
	key := strings.Repeat("a", 64)
	if err := st.db.Exec("INSERT INTO cluster_admissions (key_fingerprint) VALUES (?)", key).Error; err != nil {
		t.Fatal(err)
	}
	var refused atomic.Int32
	st.OnWriterRefused(func() { refused.Add(1) })
	st.writerGuard.key.Store(&key)
	write := func(ctx context.Context, db *gorm.DB) error {
		return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error { return tx.Exec("INSERT INTO things (n) VALUES (1)").Error })
	}
	notRefused := func(name string, err error) {
		t.Helper()
		if err == nil || errors.Is(err, ErrBusinessWritesClosed) || errors.Is(err, ErrClusterAdmissionRejected) {
			t.Fatalf("%s: err=%v, want the failure itself", name, err)
		}
	}
	// The writer is held elsewhere for longer than the caller waits.
	hold, err := st.db.Statement.ConnPool.(*watchedPool).ConnPool.(*replicatedWriterPool).DB.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := hold.Exec("INSERT INTO things (n) VALUES (0)"); err != nil {
		t.Fatal(err)
	}
	busy, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	notRefused("writer busy", write(busy, st.schedulingDB))
	cancel()
	if err := hold.Rollback(); err != nil {
		t.Fatal(err)
	}
	// The caller's context ends before the check.
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	notRefused("context ended", write(ended, st.db))
	// The admission cannot be read at all.
	if err := st.membershipTransaction(t.Context(), func(tx *gorm.DB) error {
		return tx.Exec("ALTER TABLE cluster_admissions RENAME TO moved").Error
	}); err != nil {
		t.Fatal(err)
	}
	notRefused("admission unreadable", write(t.Context(), st.db))
	notRefused("admission unreadable, statement outside a transaction", st.db.Exec("INSERT INTO things (n) VALUES (1)").Error)
	time.Sleep(50 * time.Millisecond)
	if refused.Load() != 0 {
		t.Fatalf("a failed check was reported as a refusal %d times", refused.Load())
	}
}

// What decides whether a statement reads: its verb, not a word in a comment,
// a literal or a subquery. An unknown shape counts as a write.
func TestStatementVerb(t *testing.T) {
	for _, tc := range []struct {
		query string
		verb  string
		read  bool
	}{
		{"SELECT 1", "SELECT", true},
		{"  select * from t where n = 'UPDATE x'", "SELECT", true},
		{"-- note\nSELECT 1", "SELECT", true},
		{"SELECT/**/1", "SELECT", true},
		{"SELECT--x\n1", "SELECT", true},
		{"SELECT 1;", "SELECT", true},
		{"SELECT 1; -- done\n", "SELECT", true},
		{"SELECT ';' AS s", "SELECT", true},
		{"SELECT 1; DELETE FROM t", "SELECT", false},
		{"SAVEPOINT a; INSERT INTO t (n) VALUES (1)", "SAVEPOINT", false},
		{"PRAGMA foreign_keys = OFF", "PRAGMA", false},
		{"PRAGMA foreign_keys=OFF", "PRAGMA", false},
		{"PRAGMA user_version(5)", "PRAGMA", false},
		{"PRAGMA wal_checkpoint(TRUNCATE)", "PRAGMA", false},
		{"PRAGMA user_version", "PRAGMA", true},
		{"PRAGMA integrity_check", "PRAGMA", true},
		{"PRAGMA table_info(\"nodes\")", "PRAGMA", true},
		{"pragma index_list(nodes)", "PRAGMA", true},
		{"PRAGMA main.table_info(nodes)", "PRAGMA", false},
		{"PRAGMA optimize(0x10002)", "PRAGMA", false},
		{"/* UPDATE */ SELECT 1", "SELECT", true},
		{"-- note\nUPDATE t SET n = 1 RETURNING id", "UPDATE", false},
		{"/* SELECT */ DELETE FROM t RETURNING id", "DELETE", false},
		{"(SELECT 1)", "SELECT", true},
		{"VALUES (1)", "VALUES", true},
		{"WITH a AS (SELECT 'UPDATE ' AS s) SELECT s FROM a", "SELECT", true},
		{"WITH RECURSIVE a(n) AS (VALUES (1) UNION ALL SELECT n + 1 FROM a) SELECT n FROM a", "SELECT", true},
		{"WITH a AS (SELECT 1) INSERT INTO t SELECT * FROM a RETURNING id", "INSERT", false},
		{"with a as materialized (select 1), b as (select 2) update t set n = 1 returning id", "UPDATE", false},
		{"INSERT INTO t (n) VALUES (1) RETURNING id", "INSERT", false},
		{"REPLACE INTO t (n) VALUES (1)", "REPLACE", false},
		{"SAVEPOINT sp1", "SAVEPOINT", false},
		{"VACUUM INTO 'x'", "VACUUM", false},
		{"/* unterminated SELECT 1", "", false},
		{"", "", false},
	} {
		if got := statementVerb(tc.query); got != tc.verb || readStatement(tc.query) != tc.read {
			t.Errorf("%q: verb %q read %t, want %q %t", tc.query, got, readStatement(tc.query), tc.verb, tc.read)
		}
	}
	for _, query := range []string{"SAVEPOINT a", "RELEASE SAVEPOINT a", "ROLLBACK TO SAVEPOINT a"} {
		if !savepointStatement(query) {
			t.Errorf("%q is not taken for a savepoint statement", query)
		}
	}
	for _, query := range []string{"UPDATE t SET n = 1", "SAVEPOINT a; INSERT INTO t (n) VALUES (1)", "RELEASE a; DELETE FROM t"} {
		if savepointStatement(query) {
			t.Errorf("%q is taken for a savepoint statement", query)
		}
	}
}

// Statements that would write without the read are refused on a member; a
// read never is, and the same write inside a transaction runs, checked.
func TestMemberWriteOutsideAWriteTransactionIsRefused(t *testing.T) {
	st := replicatedOnSQLite(t)
	key := strings.Repeat("a", 64)
	if err := st.db.Exec("INSERT INTO cluster_admissions (key_fingerprint) VALUES (?)", key).Error; err != nil {
		t.Fatal(err)
	}
	st.writerGuard.key.Store(&key)
	if err := st.db.Raw("INSERT INTO things (n) VALUES (9) RETURNING id").Scan(new(int)).Error; !errors.Is(err, errWriteNeedsTransaction) {
		t.Fatalf("a write returning rows outside a transaction: %v", err)
	}
	if err := st.db.Raw("-- hidden\nINSERT INTO things (n) VALUES (9) RETURNING id").Scan(new(int)).Error; !errors.Is(err, errWriteNeedsTransaction) {
		t.Fatalf("a write behind a comment outside a transaction: %v", err)
	}
	if err := st.db.Raw("UPDATE things SET n = 1 RETURNING id").Row().Scan(new(int)); err == nil {
		t.Fatal("a single-row write outside a transaction ran")
	}
	if err := st.db.Raw("WITH a AS (SELECT 'UPDATE ' AS s) SELECT count(*) FROM a").Scan(new(int)).Error; err != nil {
		t.Fatalf("a read that mentions a write in a literal was refused: %v", err)
	}
	readOnly := &sql.TxOptions{ReadOnly: true}
	if err := st.db.Transaction(func(tx *gorm.DB) error { return tx.Exec("INSERT INTO things (n) VALUES (10)").Error }, readOnly); !errors.Is(err, errWriteNeedsTransaction) {
		t.Fatalf("a write in a read-only transaction: %v", err)
	}
	if err := st.db.Transaction(func(tx *gorm.DB) error {
		return tx.Raw("DELETE FROM things RETURNING id").Scan(new(int)).Error
	}, readOnly); !errors.Is(err, errWriteNeedsTransaction) {
		t.Fatalf("a write returning rows in a read-only transaction: %v", err)
	}
	var n int64
	if err := st.db.Raw("SELECT count(*) FROM things").Scan(&n).Error; err != nil || n != 0 {
		t.Fatalf("a refused statement changed rows: n=%d err=%v", n, err)
	}
	if err := st.db.Transaction(func(tx *gorm.DB) error {
		return tx.Raw("INSERT INTO things (n) VALUES (9) RETURNING id").Scan(new(int)).Error
	}); err != nil {
		t.Fatalf("a write returning rows inside a transaction: %v", err)
	}
	// Revoked: the same write inside a transaction is refused by the check.
	if err := st.membershipTransaction(t.Context(), func(tx *gorm.DB) error {
		return tx.Exec("UPDATE cluster_admissions SET revoked_at = ?", time.Now().UTC()).Error
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.db.Transaction(func(tx *gorm.DB) error {
		return tx.Raw("INSERT INTO things (n) VALUES (9) RETURNING id").Scan(new(int)).Error
	}); !errors.Is(err, ErrClusterAdmissionRejected) {
		t.Fatalf("a revoked member's write returning rows inside a transaction: %v", err)
	}
}

// Whether a transaction is checked is fixed when it begins: a statement
// inside it that carries the exemption cannot switch the check off for
// itself or for the statements after it. Both pools of this stand-in are
// checked at their begin; the last part drives a transaction that is checked
// at its first write, as the ordinary pool's is on the real database.
func TestExemptStatementInsideACheckedTransactionIsStillChecked(t *testing.T) {
	st := replicatedOnSQLite(t)
	key := strings.Repeat("a", 64)
	st.writerGuard.key.Store(&key) // no admission row: not admitted
	count := func() (n int64) {
		if err := st.db.Raw("SELECT count(*) FROM things").Scan(&n).Error; err != nil {
			t.Fatal(err)
		}
		return n
	}
	for name, db := range map[string]*gorm.DB{"normal pool": st.db, "scheduling pool": st.schedulingDB} {
		err := db.Transaction(func(tx *gorm.DB) error {
			if err := tx.WithContext(withoutWriterGuard(t.Context())).Exec("INSERT INTO things (n) VALUES (1)").Error; err != nil {
				return err
			}
			return tx.Exec("INSERT INTO things (n) VALUES (2)").Error
		})
		if !errors.Is(err, ErrClusterAdmissionRejected) || count() != 0 {
			t.Fatalf("%s: err=%v rows=%d, want a refusal and no row", name, err, count())
		}
	}
	// Checked at the first write: that write carries the exemption.
	raw, err := st.db.Statement.ConnPool.(*watchedPool).ConnPool.(*replicatedWriterPool).DB.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	lazy := &guardedTx{Tx: raw, guard: st.writerGuard, key: key, ownsWriter: true}
	_, first := lazy.ExecContext(withoutWriterGuard(t.Context()), "INSERT INTO things (n) VALUES (1)")
	_, second := lazy.ExecContext(t.Context(), "INSERT INTO things (n) VALUES (2)")
	if !errors.Is(first, ErrClusterAdmissionRejected) || !errors.Is(second, ErrClusterAdmissionRejected) {
		t.Fatalf("first write (exempt context): %v; second write: %v; want both refused", first, second)
	}
	if err := raw.Rollback(); err != nil {
		t.Fatal(err)
	}
	if count() != 0 {
		t.Fatalf("a member that is not admitted wrote %d rows", count())
	}
	// The exemption does work where it belongs: on the transaction's begin.
	if err := st.db.WithContext(withoutWriterGuard(t.Context())).Transaction(func(tx *gorm.DB) error {
		return tx.Exec("INSERT INTO things (n) VALUES (3)").Error
	}); err != nil || count() != 1 {
		t.Fatalf("exempt transaction: err=%v rows=%d", err, count())
	}
}
