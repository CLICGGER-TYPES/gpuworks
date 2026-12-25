package api

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/featuregate"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Tenants (ADR 0136 decision 11), all tenants.manage, a platform
// administrator's:
//
//   - GET /api/v1/tenants lists every tenant, the default tenant first, or
//     one page of them with page or page_size, with the list's actions and,
//     when no tenant can be created now, the refusal POST would answer;
//   - POST /api/v1/tenants {slug, name, admin?} creates one, with its first
//     administrator when admin is given, all or nothing (201);
//   - GET /api/v1/tenants/{id} reads one;
//   - PATCH /api/v1/tenants/{id} {name} renames one: the slug never changes;
//   - POST /api/v1/tenants/{id}/disable {reason} and
//     POST /api/v1/tenants/{id}/enable change its state (ADR 0100 decision
//     5, tenants_state.go).
//
// A tenant is created against the tenant capacity compiled modules push
// (tenant_capacity@1, decision 11.4). Under a server limit creating and
// renaming are changes; a limit that refuses only growth serves them, since
// a tenant holds nothing (decision 11.5). Enabling is a change too, and
// disabling only takes access away, so it is served under any limit (ADR
// 0100 decision 6).

// tenantDTO is t as a platform administrator sees it; changes says whether
// the server's limit lets a tenant be changed now (platformChangeRefusal).
func tenantDTO(t store.TenantSummary, changes bool) dto.Tenant {
	out := dto.Tenant{ID: uint64(t.ID), Slug: t.Slug, Name: t.Name, State: dto.TenantEnabled, CreatedAt: t.CreatedAt, SignInPath: tenantSignInPath(t),
		Actions: dto.TenantActions{CanRename: changes, CanDisable: t.ID != store.DefaultTenantID}}
	if t.Disabled != nil {
		out.State = dto.TenantDisabled
		out.Disable = &dto.TenantDisable{Reason: t.Disabled.Reason, DisabledAt: t.Disabled.Since}
		out.Actions.CanDisable, out.Actions.CanEnable = false, changes
	}
	return out
}

// tenantSignInPath is the console page t's users sign in on: /login for the
// default tenant and /t/<slug>/login for any other (ADR 0136 decision 3).
func tenantSignInPath(t store.TenantSummary) string {
	if t.ID == store.DefaultTenantID {
		return "/login"
	}
	return "/t/" + t.Slug + "/login"
}

func tenantDTOs(rows []store.TenantSummary, changes bool) []dto.Tenant {
	out := make([]dto.Tenant, len(rows))
	for i, row := range rows {
		out[i] = tenantDTO(row, changes)
	}
	return out
}

// tenantCapacityNotSet is the capacity without pushed state: only the
// default tenant (ADR 0136 decision 11.4, amended 2026-12-13).
var tenantCapacityNotSet = &store.TenantLimit{Max: 1,
	Refuse: messages.NewProductError(messages.ErrorTenantCapacityNotSet, messages.TenantCapacityNotSetFallback, nil)}

// tenantCapacity is the tenant capacity in force, nil for none.
func (a *apiHandlers) tenantCapacity() *store.TenantLimit {
	if a.d.Extensions.TenantCapacity == nil {
		return tenantCapacityNotSet
	}
	return a.d.Extensions.TenantCapacity()
}

// tenantCreateRefusal is what POST /api/v1/tenants would answer now
// instead of creating a tenant, given the tenants there are: the server's
// limit, which refuses it before the handler as a change, then the tenant
// capacity; nil when a tenant can be created.
func (a *apiHandlers) tenantCreateRefusal(tenants int64) *messages.ProductError {
	if refusal := a.platformChangeRefusal(); refusal != nil {
		return refusal
	}
	if c := a.tenantCapacity(); c != nil && (c.NotRead || tenants >= c.Max) {
		return c.Refuse
	}
	return nil
}

// tenancyInUse reports whether the console names tenants to claims at all
// (ADR 0136 decisions 11.7 and 11.10, amended and added 2026-12-13): the
// caller is outside the default tenant, a tenant can be created now, or one
// besides the default tenant exists. An installation that cannot create
// tenants and never did names none: it shows neither the tenants page nor
// the tenant in the account menu; one that has tenants keeps both. The
// existence is one read along the primary key, made only for a caller in the
// default tenant, only when no tenant can be created, and only until it
// finds one: tenants are never deleted, so a found tenant is latched. A
// failed read names nothing and is logged unless the request went away: the
// rest of the manifest still answers, and the next read asks again.
func (a *apiHandlers) tenancyInUse(ctx context.Context, claims auth.Claims) bool {
	if a.d.Store == nil {
		return false
	}
	if !claims.InDefaultTenant() || a.otherTenantSeen.Load() || a.tenantCreateRefusal(1) == nil {
		return true
	}
	page, err := a.d.Store.TenantDirectory(ctx, store.DefaultTenantID, 1)
	if err != nil {
		if a.d.Log != nil && ctx.Err() == nil {
			a.d.Log.Warn("console manifest: reading whether a tenant besides the default exists failed", "error", err)
		}
		return false
	}
	if len(page.Tenants) == 0 {
		return false
	}
	a.otherTenantSeen.Store(true)
	return true
}

// platformChangeRefusal is the refusal the server's limit gives every
// change to a tenant before its handler (ADR 0102), nil while it is not
// limited. Creating and renaming are both changes.
func (a *apiHandlers) platformChangeRefusal() *messages.ProductError {
	if limiter := a.d.Extensions.Platform; limiter != nil {
		if limit := limiter.PlatformLimit(); limit.Access != featuregate.Full {
			return platformRefusal(limit)
		}
	}
	return nil
}

// tenantListState is the list's actions and create refusal.
func (a *apiHandlers) tenantListState(tenants int64) dto.TenantListState {
	refusal := a.tenantCreateRefusal(tenants)
	out := dto.TenantListState{Actions: dto.TenantListActions{CanCreate: refusal == nil}}
	if refusal != nil {
		out.CreateRefusal = &dto.ProductMessage{Code: refusal.Code(), Params: refusal.Params(), Message: refusal.Error()}
	}
	return out
}

// listTenants answers every tenant, or the page q asks for, reading only
// that page and the count. No filter is taken: q and state are refused.
func (a *apiHandlers) listTenants(w http.ResponseWriter, r *http.Request) {
	if a.d.Store == nil {
		writeProductError(w, http.StatusServiceUnavailable, ErrorAuthNotConfigured, "management auth is not configured", nil)
		return
	}
	q, err := parseListQuery(r, nil)
	if err == nil && r.URL.Query().Has("q") {
		err = listFilterError("q", r.URL.Query().Get("q"))
	}
	if err == nil && r.URL.Query().Has("state") {
		err = listFilterError("state", r.URL.Query().Get("state"))
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	ctx := r.Context()
	if q.paged {
		rows, total, err := a.d.Store.TenantPage(ctx, q.offset(), q.pageSize)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, http.StatusOK, dto.TenantPage{
			ListPage:        dto.ListPage[dto.Tenant]{Items: tenantDTOs(rows, a.platformChangeRefusal() == nil), Page: q.page, PageSize: q.pageSize, Total: int(total)},
			TenantListState: a.tenantListState(total)})
		return
	}
	var rows []store.TenantSummary
	for cursor := store.TenantID(0); ; {
		page, err := a.d.Store.TenantDirectory(ctx, cursor, store.MaxTenantReadBatch)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		rows = append(rows, page.Tenants...)
		if page.Next == 0 {
			break
		}
		cursor = page.Next
	}
	writeJSON(w, http.StatusOK, dto.TenantList{List: dto.NewList(tenantDTOs(rows, a.platformChangeRefusal() == nil)), TenantListState: a.tenantListState(int64(len(rows)))})
}

// tenantCapacityRetryAfter is when a creation refused because the
// capacity in force is not read yet may be sent again.
const tenantCapacityRetryAfter = time.Second

// createTenant creates a tenant and, when the body names one, its first
// administrator. The refusals of the administrator are those of POST
// /api/v1/users; the tenancy records of this server's data files are raised
// before the answer (decision 11.6).
func (a *apiHandlers) createTenant(w http.ResponseWriter, r *http.Request) {
	if a.d.Store == nil {
		writeProductError(w, http.StatusServiceUnavailable, ErrorAuthNotConfigured, "management auth is not configured", nil)
		return
	}
	var req dto.CreateTenantRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	n := store.NewTenant{Slug: req.Slug, Name: req.Name}
	if req.Admin != nil {
		if req.Admin.Password != "" && a.localPasswordRefused(w) {
			return
		}
		n.Admin = &store.NewTenantAdmin{Username: req.Admin.Username, DisplayName: req.Admin.DisplayName, Password: req.Admin.Password}
	}
	created, err := a.d.Store.CreateTenant(r.Context(), n, a.tenantCapacity)
	var refusal *messages.ProductError
	switch {
	case errors.Is(err, store.ErrTenantSlugInvalid):
		writeProductError(w, http.StatusBadRequest, ErrorTenantSlugInvalid,
			"a slug is 2 to 32 characters of a-z, 0-9 and -, starting with a letter and not ending with -",
			map[string]any{"min": store.MinTenantSlug, "max": store.MaxTenantSlug})
		return
	case errors.Is(err, store.ErrTenantNameInvalid):
		writeTenantNameInvalid(w)
		return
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
	case errors.Is(err, store.ErrTenantCapacityReached) && errors.As(err, &refusal):
		writeErr(w, http.StatusConflict, refusal)
		return
	case errors.Is(err, store.ErrTenantCapacityNotRead) && errors.As(err, &refusal):
		// Refused before anything was written, and the capacity is read
		// within a moment: a refusal, retryable after a second (ADR 0147
		// decision 2).
		writeErr(w, http.StatusServiceUnavailable, messages.Retryable(refusal.Code(), tenantCapacityRetryAfter, refusal.Params(), refusal.Error()).Wrapping(err))
		return
	case errors.Is(err, store.ErrTenantSlugTaken):
		writeProductError(w, http.StatusConflict, ErrorTenantSlugTaken, "another tenant has this slug", map[string]any{"slug": req.Slug})
		return
	case err != nil:
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if err := a.serverSettings().RaiseDataFileTenancy(store.TenancyMarkerVersion); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if a.d.Log != nil {
		actor, _ := a.claimsFromRequest(r)
		attrs := []any{"action", "create", "actor_user_id", actor.UserID, "tenant_id", uint64(created.Tenant.ID), "slug", created.Tenant.Slug}
		if created.Admin != nil {
			attrs = append(attrs, "admin_user_id", created.Admin.ID)
		}
		a.d.Log.Info("tenant changed", attrs...)
	}
	out := dto.CreatedTenant{Tenant: tenantDTO(created.Tenant, a.platformChangeRefusal() == nil)}
	if created.Admin != nil {
		tenant := a.d.Store.InTenant(created.Tenant.ID)
		items, err := userDTOs(tenant, []store.User{*created.Admin})
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		out.Admin = &items[0]
	}
	writeJSON(w, http.StatusCreated, out)
}

// getTenant reads one tenant.
func (a *apiHandlers) getTenant(w http.ResponseWriter, r *http.Request) {
	t, ok := a.tenantFromPath(w, r)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, tenantDTO(t, a.platformChangeRefusal() == nil))
}

// renameTenant sets a tenant's name: {name}.
func (a *apiHandlers) renameTenant(w http.ResponseWriter, r *http.Request) {
	if a.d.Store == nil {
		writeProductError(w, http.StatusServiceUnavailable, ErrorAuthNotConfigured, "management auth is not configured", nil)
		return
	}
	id, ok := pathID(w, r, "id", ErrorTenantNotFound)
	if !ok {
		return
	}
	var req dto.RenameTenantRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if req.Name == nil {
		writeTenantNameInvalid(w)
		return
	}
	t, err := a.d.Store.RenameTenant(r.Context(), store.TenantID(id), *req.Name)
	switch {
	case errors.Is(err, store.ErrTenantNameInvalid):
		writeTenantNameInvalid(w)
		return
	case errors.Is(err, store.ErrTenantNotFound):
		writeTenantNotFound(w, id)
		return
	case err != nil:
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if a.d.Log != nil {
		actor, _ := a.claimsFromRequest(r)
		a.d.Log.Info("tenant changed", "action", "rename", "actor_user_id", actor.UserID, "tenant_id", uint64(t.ID))
	}
	writeJSON(w, http.StatusOK, tenantDTO(t, a.platformChangeRefusal() == nil))
}

// tenantFromPath reads the tenant the path's id names, answering 404
// TENANT_NOT_FOUND when there is none.
func (a *apiHandlers) tenantFromPath(w http.ResponseWriter, r *http.Request) (store.TenantSummary, bool) {
	if a.d.Store == nil {
		writeProductError(w, http.StatusServiceUnavailable, ErrorAuthNotConfigured, "management auth is not configured", nil)
		return store.TenantSummary{}, false
	}
	id, ok := pathID(w, r, "id", ErrorTenantNotFound)
	if !ok {
		return store.TenantSummary{}, false
	}
	t, err := a.d.Store.TenantByID(r.Context(), store.TenantID(id))
	if errors.Is(err, store.ErrTenantNotFound) {
		writeTenantNotFound(w, id)
		return store.TenantSummary{}, false
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return store.TenantSummary{}, false
	}
	return t, true
}

func writeTenantNotFound(w http.ResponseWriter, id uint) {
	writeProductError(w, http.StatusNotFound, ErrorTenantNotFound, "no tenant has this id", map[string]any{"tenant_id": id})
}

func writeTenantNameInvalid(w http.ResponseWriter) {
	writeProductError(w, http.StatusBadRequest, ErrorTenantNameInvalid,
		"name is required: 1 to 128 characters without control characters", map[string]any{"max": store.MaxTenantName})
}

// tenantRoutes mounts /api/v1/tenants (ADR 0136 decision 11, ADR 0100
// decision 5): tenants.manage, a platform administrator's, from a login
// session like the accounts.
func (a *apiHandlers) tenantRoutes(r chi.Router) {
	r.Use(a.managementAuth, sessionOnly)
	r.Get("/tenants", a.listTenants)
	r.Post("/tenants", a.createTenant)
	r.Get("/tenants/{id}", a.getTenant)
	r.Patch("/tenants/{id}", a.renameTenant)
	r.Post("/tenants/{id}/disable", a.disableTenant)
	r.Post("/tenants/{id}/enable", a.enableTenant)
}
