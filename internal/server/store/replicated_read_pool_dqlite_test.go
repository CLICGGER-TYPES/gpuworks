//go:build linux && dqlite

package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/rpccontext"
)

// When all connections of the dedicated 8-connection replicated read pool
// (db.Read) are checked out, a 9th read fails fast at AdmissionWait with
// retryable CLUSTER_DATABASE_BUSY instead of blocking indefinitely inside
// database/sql.DB.conn (ADR 0147 decision 4).
func TestNativeSaturatedReadPoolFailsFastAtAdmissionWait(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()

	dbPath := filepath.Join(t.TempDir(), "gpuworks.db")
	st, err := OpenRuntimeWith(ctx, dbPath, bus.New(), OpenOptions{Backend: ReplicatedBackend()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	if st.readDB == nil {
		t.Fatal("expected dedicated replicated readDB to be bound")
	}
	rawRead, err := st.readDB.DB()
	if err != nil {
		t.Fatal(err)
	}
	maxConns := rawRead.Stats().MaxOpenConnections
	if maxConns != 8 {
		t.Fatalf("readDB MaxOpenConnections = %d, want 8", maxConns)
	}
	held := make([]*sql.Conn, 0, maxConns)
	for i := 0; i < maxConns; i++ {
		c, err := rawRead.Conn(ctx)
		if err != nil {
			t.Fatalf("checkout read conn %d: %v", i, err)
		}
		held = append(held, c)
	}
	defer func() {
		for _, c := range held {
			_ = c.Close()
		}
	}()

	assertRefusalBusy := func(t *testing.T, err error) {
		t.Helper()
		var refusal *messages.Refusal
		if !errors.As(err, &refusal) {
			t.Fatalf("err = %v (%T), want *messages.Refusal", err, err)
		}
		if refusal.Code() != messages.ErrorClusterDatabaseBusy {
			t.Fatalf("code = %q, want %q", refusal.Code(), messages.ErrorClusterDatabaseBusy)
		}
		if refusal.RetryAfter != 2*time.Second {
			t.Fatalf("RetryAfter = %s, want 2s", refusal.RetryAfter)
		}
		waited, _ := refusal.Params()["waited_ms"].(int64)
		if waited < 200 {
			t.Fatalf("waited_ms = %v, want >= 200", refusal.Params()["waited_ms"])
		}
	}

	t.Run("QueryContext", func(t *testing.T) {
		waitCtx := rpccontext.WithAdmissionWait(ctx, 250*time.Millisecond)
		started := time.Now()
		var rows []KubeCluster
		err := st.reader().WithContext(waitCtx).Find(&rows).Error
		elapsed := time.Since(started)
		assertRefusalBusy(t, err)
		if elapsed > 2*time.Second {
			t.Fatalf("saturated read QueryContext lasted %s, want near 250ms", elapsed)
		}
	})

	t.Run("QueryRowContext", func(t *testing.T) {
		waitCtx := rpccontext.WithAdmissionWait(ctx, 250*time.Millisecond)
		started := time.Now()
		var one int
		err := st.reader().WithContext(waitCtx).Raw("SELECT 1").Row().Scan(&one)
		elapsed := time.Since(started)
		assertRefusalBusy(t, err)
		if elapsed > 2*time.Second {
			t.Fatalf("saturated read QueryRowContext lasted %s, want near 250ms", elapsed)
		}
	})
}

// An unprimed platform token's best-effort last_used_at write must not hang a
// pure read behind a held replicated writer.
func TestNativeVerifyPlatformTokenContextDoesNotHangBehindHeldWriter(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()

	dbPath := filepath.Join(t.TempDir(), "gpuworks.db")
	st, err := OpenRuntimeWith(ctx, dbPath, bus.New(), OpenOptions{Backend: ReplicatedBackend()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	admin := User{TenantID: DefaultTenantID, Username: "admin", PasswordHash: "hash", Role: "admin"}
	if err := st.DB().Create(&admin).Error; err != nil {
		t.Fatal(err)
	}
	presented, _, err := st.InTenant(DefaultTenantID).CreatePlatformToken(admin.ID, "unprimed", PlatformTokenRead, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Verify that even when the token's last_used_at write commits (no held
	// writer), a caller context carrying a read-route write ledger + outcome is
	// never tainted by the best-effort housekeeping write.
	checkLedgerCtx, outcome := rpccontext.WithOutcome(ctx)
	checkLedgerCtx, ledger, closeLedger := rpccontext.OpenLedger(checkLedgerCtx)
	defer closeLedger()
	primedToken, _, err := st.InTenant(DefaultTenantID).CreatePlatformToken(admin.ID, "ledger-clean", PlatformTokenRead, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.VerifyPlatformTokenContext(checkLedgerCtx, primedToken); err != nil {
		t.Fatalf("VerifyPlatformTokenContext(ledger-clean): %v", err)
	}
	if !ledger.Empty() || outcome.Unknown() {
		t.Fatalf("best-effort last_used_at write tainted request ledger/outcome: empty=%v unknown=%v", ledger.Empty(), outcome.Unknown())
	}

	rawSQL, err := st.DB().DB()
	if err != nil {
		t.Fatal(err)
	}
	held, err := cluster.BeginWriterTransaction(ctx, rawSQL, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Rollback()

	started := time.Now()
	_, user, err := st.VerifyPlatformTokenContext(ctx, presented)
	elapsed := time.Since(started)
	if err != nil {
		t.Fatalf("VerifyPlatformTokenContext while writer held: %v", err)
	}
	if user == nil || user.ID != admin.ID {
		t.Fatalf("user = %+v, want admin id=%d", user, admin.ID)
	}
	if elapsed > time.Second {
		t.Fatalf("VerifyPlatformTokenContext took %s while writer held; want fast bounded best-effort write", elapsed)
	}
}
