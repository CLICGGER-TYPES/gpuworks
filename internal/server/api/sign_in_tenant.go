package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Signing in to a tenant by the slug of its sign-in page, /t/<slug>/login
// (ADR 0136 decision 3.1): the password sign-in names the tenant in its
// body, the page asks for its sign-in options with it, and /auth/me says
// which tenant the session is in.

// signInTenant is the tenant a sign-in page names by slug, the default
// tenant when it names none (read without a lookup); found is false when
// no tenant has the slug.
func (a *apiHandlers) signInTenant(ctx context.Context, slug string) (tenant store.TenantSummary, found bool, err error) {
	if slug == "" {
		return store.TenantSummary{ID: store.DefaultTenantID}, true, nil
	}
	tenant, err = a.d.Store.TenantBySlug(ctx, slug)
	if errors.Is(err, store.ErrTenantNotFound) {
		return store.TenantSummary{}, false, nil
	}
	if err != nil {
		return store.TenantSummary{}, false, err
	}
	return tenant, true, nil
}

// tenantAccount names an account across tenants for the sign-in throttle:
// the bare username in the default tenant, as before there were tenants,
// and the tenant's id with it in any other, so guesses at one tenant's
// "admin" never slow another's.
func tenantAccount(tenant store.TenantID, username string) string {
	if tenant == store.DefaultTenantID {
		return username
	}
	return fmt.Sprintf("%d\x00%s", tenant, username)
}

// unknownTenantAccount names, for the sign-in throttle, an account under a
// slug no tenant has; it starts with a letter, so no tenant's name collides
// with it.
func unknownTenantAccount(slug, username string) string {
	return "slug\x00" + slug + "\x00" + username
}

// signInPageTenant reads the tenant query parameter of the sign-in
// options: nil when the page names none (the default tenant's /login);
// 400 FIELD_INVALID when it is given more than once and 404
// TENANT_NOT_FOUND when no tenant has the slug, both answered here with ok
// false. Knowing a slug shows the tenant's name; there is no list of
// tenants (ADR 0136 decision 3). An installation that names no tenants
// (tenancyInUse, ADR 0136 decision 11.10) answers its default tenant's
// page as /login: the form signs in to it, and the page names no tenant.
func (a *apiHandlers) signInPageTenant(w http.ResponseWriter, r *http.Request) (page *dto.SignInTenant, ok bool) {
	values, present := r.URL.Query()["tenant"]
	if !present {
		return nil, true
	}
	if len(values) != 1 {
		writeProductError(w, http.StatusBadRequest, ErrorFieldInvalid, "tenant must be given once", map[string]any{"field": "tenant"})
		return nil, false
	}
	var tenant store.TenantSummary
	found := false
	if values[0] != "" {
		var err error
		if tenant, found, err = a.signInTenant(r.Context(), values[0]); err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return nil, false
		}
	}
	if !found {
		writeProductError(w, http.StatusNotFound, ErrorTenantNotFound, "no tenant has this slug", map[string]any{"slug": values[0]})
		return nil, false
	}
	// A tenant besides the default already shows that tenants are in use.
	if tenant.ID == store.DefaultTenantID && !a.tenancyInUse(r.Context(), auth.Claims{}) {
		return nil, true
	}
	return &dto.SignInTenant{Slug: tenant.Slug, Name: tenant.Name}, true
}
