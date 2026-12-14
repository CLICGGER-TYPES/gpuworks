package store

import "gorm.io/gorm"

// AccountStatesTenantVersion is the account_states marker's version once a
// tenant can be disabled (ADR 0100 decision 9): migration 318 raises the
// marker to it in the transaction that adds the tenant state, so a release
// that reads only version 1 refuses the database (PLUGIN_STATE_TOO_NEW)
// rather than let a disabled tenant's accounts sign in.
const AccountStatesTenantVersion = 2

// tenantStateColumns are the columns migration 318 adds to tenants, in
// order, each with its part of the table's constraints (ADR 0100 decision
// 5): disabled_at and disable_reason are empty together, and the reason is
// admin, policy or security. The default tenant (DefaultTenantID, the 1 of
// the CHECK: a constraint cannot name a Go constant) can never be disabled. The
// types are the ones GORM gives the entity's fields. A CHECK added with a
// column is tested against the rows already there; every row has both
// empty, which passes.
var tenantStateColumns = []struct{ name, definition string }{
	{"disabled_at", "`disabled_at` datetime CONSTRAINT `chk_tenants_default_enabled` CHECK (id <> 1 OR disabled_at IS NULL)"},
	{"disable_reason", "`disable_reason` text CONSTRAINT `chk_tenants_disable_reason` CHECK ((disabled_at IS NULL) = (disable_reason IS NULL) AND (disable_reason IS NULL OR disable_reason IN ('admin', 'policy', 'security')))"},
}

// addTenantState adds the tenant state to tenants (ADR 0100 decision 5):
// two nullable columns, no row changed, and the account_states marker
// raised to AccountStatesTenantVersion in the same transaction. A column
// already there was added by an earlier run and is left alone.
func addTenantState(db *gorm.DB) error {
	m := db.Migrator()
	if m.HasTable("tenants") {
		for _, c := range tenantStateColumns {
			if m.HasColumn("tenants", c.name) {
				continue
			}
			if err := db.Exec("ALTER TABLE `tenants` ADD COLUMN " + c.definition).Error; err != nil {
				return err
			}
		}
	}
	return writeCoreMarker(db, AccountStatesMarker, AccountStatesTenantVersion)
}
