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

// signInStartPage is the tenant whose sign-in page a sign-in through an
// identity source starts from: the one /auth/sign-in/start names by ?tenant=,
// the default tenant when it names none or an empty one; found is false when
// no tenant has the slug, or the parameter is given more than once.
func (a *apiHandlers) signInStartPage(r *http.Request) (page store.TenantSummary, found bool, err error) {
	values := r.URL.Query()["tenant"]
	switch len(values) {
	case 0:
		return store.TenantSummary{ID: store.DefaultTenantID}, true, nil
	case 1:
		return a.signInTenant(r.Context(), values[0])
	}
	return store.TenantSummary{}, false, nil
}

// signInPage is a sign-in page that asks for its options.
type signInPage struct {
	// tenant is the page's; only its ID is set for the default tenant's
	// /login, which is not looked up.
	tenant store.TenantSummary
	// named: the page named its tenant by slug; /login does not.
	named bool
	// shown is the tenant the page tells its visitor, nil for none.
	shown *dto.SignInTenant
}

// signInPageTenant reads the tenant query parameter of the sign-in
// options: the default tenant's /login when the page names none;
// 400 FIELD_INVALID when it is given more than once and 404
// TENANT_NOT_FOUND when no tenant has the slug, both answered here with ok
// false. Knowing a slug shows the tenant's name; there is no list of
// tenants (ADR 0136 decision 3). An installation that names no tenants
// (tenancyInUse, ADR 0136 decision 11.10) answers its default tenant's
// page as /login: the form signs in to it, and the page names no tenant.
func (a *apiHandlers) signInPageTenant(w http.ResponseWriter, r *http.Request) (page signInPage, ok bool) {
	values, present := r.URL.Query()["tenant"]
	if !present {
		return signInPage{tenant: store.TenantSummary{ID: store.DefaultTenantID}}, true
	}
	if len(values) != 1 {
		writeProductError(w, http.StatusBadRequest, ErrorFieldInvalid, "tenant must be given once", map[string]any{"field": "tenant"})
		return signInPage{}, false
	}
	var tenant store.TenantSummary
	found := false
	if values[0] != "" {
		var err error
		if tenant, found, err = a.signInTenant(r.Context(), values[0]); err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return signInPage{}, false
		}
	}
	if !found {
		writeProductError(w, http.StatusNotFound, ErrorTenantNotFound, "no tenant has this slug", map[string]any{"slug": values[0]})
		return signInPage{}, false
	}
	// A tenant besides the default already shows that tenants are in use.
	if tenant.ID == store.DefaultTenantID && !a.tenancyInUse(r.Context(), auth.Claims{}) {
		return signInPage{tenant: tenant, named: true}, true
	}
	return signInPage{tenant: tenant, named: true, shown: &dto.SignInTenant{Slug: tenant.Slug, Name: tenant.Name}}, true
}
