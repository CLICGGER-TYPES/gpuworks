package api

import (
	"errors"
	"net/http"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// The codes of creating, renaming, disabling and enabling tenants (ADR 0136
// decision 11.2, ADR 0100 decision 5).
const (
	// ErrorTenantDisabled: the tenant is disabled (messages).
	ErrorTenantDisabled = messages.ErrorTenantDisabled
	// ErrorTenantDefaultProtected: the default tenant cannot be disabled.
	ErrorTenantDefaultProtected = "TENANT_DEFAULT_PROTECTED"
	// ErrorTenantSlugInvalid: the slug is not {min} to {max} characters of
	// a-z, 0-9 and -, starting with a letter and not ending with -.
	ErrorTenantSlugInvalid = "TENANT_SLUG_INVALID"
	// ErrorTenantSlugTaken: another tenant has the slug {slug}.
	ErrorTenantSlugTaken = "TENANT_SLUG_TAKEN"
	// ErrorTenantNameInvalid: the name is empty, or longer than {max}
	// characters once trimmed, or holds a control character.
	ErrorTenantNameInvalid = "TENANT_NAME_INVALID"
)

// writeTenantDisabled answers err with 409 TENANT_DISABLED when it is the
// store's refusal of new work for a disabled tenant (ADR 0100 decision 5),
// and reports whether it did.
func writeTenantDisabled(w http.ResponseWriter, err error) bool {
	if !errors.Is(err, store.ErrTenantDisabled) {
		return false
	}
	pe := messages.TenantDisabled()
	writeProductError(w, http.StatusConflict, pe.Code(), pe.Error(), nil)
	return true
}
