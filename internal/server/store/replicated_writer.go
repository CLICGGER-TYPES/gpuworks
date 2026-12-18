package store

import (
	"context"
	"database/sql"
	"sync"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/rpccontext"
)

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
	// scheduling pool begins a plain transaction.
	queued bool
	guard  *writerGuard
}

func (p *replicatedWriterPool) begin(ctx context.Context, options *sql.TxOptions) (*sql.Tx, error) {
	if p.queued {
		return cluster.BeginWriterTransaction(ctx, p.DB, options)
	}
	return p.DB.BeginTx(ctx, options)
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
	tx, err := p.beginTx(ctx, options)
	if err != nil {
		return nil, clusterAnswer(phaseBegin, p.guard.classify(err, write, false, stopCallClassOf(ctx), "BEGIN"))
	}
	return &stopClassifiedTx{stopBoundTxPool: tx, guard: p.guard, write: write, class: stopCallClassOf(ctx)}, nil
}

func (p *replicatedWriterPool) beginTx(ctx context.Context, options *sql.TxOptions) (stopBoundTxPool, error) {
	tx, err := p.begin(ctx, options)
	if err != nil {
		return nil, err
	}
	if options != nil && options.ReadOnly {
		// Not checked, so it must not write.
		return readOnlyTx{tx}, nil
	}
	// Whether the transaction is checked, and for which member, is decided
	// here, from the context it begins with. Statements inside it may carry
	// other contexts; none of them can switch the check off.
	key, ok := p.guard.applies(ctx)
	if !ok {
		return tx, nil
	}
	guarded := &guardedTx{Tx: tx, guard: p.guard, key: key, ownsWriter: p.ownsWriterAtBegin()}
	if !guarded.ownsWriter {
		// A deferred transaction that reads first pins a snapshot, and its
		// later write then fails for good when the other pool committed in
		// between. So it takes the writer, and is checked, at its begin.
		if err := guarded.admit(ctx); err != nil {
			_ = tx.Rollback()
			return nil, err
		}
	}
	return guarded, nil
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
	result, committing, err := p.exec(ctx, query, args...)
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
	tx, err := p.begin(ctx, nil)
	if err != nil {
		return nil, false, err
	}
	if err := p.guard.check(ctx, tx, key, p.ownsWriterAtBegin()); err != nil {
		_ = tx.Rollback()
		return nil, false, err
	}
	result, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		_ = tx.Rollback()
		return nil, false, err
	}
	if err := tx.Commit(); err != nil {
		return nil, true, err
	}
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
		if _, ok := p.guard.applies(ctx); ok {
			return nil, errWriteNeedsTransaction
		}
		phase = phaseCommit
		rpccontext.Mark(ctx, rpccontext.CommitSend)
	}
	rows, err := p.DB.QueryContext(ctx, query, args...)
	return rows, clusterAnswer(phase, p.guard.classify(err, write, write, stopCallClassOf(ctx), statementVerb(query)))
}

func (p *replicatedWriterPool) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	if !readStatement(query) {
		if _, ok := p.guard.applies(ctx); ok {
			ctx = refusedContext(ctx)
		} else {
			rpccontext.Mark(ctx, rpccontext.CommitSend)
		}
	}
	// A row carries its error to Scan, past this pool, so a read a stop
	// gave up is not counted or logged here; its error still wraps
	// cluster.ErrStopNotSent.
	return p.DB.QueryRowContext(ctx, query, args...)
}

// PrepareContext refuses a statement that writes: a prepared statement run
// outside a transaction would commit on its own past this pool, where
// nothing marks it on the request's write ledger or answers it (ADR 0147
// decision 3). A write belongs in a transaction, whose COMMIT is marked.
func (p *replicatedWriterPool) PrepareContext(ctx context.Context, query string) (*sql.Stmt, error) {
	if !readStatement(query) {
		return nil, errWriteNeedsTransaction
	}
	return p.DB.PrepareContext(ctx, query)
}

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
