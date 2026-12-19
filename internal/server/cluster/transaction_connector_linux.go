//go:build linux && dqlite

package cluster

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	dqlitedriver "github.com/canonical/go-dqlite/v3/driver"

	"gpuworks.ai/gpuworks/internal/server/rpccontext"
)

// beginReplyLimit bounds how long a single BEGIN (or BEGIN IMMEDIATE) RPC
// waits for the database helper's reply before aborting, closing the wedged
// connection, and releasing writer admission. Matching
// SQLConnectionLivenessLimit (3 s) keeps one stalled BEGIN from holding the
// writer queue past the 5 s entry wait budget. Tests may shorten it.
var beginReplyLimit = func() time.Duration { return SQLConnectionLivenessLimit() }

// maxInflightConnects caps concurrent in-flight and abandoned leader-search
// Connect calls per connector so leaderless load cannot spawn unbounded
// goroutines when callers time out or stop cuts searches (ADR 0147 decision 10.2).
const maxInflightConnects = 16

// openTransactionSQL wraps a native connector so failed transaction
// completion discards its wire. Only the ordinary pool queues writers.
func openTransactionSQL(connector driver.Connector, admission bool) *sql.DB {
	return openTransactionSQLWithStop(connector, admission, nil)
}

// openTransactionSQLWithStop is openTransactionSQL with a caller-supplied
// StopDeadline so pools targeting the same cluster leader share stop state.
func openTransactionSQLWithStop(connector driver.Connector, admission bool, stop *StopDeadline) *sql.DB {
	owner := &transactionSQLConnector{Connector: connector, sharedStop: stop}
	if admission {
		owner.writer = make(chan struct{}, 1)
	}
	return sql.OpenDB(owner)
}

// notSent marks err as a wait for a leader the stop gave up.
func notSent(err error) error {
	return fmt.Errorf("%w: %w", ErrStopNotSent, err)
}

// errSearchAbandoned is what a leader search the stop gave up while the
// client was still searching returns; the client's call finishes on its own.
var errSearchAbandoned = errors.New("leader search given up while the database client was still searching")

// errSearchNotBegun is why a leader search the stop had already given up
// before it began made no attempt.
var errSearchNotBegun = errors.New("no leader search made: the stop already found no database leader")

// errWriterQueue is what a write cut in the writer admission queue was
// waiting for.
var errWriterQueue = errors.New("waiting for the database writer")

type transactionSQLConnector struct {
	driver.Connector
	writer chan struct{}
	// connectSlots caps concurrent in-flight/abandoned Connector.Connect
	// goroutines for this connector (ADR 0147 decision 10.2). maxConnects
	// overrides maxInflightConnects in tests.
	connectSemOnce sync.Once
	connectSlots   chan struct{}
	maxConnects    int
	// stop bounds the waits for a leader once the member stops: the leader
	// search in Connect and the writer admission queue (BoundConnectsForStop).
	stop StopDeadline
	// sharedStop, when non-nil, overrides stop so pools talking to the same
	// cluster leader share one StopDeadline.
	sharedStop *StopDeadline
}

func (c *transactionSQLConnector) stopDeadline() *StopDeadline {
	if c.sharedStop != nil {
		return c.sharedStop
	}
	return &c.stop
}

func (c *transactionSQLConnector) hasWriterAdmission() bool { return c.writer != nil }

func (c *transactionSQLConnector) connectSem() chan struct{} {
	c.connectSemOnce.Do(func() {
		limit := c.maxConnects
		if limit <= 0 {
			limit = maxInflightConnects
		}
		c.connectSlots = make(chan struct{}, limit)
	})
	return c.connectSlots
}

// Returning this per-pool owner preserves admission across independent Store
// bindings without a global pool registry or a separate Store lifetime.
func (c *transactionSQLConnector) Driver() driver.Driver { return c }

func (c *transactionSQLConnector) Open(name string) (driver.Conn, error) {
	// database/sql opens through Connect; Open has no context to bound.
	return wrapTransactionSQLConn(c.Connector.Driver().Open(name))
}

func (c *transactionSQLConnector) acquireWriter(ctx context.Context) (func(), error) {
	if c.writer != nil {
		if observed := observeTransactionBegin(ctx, "admission_queue"); observed != nil {
			defer observed()
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c.writer == nil {
		// The local-only scheduling connector deliberately has no admission.
		return nil, nil
	}
	started, deadline, hasWait := activeAdmissionWait(ctx)
	waitCtx := ctx
	var cancelWait context.CancelFunc
	if hasWait {
		if !time.Now().Before(deadline) {
			return nil, databaseBusyError("writer_queue", time.Since(started), context.DeadlineExceeded)
		}
		waitCtx, cancelWait = context.WithDeadline(ctx, deadline)
	}
	releaseWait := func() {
		if cancelWait != nil {
			cancelWait()
		}
	}
	// The queue is a wait for a leader too when the writer ahead is the one
	// waiting for it. The stop cuts it only once a leader search found no
	// leader, and its cut concludes nothing: the writer ahead may be slow on
	// a leader that is there.
	queued, done, cut := c.stopDeadline().boundLeaderWait(waitCtx, false)
	select {
	case c.writer <- struct{}{}:
		// A free writer is taken before anything else: a select between it
		// and a wait the stop already ended would pick either.
		done()
		releaseWait()
	default:
		select {
		case c.writer <- struct{}{}:
			done()
			releaseWait()
		case <-queued.Done():
			done()
			waitExpired := hasWait && ctx.Err() == nil && (waitCtx.Err() != nil || !time.Now().Before(deadline)) && !cut()
			releaseWait()
			if cut() {
				return nil, notSent(errWriterQueue)
			}
			if waitExpired {
				return nil, databaseBusyError("writer_queue", time.Since(started), context.DeadlineExceeded)
			}
			return nil, ctx.Err()
		}
	}
	var once sync.Once
	release := func() { once.Do(func() { <-c.writer }) }
	if err := ctx.Err(); err != nil {
		release()
		return nil, err
	}
	return release, nil
}

// Connect searches for the leader; once the member stops, the search is
// given up as StopDeadline says and fails with ErrStopNotSent. A connection
// it returns is never cut by the stop.
//
// A search the stop gives up returns when it is given up (within a poll),
// not when the database client returns: every go-dqlite client sleeps its
// backoff between attempts without watching its context (200 ms doubling to
// 1 s), and the unpatched v3.0.4 client also lets an attempt already
// waiting on a member's answer end only with that answer or the attempt's
// own timeout (15 s). The client's call is left to finish on its own (ADR
// 0112, decision 9: the waits after the end fail at once). It holds nothing
// the stop waits on: no lock of the stop, and no slot of the pool, which
// database/sql frees when Connect returns the error. A connection it still
// returns (the leader was found before the cut and the connection was being
// opened) is closed and shows there is a leader, see
// StopDeadline.foundLeader.
//
// One abandoned call per search: a cut leaves behind only the search's own
// call. A single cut abandons at most as many calls as the pool has
// connections (4 replicated, 1 local scheduling), each search holding one
// when it is cut. Abandoned calls hold no slot, so they are not bounded by
// the pool over time: the total is bounded by the number of cuts, one per
// search cut between the deadline and the end (a serial caller can be cut
// once per retry), and none after the end once the mark is set, when
// searches are not handed to the client. Each ends at the client's next look
// at its context: within its backoff (1 s at most), or, on the unpatched
// client, its attempt's timeout (15 s), so calls abandoned at different
// cuts can be in flight together.
func poolConnCallerContext(ctx context.Context) context.Context {
	if caller, ok := ctx.Value(poolConnCallerCtxKey{}).(context.Context); ok && caller != nil {
		return caller
	}
	return ctx
}

func (c *transactionSQLConnector) Connect(ctx context.Context) (driver.Conn, error) {
	callerCtx := poolConnCallerContext(ctx)
	started, deadline, hasWait := activeAdmissionWait(callerCtx)
	if hasWait && callerCtx.Err() == nil && !time.Now().Before(deadline) {
		return nil, databaseBusyError("connect", time.Since(started), context.DeadlineExceeded)
	}
	waitCtx := callerCtx
	if hasWait {
		var cancelWait context.CancelFunc
		waitCtx, cancelWait = context.WithDeadline(callerCtx, deadline)
		defer cancelWait()
	}
	stop := c.stopDeadline()
	search, done, cut := stop.boundLeaderWait(waitCtx, true)
	if cut() {
		// Given up before it began (the stop found no leader and its end
		// is past): the client would still make an attempt and sleep its
		// first backoff before it looked at the context.
		done()
		return nil, notSent(errSearchNotBegun)
	}
	if err := callerCtx.Err(); err != nil && stop.Begun() {
		done()
		return nil, err
	}
	sem := c.connectSem()
	select {
	case sem <- struct{}{}:
	default:
		select {
		case sem <- struct{}{}:
		case <-search.Done():
			done()
			if cut() {
				return nil, notSent(errSearchAbandoned)
			}
			if hasWait && callerCtx.Err() == nil && (waitCtx.Err() != nil || !time.Now().Before(deadline)) {
				return nil, databaseBusyError("connect", time.Since(started), context.DeadlineExceeded)
			}
			return nil, callerCtx.Err()
		}
	}
	type answer struct {
		conn driver.Conn
		err  error
	}
	answered := make(chan answer, 1)
	go func() {
		defer func() { <-sem }()
		conn, err := c.Connector.Connect(search)
		answered <- answer{conn, err}
	}()
	abandon := func() {
		done()
		go func() {
			if late := <-answered; late.conn != nil {
				_ = late.conn.Close()
				stop.foundLeader()
			}
		}()
	}
	var got answer
	select {
	case got = <-answered:
	case <-search.Done():
		if cut() {
			abandon()
			return nil, notSent(errSearchAbandoned)
		}
		if hasWait && callerCtx.Err() == nil && (waitCtx.Err() != nil || !time.Now().Before(deadline)) {
			abandon()
			return nil, databaseBusyError("connect", time.Since(started), context.DeadlineExceeded)
		}
		// The caller's own end: outside a stop, wait for the client as it
		// always has; once the member is stopping, abandon a client call
		// that outlives the canceled caller so shutdown drains on time
		// without setting leaderless.
		select {
		case got = <-answered:
		default:
			select {
			case got = <-answered:
			case <-stop.begunSignal():
				abandon()
				return nil, callerCtx.Err()
			}
		}
	}
	conn, err := got.conn, got.err
	ended := search.Err() != nil
	done()
	if err != nil && cut() {
		return nil, notSent(err)
	}
	if err != nil && hasWait && callerCtx.Err() == nil && (waitCtx.Err() != nil || !time.Now().Before(deadline)) {
		return nil, databaseBusyError("connect", time.Since(started), context.DeadlineExceeded)
	}
	if err == nil || !ended {
		// The search ended on an answer (a connection, or an error of the
		// leader's own), not on its context: there is a leader, whatever an
		// earlier search concluded. A connection proves it even when the
		// stop cut the search in the moment it returned.
		stop.foundLeader()
	}
	return wrapTransactionSQLConn(conn, err)
}

func wrapTransactionSQLConn(conn driver.Conn, err error) (driver.Conn, error) {
	if err != nil {
		return nil, err
	}
	native, ok := conn.(*dqlitedriver.Conn)
	if !ok {
		return nil, errors.Join(errors.New("transaction SQL requires a native dqlite connection"), conn.Close())
	}
	return &transactionSQLConn{checkpointConn: checkpointConn{native}}, nil
}

// Embedding the concrete SDK connection preserves its optional execution,
// preparation, and row interfaces. Transaction completion is wrapped, and
// every statement, BEGIN and COMMIT included, is sent past a checkpoint
// (checkpointConn).
type transactionSQLConn struct {
	checkpointConn
	invalid atomic.Bool
}

func (c *transactionSQLConn) IsValid() bool { return !c.invalid.Load() }

// database/sql serializes driver calls on this connection. Failed completion
// discards its wire before writer admission is released; the later pool close
// must not close the same SDK connection again.
func (c *transactionSQLConn) Close() error {
	if !c.invalid.CompareAndSwap(false, true) {
		return nil
	}
	return c.Conn.Close()
}

// ExecContext, QueryContext, and PrepareContext mark the connection invalid on
// driver.ErrBadConn so an explicit (*sql.Conn).Close racing rows.Close() never
// returns a broken wire to the idle pool.
func (c *transactionSQLConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if !c.IsValid() {
		return nil, driver.ErrBadConn
	}
	res, err := c.checkpointConn.ExecContext(ctx, query, args)
	if errors.Is(err, driver.ErrBadConn) {
		_ = c.Close()
	}
	return res, err
}

func (c *transactionSQLConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if !c.IsValid() {
		return nil, driver.ErrBadConn
	}
	rows, err := c.checkpointConn.QueryContext(ctx, query, args)
	if err != nil {
		if errors.Is(err, driver.ErrBadConn) {
			_ = c.Close()
		}
		return nil, err
	}
	if native, ok := rows.(*dqlitedriver.Rows); ok {
		return &transactionSQLRows{Rows: native, conn: c}, nil
	}
	return rows, nil
}

func (c *transactionSQLConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if !c.IsValid() {
		return nil, driver.ErrBadConn
	}
	stmt, err := c.checkpointConn.PrepareContext(ctx, query)
	if err != nil {
		if errors.Is(err, driver.ErrBadConn) {
			_ = c.Close()
		}
		return nil, err
	}
	return stmt, nil
}

// transactionSQLRows wraps native rows (preserving ColumnTypeScanType and
// ColumnTypeDatabaseTypeName) so a mid-stream driver.ErrBadConn marks the
// parent connection invalid before database/sql can return it to the pool.
type transactionSQLRows struct {
	*dqlitedriver.Rows
	conn *transactionSQLConn
}

func (r *transactionSQLRows) Next(dest []driver.Value) error {
	err := r.Rows.Next(dest)
	if errors.Is(err, driver.ErrBadConn) {
		_ = r.conn.Close()
	}
	return err
}

func (r *transactionSQLRows) Close() error {
	err := r.Rows.Close()
	if errors.Is(err, driver.ErrBadConn) {
		_ = r.conn.Close()
	}
	return err
}

func (c *transactionSQLConn) Begin() (driver.Tx, error) {
	if !c.IsValid() {
		return nil, driver.ErrBadConn
	}
	var tx driver.Tx
	err := sendPastCheckpoint(context.Background(), "BEGIN", func() (err error) {
		tx, err = c.Conn.Begin()
		return err
	})
	if err != nil {
		return nil, err
	}
	return &transactionSQLTx{Tx: tx, conn: c}, nil
}

func (c *transactionSQLConn) BeginTx(ctx context.Context, options driver.TxOptions) (driver.Tx, error) {
	if !c.IsValid() {
		return nil, driver.ErrBadConn
	}
	release, _ := ctx.Value(writerAdmissionKey{}).(func())
	observed := observeTransactionBegin(ctx, "driver_begin")
	tx, err := c.beginBounded(ctx, options, release != nil && !options.ReadOnly)
	if observed != nil {
		observed()
	}
	if err != nil {
		return nil, err
	}
	return &transactionSQLTx{Tx: tx, conn: c, releaseWriter: release, ctx: ctx, readOnly: options.ReadOnly}, nil
}

// beginBounded bounds each BEGIN (or BEGIN IMMEDIATE) attempt by
// beginReplyLimit and, when ctx carries a request admission wait budget, by
// that deadline too. An owning-writer transaction uses BEGIN IMMEDIATE so a
// writer outside admission waits instead of causing a snapshot conflict. On a
// reply timeout the physical connection is closed so database/sql discards
// the desynchronized wire and never replays BEGIN.
func (c *transactionSQLConn) beginBounded(ctx context.Context, options driver.TxOptions, owningWriter bool) (driver.Tx, error) {
	callStart := time.Now()
	waitStarted, waitDeadline, hasWait := activeAdmissionWait(ctx)
	if !hasWait {
		waitStarted = callStart
	}
	if hasWait && ctx.Err() == nil && !callStart.Before(waitDeadline) {
		return nil, databaseBusyError("begin", time.Since(waitStarted), context.DeadlineExceeded)
	}
	loopCtx := ctx
	if hasWait {
		var cancelLoop context.CancelFunc
		loopCtx, cancelLoop = context.WithDeadline(ctx, waitDeadline)
		defer cancelLoop()
	}
	var tx driver.Tx
	err := sendPastCheckpoint(loopCtx, "BEGIN", func() error {
		attemptDeadline := time.Now().Add(beginReplyLimit())
		if hasWait && waitDeadline.Before(attemptDeadline) {
			attemptDeadline = waitDeadline
		}
		attemptCtx, cancelAttempt := context.WithDeadline(ctx, attemptDeadline)
		var sendErr error
		if owningWriter {
			_, sendErr = c.Conn.ExecContext(attemptCtx, "BEGIN IMMEDIATE", nil)
			if sendErr == nil {
				tx = ownedWriterTx{conn: c.Conn}
			}
		} else {
			tx, sendErr = c.Conn.BeginTx(attemptCtx, options)
		}
		attemptExpired := ctx.Err() == nil && (attemptCtx.Err() != nil || !time.Now().Before(attemptDeadline))
		cancelAttempt()
		if sendErr != nil && attemptExpired {
			_ = c.Close()
			return databaseBusyError("begin", time.Since(waitStarted), context.DeadlineExceeded)
		}
		if sendErr != nil && ctx.Err() != nil {
			_ = c.Close()
		}
		return sendErr
	})
	if err != nil && hasWait && ctx.Err() == nil && (loopCtx.Err() != nil || !time.Now().Before(waitDeadline)) && !isDatabaseBusy(err) {
		return nil, databaseBusyError("begin", time.Since(waitStarted), context.DeadlineExceeded)
	}
	if err != nil {
		return nil, err
	}
	return tx, nil
}

// ownedWriterTx completes a transaction begun by beginOwningWriter when its
// owner has no lifetime context, as the SDK transaction does.
type ownedWriterTx struct{ conn *dqlitedriver.Conn }

func (tx ownedWriterTx) Commit() error {
	_, err := tx.conn.ExecContext(context.Background(), "COMMIT", nil)
	return err
}

func (tx ownedWriterTx) Rollback() error {
	_, err := tx.conn.ExecContext(context.Background(), "ROLLBACK", nil)
	return err
}

type transactionSQLTx struct {
	driver.Tx
	conn          *transactionSQLConn
	releaseWriter func()
	ctx           context.Context
	// readOnly is a transaction begun read-only: its COMMIT changes nothing
	// and is not marked on the request's write ledger.
	readOnly bool
}

func (tx *transactionSQLTx) Commit() error {
	return tx.complete("COMMIT", tx.Tx.Commit)
}

func (tx *transactionSQLTx) Rollback() error {
	return tx.complete("ROLLBACK", tx.Tx.Rollback)
}

func (tx *transactionSQLTx) complete(statement string, legacy func() error) error {
	if tx.releaseWriter != nil {
		defer tx.releaseWriter()
	}
	var err error
	if tx.ctx == nil {
		// Begin has no lifetime context; retain the SDK compatibility path.
		err = sendPastCheckpoint(context.Background(), statement, legacy)
	} else if err = tx.ctx.Err(); err == nil {
		if statement == "COMMIT" && !tx.readOnly {
			// Marked before it is sent: a COMMIT that reached the leader
			// may have taken effect even if its answer is lost or the
			// connection is closed under it, so the request's later
			// refusal is not "nothing ran" (ADR 0147 decision 3 B). On an
			// admitted member a write outside a transaction is sent inside
			// a transaction of its own (store's replicatedWriterPool),
			// whose COMMIT is marked here.
			rpccontext.Mark(tx.ctx, rpccontext.CommitSend)
		}
		// The pinned SDK Tx methods replace the BeginTx context with
		// Background. Send their same single statement through the native
		// connection so its original deadline bounds the response read.
		// The patched go-dqlite client that a build with the cluster runtime
		// links also ends an in-flight call on cancellation and never reports
		// a canceled or timed-out call as driver.ErrBadConn, which would
		// replay it (ADR 0080, decision 6).
		// A refusal for a checkpoint comes before the statement runs, so
		// it is sent again on this connection (sendPastCheckpoint); the
		// transaction is still open as it was.
		_, err = tx.conn.ExecContext(tx.ctx, statement, nil)
	}
	if err != nil {
		// A failed or canceled completion may leave the native transaction
		// open. Discard its wire before releasing admission; never replay SQL.
		if closeErr := tx.conn.Close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
	}
	return err
}

var (
	_ driver.Validator          = (*transactionSQLConn)(nil)
	_ driver.ConnBeginTx        = (*transactionSQLConn)(nil)
	_ driver.ConnPrepareContext = (*transactionSQLConn)(nil)
	_ driver.ExecerContext      = (*transactionSQLConn)(nil)
	_ driver.QueryerContext     = (*transactionSQLConn)(nil)
	_ driver.Execer             = (*transactionSQLConn)(nil)
	_ driver.Queryer            = (*transactionSQLConn)(nil)
)

var (
	_ driver.RowsColumnTypeScanType         = (*transactionSQLRows)(nil)
	_ driver.RowsColumnTypeDatabaseTypeName = (*transactionSQLRows)(nil)
)
