package app

import (
	"context"
	"errors"

	"gpuworks.ai/gpuworks/internal/server/memberdata"
	"gpuworks.ai/gpuworks/internal/server/obsfan"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/tenantscope"
)

// dataMembers lists the members a read over member-local data asks
// (memberdata.MemberList): the members this member's route knows. A server
// that is not a cluster member has none, and its reads are whole; a member
// whose route is not up yet cannot say, and its reads are partial.
func (a *App) dataMembers(ctx context.Context) ([]memberdata.Member, error) {
	members, err := a.routeMembers(ctx)
	if errors.Is(err, ErrNotClusterMember) {
		return nil, nil
	}
	return members, err
}

// askDataMember asks member's module over the member route.
func (a *App) askDataMember(ctx context.Context, member memberdata.Member, module string, question []byte) ([]byte, error) {
	return a.askMember(ctx, member.ID, module, question)
}

// reachMembers makes the API's log and metric reads ask every member of a
// control-plane cluster, and lets this member answer theirs (ADR 0120
// decision 4.2).
func (o *observability) reachMembers(a *App) {
	o.fan.Members = a.dataMembers
	o.fan.Ask = a.askDataMember
	o.fan.Scope = requestScope(a.store)
	o.SetStorageCritical(a.storageCritical)
}

// requestScope reads a tenant's deployments and keys from the replicated
// database for a request lookup (ADR 0099 decision 5): a member answering
// another's lookup reads the scope itself, so only the tenant travels.
func requestScope(st *store.Store) obsfan.RequestScope {
	return func(tenant uint) (tenantscope.Deployments, tenantscope.Keys, error) {
		id := store.TenantID(tenant)
		if id == 0 {
			id = store.DefaultTenantID
		}
		handle := st.InTenant(id)
		deployments, err := handle.DeploymentScope()
		if err != nil {
			return tenantscope.Deployments{}, tenantscope.Keys{}, err
		}
		keys, err := handle.KeyScope()
		return deployments, keys, err
	}
}
