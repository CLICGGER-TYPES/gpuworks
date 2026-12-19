//go:build linux && dqlite

package cluster

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/canonical/go-dqlite/v3/client"
	dqlitedriver "github.com/canonical/go-dqlite/v3/driver"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/rpccontext"
)

func shortenBeginReplyLimit(t *testing.T, limit time.Duration) {
	t.Helper()
	previous := beginReplyLimit
	beginReplyLimit = func() time.Duration { return limit }
	t.Cleanup(func() { beginReplyLimit = previous })
}

func assertDatabaseBusy(t *testing.T, err error, minWait time.Duration) {
	t.Helper()
	var product *messages.ProductError
	if !errors.As(err, &product) || product.Code() != messages.ErrorClusterDatabaseBusy {
		t.Fatalf("err = %v, want %s", err, messages.ErrorClusterDatabaseBusy)
	}
	if errors.Is(err, driver.ErrBadConn) {
		t.Fatalf("database busy error wrapped driver.ErrBadConn, which would cause database/sql to replay BEGIN: %v", err)
	}
	if waited, _ := product.Params()["waited_ms"].(int64); waited < minWait.Milliseconds() {
		t.Fatalf("waited_ms = %v, want >= %d", product.Params()["waited_ms"], minWait.Milliseconds())
	}
}

// A single BEGIN IMMEDIATE that stalls waiting on the helper fails fast at
// beginReplyLimit (even with no caller deadline, e.g. a background worker),
// closes the wedged connection without database/sql replaying BEGIN, and
// releases writer admission so queued writers proceed right away (GWKS-1029).
func TestNativeStalledBeginFailsFastAndReleasesWriterQueue(t *testing.T) {
	requireDatabaseHelper(t)
	const limit = 300 * time.Millisecond
	shortenBeginReplyLimit(t, limit)

	db := contentionDatabase(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	h := &completionReplyHold{entered: make(chan struct{}), release: make(chan struct{})}
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(h.release) }) }
	defer release()

	seeds := client.NewInmemNodeStore()
	if err := seeds.Set(ctx, []client.NodeInfo{{ID: db.ID, Address: db.Address}}); err != nil {
		t.Fatal(err)
	}
	native, err := dqlitedriver.New(seeds, dqlitedriver.WithDialFunc(h.dial))
	if err != nil {
		t.Fatal(err)
	}
	connector, err := native.OpenConnector("contention.db")
	if err != nil {
		t.Fatal(err)
	}
	// Share the live pool's writer admission channel to verify a queued waiter
	// on db.SQL is unblocked as soon as the stalled BEGIN times out.
	owner := &transactionSQLConnector{Connector: connector, writer: db.SQL.Driver().(*transactionSQLConnector).writer}
	pool := sql.OpenDB(owner)
	defer func() { release(); _ = pool.Close() }()

	// Warm one connection so Connect/OPEN completes before we arm the hold on BEGIN.
	if err := pool.PingContext(ctx); err != nil {
		t.Fatal(err)
	}

	h.armed.Store(true)
	started := time.Now()
	stalledDone := make(chan error, 1)
	go func() {
		// No deadline on caller context: beginReplyLimit must still bound BEGIN.
		_, err := BeginWriterTransaction(context.Background(), pool, nil)
		stalledDone <- err
	}()

	select {
	case <-h.entered:
	case <-ctx.Done():
		t.Fatal("BEGIN IMMEDIATE did not reach wire hold", ctx.Err())
	}

	// Queue a second writer behind the stalled BEGIN on the same admission.
	queuedDone := make(chan error, 1)
	go func() {
		tx, err := BeginWriterTransaction(ctx, db.SQL, nil)
		if err != nil {
			queuedDone <- err
			return
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO contention (id) VALUES (401)"); err != nil {
			_ = tx.Rollback()
			queuedDone <- err
			return
		}
		queuedDone <- tx.Commit()
	}()

	var stalledErr error
	select {
	case stalledErr = <-stalledDone:
	case <-time.After(2 * time.Second):
		release()
		t.Fatal("stalled BEGIN IMMEDIATE exceeded beginReplyLimit")
	}
	elapsed := time.Since(started)
	release()

	assertDatabaseBusy(t, stalledErr, limit-50*time.Millisecond)
	if elapsed > 2*time.Second {
		t.Fatalf("stalled BEGIN returned after %s, want near %s", elapsed, limit)
	}
	if got := h.count("BEGIN IMMEDIATE"); got != 1 {
		t.Fatalf("BEGIN IMMEDIATE sent %d times, want 1 (must not replay on timeout)", got)
	}

	select {
	case err := <-queuedDone:
		if err != nil {
			t.Fatalf("queued writer failed after stalled BEGIN timed out: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("queued writer remained blocked after stalled BEGIN timed out")
	}
	assertContentionRows(t, db.SQL, 1)
}

// Request pre-work waits in the writer admission queue and in leader Connect
// fail fast at the request's AdmissionWait budget W with CLUSTER_DATABASE_BUSY
// without consuming a SQL connection (ADR 0147 decision 4).
func TestNativeAdmissionWaitBoundsWriterQueueAndConnect(t *testing.T) {
	requireDatabaseHelper(t)

	t.Run("writer_queue", func(t *testing.T) {
		db := contentionDatabase(t)
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()

		holder, err := BeginWriterTransaction(ctx, db.SQL, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer holder.Rollback()

		before := db.SQL.Stats()
		waitCtx := rpccontext.WithAdmissionWait(ctx, 250*time.Millisecond)
		started := time.Now()
		_, err = BeginWriterTransaction(waitCtx, db.SQL, nil)
		elapsed := time.Since(started)
		after := db.SQL.Stats()

		assertDatabaseBusy(t, err, 200*time.Millisecond)
		if elapsed > 2*time.Second {
			t.Fatalf("writer queue wait lasted %s, want near 250ms", elapsed)
		}
		if after.InUse != before.InUse || after.WaitCount != before.WaitCount {
			t.Fatalf("expired writer queue wait consumed a pool connection: before=%+v after=%+v", before, after)
		}
	})

	t.Run("connect", func(t *testing.T) {
		release := make(chan struct{})
		defer close(release)
		pool := openTransactionSQL(&hangingConnector{release: release}, true)
		defer pool.Close()

		waitCtx := rpccontext.WithAdmissionWait(t.Context(), 250*time.Millisecond)
		started := time.Now()
		_, err := BeginWriterTransaction(waitCtx, pool, nil)
		elapsed := time.Since(started)

		assertDatabaseBusy(t, err, 200*time.Millisecond)
		if elapsed > 2*time.Second {
			t.Fatalf("connect wait lasted %s, want near 250ms", elapsed)
		}
	})

	t.Run("connect_goroutine_cap", func(t *testing.T) {
		release := make(chan struct{})
		released := false
		releaseOnce := func() {
			if !released {
				released = true
				close(release)
			}
		}
		defer releaseOnce()
		// ignoreCancel models go-dqlite's uninterruptible attempt so the first
		// two abandoned Connects keep holding both semaphore slots.
		hanging := &hangingConnector{release: release, ignoreCancel: true}
		owner := &transactionSQLConnector{Connector: hanging, maxConnects: 2}
		pool := sql.OpenDB(owner)
		defer pool.Close()

		// Two abandoned Connect calls saturate the connector's 2-slot cap.
		for i := 0; i < 2; i++ {
			waitCtx := rpccontext.WithAdmissionWait(t.Context(), 120*time.Millisecond)
			_, err := owner.Connect(waitCtx)
			assertDatabaseBusy(t, err, 80*time.Millisecond)
		}
		if got := hanging.calls.Load(); got != 2 {
			t.Fatalf("underlying Connect calls = %d, want 2", got)
		}
		// A third caller must fail fast without spawning another Connect goroutine.
		waitCtx := rpccontext.WithAdmissionWait(t.Context(), 120*time.Millisecond)
		_, err := owner.Connect(waitCtx)
		assertDatabaseBusy(t, err, 80*time.Millisecond)
		if got := hanging.calls.Load(); got != 2 {
			t.Fatalf("capped connector spawned extra goroutine: calls = %d, want 2", got)
		}
		// Releasing the stuck attempts drains the semaphore so a subsequent
		// Connect enters the underlying connector again.
		releaseOnce()
		deadline := time.Now().Add(2 * time.Second)
		for len(owner.connectSem()) > 0 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if _, err := owner.Connect(rpccontext.WithAdmissionWait(t.Context(), time.Second)); err == nil {
			t.Fatal("expected closed error after release")
		}
		if got := hanging.calls.Load(); got != 3 {
			t.Fatalf("after drain underlying Connect calls = %d, want 3", got)
		}
	})

	t.Run("uninterruptible_pool_conn_connect", func(t *testing.T) {
		release := make(chan struct{})
		defer close(release)
		pool := openTransactionSQL(&hangingConnector{release: release, ignoreCancel: true}, true)
		defer pool.Close()

		waitCtx := rpccontext.WithAdmissionWait(t.Context(), 200*time.Millisecond)
		started := time.Now()
		_, err := AcquirePoolConn(waitCtx, pool)
		elapsed := time.Since(started)
		assertDatabaseBusy(t, err, 150*time.Millisecond)
		if elapsed > 2*time.Second {
			t.Fatalf("AcquirePoolConn against uninterruptible Connect lasted %s, want near 200ms", elapsed)
		}

		waitCtx2 := rpccontext.WithAdmissionWait(t.Context(), 200*time.Millisecond)
		started = time.Now()
		_, _, err = BeginBoundedWriterTransaction(waitCtx2, pool, nil)
		elapsed = time.Since(started)
		assertDatabaseBusy(t, err, 150*time.Millisecond)
		if elapsed > 2*time.Second {
			t.Fatalf("BeginBoundedWriterTransaction against uninterruptible Connect lasted %s, want near 200ms", elapsed)
		}
	})

	t.Run("saturated_pool", func(t *testing.T) {
		db := contentionDatabase(t)
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()

		maxConns := db.Read.Stats().MaxOpenConnections
		if maxConns <= 0 {
			t.Fatalf("db.Read MaxOpenConnections = %d, want > 0", maxConns)
		}
		held := make([]*sql.Conn, 0, maxConns)
		for i := 0; i < maxConns; i++ {
			c, err := db.Read.Conn(ctx)
			if err != nil {
				t.Fatalf("checkout conn %d: %v", i, err)
			}
			held = append(held, c)
		}
		defer func() {
			for _, c := range held {
				_ = c.Close()
			}
		}()

		waitCtx := rpccontext.WithAdmissionWait(ctx, 250*time.Millisecond)
		started := time.Now()
		_, err := AcquirePoolConn(waitCtx, db.Read)
		elapsed := time.Since(started)
		assertDatabaseBusy(t, err, 200*time.Millisecond)
		if elapsed > 2*time.Second {
			t.Fatalf("AcquirePoolConn on saturated db.Read lasted %s, want near 250ms", elapsed)
		}

		started = time.Now()
		_, _, err = BeginBoundedWriterTransaction(waitCtx, db.Read, &sql.TxOptions{ReadOnly: true})
		elapsed = time.Since(started)
		assertDatabaseBusy(t, err, 200*time.Millisecond)
		if elapsed > 2*time.Second {
			t.Fatalf("BeginBoundedWriterTransaction on saturated db.Read lasted %s, want near 250ms", elapsed)
		}
	})
}

type hangingConnector struct {
	release      <-chan struct{}
	ignoreCancel bool
	calls        atomic.Int32
}

func (c *hangingConnector) Connect(ctx context.Context) (driver.Conn, error) {
	c.calls.Add(1)
	if c.ignoreCancel {
		<-c.release
		return nil, errors.New("closed")
	}
	select {
	case <-c.release:
		return nil, errors.New("closed")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *hangingConnector) Driver() driver.Driver { return nil }

// A panic while beginning a transaction must still release writer admission so
// subsequent writers never deadlock.
func TestBeginWriterTransactionReleasesAdmissionOnPanic(t *testing.T) {
	writer := make(chan struct{}, 1)
	owner := &panicWriterConnector{writer: writer}
	pool := sql.OpenDB(owner)
	defer pool.Close()

	for _, tc := range []struct {
		name string
		call func()
	}{
		{
			name: "BeginWriterTransaction",
			call: func() { _, _ = BeginWriterTransaction(t.Context(), pool, nil) },
		},
		{
			name: "BeginBoundedWriterTransaction",
			call: func() {
				_, _, _ = BeginBoundedWriterTransaction(rpccontext.WithAdmissionWait(t.Context(), time.Second), pool, nil)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			func() {
				defer func() {
					if r := recover(); r == nil {
						t.Fatal("expected panic")
					}
				}()
				tc.call()
			}()

			select {
			case writer <- struct{}{}:
				<-writer
			default:
				t.Fatalf("writer admission remained locked after panic in %s", tc.name)
			}
		})
	}
}

type panicWriterConnector struct {
	writer chan struct{}
}

func (c *panicWriterConnector) acquireWriter(ctx context.Context) (func(), error) {
	select {
	case c.writer <- struct{}{}:
		var once sync.Once
		return func() { once.Do(func() { <-c.writer }) }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *panicWriterConnector) Connect(context.Context) (driver.Conn, error) {
	panic("injected connect panic")
}
func (c *panicWriterConnector) Driver() driver.Driver            { return c }
func (c *panicWriterConnector) Open(string) (driver.Conn, error) { return nil, errors.New("unused") }

// Once BEGIN succeeds, COMMIT is NOT bounded by beginReplyLimit or the
// request's pre-work AdmissionWait W (ADR 0147 decision 4): cutting COMMIT
// would turn a slow write into an unknown outcome.
func TestNativeCommitIsNotBoundedByBeginLimitOrAdmissionWait(t *testing.T) {
	requireDatabaseHelper(t)
	shortenBeginReplyLimit(t, 200*time.Millisecond)

	db := contentionDatabase(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	h := &completionReplyHold{entered: make(chan struct{}), release: make(chan struct{})}
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(h.release) }) }
	defer release()

	seeds := client.NewInmemNodeStore()
	if err := seeds.Set(ctx, []client.NodeInfo{{ID: db.ID, Address: db.Address}}); err != nil {
		t.Fatal(err)
	}
	native, err := dqlitedriver.New(seeds, dqlitedriver.WithDialFunc(h.dial))
	if err != nil {
		t.Fatal(err)
	}
	connector, err := native.OpenConnector("contention.db")
	if err != nil {
		t.Fatal(err)
	}
	pool := openTransactionSQL(connector, true)
	defer func() { release(); _ = pool.Close() }()

	reqCtx := rpccontext.WithAdmissionWait(ctx, 200*time.Millisecond)
	tx, err := BeginWriterTransaction(reqCtx, pool, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(reqCtx, "INSERT INTO contention (id) VALUES (501)"); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	h.armed.Store(true)
	committed := make(chan error, 1)
	go func() { committed <- tx.Commit() }()
	select {
	case <-h.entered:
	case <-ctx.Done():
		t.Fatal("COMMIT did not reach wire hold", ctx.Err())
	}
	// Hold COMMIT longer than both beginReplyLimit (200ms) and AdmissionWait (200ms).
	time.Sleep(450 * time.Millisecond)
	release()
	if err := <-committed; err != nil {
		t.Fatalf("COMMIT was cut by begin/admission bound: %v", err)
	}
	assertContentionRows(t, db.SQL, 1)
}

// Read-only transactions and the dedicated Read pool never queue behind a held
// writer admission slot.
func TestNativeReadPoolAndReadOnlyTxBypassSaturatedWriter(t *testing.T) {
	requireDatabaseHelper(t)
	db := contentionDatabase(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	if db.Read == nil {
		t.Fatal("Database.Read is nil; expected a dedicated read pool")
	}
	if !OwnsWriterAtBegin(db.SQL) {
		t.Fatal("OwnsWriterAtBegin(db.SQL) = false, want true")
	}
	for name, pool := range map[string]*sql.DB{"Scheduling": db.Scheduling, "Read": db.Read, "Readiness": db.Readiness} {
		if OwnsWriterAtBegin(pool) {
			t.Fatalf("OwnsWriterAtBegin(db.%s) = true, want false", name)
		}
	}
	if _, err := db.SQL.ExecContext(ctx, "INSERT INTO contention (id) VALUES (601)"); err != nil {
		t.Fatal(err)
	}

	holder, err := BeginWriterTransaction(ctx, db.SQL, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback()

	// 1. Read-only tx on db.SQL bypasses writer admission.
	roCtx, stopRO := context.WithTimeout(ctx, 2*time.Second)
	defer stopRO()
	roTx, err := BeginWriterTransaction(roCtx, db.SQL, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatalf("read-only tx on db.SQL blocked behind held writer: %v", err)
	}
	var count int
	if err := roTx.QueryRowContext(ctx, "SELECT count(*) FROM contention").Scan(&count); err != nil || count != 1 {
		_ = roTx.Rollback()
		t.Fatalf("read-only tx query = %d, %v; want 1", count, err)
	}
	if err := roTx.Commit(); err != nil {
		t.Fatal(err)
	}

	// 2. Plain read and read-only tx on db.Read complete immediately too.
	readCtx, stopRead := context.WithTimeout(ctx, 2*time.Second)
	defer stopRead()
	if err := db.Read.QueryRowContext(readCtx, "SELECT count(*) FROM contention").Scan(&count); err != nil || count != 1 {
		t.Fatalf("db.Read query = %d, %v; want 1", count, err)
	}
	rtx, err := db.Read.BeginTx(readCtx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatalf("db.Read read-only tx blocked: %v", err)
	}
	if err := rtx.QueryRowContext(readCtx, "SELECT count(*) FROM contention").Scan(&count); err != nil || count != 1 {
		_ = rtx.Rollback()
		t.Fatalf("db.Read read-only tx query = %d, %v; want 1", count, err)
	}
	if err := rtx.Commit(); err != nil {
		t.Fatal(err)
	}
}
