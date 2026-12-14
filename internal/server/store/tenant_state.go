package store

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

// Tenant states (ADR 0100 decision 5): the snapshot every request check
// reads, and what follows a state write. The state is read and written
// only in account_state.go (the budget account_state_reads_outside_refusal);
// nothing here names a state column or field.

var (
	// ErrTenantDisabled: the tenant is disabled. It is the TENANT_DISABLED
	// product error itself, built once, so a caller that reports a refusal's
	// code (the automation's failed orders) reports this one without a
	// mapping of its own.
	ErrTenantDisabled error = messages.TenantDisabled()
	// ErrTenantDefaultProtected: the default tenant cannot be disabled
	// (TENANT_DEFAULT_PROTECTED).
	ErrTenantDefaultProtected = errors.New("the default tenant cannot be disabled")
)

// TenantDisable is a tenant's disable: why, and since when.
type TenantDisable struct {
	Reason string
	Since  time.Time
}

func tenantSummaries(rows []tenantRow) []TenantSummary {
	out := make([]TenantSummary, len(rows))
	for i, r := range rows {
		out[i] = r.summary()
	}
	return out
}

// tenantStateCache is the snapshot of the disabled tenants every check
// reads (ADR 0100 decision 7): one atomic load and a map lookup, never the
// Store. It is built from tenants on first use (the server reads it before
// it serves, LoadTenantStates), rebuilt in this process after each
// committed state write, and read again every minute (RefreshTenantStates)
// for the writes of other processes. A tenant missing from it is enabled:
// every tenant is created enabled (CreateTenant writes no state) and only
// DisableTenant puts one in, so the only lag is another process's disable
// until the next read, at most a minute.
type tenantStateCache struct {
	disabled atomic.Pointer[map[TenantID]struct{}]
	// load serializes the builds, so a build that read before a commit
	// cannot store over the one after it.
	load sync.Mutex
}

// RefreshTenantStates reads the tenant states again every every until ctx
// ends, so another process's disable or enable reaches this one within it.
// A failed read keeps the snapshot it had and is tried again next time.
func (s *Store) RefreshTenantStates(ctx context.Context, every time.Duration, failed func(error)) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := s.LoadTenantStates(ctx); err != nil && failed != nil && ctx.Err() == nil {
				failed(err)
			}
		}
	}
}

// TenantRefusal is ErrTenantDisabled for a disabled tenant and nil
// otherwise, from the snapshot: no allocation on the allow path. The
// default tenant is never disabled. A snapshot that cannot be built refuses
// with the read's error.
//
// A tenant missing from the snapshot reads as enabled, and that is right,
// not a gap: every tenant is created enabled (CreateTenant writes no
// state), and only
// DisableTenant puts a tenant into the snapshot, rebuilding it in the same
// process right after its commit. So a tenant created after the snapshot
// was read is enabled, and the one thing the snapshot can miss is a disable
// committed by another process, for at most the minute until its next read
// (ADR 0100 decision 7). TestATenantMissingFromTheSnapshotIsEnabled pins it.
func (s *Store) TenantRefusal(id TenantID) error {
	if id == DefaultTenantID {
		return nil
	}
	m := s.tenantStates.disabled.Load()
	if m == nil {
		if err := s.LoadTenantStates(context.Background()); err != nil {
			return err
		}
		m = s.tenantStates.disabled.Load()
	}
	if _, off := (*m)[id]; off {
		return ErrTenantDisabled
	}
	return nil
}

// deploymentTenantRefusalTx is tenantRefusalTx for the tenant of
// deployment id, read in db: the new work of a deployment (a start, more
// replicas) is refused while its tenant is disabled (decision 5). A
// deployment that is not there is no refusal; the write that follows finds
// it gone.
func deploymentTenantRefusalTx(db *gorm.DB, id uint) error {
	var tenants []TenantID
	if err := acrossTenants(db).db.Model(&Deployment{}).Where("id = ?", id).Limit(1).Pluck("tenant_id", &tenants).Error; err != nil {
		return fmt.Errorf("read deployment tenant: %w", err)
	}
	if len(tenants) == 0 {
		return nil
	}
	return tenantRefusalTx(db, tenants[0])
}

// tenantChanged runs after the commit of a tenant's state write: this
// process's snapshot is rebuilt at once (a failed read leaves the next
// minute's to do it, and a disable is put in directly so it holds here
// meanwhile), the deleted sessions' streams end, and tenant_state is
// published.
func (s *Store) tenantChanged(id TenantID, state TenantState, sessions []ManagementSession) {
	if err := s.LoadTenantStates(context.Background()); err != nil && state == TenantStateDisabled {
		s.holdDisabled(id)
	}
	for _, session := range sessions {
		s.publishManagementSession(session.TokenHash, "tenant-disabled")
	}
	s.publishTenantState(id, state)
}

// holdDisabled puts tenant id into the snapshot this process holds, when
// its rebuild after a disable failed. A snapshot never built is left unbuilt:
// a set of this tenant alone would read every other disabled tenant as
// enabled, while an unbuilt one is read again, and refuses, at each check.
func (s *Store) holdDisabled(id TenantID) {
	s.tenantStates.load.Lock()
	defer s.tenantStates.load.Unlock()
	old := s.tenantStates.disabled.Load()
	if old == nil {
		return
	}
	m := make(map[TenantID]struct{}, len(*old)+1)
	for k := range *old {
		m[k] = struct{}{}
	}
	m[id] = struct{}{}
	s.tenantStates.disabled.Store(&m)
}
