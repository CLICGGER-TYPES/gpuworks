//go:build linux && dqlite

package cluster

import (
	"context"
	"database/sql"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/rpccontext"
)

// A COMMIT is marked on the request's write ledger before it is sent: the
// mark is already there when the COMMIT reaches the database, and it stays
// when the COMMIT's answer is a failure. A read-only transaction's COMMIT and
// a ROLLBACK change nothing and are not marked (ADR 0147 decision 3 B).
//
// GPUWORKS_DQLITE_BIN=<helper> GPUWORKS_TEST_STRICT=1 GPUWORKS_DQLITE_CLIENT=upstream CGO_ENABLED=0 go test -tags dqlite,nosqlite3 -run 'TestACommitIsMarked' ./internal/server/cluster/
func TestACommitIsMarkedOnTheLedgerBeforeItIsSent(t *testing.T) {
	requireDatabaseHelper(t)
	db := contentionDatabase(t)
	refusals := newCheckpointRefusals()
	admitted := checkpointRefusingPool(t, db, "contention.db", refusals, true)
	plain := checkpointRefusingPool(t, db, "contention.db", refusals, false)

	var mu sync.Mutex
	var current *rpccontext.Ledger
	var atSend []int64
	// Forward every COMMIT, noting how many commits the request's ledger
	// held as it arrived.
	refusals.armWith(func(_ byte, sql string) bool {
		if sql == "COMMIT" {
			mu.Lock()
			atSend = append(atSend, current.Marks(rpccontext.CommitSend))
			mu.Unlock()
		}
		return false
	}, -1, 1, "unused")

	begin := func(pool *sql.DB, ctx context.Context, options *sql.TxOptions) (*sql.Tx, error) {
		if pool == admitted && (options == nil || !options.ReadOnly) {
			return BeginWriterTransaction(ctx, pool, options)
		}
		return pool.BeginTx(ctx, options)
	}
	for id, pool := range []*sql.DB{admitted, plain} {
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		ctx, l, end := rpccontext.OpenLedger(ctx)
		mu.Lock()
		current, atSend = l, nil
		mu.Unlock()

		tx, err := begin(pool, ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO contention (id) VALUES (?)", 100+id); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		got := append([]int64(nil), atSend...)
		mu.Unlock()
		if len(got) != 1 || got[0] != 1 {
			t.Fatalf("pool %d: commits marked as each COMMIT arrived = %v, want [1]: the mark comes before the send", id, got)
		}

		readOnly, err := begin(pool, ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		var n int
		if err := readOnly.QueryRowContext(ctx, "SELECT COUNT(*) FROM contention").Scan(&n); err != nil {
			t.Fatal(err)
		}
		if err := readOnly.Commit(); err != nil {
			t.Fatal(err)
		}
		rolledBack, err := begin(pool, ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := rolledBack.ExecContext(ctx, "INSERT INTO contention (id) VALUES (?)", 200+id); err != nil {
			t.Fatal(err)
		}
		if err := rolledBack.Rollback(); err != nil {
			t.Fatal(err)
		}
		if l.Marks(rpccontext.CommitSend) != 1 {
			t.Fatalf("pool %d: commits marked = %d, want 1: a read-only COMMIT or a ROLLBACK was marked", id, l.Marks(rpccontext.CommitSend))
		}
		end()
		cancel()
	}

	// A COMMIT the database answers with a failure was still sent: its mark
	// stays.
	refusals.armWith(sqlPrefix("COMMIT"), 1, 1, "commit failed")
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	ctx, l, end := rpccontext.OpenLedger(ctx)
	defer end()
	tx, err := begin(admitted, ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO contention (id) VALUES (?)", 300); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err == nil {
		t.Fatal("the refused COMMIT succeeded")
	}
	if l.Marks(rpccontext.CommitSend) != 1 {
		t.Fatalf("commits marked after a failed COMMIT = %d, want 1", l.Marks(rpccontext.CommitSend))
	}

	// A transaction whose context carries no ledger commits as before.
	refusals.disarm()
	other, err := begin(admitted, t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.ExecContext(t.Context(), "INSERT INTO contention (id) VALUES (?)", 301); err != nil {
		t.Fatal(err)
	}
	if err := other.Commit(); err != nil {
		t.Fatal(err)
	}
}
