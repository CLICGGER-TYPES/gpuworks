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

	dqlitedriver "github.com/canonical/go-dqlite/v3/driver"

	"gpuworks.ai/gpuworks/internal/server/rpccontext"
)

// openTransactionSQL wraps a native connector so failed transaction
// completion discards its wire. Only the ordinary pool queues writers.
func openTransactionSQL(connector driver.Connector, admission bool) *sql.DB {
	owner := &transactionSQLConnector{Connector: connector}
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
	// stop bounds the waits for a leader once the member stops: the leader
	// search in Connect and the writer admission queue (BoundConnectsForStop).
	stop StopDeadline
}

func (c *transactionSQLConnector) stopDeadline() *StopDeadline { return &c.stop }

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
		return func() {}, nil
	}
	// The queue is a wait for a leader too when the writer ahead is the one
	// waiting for it. The stop cuts it only once a leader search found no
	// leader, and its cut concludes nothing: the writer ahead may be slow on
	// a leader that is there.
	queued, done, cut := c.stop.boundLeaderWait(ctx, false)
	select {
	case c.writer <- struct{}{}:
		// A free writer is taken before anything else: a select between it
		// and a wait the stop already ended would pick either.
		done()
	default:
		select {
		case c.writer <- struct{}{}:
			done()
		case <-queued.Done():
			done()
			if cut() {
				return nil, notSent(errWriterQueue)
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
func (c *transactionSQLConnector) Connect(ctx context.Context) (driver.Conn, error) {
	search, done, cut := c.stop.boundLeaderWait(ctx, true)
	if cut() {
		// Given up before it began (the stop found no leader and its end
		// is past): the client would still make an attempt and sleep its
		// first backoff before it looked at the context.
		done()
		return nil, notSent(errSearchNotBegun)
	}
	type answer struct {
		conn driver.Conn
		err  error
	}
	answered := make(chan answer, 1)
	go func() {
		conn, err := c.Connector.Connect(search)
		answered <- answer{conn, err}
	}()
	var got answer
	select {
	case got = <-answered:
	case <-search.Done():
		if cut() {
			done()
			go func() {
				if late := <-answered; late.conn != nil {
					_ = late.conn.Close()
					c.stop.foundLeader()
				}
			}()
			return nil, notSent(errSearchAbandoned)
		}
		// The caller's own end: the client returns on it as it always has.
		got = <-answered
	}
	conn, err := got.conn, got.err
	ended := search.Err() != nil
	done()
	if err != nil && cut() {
		return nil, notSent(err)
	}
	if err == nil || !ended {
		// The search ended on an answer (a connection, or an error of the
		// leader's own), not on its context: there is a leader, whatever an
		// earlier search concluded. A connection proves it even when the
		// stop cut the search in the moment it returned.
		c.stop.foundLeader()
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
	var tx driver.Tx
	var err error
	if release != nil && !options.ReadOnly {
		tx, err = c.beginOwningWriter(ctx)
	} else {
		err = sendPastCheckpoint(ctx, "BEGIN", func() (err error) {
			tx, err = c.Conn.BeginTx(ctx, options)
			return err
		})
	}
	if observed != nil {
		observed()
	}
	if err != nil {
		return nil, err
	}
	return &transactionSQLTx{Tx: tx, conn: c, releaseWriter: release, ctx: ctx, readOnly: options.ReadOnly}, nil
}

// beginOwningWriter starts an admitted transaction that holds the database
// write lock from its first statement. A deferred transaction takes a read
// snapshot on its first SELECT; if a writer outside this admission (the
// local scheduling pool, or a statement run outside a transaction) commits
// before the transaction's first write, that write fails at once with a
// snapshot conflict that no busy timeout can wait out. Owning the writer up
// front makes the other writer wait instead.
func (c *transactionSQLConn) beginOwningWriter(ctx context.Context) (driver.Tx, error) {
	if _, err := c.ExecContext(ctx, "BEGIN IMMEDIATE", nil); err != nil {
		return nil, err
	}
	return ownedWriterTx{conn: c.Conn}, nil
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
