package api

import (
	"errors"
	"net/http"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// disableTenant disables a tenant (ADR 0100 decision 5): {reason}, admin,
// policy or security. Its management sessions are deleted in the same
// write; its sign-ins, platform tokens and API keys are refused with
// TENANT_DISABLED, at once in this process and within a minute in any other
// (decision 7), and its new work is refused while what runs keeps running.
// The default tenant is TENANT_DEFAULT_PROTECTED. A disabled tenant is
// answered as it is. It takes access away, so it is served under any limit
// of the server (platformReducingWrites).
func (a *apiHandlers) disableTenant(w http.ResponseWriter, r *http.Request) {
	id, ok := a.tenantStateID(w, r)
	if !ok {
		return
	}
	var req dto.DisableTenantRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	t, err := a.d.Store.DisableTenant(r.Context(), store.TenantID(id), req.Reason)
	switch {
	case errors.Is(err, store.ErrTenantDefaultProtected):
		writeProductError(w, http.StatusConflict, ErrorTenantDefaultProtected, "the default tenant cannot be disabled", nil)
		return
	case errors.Is(err, store.ErrStateReasonInvalid):
		writeProductError(w, http.StatusBadRequest, ErrorStateReasonInvalid, "reason must be admin, policy or security", map[string]any{"reason": req.Reason})
		return
	}
	a.answerTenantState(w, r, id, t, err, "disable")
}

// enableTenant enables a tenant: each of its accounts is back in the state
// it had. An enabled tenant is answered as it is. It gives access back, so
// a limit of the server refuses it as a change, before this handler.
func (a *apiHandlers) enableTenant(w http.ResponseWriter, r *http.Request) {
	id, ok := a.tenantStateID(w, r)
	if !ok {
		return
	}
	t, err := a.d.Store.EnableTenant(r.Context(), store.TenantID(id))
	a.answerTenantState(w, r, id, t, err, "enable")
}

// tenantStateID is the tenant id of a state change's path.
func (a *apiHandlers) tenantStateID(w http.ResponseWriter, r *http.Request) (uint, bool) {
	if a.d.Store == nil {
		writeProductError(w, http.StatusServiceUnavailable, ErrorAuthNotConfigured, "management auth is not configured", nil)
		return 0, false
	}
	return pathID(w, r, "id", ErrorTenantNotFound)
}

// answerTenantState answers a state change of tenant id with the tenant as
// it is now, and logs who changed it.
func (a *apiHandlers) answerTenantState(w http.ResponseWriter, r *http.Request, id uint, t store.TenantSummary, err error, action string) {
	switch {
	case errors.Is(err, store.ErrTenantNotFound):
		writeTenantNotFound(w, id)
		return
	case err != nil:
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if a.d.Log != nil {
		actor, _ := a.claimsFromRequest(r)
		a.d.Log.Info("tenant changed", "action", action, "actor_user_id", actor.UserID, "tenant_id", uint64(t.ID))
	}
	writeJSON(w, http.StatusOK, tenantDTO(t, a.platformChangeRefusal() == nil))
}
