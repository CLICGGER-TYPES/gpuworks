package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/rpccontext"
)

// A statement outside a transaction that writes commits on its own, with no
// COMMIT for the connection layer to mark: where the member's check does not
// apply and it is sent, the pool marks it on the request's write ledger
// before it is sent. A read and a VACUUM are not marked, and a prepared write
// is refused before anything is sent (ADR 0147 decision 3 B).
func TestAWriteOutsideATransactionIsMarkedBeforeItIsSent(t *testing.T) {
	ctx, l, end := rpccontext.OpenLedger(context.Background())
	defer end()
	var arrived []string
	var marksAtArrival []int64
	db := sql.OpenDB(arrivalConnector{arrived: func(query string) {
		arrived = append(arrived, query)
		marksAtArrival = append(marksAtArrival, l.Marks(rpccontext.CommitSend))
	}})
	t.Cleanup(func() { _ = db.Close() })
	pool := &replicatedWriterPool{DB: db}

	_, _ = pool.ExecContext(ctx, "UPDATE t SET a = 1")
	_, _ = pool.ExecContext(ctx, "VACUUM")
	_, _ = pool.QueryContext(ctx, "SELECT a FROM t")
	_, _ = pool.QueryContext(ctx, "INSERT INTO t (a) VALUES (1) RETURNING id")
	var id int
	_ = pool.QueryRowContext(ctx, "SELECT a FROM t").Scan(&id)
	_ = pool.QueryRowContext(ctx, "UPDATE t SET a = 2 RETURNING id").Scan(&id)
	if _, err := pool.PrepareContext(ctx, "DELETE FROM t"); !errors.Is(err, errWriteNeedsTransaction) {
		t.Errorf("a prepared write outside a transaction: %v, want it refused", err)
	}
	if stmt, err := pool.PrepareContext(ctx, "SELECT a FROM t"); err == nil {
		_ = stmt.Close()
	}

	want := []struct {
		query string
		marks int64
	}{
		{"UPDATE t SET a = 1", 1},
		{"VACUUM", 1},
		{"SELECT a FROM t", 1},
		{"INSERT INTO t (a) VALUES (1) RETURNING id", 2},
		{"SELECT a FROM t", 2},
		{"UPDATE t SET a = 2 RETURNING id", 3},
		{"prepare SELECT a FROM t", 3},
	}
	if len(arrived) != len(want) {
		t.Fatalf("statements that reached the database = %q", arrived)
	}
	for i, w := range want {
		if arrived[i] != w.query || marksAtArrival[i] != w.marks {
			t.Errorf("%q arrived with %d marks, want %q with %d", arrived[i], marksAtArrival[i], w.query, w.marks)
		}
	}
}

// arrivalConnector is a database that tells what reaches it, with every
// statement failing after it arrived (no rows to read).
type arrivalConnector struct{ arrived func(query string) }

func (c arrivalConnector) Connect(context.Context) (driver.Conn, error) { return arrivalConn(c), nil }
func (c arrivalConnector) Driver() driver.Driver                        { return nil }

type arrivalConn struct{ arrived func(query string) }

var errArrived = errors.New("statement arrived")

func (c arrivalConn) Prepare(query string) (driver.Stmt, error) {
	c.arrived("prepare " + query)
	return arrivalStmt{}, nil
}
func (arrivalConn) Close() error              { return nil }
func (arrivalConn) Begin() (driver.Tx, error) { return nil, errArrived }
func (c arrivalConn) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	c.arrived(query)
	return nil, errArrived
}
func (c arrivalConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	c.arrived(query)
	return nil, errArrived
}

type arrivalStmt struct{}

func (arrivalStmt) Close() error                               { return nil }
func (arrivalStmt) NumInput() int                              { return -1 }
func (arrivalStmt) Exec([]driver.Value) (driver.Result, error) { return nil, errArrived }
func (arrivalStmt) Query([]driver.Value) (driver.Rows, error)  { return nil, errArrived }
