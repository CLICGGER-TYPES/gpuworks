package api

import (
	"errors"
	"net/http"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Display names (ADR 0135). An administrator names any account of the
// tenant (users.manage); an account linked to no external identity names
// itself. The name is not unique and never used to find an account.

// displayNameRequest decodes the body of a display-name write and answers the
// value, or writes 400 DISPLAY_NAME_INVALID when display_name is missing.
func displayNameRequest(w http.ResponseWriter, r *http.Request) (string, bool) {
	var req dto.DisplayNameRequest
	if !decodeJSONBody(w, r, &req) {
		return "", false
	}
	if req.DisplayName == nil {
		writeDisplayNameInvalid(w)
		return "", false
	}
	return *req.DisplayName, true
}

func writeDisplayNameInvalid(w http.ResponseWriter) {
	writeProductError(w, http.StatusBadRequest, ErrorDisplayNameInvalid,
		"display_name is required: text of at most 128 characters without control characters, \"\" to clear it",
		map[string]any{"max": store.MaxDisplayName})
}

// setUserDisplayName sets an account's display name: {display_name}.
func (a *apiHandlers) setUserDisplayName(w http.ResponseWriter, r *http.Request) {
	id, ok := a.userIDFromPath(w, r)
	if !ok {
		return
	}
	tenant, ok := a.accountTenant(w, r, auth.ActionUsersManage)
	if !ok {
		return
	}
	value, ok := displayNameRequest(w, r)
	if !ok {
		return
	}
	u, err := tenant.SetUserDisplayName(id, value)
	if errors.Is(err, store.ErrDisplayNameInvalid) {
		writeDisplayNameInvalid(w)
		return
	}
	if writeAccountWriteError(w, id, err) {
		return
	}
	a.logAccountChange(r, tenant, "display_name", id, "")
	writeUser(w, tenant, u)
}

// setOwnDisplayName sets the caller's own display name: {display_name}. A
// login session only (sessionOnly), and only for an account linked to no
// external identity. It answers what /auth/me answers.
func (a *apiHandlers) setOwnDisplayName(w http.ResponseWriter, r *http.Request) {
	claims, ok := a.claimsFromRequest(r)
	if !ok {
		writeProductError(w, http.StatusUnauthorized, ErrorAuthenticationRequired, "authentication required", nil)
		return
	}
	value, ok := displayNameRequest(w, r)
	if !ok {
		return
	}
	tenant := a.callerTenant(r)
	u, err := tenant.SetOwnDisplayName(claims.UserID, value)
	switch {
	case errors.Is(err, store.ErrDisplayNameInvalid):
		writeDisplayNameInvalid(w)
		return
	case errors.Is(err, store.ErrDisplayNameFromIdentitySource):
		writeProductError(w, http.StatusForbidden, ErrorDisplayNameSetByIdentitySource,
			"this account is linked to an identity source, which decides its display name; an administrator can change it", nil)
		return
	case errors.Is(err, store.ErrNotFound):
		writeProductError(w, http.StatusUnauthorized, ErrorAuthenticationRequired, "authentication required", nil)
		return
	case err != nil:
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	a.logAccountChange(r, tenant, "display_name", claims.UserID, "")
	claims.DisplayName = u.DisplayName
	me, err := a.meOf(r, claims, true)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, me)
}

// meOf is the caller's own account as /auth/me answers it. session says the
// caller holds a login session, not a platform token: only a session can
// set its display name (the route is sessionOnly), and only for an account
// linked to no external identity, read here.
func (a *apiHandlers) meOf(r *http.Request, claims auth.Claims, session bool) (dto.Me, error) {
	may := false
	methods := []string{}
	if session {
		var err error
		if may, err = a.callerTenant(r).MaySetOwnDisplayName(claims.UserID); err != nil {
			return dto.Me{}, err
		}
		have, err := a.callerTenant(r).MFAMethods(claims.UserID)
		if err != nil {
			return dto.Me{}, err
		}
		methods = mfaMethodNames(have)
	}
	tenant, err := a.d.Store.TenantByID(r.Context(), claimsTenant(claims))
	if err != nil {
		return dto.Me{}, err
	}
	return dto.Me{ID: claims.UserID, Username: claims.Username, DisplayName: claims.DisplayName, Role: claims.Role,
		TemplateMarketLocal:  hasLocalCatalog(a.d.Outside.Marketplace),
		TemplateMarketOnline: a.d.Outside.Marketplace != nil && a.d.Outside.Marketplace.OnlineEnabled(),
		LocalAdmin:           claims.LocalAdmin, CanSetDisplayName: may, PasswordPolicy: passwordPolicy(), MFAMethods: methods,
		Tenant: dto.MeTenant{ID: uint64(tenant.ID), Slug: tenant.Slug, Name: tenant.Name, SignInPath: tenantSignInPath(tenant)}}, nil
}
