//go:build linux && dqlite

package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/rpccontext"
	"gpuworks.ai/gpuworks/internal/server/yieldpolicy"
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

// Every Store / TenantStore / ExtensionTables method that opens a transaction
// on the dedicated read-only replicated pool (st.readDB) must pass
// &sql.TxOptions{ReadOnly: true} and succeed against a real dqlite store.
func TestNativeReaderTransactionsUseReadOnlyOptions(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()

	dbPath := filepath.Join(t.TempDir(), "gpuworks.db")
	st, err := OpenRuntimeWith(ctx, dbPath, bus.New(), OpenOptions{
		Backend:    ReplicatedBackend(),
		Extensions: []MigrationSet{quotaSet()},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	if st.readDB == nil {
		t.Fatal("expected dedicated replicated readDB to be bound")
	}

	admin := User{TenantID: DefaultTenantID, Username: "readonly-admin", PasswordHash: "hash", Role: "admin"}
	if err := st.DB().Create(&admin).Error; err != nil {
		t.Fatal(err)
	}
	node := &Node{UUID: "node-ro-1", Name: "node-ro-1", Hostname: "node-ro-1", State: "online"}
	if err := st.DB().Create(node).Error; err != nil {
		t.Fatal(err)
	}
	dep := Deployment{
		TenantID:       DefaultTenantID,
		OwnerAccountID: admin.ID,
		Name:           "sharing-dep",
		ServedName:     "sharing-dep",
		NodeID:         node.ID,
		State:          DeployActive,
		YieldPolicy:    yieldpolicy.Idle,
	}
	if err := st.DB().Create(&dep).Error; err != nil {
		t.Fatal(err)
	}
	inst := Instance{
		TenantID:     DefaultTenantID,
		UUID:         "inst-ro-1",
		DeploymentID: dep.ID,
		NodeID:       node.ID,
		State:        proto.InstRunning,
	}
	if err := st.DB().Create(&inst).Error; err != nil {
		t.Fatal(err)
	}

	if _, err := st.LoadPushedState(ctx); err != nil {
		t.Fatalf("LoadPushedState on replicated readDB: %v", err)
	}

	work, err := st.NodeFleetWork(ctx, nil)
	if err != nil {
		t.Fatalf("NodeFleetWork on replicated readDB: %v", err)
	}
	if len(work) != 1 || work[0].ActiveInstances != 1 {
		t.Fatalf("NodeFleetWork = %+v, want 1 node with 1 active instance", work)
	}

	busy, err := st.busyNodes(ctx, nil)
	if err != nil {
		t.Fatalf("busyNodes on replicated readDB: %v", err)
	}
	if !busy[node.ID] {
		t.Fatalf("busyNodes = %v, want node %d marked busy", busy, node.ID)
	}

	sharingDeps, err := st.SharingDeployments()
	if err != nil {
		t.Fatalf("SharingDeployments on replicated readDB: %v", err)
	}
	if len(sharingDeps) != 1 || sharingDeps[0].ID != dep.ID {
		t.Fatalf("SharingDeployments = %+v, want dep %d", sharingDeps, dep.ID)
	}

	kept := NewKeptInstances(time.Minute)
	keptRows, _, _, err := st.SharingInstancesKept(kept, []uint{dep.ID})
	if err != nil {
		t.Fatalf("SharingInstancesKept on replicated readDB: %v", err)
	}
	if len(keptRows) != 1 || keptRows[0].UUID != inst.UUID {
		t.Fatalf("SharingInstancesKept = %+v, want %q", keptRows, inst.UUID)
	}

	users, total, err := st.InTenant(DefaultTenantID).UserPage(0, 10)
	if err != nil {
		t.Fatalf("UserPage on replicated readDB: %v", err)
	}
	if total == 0 || len(users) == 0 {
		t.Fatalf("UserPage = (%d rows, total=%d), want seeded admin", len(users), total)
	}

	nodes, err := st.ListNodes()
	if err != nil {
		t.Fatalf("ListNodes on replicated readDB: %v", err)
	}
	if len(nodes) != 1 || nodes[0].UUID != node.UUID {
		t.Fatalf("ListNodes = %+v, want %q", nodes, node.UUID)
	}

	tables, err := st.ExtensionTables("quota")
	if err != nil {
		t.Fatalf("ExtensionTables(quota): %v", err)
	}
	if err := tables.Write(func(tx *gorm.DB) error {
		return tx.Create(&quotaItem{Key: "k1"}).Error
	}); err != nil {
		t.Fatalf("ExtensionTables.Write: %v", err)
	}
	var keys []string
	if err := tables.Read(func(db *gorm.DB) error {
		return db.Model(&quotaItem{}).Order("id").Pluck("key", &keys).Error
	}); err != nil {
		t.Fatalf("ExtensionTables.Read on replicated readDB: %v", err)
	}
	if len(keys) != 1 || keys[0] != "k1" {
		t.Fatalf("ExtensionTables.Read keys = %v, want [k1]", keys)
	}
	if err := tables.Read(func(db *gorm.DB) error {
		return db.Create(&quotaItem{Key: "k2"}).Error
	}); !errors.Is(err, errWriteNeedsTransaction) {
		t.Fatalf("write inside ExtensionTables.Read = %v, want errWriteNeedsTransaction", err)
	}
}
