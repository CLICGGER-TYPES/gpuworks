package store

import "gorm.io/gorm"

// TenantStore answers for one tenant (ADR 0094 decision 4): every statement
// it runs on a tenant-owned table (accounts, external identities, the
// credentials and the resources) carries the tenant, reads by primary
// key included, so an id from another tenant reads as missing rather than as
// that tenant's row. The caller names a tenant that exists; only the default
// tenant does until tenants can be created.
type TenantStore struct {
	s  *Store
	id TenantID
	// deploymentCap is the most deployments the tenant may hold, counted
	// in the transaction that inserts one (WithDeploymentCap); nil for none.
	deploymentCap *int64
}

// InTenant is the store's handle on one tenant's accounts and external
// identities.
func (s *Store) InTenant(id TenantID) *TenantStore {
	return &TenantStore{s: s, id: id}
}

// Tenant is the tenant the handle answers for.
func (t *TenantStore) Tenant() TenantID { return t.id }

// defaultTenant is the default-tenant API: the Store's account methods keep
// their signatures from before tenants and answer in the default tenant
// through it, because their callers (the accounts package, the API, the Host
// interface) do not name a tenant until step 3 of ADR 0094 moves them onto
// InTenant. Each call is counted by the budget
// store_default_tenant_uses, which only shrinks.
func (s *Store) defaultTenant() *TenantStore { return s.InTenant(DefaultTenantID) }

// credentialAccounts is db on the users of tenant, where the account behind
// a management session, platform token or sign-in ticket found by its hash
// is read (ADR 0094 decision 4): the credential names its tenant, copied
// from its account when it was made, and the account is read in that tenant
// with the predicate written out, so an account of another tenant reads as
// missing.
func credentialAccounts(db *gorm.DB, tenant TenantID) *gorm.DB {
	return tenantUsers(markTenant(db, tenant), tenant)
}

// credentialAccountLinks is credentialAccounts on user_identities, for the
// link a sign-in ticket names.
func credentialAccountLinks(db *gorm.DB, tenant TenantID) *gorm.DB {
	return tenantIdentities(markTenant(db, tenant), tenant)
}

// tenantUsers is db limited to the users of tenant.
func tenantUsers(db *gorm.DB, tenant TenantID) *gorm.DB {
	return db.Model(&User{}).Where("tenant_id = ?", tenant)
}

// tenantIdentities is db limited to the external identities of tenant.
func tenantIdentities(db *gorm.DB, tenant TenantID) *gorm.DB {
	return db.Model(&UserIdentity{}).Where("tenant_id = ?", tenant)
}

// tenantSessions is db limited to the management sessions of tenant.
func tenantSessions(db *gorm.DB, tenant TenantID) *gorm.DB {
	return db.Model(&ManagementSession{}).Where("tenant_id = ?", tenant)
}

// tenantPlatformTokens is db limited to the platform tokens of tenant.
func tenantPlatformTokens(db *gorm.DB, tenant TenantID) *gorm.DB {
	return db.Model(&PlatformToken{}).Where("tenant_id = ?", tenant)
}

// tenantMFAFactors is db limited to the second factors of tenant.
func tenantMFAFactors(db *gorm.DB, tenant TenantID) *gorm.DB {
	return db.Model(&MFAFactor{}).Where("tenant_id = ?", tenant)
}

// tenantTOTPFactors is db limited to what the TOTP factors of tenant keep.
func tenantTOTPFactors(db *gorm.DB, tenant TenantID) *gorm.DB {
	return db.Model(&TOTPFactor{}).Where("tenant_id = ?", tenant)
}

// tenantMFAChallenges is db limited to the sign-ins of tenant waiting for
// their second factor.
func tenantMFAChallenges(db *gorm.DB, tenant TenantID) *gorm.DB {
	return db.Model(&MFAChallenge{}).Where("tenant_id = ?", tenant)
}

// tenantAuditEvents is db limited to the audit events of tenant.
func tenantAuditEvents(db *gorm.DB, tenant TenantID) *gorm.DB {
	return db.Model(&AuditEvent{}).Where("tenant_id = ?", tenant)
}

func (t *TenantStore) auditEvents(db *gorm.DB) *gorm.DB { return tenantAuditEvents(db, t.id) }

func (t *TenantStore) mfaChallenges(db *gorm.DB) *gorm.DB { return tenantMFAChallenges(db, t.id) }
func (t *TenantStore) mfaFactors(db *gorm.DB) *gorm.DB    { return tenantMFAFactors(db, t.id) }
func (t *TenantStore) totpFactors(db *gorm.DB) *gorm.DB   { return tenantTOTPFactors(db, t.id) }

func (t *TenantStore) users(db *gorm.DB) *gorm.DB          { return tenantUsers(db, t.id) }
func (t *TenantStore) identities(db *gorm.DB) *gorm.DB     { return tenantIdentities(db, t.id) }
func (t *TenantStore) sessions(db *gorm.DB) *gorm.DB       { return tenantSessions(db, t.id) }
func (t *TenantStore) platformTokens(db *gorm.DB) *gorm.DB { return tenantPlatformTokens(db, t.id) }

// db and reader are the store's handles marked with the tenant, so the
// dynamic check of ADR 0094 decision 5 can tell that a statement comes from
// this handle and compare its tenant_id with the handle's. Every method on
// TenantStore starts from one of them, transactions included.
func (t *TenantStore) db() *gorm.DB     { return markTenant(t.s.db, t.id) }
func (t *TenantStore) reader() *gorm.DB { return markTenant(t.s.reader(), t.id) }

// mark is tx, a transaction another part of the store opened, marked with the
// tenant, for a statement this handle makes inside it.
func (t *TenantStore) mark(tx *gorm.DB) *gorm.DB { return markTenant(tx, t.id) }
