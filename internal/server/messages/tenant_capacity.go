package messages

// The core's own answers about the tenant capacity (ADR 0136 decision
// 11.4, amended 2026-12-13): what a creation of a tenant is refused with
// when no extension's table sets the capacity in force, or before it is
// known.
const (
	// ErrorTenantCapacityNotSet: no extension's tenant capacity table is in
	// force, so the core holds the installation to its default tenant and
	// refuses a new one (409). Tenants that exist are not affected.
	ErrorTenantCapacityNotSet = "TENANT_CAPACITY_NOT_SET"
	// TenantCapacityNotSetFallback is ErrorTenantCapacityNotSet's English
	// text.
	TenantCapacityNotSetFallback = "a new tenant cannot be created: no extension sets a tenant capacity"

	// ErrorTenantCapacityNotRead: this member's leadership term has not read
	// the pushed state back from the database yet, so the tenant capacity in
	// force is not known and a creation is refused (503 with Retry-After);
	// it is known within about a second.
	ErrorTenantCapacityNotRead = "TENANT_CAPACITY_NOT_READ"
	// TenantCapacityNotReadFallback is ErrorTenantCapacityNotRead's English
	// text.
	TenantCapacityNotReadFallback = "the tenant capacity in force is still being read; try again in a moment"
)
