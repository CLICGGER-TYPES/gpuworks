package cluster

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"

	"gpuworks.ai/gpuworks/internal/server/rpccontext"
)

type writerAdmissionKey struct{}

// maxStaleConnBeginRetries matches database/sql's maxBadConnRetries for
// discarding stale pooled connections when beginning a transaction through an
// explicitly acquired *sql.Conn.
const maxStaleConnBeginRetries = 2

// BeginWriterTransaction queues participating writers before taking a SQL
// connection. The native pool owns the admission, so independently opened
// Store views share it. Read-only transactions, raw SQL transactions and other
// pools do not queue on writer admission (ADR 0147 decision 10.1).
// The native transaction releases admission after actual commit or rollback,
// including database/sql's asynchronous rollback on context cancellation.
func BeginWriterTransaction(ctx context.Context, pool *sql.DB, options *sql.TxOptions) (*sql.Tx, error) {
	ctx, _, _, _ = rpccontext.BeginAdmissionWait(ctx)
	owner, ok := pool.Driver().(interface {
		acquireWriter(context.Context) (func(), error)
	})
	if !ok || (options != nil && options.ReadOnly) {
		if observed := observeTransactionBegin(ctx, "sql_begin_total"); observed != nil {
			defer observed()
		}
		return pool.BeginTx(ctx, options)
	}
	release, err := owner.acquireWriter(ctx)
	if err != nil {
		return nil, err
	}
	handedOff := false
	if release != nil {
		defer func() {
			if !handedOff {
				release()
			}
		}()
	}
	beginCtx := ctx
	if release != nil {
		beginCtx = context.WithValue(ctx, writerAdmissionKey{}, release)
	}
	observed := observeTransactionBegin(ctx, "sql_begin_total")
	tx, err := pool.BeginTx(beginCtx, options)
	if observed != nil {
		observed()
	}
	if err != nil {
		return nil, err
	}
	handedOff = true
	return tx, nil
}

// BeginBoundedWriterTransaction is BeginWriterTransaction that also bounds
// database/sql pool connection acquisition when ctx carries an AdmissionWait
// budget (W = 5 s, ADR 0147 decision 4). The caller must invoke the returned
// releaseConn callback after Commit or Rollback finishes so the checked-out
// *sql.Conn returns to pool.
func BeginBoundedWriterTransaction(ctx context.Context, pool *sql.DB, options *sql.TxOptions) (*sql.Tx, func(), error) {
	ctx, started, deadline, hasWait := rpccontext.BeginAdmissionWait(ctx)
	if !hasWait {
		tx, err := BeginWriterTransaction(ctx, pool, options)
		return tx, nil, err
	}
	owner, ok := pool.Driver().(interface {
		acquireWriter(context.Context) (func(), error)
	})
	var release func()
	if ok && (options == nil || !options.ReadOnly) {
		var err error
		release, err = owner.acquireWriter(ctx)
		if err != nil {
			return nil, nil, err
		}
	}
	handedOff := false
	if release != nil {
		defer func() {
			if !handedOff {
				release()
			}
		}()
	}
	beginCtx := ctx
	if release != nil {
		beginCtx = context.WithValue(ctx, writerAdmissionKey{}, release)
	}
	observed := observeTransactionBegin(ctx, "sql_begin_total")
	if observed != nil {
		defer observed()
	}
	for attempt := 0; ; attempt++ {
		conn, err := acquirePoolConn(ctx, pool, started, deadline)
		if err != nil {
			return nil, nil, err
		}
		tx, err := conn.BeginTx(beginCtx, options)
		if err == nil {
			handedOff = true
			return tx, func() { _ = conn.Close() }, nil
		}
		_ = conn.Close()
		if !errors.Is(err, driver.ErrBadConn) || attempt >= maxStaleConnBeginRetries {
			return nil, nil, err
		}
	}
}

// OwnsWriterAtBegin reports whether BeginWriterTransaction on pool returns a
// transaction that already holds the database writer. Only the admitted native
// writer pool does; scheduling, read, readiness, and other pools begin
// deferred transactions that take the writer on their first write.
func OwnsWriterAtBegin(pool *sql.DB) bool {
	owner, ok := pool.Driver().(interface{ hasWriterAdmission() bool })
	return ok && owner.hasWriterAdmission()
}
