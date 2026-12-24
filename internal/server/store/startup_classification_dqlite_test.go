//go:build linux && dqlite

package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	dqlitedriver "github.com/canonical/go-dqlite/v3/driver"
	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/bus"
)

// classificationFixture is a single-member replicated database that a seed
// member with key and address qualifies against: what OpenClassifiedStore
// reads at startup, without the transport identity files around it.
type classificationFixture struct {
	st       *Store
	expected ClusterIdentity
	key      string
	address  string
	raftDir  string
}

func newClassificationFixture(t *testing.T) classificationFixture {
	t.Helper()
	ctx := dqliteTestContext(t)
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "gpuworks.db")
	st, err := OpenRuntimeWith(ctx, path, bus.New(), OpenOptions{Backend: ReplicatedBackend()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	expected, err := st.ClusterIdentity(ctx)
	if errors.Is(err, ErrClusterNotInitialized) {
		expected = ClusterIdentity{ID: 1, ClusterID: strings.Repeat("d", 32), CAFingerprint: strings.Repeat("e", 64), Protocol: ClusterProtocolVersion}
		err = st.db.Create(&expected).Error
	}
	if err != nil {
		t.Fatal(err)
	}
	f := classificationFixture{st: st, expected: expected, key: strings.Repeat("a", 64), address: "192.0.2.1:9001", raftDir: path + ".dqlite"}
	if err := st.db.Exec(`INSERT INTO cluster_admissions (key_fingerprint, invitation_hash, address, enrollment_origin, admitted_at, material_grant_sequence)
		VALUES (?, '', ?, '', ?, 0)`, f.key, f.address, time.Now().UTC()).Error; err != nil {
		t.Fatal(err)
	}
	return f
}

func (f classificationFixture) observe(ctx context.Context, db *gorm.DB) (bool, error) {
	return observeEstablishedRuntimeSnapshot(ctx, db, f.expected, f.key, f.address, f.raftDir)
}

// holdWriter takes the database's one writer on the local scheduling pool,
// which has no writer admission, as another member's or pool's open write
// transaction does. release ends it.
func holdWriter(t *testing.T, st *Store) (release func()) {
	t.Helper()
	held, done := make(chan error, 1), make(chan struct{})
	go func() {
		held <- st.schedulingDB.Transaction(func(tx *gorm.DB) error {
			if err := tx.Exec(`UPDATE cluster_admissions SET material_grant_sequence = material_grant_sequence + 1`).Error; err != nil {
				return err
			}
			held <- nil
			<-done
			return nil
		})
	}()
	if err := <-held; err != nil {
		t.Fatalf("hold the writer: %v", err)
	}
	var once sync.Once
	release = func() {
		once.Do(func() {
			close(done)
			if err := <-held; err != nil {
				t.Errorf("held write transaction: %v", err)
			}
		})
	}
	t.Cleanup(release)
	return release
}

// A member that starts while another connection holds the database's writer
// (a recovering member's catch-up, a staggered peer's startup write) still
// classifies: the classification only reads, so it neither waits for the
// writer nor fails with the writer's busy answer.
func TestNativeStartupClassificationReadsPastAHeldWriter(t *testing.T) {
	f := newClassificationFixture(t)
	release := holdWriter(t, f.st)
	defer release()
	ctx, cancel := context.WithTimeout(dqliteTestContext(t), 30*time.Second)
	defer cancel()
	started := time.Now()
	legacy, err := f.observe(ctx, f.st.db)
	if err != nil || legacy {
		t.Fatalf("classification with the writer held = legacy %t, %v; want the current schema", legacy, err)
	}
	if took := time.Since(started); took > 10*time.Second {
		t.Fatalf("classification waited %s for the held writer", took)
	}
}

// beginFailures fails the first begins of a pool with the given errors and
// records the options of every begin. With read set, a begun transaction's
// reads are first offered to read, with the transaction's number from 1 and
// the query; an error it returns is the read's.
type beginFailures struct {
	gorm.ConnPool
	mu       sync.Mutex
	fail     []error
	repeat   error
	begins   int
	readOnly []bool
	read     func(begin int, query string) error
	// production counts transactions whose reads went through the pool's
	// own read-only transaction (readOnlyTx, inside stopClassifiedTx).
	production int
}

// readFailingTx is a begun transaction whose reads are offered to fail
// first. It completes as the transaction it wraps.
type readFailingTx struct {
	gorm.ConnPool
	fail func(query string) error
}

func (t *readFailingTx) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if err := t.fail(query); err != nil {
		return nil, err
	}
	return t.ConnPool.QueryContext(ctx, query, args...)
}

func (t *readFailingTx) Commit() error   { return t.ConnPool.(gorm.TxCommitter).Commit() }
func (t *readFailingTx) Rollback() error { return t.ConnPool.(gorm.TxCommitter).Rollback() }

func (p *beginFailures) BeginTx(ctx context.Context, options *sql.TxOptions) (gorm.ConnPool, error) {
	p.mu.Lock()
	p.begins++
	p.readOnly = append(p.readOnly, options != nil && options.ReadOnly)
	var err error
	if len(p.fail) > 0 {
		err, p.fail = p.fail[0], p.fail[1:]
	} else if p.repeat != nil {
		err = p.repeat
	}
	p.mu.Unlock()
	if err != nil {
		return nil, err
	}
	tx, err := p.ConnPool.(gorm.ConnPoolBeginner).BeginTx(ctx, options)
	if err != nil || p.read == nil {
		return tx, err
	}
	p.mu.Lock()
	begin := p.begins
	if watched, ok := tx.(*watchedTx); ok {
		// The replicated pool hands its transactions out in the wrapper a
		// stopping member classifies their commit through; the read-only
		// transaction is the one it wraps.
		begun := watched.watchedPool.ConnPool
		if classified, ok := begun.(*stopClassifiedTx); ok {
			begun = classified.stopBoundTxPool
		}
		if _, ok := begun.(readOnlyTx); ok {
			p.production++
		}
	}
	p.mu.Unlock()
	return &readFailingTx{ConnPool: tx, fail: func(query string) error { return p.read(begin, query) }}, nil
}

func (p *beginFailures) attempts() (int, []bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.begins, append([]bool(nil), p.readOnly...)
}

func withBeginFailures(db *gorm.DB, pool *beginFailures) *gorm.DB {
	pool.ConnPool = db.Statement.ConnPool
	injected := db.Session(&gorm.Session{})
	injected.Statement.ConnPool = pool
	return injected
}

// The native answers a begin gets while a second member recovers or the
// members start staggered: the database's busy answers (SQLITE_BUSY and its
// recovery and snapshot variants) and SQLITE_INTERRUPT. None of them ran the
// classification.
func transientBeginAnswers() []error {
	return []error{
		dqlitedriver.Error{Code: dqlitedriver.ErrBusyRecovery, Message: "database is locked"},
		dqlitedriver.Error{Code: 9, Message: "interrupted"},
		dqlitedriver.Error{Code: dqlitedriver.ErrBusy, Message: "database is locked"},
		dqlitedriver.Error{Code: dqlitedriver.ErrBusySnapshot, Message: "database is locked"},
	}
}

// A begin that the database answers busy or interrupted ran nothing, so the
// classification begins again and succeeds once the database answers; every
// attempt is a read-only transaction.
func TestNativeStartupClassificationRetriesATransientBegin(t *testing.T) {
	f := newClassificationFixture(t)
	pool := &beginFailures{fail: transientBeginAnswers()}
	ctx, cancel := context.WithTimeout(dqliteTestContext(t), 30*time.Second)
	defer cancel()
	legacy, err := f.observe(ctx, withBeginFailures(f.st.db, pool))
	if err != nil || legacy {
		t.Fatalf("classification after transient begins = legacy %t, %v; want the current schema", legacy, err)
	}
	begins, readOnly := pool.attempts()
	if begins != len(transientBeginAnswers())+1 {
		t.Fatalf("began %d times, want %d", begins, len(transientBeginAnswers())+1)
	}
	for i, ro := range readOnly {
		if !ro {
			t.Fatalf("begin %d was not read-only", i+1)
		}
	}
}

// A transient answer that never ends is bounded by the caller's context: the
// classification returns the native cause together with the deadline.
func TestNativeStartupClassificationTransientBeginIsBoundedByContext(t *testing.T) {
	f := newClassificationFixture(t)
	busy := dqlitedriver.Error{Code: dqlitedriver.ErrBusyRecovery, Message: "database is locked"}
	pool := &beginFailures{repeat: busy}
	ctx, cancel := context.WithTimeout(dqliteTestContext(t), 500*time.Millisecond)
	defer cancel()
	_, err := f.observe(ctx, withBeginFailures(f.st.db, pool))
	var native dqlitedriver.Error
	if !errors.Is(err, context.DeadlineExceeded) || !errors.As(err, &native) || native.Code != dqlitedriver.ErrBusyRecovery {
		t.Fatalf("classification under a lasting busy answer = %v; want the busy answer and the deadline", err)
	}
	if begins, _ := pool.attempts(); begins < 2 {
		t.Fatalf("began %d times before the deadline; want repeated attempts", begins)
	}
}

// Real failures stay fatal at once: a corrupt or unreadable database, and a
// failure the classifier does not know, are not waited out.
func TestNativeStartupClassificationRealBeginFailureIsFatal(t *testing.T) {
	for _, failure := range []error{
		dqlitedriver.Error{Code: 11, Message: "database disk image is malformed"},
		dqlitedriver.Error{Code: 26, Message: "file is not a database"},
		dqlitedriver.Error{Code: 10, Message: "disk I/O error"},
		errors.New("something else"),
	} {
		f := newClassificationFixture(t)
		pool := &beginFailures{repeat: failure}
		ctx, cancel := context.WithTimeout(dqliteTestContext(t), 30*time.Second)
		_, err := f.observe(ctx, withBeginFailures(f.st.db, pool))
		cancel()
		if !errors.Is(err, failure) || errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("classification under %v = %v; want that failure at once", failure, err)
		}
		if begins, _ := pool.attempts(); begins != 1 {
			t.Fatalf("under %v began %d times; want one", failure, begins)
		}
	}
}

// A busy or interrupted answer arrives just as well on the snapshot's first
// read, since its begin is deferred; there it comes back inside the schema
// check's ErrSchemaIncompatible. That read was not observed: the snapshot is
// read again and qualifies.
func TestNativeStartupClassificationRetriesATransientSnapshotRead(t *testing.T) {
	f := newClassificationFixture(t)
	answers := []error{
		dqlitedriver.Error{Code: dqlitedriver.ErrBusyRecovery, Message: "database is locked"},
		dqlitedriver.Error{Code: 9, Message: "interrupted"},
	}
	pool := &beginFailures{read: func(begin int, query string) error {
		if begin <= len(answers) && strings.Contains(query, "schema_migrations") {
			return answers[begin-1]
		}
		return nil
	}}
	ctx, cancel := context.WithTimeout(dqliteTestContext(t), 30*time.Second)
	defer cancel()
	legacy, err := f.observe(ctx, withBeginFailures(f.st.db, pool))
	if err != nil || legacy {
		t.Fatalf("classification after transient reads = legacy %t, %v; want the current schema", legacy, err)
	}
	if begins, _ := pool.attempts(); begins != len(answers)+1 {
		t.Fatalf("began %d times, want %d", begins, len(answers)+1)
	}
	if pool.production != len(answers)+1 {
		t.Fatalf("%d of the transactions read through the pool's read-only transaction, want all %d", pool.production, len(answers)+1)
	}
}

// A schema check that fails on something other than the database's answer
// is a finding at once, though it comes back as the same wrapped
// ErrSchemaIncompatible.
func TestNativeStartupClassificationFailedSnapshotReadIsFatal(t *testing.T) {
	f := newClassificationFixture(t)
	unreadable := errors.New("no such column: name")
	pool := &beginFailures{read: func(_ int, query string) error {
		if strings.Contains(query, "schema_migrations") {
			return unreadable
		}
		return nil
	}}
	ctx, cancel := context.WithTimeout(dqliteTestContext(t), 30*time.Second)
	defer cancel()
	_, err := f.observe(ctx, withBeginFailures(f.st.db, pool))
	if !errors.Is(err, ErrSchemaIncompatible) || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("classification with an unreadable schema = %v; want ErrSchemaIncompatible at once", err)
	}
	if begins, _ := pool.attempts(); begins != 1 {
		t.Fatalf("began %d times; want one", begins)
	}
}

// A schema behind this executable (a rolling upgrade, a staggered start) is
// read three times: the legacy check, the current check, then the pending
// migrations. A transient answer on that last read leaves the schema
// unobserved; it is read again and found pending, not incompatible.
func TestNativeStartupClassificationRetriesATransientPendingRead(t *testing.T) {
	f := newClassificationFixture(t)
	head := plainMigrations[len(plainMigrations)-1]
	if err := f.st.db.Exec(`DELETE FROM schema_migrations WHERE version = ?`, head.Version).Error; err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(dqliteTestContext(t), 30*time.Second)
	defer cancel()
	// Which of the transaction's schema reads is the pending one: the last.
	var seen []int
	record := &beginFailures{read: func(_ int, query string) error {
		if strings.Contains(query, "schema_migrations") {
			seen = append(seen, 1)
		}
		return nil
	}}
	if _, err := f.observe(ctx, withBeginFailures(f.st.db, record)); !errors.Is(err, ErrSchemaUpgradePending) {
		t.Fatalf("a schema one migration behind = %v; want ErrSchemaUpgradePending", err)
	}
	last := len(seen)
	if last < 2 {
		t.Fatalf("the classification read the migration markers %d times; want the legacy, current and pending reads", last)
	}
	n := 0
	pool := &beginFailures{read: func(begin int, query string) error {
		if begin == 1 && strings.Contains(query, "schema_migrations") {
			if n++; n == last {
				return dqlitedriver.Error{Code: dqlitedriver.ErrBusy, Message: "database is locked"}
			}
		}
		return nil
	}}
	if _, err := f.observe(ctx, withBeginFailures(f.st.db, pool)); !errors.Is(err, ErrSchemaUpgradePending) || errors.Is(err, ErrSchemaIncompatible) {
		t.Fatalf("a schema behind with a busy pending read = %v; want ErrSchemaUpgradePending after a retry", err)
	}
	if begins, _ := pool.attempts(); begins != 2 {
		t.Fatalf("began %d times, want 2", begins)
	}
}
