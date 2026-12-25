package store

import (
	"context"
	"database/sql"
	"testing"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/rpccontext"
)

// On a single server a COMMIT on a request's context marks the request's
// write ledger before it is sent, and so does a write outside a transaction;
// a read-only transaction and a read mark nothing (ADR 0147 decision 3 B: the
// ledger is the same in every build).
func TestACommitOnARequestContextMarksItsLedger(t *testing.T) {
	st := newTestStore(t)
	db := st.DB()
	if err := db.Exec("CREATE TABLE ledger_probe (id INTEGER PRIMARY KEY, a INTEGER)").Error; err != nil {
		t.Fatal(err)
	}

	ctx, l, end := rpccontext.OpenLedger(context.Background())
	defer end()
	var n int64
	if err := db.WithContext(ctx).Raw("SELECT COUNT(*) FROM ledger_probe").Scan(&n).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return tx.Raw("SELECT COUNT(*) FROM ledger_probe").Scan(&n).Error
	}, &sql.TxOptions{ReadOnly: true}); err != nil {
		t.Fatal(err)
	}
	if !l.Empty() {
		t.Fatalf("reads marked the ledger: %d", l.Marks(rpccontext.CommitSend))
	}

	if err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return tx.Exec("INSERT INTO ledger_probe (a) VALUES (1)").Error
	}); err != nil {
		t.Fatal(err)
	}
	if got := l.Marks(rpccontext.CommitSend); got != 1 {
		t.Fatalf("a committed transaction marked %d COMMITs, want 1", got)
	}
	if err := db.WithContext(ctx).Exec("UPDATE ledger_probe SET a = 2").Error; err != nil {
		t.Fatal(err)
	}
	if got := l.Marks(rpccontext.CommitSend); got != 2 {
		t.Fatalf("a write outside a transaction: %d marks, want 2", got)
	}
}
