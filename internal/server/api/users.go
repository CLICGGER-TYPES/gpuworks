package api

import (
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Accounts and external identities (ADR 0085). Administrators list accounts,
// disable and enable them, and link them to (source, subject) pairs of an
// outside identity source. Every change is logged with who made it.

// logAccountChange records an account change: the acting administrator, the
// account, the tenant the account is in (a platform administrator may act
// in another one with ?tenant_id=), the action and, for a link, its source.
// The subject is never logged: it is an identity source's id for a person.
func (a *apiHandlers) logAccountChange(r *http.Request, tenant *store.TenantStore, action string, target uint, source string) {
	if a.d.Log == nil {
		return
	}
	actor, _ := a.claimsFromRequest(r)
	attrs := []any{"action", action, "actor_user_id", actor.UserID, "target_user_id", target, "tenant_id", uint64(tenant.Tenant())}
	if source != "" {
		attrs = append(attrs, "source", source)
	}
	a.d.Log.Info("account changed", attrs...)
}

// userDTO is u as an administrator sees it, with its view (store.AccountViews).
func userDTO(u store.User, v store.AccountView) dto.User {
	out := dto.User{
		ID: u.ID, Username: u.Username, DisplayName: u.DisplayName, Role: u.Role, LocalAdmin: u.IsLocalAdmin(),
		Disabled: v.State == store.AccountDisabled, DisabledAt: v.DisabledSince,
		State: string(v.State), APIKeysActive: v.APIKeysActive, APIKeysUsable: v.APIKeysUsable,
		Actions: dto.UserActions{CanLock: v.Actions.Lock, CanUnlock: v.Actions.Unlock, CanDisable: v.Actions.Disable,
			CanEnable: v.Actions.Enable, CanRevokeAPIKeys: v.Actions.RevokeAPIKeys,
			CanGrantAdmin: v.Actions.GrantAdmin, CanRevokeAdmin: v.Actions.RevokeAdmin, CanResetMFA: v.Actions.ResetMFA},
		MFAMethods: mfaMethodNames(v.MFAMethods),
		CreatedAt:  u.CreatedAt, UpdatedAt: u.UpdatedAt,
	}
	if v.Lock != nil {
		out.Lock = &dto.UserLock{Reason: v.Lock.Reason, LockedAt: v.Lock.Since, Until: v.Lock.Until}
	}
	return out
}

// userDTOs is rows, accounts of tenant, as an administrator sees them.
func userDTOs(tenant *store.TenantStore, rows []store.User) ([]dto.User, error) {
	views, err := tenant.AccountViews(rows)
	if err != nil {
		return nil, err
	}
	out := make([]dto.User, len(rows))
	for i, row := range rows {
		out[i] = userDTO(row, views[i])
	}
	return out, nil
}

// writeUser answers u, an account of tenant, as an administrator sees it.
func writeUser(w http.ResponseWriter, tenant *store.TenantStore, u *store.User) {
	items, err := userDTOs(tenant, []store.User{*u})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, items[0])
}

// callerTenant is the store's handle on the tenant of the request's caller
// (ADR 0094 decision 4): an account of another tenant reads as missing, so
// its id answers 404 USER_NOT_FOUND (ADR 0100 decision 6).
func (a *apiHandlers) callerTenant(r *http.Request) *store.TenantStore {
	claims, _ := a.claimsFromRequest(r)
	tenant := store.DefaultTenantID
	if claims.TenantID != 0 {
		tenant = store.TenantID(claims.TenantID)
	}
	return a.d.Store.InTenant(tenant)
}

func externalIdentityDTO(i store.UserIdentity) dto.ExternalIdentity {
	return dto.ExternalIdentity{
		ID: i.ID, Source: i.Source, Subject: i.Subject,
		CreatedAt: i.CreatedAt, LastSignInAt: i.LastSignInAt,
	}
}

// listUsers answers the tenant's accounts, disabled ones included: an
// administrator manages accounts, and a console has to show what it has
// disabled. With page or page_size it answers one dto.ListPage read from the
// store a page at a time, as the console reads it; without them, every
// account (the original response, kept for scripts). No other filter is
// taken, so q and state are refused rather than ignored.
func (a *apiHandlers) listUsers(w http.ResponseWriter, r *http.Request) {
	if a.d.Store == nil {
		writeUnavailable(w, ErrorAuthNotConfigured, "management auth is not configured", nil)
		return
	}
	tenant, ok := a.accountTenant(w, r, auth.ActionUsersRead)
	if !ok {
		return
	}
	q, err := parseListQuery(r, nil)
	if err == nil && r.URL.Query().Has("q") {
		err = listFilterError("q", r.URL.Query().Get("q"))
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if q.paged {
		a.listUsersPage(w, tenant, q)
		return
	}
	rows, err := tenant.ListUsers()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	items, err := userDTOs(tenant, rows)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, dto.NewList(items))
}

// listUsersPage answers the page q asks for, reading only that page's
// accounts and the tenant's count.
func (a *apiHandlers) listUsersPage(w http.ResponseWriter, tenant *store.TenantStore, q listQuery) {
	rows, total, err := tenant.UserPage(q.offset(), q.pageSize)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	items, err := userDTOs(tenant, rows)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, dto.ListPage[dto.User]{Items: items, Page: q.page, PageSize: q.pageSize, Total: int(total)})
}

// disableUser disables an account: its sessions end at once, and its sign-in,
// platform tokens and inference API keys are refused. The last local
// administrator who can sign in (enabled and not locked) cannot be disabled
// (ADR 0071 decision 11, ADR 0100 decision 4), which also keeps an
// administrator from shutting themselves out by disabling their own account.
func (a *apiHandlers) disableUser(w http.ResponseWriter, r *http.Request) {
	a.setUserDisabled(w, r, true)
}

// enableUser restores a disabled account; its data and keys work again.
func (a *apiHandlers) enableUser(w http.ResponseWriter, r *http.Request) {
	a.setUserDisabled(w, r, false)
}

func (a *apiHandlers) setUserDisabled(w http.ResponseWriter, r *http.Request, disabled bool) {
	id, ok := a.userIDFromPath(w, r)
	if !ok {
		return
	}
	tenant, ok := a.accountTenant(w, r, auth.ActionUsersManage)
	if !ok {
		return
	}
	var (
		u   *store.User
		err error
	)
	if disabled {
		u, err = tenant.DisableUser(id)
	} else {
		u, err = tenant.EnableUser(id)
	}
	if writeAccountWriteError(w, id, err) {
		return
	}
	action := "enable"
	if disabled {
		action = "disable"
	}
	a.logAccountChange(r, tenant, action, id, "")
	writeUser(w, tenant, u)
}

// writeAccountWriteError answers the store's refusal of a state write to
// the account id, or its failure, and reports whether there was one.
func writeAccountWriteError(w http.ResponseWriter, id uint, err error) bool {
	switch {
	case err == nil:
		return false
	case errors.Is(err, store.ErrNotFound):
		writeProductError(w, http.StatusNotFound, ErrorUserNotFound, "no account has this id", map[string]any{"id": id})
	case errors.Is(err, store.ErrLastLocalAdmin):
		writeProductError(w, http.StatusForbidden, ErrorLastLocalAdmin,
			"this is the last local administrator who can sign in; the platform needs one to stay reachable, so it cannot be disabled or locked", nil)
	default:
		writeErr(w, http.StatusInternalServerError, err)
	}
	return true
}

// listUserIdentities answers the account's links to outside identity sources.
func (a *apiHandlers) listUserIdentities(w http.ResponseWriter, r *http.Request) {
	id, ok := a.userIDFromPath(w, r)
	if !ok {
		return
	}
	tenant, ok := a.accountTenant(w, r, auth.ActionUsersRead)
	if !ok {
		return
	}
	if _, err := tenant.UserByID(id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeProductError(w, http.StatusNotFound, ErrorUserNotFound, "no account has this id", map[string]any{"id": id})
			return
		}
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	rows, err := tenant.ExternalIdentities(id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	items := make([]dto.ExternalIdentity, 0, len(rows))
	for _, row := range rows {
		items = append(items, externalIdentityDTO(row))
	}
	writeJSON(w, http.StatusOK, dto.NewList(items))
}

// linkUserIdentity links an existing account to (source, subject). It never
// creates an account and never changes its role: an identity connector cannot
// make anyone an administrator (ADR 0085 decision 5).
func (a *apiHandlers) linkUserIdentity(w http.ResponseWriter, r *http.Request) {
	id, ok := a.userIDFromPath(w, r)
	if !ok {
		return
	}
	tenant, ok := a.accountTenant(w, r, auth.ActionUsersManage)
	if !ok {
		return
	}
	var req dto.ExternalIdentityRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	row, err := tenant.LinkIdentity(id, req.Source, req.Subject)
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeProductError(w, http.StatusNotFound, ErrorUserNotFound, "no account has this id", map[string]any{"id": id})
		return
	case errors.Is(err, store.ErrInvalidIdentity):
		writeProductError(w, http.StatusBadRequest, ErrorExternalIdentityInvalid,
			"source must match [a-z][a-z0-9_]{1,31} and subject must be 1 to 256 bytes", map[string]any{"max_subject": 256})
		return
	case errors.Is(err, store.ErrIdentityTaken):
		writeProductError(w, http.StatusConflict, ErrorExternalIdentityTaken,
			"this external identity is already linked to an account", map[string]any{"source": req.Source, "subject": req.Subject})
		return
	case err != nil:
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	a.logAccountChange(r, tenant, "link", id, row.Source)
	writeJSON(w, http.StatusCreated, externalIdentityDTO(*row))
}

// unlinkUserIdentity removes one of the account's links; a link of another
// account answers 404, so an id cannot be taken away by guessing it.
func (a *apiHandlers) unlinkUserIdentity(w http.ResponseWriter, r *http.Request) {
	id, ok := a.userIDFromPath(w, r)
	if !ok {
		return
	}
	identityID, ok := pathID(w, r, "identityID", ErrorExternalIdentityNotFound)
	if !ok {
		return
	}
	tenant, ok := a.accountTenant(w, r, auth.ActionUsersManage)
	if !ok {
		return
	}
	removed, err := tenant.UnlinkIdentity(id, identityID)
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeProductError(w, http.StatusNotFound, ErrorExternalIdentityNotFound,
			"no external identity of this account has this id", map[string]any{"id": identityID})
		return
	case err != nil:
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	a.logAccountChange(r, tenant, "unlink", id, removed.Source)
	w.WriteHeader(http.StatusNoContent)
}

func (a *apiHandlers) userIDFromPath(w http.ResponseWriter, r *http.Request) (uint, bool) {
	if a.d.Store == nil {
		writeUnavailable(w, ErrorAuthNotConfigured, "management auth is not configured", nil)
		return 0, false
	}
	return pathID(w, r, "id", ErrorUserNotFound)
}

// pathID parses a numeric path parameter. A value that is not a positive
// integer names no resource, so it answers 404 with notFound, the code a
// missing resource of that kind gets, without parameters: an id parameter is
// a number wherever it appears.
func pathID(w http.ResponseWriter, r *http.Request, name, notFound string) (uint, bool) {
	raw := chi.URLParam(r, name)
	var n uint64
	for i := 0; i < len(raw); i++ {
		if raw[i] < '0' || raw[i] > '9' {
			n = 0
			break
		}
		n = n*10 + uint64(raw[i]-'0')
		if n > 1<<32 {
			n = 0
			break
		}
	}
	if n == 0 {
		writeProductError(w, http.StatusNotFound, notFound, "no resource has this id", nil)
		return 0, false
	}
	return uint(n), true
}
