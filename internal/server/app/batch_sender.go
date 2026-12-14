package app

import (
	"context"
	"errors"
	"net/http"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/batch"
	"gpuworks.ai/gpuworks/internal/server/proxy"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/uxrecord"
)

// batchSender sends a batch's requests through the gateway in process, as the
// batch owner's: routing, the wake hold and the accounting of a client's
// request, so a batch is traffic of the deployment it reaches.
type batchSender struct {
	proxy *proxy.Proxy
}

func (s batchSender) Send(ctx context.Context, owner batch.Owner, path string, body []byte) batch.Reply {
	// The request acts in the batch's tenant (ADR 0099 decision 4).
	r := s.proxy.Do(ctx, uxrecord.Caller{APIKeyID: owner.APIKeyID, UserID: owner.UserID, TenantID: uint(batchTenant(owner.TenantID)), Source: uxrecord.SourceBatch}, path, body, proxy.WithPriorityClass(owner.PriorityClass))
	return batch.Reply{Status: r.Status, RequestID: r.RequestID, Body: r.Body, RetryAfter: r.RetryAfter, TooLarge: r.TooLarge, Err: r.Err}
}

// priorityClassExists says whether a request priority class of the name
// exists, for a batch created with one.
func priorityClassExists(st *store.Store) batch.PriorityClasses {
	return func(name string) (bool, error) {
		table, err := st.PriorityClassTable()
		if err != nil {
			return false, err
		}
		_, ok := table.ByName(name)
		return ok, nil
	}
}

// batchAuth names the caller of a batch or file request from its API key, as
// the gateway does for a model request, and the claims of the key's
// account that its route's action is checked against: the owner's role and
// tenant and the action restrictions in force (ADR 0101 decision 2).
// restrictions reads the restrictions once per request; it may answer nil.
func batchAuth(px *proxy.Proxy, restrictions func() *auth.ActionRestrictions) batch.Authenticate {
	return func(r *http.Request) (batch.Owner, auth.Claims, error) {
		caller, key, err := px.IdentifyKey(r)
		if errors.Is(err, store.ErrTenantDisabled) {
			return batch.Owner{}, auth.Claims{}, batch.ErrTenantDisabled
		}
		if errors.Is(err, store.ErrUserDisabled) {
			return batch.Owner{}, auth.Claims{}, batch.ErrUserDisabled
		}
		if errors.Is(err, store.ErrInvalidAPIKey) {
			return batch.Owner{}, auth.Claims{}, batch.ErrInvalidAPIKey
		}
		if err != nil {
			return batch.Owner{}, auth.Claims{}, err
		}
		claims := auth.Claims{UserID: key.UserID, Role: key.Role, TenantID: key.TenantID, Restrictions: restrictions()}
		// The batch acts in the key's tenant; a request the gateway accepted
		// without a key acts in the default tenant.
		return batch.Owner{TenantID: uint(batchTenant(key.TenantID)), UserID: caller.UserID, APIKeyID: caller.APIKeyID}, claims, nil
	}
}

// ActionRestrictions are the action restrictions pushed state holds now
// (ADR 0101 decision 5), which every management request and every /v1
// batch request reads once: one atomic load. Nil before the extensions
// started or while no row is in force. Contract tests measure the check
// against it.
func (a *App) ActionRestrictions() *auth.ActionRestrictions {
	if a.ext == nil {
		return nil
	}
	if state := a.ext.state.Load(); state != nil {
		return state.ActionRestrictions()
	}
	return nil
}
