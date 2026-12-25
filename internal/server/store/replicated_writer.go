package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"sync"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/rpccontext"
)

// maxStaleConnReadRetries matches database/sql's maxBadConnRetries when
// executing a read through an explicitly acquired *sql.Conn.
const maxStaleConnReadRetries = 2

// replicatedWriterPool is the pool every write of a replicated Store goes
// through, for both of its SQL pools. GORM begins outside database/sql's
// connection acquisition. Transaction views retain the returned transaction,
// so nested transactions use savepoints without beginning here again.
//
// It is also where a cluster member's writes are refused once the member's
// admission is gone or revoked (writerGuard): the check sits in the pool, not
// in each Store method, so a write added later cannot be without it.
type replicatedWriterPool struct {
	*sql.DB
	// queued says the pool queues its writers (the normal pool). The local
	// scheduling pool and dedicated read pool begin a plain transaction.
	queued bool
	// readOnly refuses every write statement and non-read-only transaction,
	// matching SQLite's mode=ro + query_only read pool.
	readOnly bool
	guard    *writerGuard
}

func (p *replicatedWriterPool) begin(ctx context.Context, options *sql.TxOptions) (*sql.Tx, func(), error) {
	if p.queued {
		return cluster.BeginBoundedWriterTransaction(ctx, p.DB, options)
	}
	if _, _, hasWait := rpccontext.AdmissionDeadline(ctx); hasWait {
		for attempt := 0; ; attempt++ {
			conn, err := cluster.AcquirePoolConn(ctx, p.DB)
			if err != nil {
				return nil, nil, err
			}
			tx, err := conn.BeginTx(ctx, options)
			if err == nil {
				return tx, func() { _ = conn.Close() }, nil
			}
			_ = conn.Close()
			if !errors.Is(err, driver.ErrBadConn) || attempt >= maxStaleConnReadRetries {
				return nil, nil, err
			}
		}
	}
	tx, err := p.DB.BeginTx(ctx, options)
	return tx, nil, err
}

// ownsWriterAtBegin reports a transaction that holds the database writer
// from its first statement.
func (p *replicatedWriterPool) ownsWriterAtBegin() bool {
	return p.queued && cluster.OwnsWriterAtBegin(p.DB)
}

// BeginTx begins a transaction whose commit a stopping member classifies
// (writerGuard.classify). Its begin is where it waits for a leader.
func (p *replicatedWriterPool) BeginTx(ctx context.Context, options *sql.TxOptions) (gorm.ConnPool, error) {
	write := options == nil || !options.ReadOnly
	if p.readOnly && write {
		return nil, errWriteNeedsTransaction
	}
	waitCtx, _, _, _ := rpccontext.BeginAdmissionWait(ctx)
	tx, releaseConn, err := p.beginTx(waitCtx, options)
	if err != nil {
		return nil, clusterAnswer(phaseBegin, p.guard.classify(err, write, false, stopCallClassOf(ctx), "BEGIN"))
	}
	return &stopClassifiedTx{stopBoundTxPool: tx, guard: p.guard, write: write, class: stopCallClassOf(ctx), releaseConn: releaseConn}, nil
}

func (p *replicatedWriterPool) beginTx(ctx context.Context, options *sql.TxOptions) (stopBoundTxPool, func(), error) {
	tx, releaseConn, err := p.begin(ctx, options)
	if err != nil {
		return nil, nil, err
	}
	if options != nil && options.ReadOnly {
		// Not checked, so it must not write.
		return readOnlyTx{tx}, releaseConn, nil
	}
	// Whether the transaction is checked, and for which member, is decided
	// here, from the context it begins with. Statements inside it may carry
	// other contexts; none of them can switch the check off.
	key, ok := p.guard.applies(ctx)
	if !ok {
		return tx, releaseConn, nil
	}
	guarded := &guardedTx{Tx: tx, guard: p.guard, key: key, ownsWriter: p.ownsWriterAtBegin()}
	if !guarded.ownsWriter {
		// A deferred transaction that reads first pins a snapshot, and its
		// later write then fails for good when the other pool committed in
		// between. So it takes the writer, and is checked, at its begin.
		if err := guarded.admit(ctx); err != nil {
			_ = tx.Rollback()
			if releaseConn != nil {
				releaseConn()
			}
			return nil, nil, err
		}
	}
	return guarded, releaseConn, nil
}

// guardedTx is a member's write transaction. Before its first write it
// reads, in the same transaction and holding the database writer, the
// member's own admission. On the queued pool the transaction owns the writer
// from its begin (BEGIN IMMEDIATE), so the read waits for the first write
// and a transaction that only reads is not checked. On the other pool the
// writer is taken and the read is made at the begin.
type guardedTx struct {
	*sql.Tx
	guard      *writerGuard
	key        string
	ownsWriter bool
	mu         sync.Mutex
	checked    bool
	err        error
}

func (t *guardedTx) admit(ctx context.Context) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.checked {
		t.checked, t.err = true, t.guard.check(ctx, t.Tx, t.key, t.ownsWriter)
	}
	return t.err
}

func (t *guardedTx) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	if !savepointStatement(query) {
		if err := t.admit(ctx); err != nil {
			return nil, err
		}
	}
	return t.Tx.ExecContext(ctx, query, args...)
}

func (t *guardedTx) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if !readStatement(query) {
		if err := t.admit(ctx); err != nil {
			return nil, err
		}
	}
	return t.Tx.QueryContext(ctx, query, args...)
}

func (t *guardedTx) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	if !readStatement(query) {
		if err := t.admit(ctx); err != nil {
			ctx = refusedContext(ctx)
		}
	}
	return t.Tx.QueryRowContext(ctx, query, args...)
}

func (t *guardedTx) PrepareContext(ctx context.Context, query string) (*sql.Stmt, error) {
	if !readStatement(query) {
		if err := t.admit(ctx); err != nil {
			return nil, err
		}
	}
	return t.Tx.PrepareContext(ctx, query)
}

// readOnlyTx is a read-only transaction of the pool. The database does not
// enforce the option, so the statements that write are refused here.
type readOnlyTx struct{ *sql.Tx }

func (t readOnlyTx) ExecContext(context.Context, string, ...any) (sql.Result, error) {
	return nil, errWriteNeedsTransaction
}

func (t readOnlyTx) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if !readStatement(query) {
		return nil, errWriteNeedsTransaction
	}
	return t.Tx.QueryContext(ctx, query, args...)
}

func (t readOnlyTx) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	if !readStatement(query) {
		ctx = refusedContext(ctx)
	}
	return t.Tx.QueryRowContext(ctx, query, args...)
}

func (t readOnlyTx) PrepareContext(ctx context.Context, query string) (*sql.Stmt, error) {
	if !readStatement(query) {
		return nil, errWriteNeedsTransaction
	}
	return t.Tx.PrepareContext(ctx, query)
}

// ExecContext is a statement outside any transaction. On a member it runs in
// a transaction of its own, so that it carries the admission read too.
func (p *replicatedWriterPool) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	if p.readOnly {
		return nil, errWriteNeedsTransaction
	}
	waitCtx, _, _, _ := rpccontext.BeginAdmissionWait(ctx)
	result, committing, err := p.exec(waitCtx, query, args...)
	phase := phaseStatement
	if committing {
		phase = phaseCommit
	}
	return result, clusterAnswer(phase, p.guard.classify(err, true, committing, stopCallClassOf(ctx), statementVerb(query)))
}

// exec reports with its error whether the statement may have reached the
// commit: a statement outside a transaction commits on its own.
func (p *replicatedWriterPool) exec(ctx context.Context, query string, args ...any) (sql.Result, bool, error) {
	// VACUUM cannot run inside a transaction and changes no row.
	key, ok := p.guard.applies(ctx)
	if vacuum := statementVerb(query) == "VACUUM" && singleStatement(query); !ok || vacuum {
		_, _, hasWait := rpccontext.AdmissionDeadline(ctx)
		if hasWait {
			conn, err := cluster.AcquirePoolConn(ctx, p.DB)
			if err != nil {
				return nil, false, err
			}
			defer func() { _ = conn.Close() }()
			if !vacuum {
				rpccontext.Mark(ctx, rpccontext.CommitSend)
			}
			result, err := conn.ExecContext(ctx, query, args...)
			return result, true, err
		}
		// One statement that commits on its own: a failure on its round
		// trip leaves its outcome unknown. It has no COMMIT for the
		// connection layer to mark, so it is marked here, before it is
		// sent, like one (ADR 0147 decision 3 B); VACUUM changes no row.
		if !vacuum {
			rpccontext.Mark(ctx, rpccontext.CommitSend)
		}
		result, err := p.DB.ExecContext(ctx, query, args...)
		return result, true, err
	}
	tx, releaseConn, err := p.begin(ctx, nil)
	if err != nil {
		return nil, false, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
		if releaseConn != nil {
			releaseConn()
		}
	}()
	if err := p.guard.check(ctx, tx, key, p.ownsWriterAtBegin()); err != nil {
		return nil, false, err
	}
	result, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return nil, false, err
	}
	if err := tx.Commit(); err != nil {
		committed = true
		return nil, true, err
	}
	committed = true
	return result, false, nil
}

// QueryContext and QueryRowContext are statements outside any transaction. A
// write that returns rows would go to the database unchecked, so on a member
// it is refused: it belongs in a transaction. A read is never refused.
//
// Where the check does not apply (an exempt context, a member still opening,
// a store without an admission key) a write that returns rows is sent: it
// commits on its own, so it is marked before it is sent and answered like a
// COMMIT (ADR 0147 decisions 3 A and 3 B).
func (p *replicatedWriterPool) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	phase, write := phaseRead, !readStatement(query)
	if write {
		if p.readOnly {
			return nil, errWriteNeedsTransaction
		}
		if _, ok := p.guard.applies(ctx); ok {
			return nil, errWriteNeedsTransaction
		}
		phase = phaseCommit
	}
	waitCtx, _, _, hasWait := rpccontext.BeginAdmissionWait(ctx)
	if hasWait {
		var rows *sql.Rows
		var err error
		for attempt := 0; ; attempt++ {
			conn, connErr := cluster.AcquirePoolConn(waitCtx, p.DB)
			if connErr != nil {
				return nil, clusterAnswer(phase, p.guard.classify(connErr, write, false, stopCallClassOf(ctx), statementVerb(query)))
			}
			if write {
				rpccontext.Mark(ctx, rpccontext.CommitSend)
			}
			rows, err = conn.QueryContext(waitCtx, query, args...)
			if err == nil {
				// Return conn to the pool once rows finishes scanning/closing;
				// (*sql.Conn).Close blocks on closemu until rows releases it.
				go func() { _ = conn.Close() }()
				break
			}
			_ = conn.Close()
			if write || !errors.Is(err, driver.ErrBadConn) || attempt >= maxStaleConnReadRetries {
				break
			}
		}
		return rows, clusterAnswer(phase, p.guard.classify(err, write, write, stopCallClassOf(ctx), statementVerb(query)))
	}
	if write {
		rpccontext.Mark(ctx, rpccontext.CommitSend)
	}
	rows, err := p.DB.QueryContext(waitCtx, query, args...)
	return rows, clusterAnswer(phase, p.guard.classify(err, write, write, stopCallClassOf(ctx), statementVerb(query)))
}

func (p *replicatedWriterPool) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	refused := false
	write := !readStatement(query)
	if write {
		if p.readOnly {
			ctx, refused = refusedContext(ctx), true
		} else if _, ok := p.guard.applies(ctx); ok {
			ctx, refused = refusedContext(ctx), true
		}
	}
	waitCtx, _, _, hasWait := rpccontext.BeginAdmissionWait(ctx)
	if !refused && hasWait {
		for attempt := 0; ; attempt++ {
			conn, err := cluster.AcquirePoolConn(waitCtx, p.DB)
			if err != nil {
				classified := clusterAnswer(phaseRead, p.guard.classify(err, write, false, stopCallClassOf(ctx), statementVerb(query)))
				return errorRowDB.QueryRowContext(errorContext{Context: waitCtx, err: classified}, query, args...)
			}
			if write {
				rpccontext.Mark(ctx, rpccontext.CommitSend)
			}
			row := conn.QueryRowContext(waitCtx, query, args...)
			if rowErr := row.Err(); rowErr != nil {
				_ = conn.Close()
				if !write && errors.Is(rowErr, driver.ErrBadConn) && attempt < maxStaleConnReadRetries {
					continue
				}
				return row
			}
			go func() { _ = conn.Close() }()
			return row
		}
	}
	if write && !refused {
		rpccontext.Mark(ctx, rpccontext.CommitSend)
	}
	// A row carries its error to Scan, past this pool, so a read a stop
	// gave up is not counted or logged here; its error still wraps
	// cluster.ErrStopNotSent.
	return p.DB.QueryRowContext(waitCtx, query, args...)
}

// PrepareContext refuses a statement that writes: a prepared statement run
// outside a transaction would commit on its own past this pool, where
// nothing marks it on the request's write ledger or answers it (ADR 0147
// decision 3). A write belongs in a transaction, whose COMMIT is marked.
func (p *replicatedWriterPool) PrepareContext(ctx context.Context, query string) (*sql.Stmt, error) {
	if !readStatement(query) {
		return nil, errWriteNeedsTransaction
	}
	waitCtx, _, _, _ := rpccontext.BeginAdmissionWait(ctx)
	return p.DB.PrepareContext(waitCtx, query)
}

// errorRowDB is a connector-only dummy *sql.DB whose Connect always returns
// ctx.Err(), guaranteeing deterministic *sql.Row error delivery without ever
// touching p.DB even when database/sql's DB.conn select picks default.
var errorRowDB = sql.OpenDB(errorRowConnector{})

type errorRowConnector struct{}

func (errorRowConnector) Connect(ctx context.Context) (driver.Conn, error) { return nil, ctx.Err() }
func (c errorRowConnector) Driver() driver.Driver                          { return c }
func (errorRowConnector) Open(string) (driver.Conn, error)                 { return nil, errors.New("unused") }

// errorContext is an already-done context whose Err() returns an arbitrary
// classified error for errorRowDB.QueryRowContext.
var closedErrorContextCh = func() chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}()

type errorContext struct {
	context.Context
	err error
}

func (c errorContext) Done() <-chan struct{} { return closedErrorContextCh }
func (c errorContext) Err() error            { return c.err }

func (p *replicatedWriterPool) GetDBConn() (*sql.DB, error) { return p.DB, nil }

// OnWriterRefused registers what runs when a write of this member was refused
// because the member is no longer admitted. The member closes its admission
// there instead of waiting for its next renewal to learn the same.
func (s *Store) OnWriterRefused(fn func()) {
	if s == nil || s.storeState == nil || s.writerGuard == nil || fn == nil {
		return
	}
	s.writerGuard.refused.Store(&fn)
}
