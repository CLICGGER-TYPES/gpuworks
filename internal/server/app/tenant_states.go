package app

import (
	"context"
	"time"
)

// tenantStatesEvery is how often a member reads the tenant states again: the
// bound ADR 0100 decision 7 states for a disable or enable written through
// another member.
const tenantStatesEvery = time.Minute

// followTenantStates builds this member's snapshot of the disabled tenants
// and reads it again every tenantStatesEvery until ctx ends. A check that
// runs before the first build builds it itself (store.TenantRefusal), so no
// request is answered from an empty snapshot; a read that fails keeps the
// snapshot it had and is logged.
func (a *App) followTenantStates(ctx context.Context) {
	if err := a.store.LoadTenantStates(ctx); err != nil && ctx.Err() == nil {
		a.log.Warn("cannot read the tenant states; trying again in a minute", "err", err)
	}
	a.store.RefreshTenantStates(ctx, tenantStatesEvery, func(err error) {
		a.log.Warn("cannot read the tenant states; keeping the last ones read", "err", err)
	})
}
