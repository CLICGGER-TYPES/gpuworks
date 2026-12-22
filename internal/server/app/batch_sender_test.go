package app

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/batch"
	"gpuworks.ai/gpuworks/internal/server/batch/consoleapi"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/proxy"
	"gpuworks.ai/gpuworks/internal/server/proxy/storeplane"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// batchAuth hands the batch routes the gateway's verdict: batch's own
// ErrInvalidAPIKey for a refused key only, and the store's error, not a
// refusal, for a key that could not be checked.
func TestBatchAuthTellsAnUncheckedKeyFromAnInvalidOne(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, ""), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	key, err := st.InTenant(store.DefaultTenantID).CreateAPIKey("batch", 0)
	if err != nil {
		t.Fatal(err)
	}
	// Registered before the proxy starts: registering a GORM callback
	// recompiles the chain the proxy's route table reads concurrently.
	var armed atomic.Bool
	const hook = "test:batch_auth_key_read"
	if err := st.DB().Callback().Query().Before("gorm:query").Register(hook, func(tx *gorm.DB) {
		if armed.Load() && tx.Statement.Table == "api_keys" {
			tx.AddError(fmt.Errorf("injected leader change: %w", driver.ErrBadConn))
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.DB().Callback().Query().Remove(hook) })
	px := proxy.New(storeplane.New(st), noServingNetworks{}, nil, nil, 0)
	t.Cleanup(px.Close)
	var restrictions *auth.ActionRestrictions
	authenticate := consoleapi.GatewayAuth(px, store.ClassifyBatchAuthError, func() *auth.ActionRestrictions { return restrictions })
	request := func(key string) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/v1/batches", nil)
		if key != "" {
			r.Header.Set("Authorization", "Bearer "+key)
		}
		return r
	}
	if owner, claims, err := authenticate(request(key)); err != nil || owner.APIKeyID == 0 || claims.Role != "" || claims.Restrictions != nil {
		t.Fatalf("valid key = %+v %+v, %v", owner, claims, err)
	}
	for _, presented := range []string{"", "gpw_bogus_secret", key + "x"} {
		if _, _, err := authenticate(request(presented)); !errors.Is(err, batch.ErrInvalidAPIKey) {
			t.Errorf("key %q = %v, want batch.ErrInvalidAPIKey", presented, err)
		}
	}
	// The key of an account carries the account's claims, with the
	// action restrictions in force when it was presented.
	owner := store.User{TenantID: store.DefaultTenantID, Username: "dora", PasswordHash: "x", Role: "user"}
	if err := st.DB().Create(&owner).Error; err != nil {
		t.Fatal(err)
	}
	disabledKey, err := st.InTenant(store.DefaultTenantID).CreateAPIKey("dora", owner.ID)
	if err != nil {
		t.Fatal(err)
	}
	restrictions = auth.NewActionRestrictions([]auth.RestrictionRow{{TenantID: 1, UserID: owner.ID, Allow: []string{"batches.read"}}})
	_, claims, err := authenticate(request(disabledKey))
	if err != nil || claims.UserID != owner.ID || claims.Role != "user" || claims.TenantID != uint(store.DefaultTenantID) || claims.Restrictions != restrictions ||
		!claims.May(auth.ActionBatchesRead) || claims.May(auth.ActionBatchesSubmit) {
		t.Fatalf("member's key claims = %+v, %v", claims, err)
	}
	// The key of a disabled account is batch's ErrUserDisabled, not an
	// invalid key and not a store failure.
	if _, err := st.DisableUser(owner.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := authenticate(request(disabledKey)); !errors.Is(err, batch.ErrUserDisabled) || errors.Is(err, batch.ErrInvalidAPIKey) {
		t.Errorf("disabled account's key = %v, want batch.ErrUserDisabled", err)
	}
	// The key of a disabled tenant's account is batch's ErrTenantDisabled,
	// not an invalid key and not a store failure (ADR 0100 decision 5).
	if err := st.DB().Create(&store.Tenant{ID: 2, Slug: "second", Name: "Second"}).Error; err != nil {
		t.Fatal(err)
	}
	tess, err := st.InTenant(2).CreateLocalUser("tess", "", "tenant-two-password-2026")
	if err != nil {
		t.Fatal(err)
	}
	tenantKey, err := st.InTenant(2).CreateAPIKey("tess", tess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.DisableTenant(context.Background(), 2, store.LockReasonAdmin); err != nil {
		t.Fatal(err)
	}
	if _, _, err := authenticate(request(tenantKey)); !errors.Is(err, batch.ErrTenantDisabled) || errors.Is(err, batch.ErrInvalidAPIKey) {
		t.Errorf("disabled tenant's key = %v, want batch.ErrTenantDisabled", err)
	}
	armed.Store(true)
	// A key not checked before, so no cached check can answer for it.
	other, err := st.InTenant(store.DefaultTenantID).CreateAPIKey("batch-other", 0)
	if err != nil {
		t.Fatal(err)
	}
	unchecked, _, err := authenticate(request(other))
	if err == nil || errors.Is(err, batch.ErrInvalidAPIKey) || unchecked != (batch.Owner{}) {
		t.Fatalf("key the store cannot check = %+v, %v; want the store's error", unchecked, err)
	}
}
