package api

import (
	"errors"
	"net/http"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Local accounts made by an administrator (ADR 0136 decision 1.3), both
// users.manage, in the caller's tenant or, for a platform administrator,
// the one ?tenant_id= names:
//
//   - POST /api/v1/users {username, password?, display_name?} creates a
//     member (201 with the account). Without a password the account has
//     none and signs in through an external identity linked to it later.
//     The administrator role is given by grant-admin alone.
//   - POST /api/v1/users/{id}/password {password} sets another account's
//     password (200 with the account); its sessions end. One's own password
//     changes through POST /api/v1/auth/password, which proves the current
//     one, and a local administrator's is not set by another administrator
//     (store.ErrLocalAdminPasswordReset).
//
// Where only local administrators sign in with a password
// (auth.local_password: local_admin), neither sets a password: 409
// LOCAL_PASSWORD_DISABLED, answered before the account is read.

// localPasswordRefused writes 409 LOCAL_PASSWORD_DISABLED and reports true
// when this server takes local passwords only from local administrators.
func (a *apiHandlers) localPasswordRefused(w http.ResponseWriter) bool {
	if a.currentSessionPolicy().LocalPassword != auth.LocalPasswordLocalAdmin {
		return false
	}
	writeProductError(w, http.StatusConflict, ErrorLocalPasswordDisabled,
		"this server signs users in through an identity source; only local administrators have a password", nil)
	return true
}

// createUser creates a member of the tenant.
func (a *apiHandlers) createUser(w http.ResponseWriter, r *http.Request) {
	if a.d.Store == nil {
		writeProductError(w, http.StatusServiceUnavailable, ErrorAuthNotConfigured, "management auth is not configured", nil)
		return
	}
	tenant, ok := a.accountTenant(w, r, auth.ActionUsersManage)
	if !ok {
		return
	}
	var req dto.CreateUserRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if req.Password != "" && a.localPasswordRefused(w) {
		return
	}
	u, err := tenant.CreateLocalUser(req.Username, req.DisplayName, req.Password)
	switch {
	case errors.Is(err, store.ErrUsernameInvalid):
		writeProductError(w, http.StatusBadRequest, ErrorUsernameInvalid,
			"username must be 1 to 64 characters of plain text without surrounding white space", map[string]any{"max": store.MaxUsername})
		return
	case errors.Is(err, store.ErrDisplayNameInvalid):
		writeDisplayNameInvalid(w)
		return
	case errors.Is(err, auth.ErrPasswordPolicy):
		writePasswordPolicyError(w, err)
		return
	case errors.Is(err, store.ErrUsernameTaken):
		writeProductError(w, http.StatusConflict, messages.ErrorIdentityUsernameTaken,
			"another account of the tenant has this username", map[string]any{"username": req.Username})
		return
	case err != nil:
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	a.logAccountChange(r, tenant, "create", u.ID, "")
	items, err := userDTOs(tenant, []store.User{*u})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusCreated, items[0])
}

// resetUserPassword sets another account's password.
func (a *apiHandlers) resetUserPassword(w http.ResponseWriter, r *http.Request) {
	id, ok := a.userIDFromPath(w, r)
	if !ok {
		return
	}
	tenant, ok := a.accountTenant(w, r, auth.ActionUsersManage)
	if !ok {
		return
	}
	var req dto.ResetPasswordRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if a.localPasswordRefused(w) {
		return
	}
	actor, _ := a.claimsFromRequest(r)
	u, err := tenant.ResetUserPassword(actor.UserID, id, req.Password)
	switch {
	case errors.Is(err, auth.ErrPasswordPolicy):
		writePasswordPolicyError(w, err)
		return
	case errors.Is(err, store.ErrOwnPasswordReset):
		writeProductError(w, http.StatusConflict, ErrorOwnPasswordReset,
			"change your own password with the current one (POST /api/v1/auth/password)", nil)
		return
	case errors.Is(err, store.ErrLocalAdminPasswordReset):
		writeProductError(w, http.StatusConflict, ErrorLocalAdminPasswordReset,
			"a local administrator changes its own password, or an operator resets it with gpuworks reset-password", map[string]any{"id": id})
		return
	}
	if writeAccountWriteError(w, id, err) {
		return
	}
	a.logAccountChange(r, tenant, "reset_password", id, "")
	writeUser(w, tenant, u)
}
