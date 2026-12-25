package cluster

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/rpccontext"
)

// databaseBusyError reports a pre-work wait (writer admission queue, pool
// connection wait, leader search, or BEGIN) that exceeded its upper bound
// before anything ran (ADR 0147 decisions 3 A and 4). It never wraps
// driver.ErrBadConn so database/sql fails fast instead of silently retrying
// BEGIN.
func databaseBusyError(stage string, waited time.Duration, cause error) error {
	waitedMS := max(waited.Milliseconds(), int64(1))
	return messages.WrapProductError(messages.ErrorClusterDatabaseBusy,
		fmt.Sprintf("the cluster database stayed busy during %s for %d ms; nothing was written, try again", stage, waitedMS),
		map[string]any{"waited_ms": waitedMS},
		cause)
}

func isDatabaseBusy(err error) bool {
	var product *messages.ProductError
	return errors.As(err, &product) && product.Code() == messages.ErrorClusterDatabaseBusy
}

func activeAdmissionWait(ctx context.Context) (time.Time, time.Time, bool) {
	if started, deadline, ok := rpccontext.AdmissionDeadline(ctx); ok {
		return started, deadline, true
	}
	if budget, ok := rpccontext.AdmissionWait(ctx); ok {
		now := time.Now()
		return now, now.Add(budget), true
	}
	return time.Time{}, time.Time{}, false
}

// AcquirePoolConn checks out one SQL connection from pool bounded by ctx's
// pre-work admission wait window (W = 5 s, ADR 0147 decision 4). When the
// pool is saturated (all MaxOpenConns in use) and the wait budget expires
// while ctx itself is still live, it returns CLUSTER_DATABASE_BUSY instead of
// blocking indefinitely inside database/sql.DB.conn.
//
// The caller owns Close on the returned *sql.Conn, and runs statements or
// BeginTx on ctx (without the temporary checkout deadline) so COMMIT and
// in-flight reads are never cut by W.
func AcquirePoolConn(ctx context.Context, pool *sql.DB) (*sql.Conn, error) {
	started, deadline, hasWait := activeAdmissionWait(ctx)
	if !hasWait {
		return pool.Conn(ctx)
	}
	return acquirePoolConn(ctx, pool, started, deadline)
}

type poolConnCallerCtxKey struct{}

func acquirePoolConn(ctx context.Context, pool *sql.DB, started, deadline time.Time) (*sql.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !time.Now().Before(deadline) {
		return nil, databaseBusyError("pool_conn", time.Since(started), context.DeadlineExceeded)
	}
	// Preserve the pre-deadline caller context so transactionSQLConnector.Connect
	// can distinguish our checkout deadline from caller cancellation and abandon
	// an uninterruptible driver connect at W (ADR 0147 decision 4).
	connCtx, cancelConn := context.WithDeadline(context.WithValue(ctx, poolConnCallerCtxKey{}, ctx), deadline)
	conn, err := pool.Conn(connCtx)
	connExpired := ctx.Err() == nil && (connCtx.Err() != nil || !time.Now().Before(deadline))
	cancelConn()
	if err != nil {
		if connExpired && !isDatabaseBusy(err) && !errors.Is(err, ErrStopNotSent) {
			return nil, databaseBusyError("pool_conn", time.Since(started), context.DeadlineExceeded)
		}
		return nil, err
	}
	return conn, nil
}
