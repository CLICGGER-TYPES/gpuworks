package app

import (
	"context"
	"errors"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/batch"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// The batch service's repository hands the store's refusal of a disabled
// tenant's new batch to the batch package as its own ErrTenantDisabled,
// which the package answers 409 tenant_disabled; nothing is written.
//
//	CGO_ENABLED=0 go test -tags tenantguard -run 'TestBatchRepoHandsOnADisabledTenant|TestBatchAuthTellsAnUncheckedKey' ./internal/server/app/
func TestBatchRepoHandsOnADisabledTenantsRefusal(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, ""), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.DB().Create(&store.Tenant{ID: 2, Slug: "second", Name: "Second"}).Error; err != nil {
		t.Fatal(err)
	}
	tess, err := st.InTenant(2).CreateLocalUser("tess", "", "tenant-two-password-2026")
	if err != nil {
		t.Fatal(err)
	}
	repo := batchRepo{st: st}
	now := time.Now().UTC()
	if err := repo.CreateFile(batch.File{ID: "file-in", TenantID: 2, UserID: tess.ID, Purpose: store.BatchFilePurposeInput, Filename: "in.jsonl", Lines: 1, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DisableTenant(context.Background(), 2, store.LockReasonAdmin); err != nil {
		t.Fatal(err)
	}
	b := batch.Batch{ID: "batch_x", TenantID: 2, UserID: tess.ID, Endpoint: "/v1/chat/completions", InputFileID: "file-in", CompletionWindow: "24h", Status: batch.StatusValidating, Total: 1, CreatedAt: now, ExpiresAt: now.Add(24 * time.Hour)}
	if err := repo.CreateBatch(b); !errors.Is(err, batch.ErrTenantDisabled) {
		t.Fatalf("a disabled tenant's batch = %v, want batch.ErrTenantDisabled", err)
	}
	if _, err := repo.GetBatch(2, "batch_x"); !errors.Is(err, batch.ErrNotFound) {
		t.Fatalf("the refused batch = %v, want none written", err)
	}
}
