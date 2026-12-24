package store

import "gorm.io/gorm"

// The cross-tenant handle (跨租户句柄): the one way store code reads or
// updates rows of a tenant-owned table without naming a tenant (ADR 0094
// decision 5). There are three kinds of such access, and every call site is
// listed with its kind in scripts/arch-constraints.md ("跨租户句柄的调用点"),
// which make check-architecture compares with the code:
//
//	(a) a cross-tenant view, a method named ...AcrossTenants;
//	(b) finding a credential row itself before its tenant is known (an API
//	    key by prefix, a session, platform token or sign-in ticket by hash).
//	    A session, platform token or sign-in ticket records its tenant, and
//	    the account behind it is read there (cross_tenant_credentials.go,
//	    credentialAccounts). An API key records its tenant too (ADR 0099
//	    decision 4): it is found by prefix through this handle
//	    (apiKeyByPrefix) and its owner is then read in the key's tenant
//	    (apiKeyOwnerRefused);
//	(c) whole-installation maintenance and platform flows, such as startup
//	    seeding, scheduling, the controller's reconcile, the gateway's
//	    route table and retention (ADR 0099 decision 6). Migrations and the
//	    in-memory schema replay run outside both checks of decision 5 and
//	    use no handle.
//
// Everything else goes through a tenant handle (Store.InTenant). The
// cross-tenant handle never inserts: a platform flow that writes a row of a
// tenant does so through the handle of that row's tenant (markTenant), as
// creating an instance writes it in its deployment's tenant.
type crossTenantDB struct{ db *gorm.DB }

// acrossTenants is db as the cross-tenant handle.
func acrossTenants(db *gorm.DB) crossTenantDB { return crossTenantDB{db: markAcrossTenants(db)} }

// users is the handle on users, every tenant's.
func (c crossTenantDB) users() *gorm.DB { return c.db.Model(&User{}) }

// auditEvents is the handle on audit_events, every tenant's.
func (c crossTenantDB) auditEvents() *gorm.DB { return c.db.Model(&AuditEvent{}) }
