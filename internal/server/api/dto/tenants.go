package dto

import "time"

// Tenant is a tenant as GET /api/v1/tenants and its other routes answer it
// to a platform administrator (ADR 0136 decision 11.1).
type Tenant struct {
	ID uint64 `json:"id"`
	// Slug names the tenant in its sign-in path; it never changes.
	Slug string `json:"slug"`
	Name string `json:"name"`
	// State is TenantEnabled or TenantDisabled (ADR 0100 decision 5).
	State string `json:"state"`
	// Disable is the tenant's disable, null while it is enabled.
	Disable   *TenantDisable `json:"disable"`
	CreatedAt time.Time      `json:"created_at"`
	// SignInPath is where the tenant's users sign in: /login for the
	// default tenant, /t/<slug>/login for another.
	SignInPath string        `json:"sign_in_path"`
	Actions    TenantActions `json:"actions"`
}

// The states of a tenant (ADR 0100 decision 5): an enabled tenant's users
// sign in and its work runs; a disabled tenant's users, platform tokens and
// API keys are refused and its new work is refused, while what runs keeps
// running.
const (
	TenantEnabled  = "enabled"
	TenantDisabled = "disabled"
)

// TenantDisable is a tenant's disable: why (admin, policy or security) and
// since when.
type TenantDisable struct {
	Reason     string    `json:"reason"`
	DisabledAt time.Time `json:"disabled_at"`
}

// DisableTenantRequest is POST /api/v1/tenants/{id}/disable: why, admin,
// policy or security.
type DisableTenantRequest struct {
	Reason string `json:"reason"`
}

// TenantActions are what a platform administrator may do to the tenant
// now. CanRename and CanEnable are false while the server's limit refuses
// changes; CanDisable, a write that only takes access away, is true for
// every enabled tenant but the default one, under any limit. CanEnable is
// true only for a disabled tenant.
type TenantActions struct {
	CanRename  bool `json:"can_rename"`
	CanDisable bool `json:"can_disable"`
	CanEnable  bool `json:"can_enable"`
}

// TenantListActions are what a platform administrator may do to the list.
type TenantListActions struct {
	// CanCreate is whether POST /api/v1/tenants would create a tenant now;
	// when it is false, the list's create_refusal says why.
	CanCreate bool `json:"can_create"`
}

// TenantListState is what every tenant list answers beside its items: the
// list's actions and, when a tenant cannot be created now, the refusal
// POST /api/v1/tenants would answer (the server's limit, or the tenant
// capacity reached); null when one can.
type TenantListState struct {
	Actions       TenantListActions `json:"actions"`
	CreateRefusal *ProductMessage   `json:"create_refusal"`
}

// TenantList is GET /api/v1/tenants without page or page_size: every
// tenant, the default tenant first.
type TenantList struct {
	List[Tenant]
	TenantListState
}

// TenantPage is GET /api/v1/tenants?page=…&page_size=…: one page of the
// tenants in creation order.
type TenantPage struct {
	ListPage[Tenant]
	TenantListState
}

// CreateTenantRequest is POST /api/v1/tenants: the tenant and, optionally,
// its first administrator.
type CreateTenantRequest struct {
	Slug  string                  `json:"slug"`
	Name  string                  `json:"name"`
	Admin *CreateTenantAdminInput `json:"admin,omitempty"`
}

// CreateTenantAdminInput is the first administrator of a new tenant, made
// by the rules of POST /api/v1/users and given the role grant-admin gives.
type CreateTenantAdminInput struct {
	Username    string `json:"username"`
	Password    string `json:"password,omitempty"`
	DisplayName string `json:"display_name,omitempty"`
}

// CreatedTenant is POST /api/v1/tenants's answer: the tenant and its first
// administrator, null when none was asked for.
type CreatedTenant struct {
	Tenant
	Admin *User `json:"admin"`
}

// RenameTenantRequest is PATCH /api/v1/tenants/{id}: the new name, the only
// thing about a tenant that changes.
type RenameTenantRequest struct {
	Name *string `json:"name"`
}
