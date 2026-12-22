package proxy

import (
	"context"

	"gpuworks.ai/gpuworks/internal/server/proxy/plane"
	"gpuworks.ai/gpuworks/internal/server/uxrecord"
)

// keyScopeKey carries a restricted API key's identity through a /v1 request,
// so every deployment selection on its path (first pick, wake hold, replay)
// stays inside the deployments the key may call.
type keyScopeKey struct{}

func withKeyScope(ctx context.Context, identity plane.APIKeyIdentity) context.Context {
	if !identity.Restricted {
		return ctx
	}
	return context.WithValue(ctx, keyScopeKey{}, &identity)
}

// keyScopeFrom is the request's key scope; nil when it may call every
// deployment (an unrestricted key, the playground, or a request the gateway
// accepted without a key because an administrator opened it).
func keyScopeFrom(ctx context.Context) *plane.APIKeyIdentity {
	identity, _ := ctx.Value(keyScopeKey{}).(*plane.APIKeyIdentity)
	return identity
}

// callerTenant is the tenant a request is routed in (ADR 0099 decision 4):
// its caller's, which the entry that accepted it set (the key's tenant, the
// signed-in account's on the playground, a batch's), and the default tenant
// for one that names none (a request the gateway accepted without a key
// because an administrator opened it).
func callerTenant(caller uxrecord.Caller) plane.TenantID {
	if caller.TenantID == 0 {
		return plane.DefaultTenantID
	}
	return plane.TenantID(caller.TenantID)
}

// requestTenant is callerTenant of the caller ctx carries.
func requestTenant(ctx context.Context) plane.TenantID {
	caller, _ := uxrecord.CallerFrom(ctx)
	return callerTenant(caller)
}

// selectForRequest selects a deployment instance of the request's tenant
// within its key scope, leased for the request's class (admissionFrom), and
// refuses it when busy if it asked to be (busyDeclared).
func (p *Proxy) selectForRequest(ctx context.Context, modelName, affinity string) (*plane.Deployment, target, *refusal, bool) {
	adm := admissionFrom(ctx)
	adm.rejectBusy = busyDeclared(ctx)
	return p.selectScopedDeploymentInstance(requestTenant(ctx), keyScopeFrom(ctx), modelName, affinity, adm)
}
