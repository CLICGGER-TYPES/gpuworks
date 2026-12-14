package store

import "gorm.io/gorm"

// AccountStatesMarker is the core version marker of account states (ADR 0100
// decision 9). Migration 261 writes it at AccountStatesLockVersion in the
// transaction that adds the lock columns, so every database that can hold a
// locked account has it, and a release from v26.12.0 on that does not know
// it refuses to start (PLUGIN_STATE_TOO_NEW) instead of letting a locked
// account sign in; migration 318 raises it to AccountStatesTenantVersion
// with the tenant state. It is never deleted or lowered, even once no
// account is locked and no tenant disabled. compat.CoreMarkers lists
// AccountStatesMarkerVersion, the version this build writes last, and a test
// keeps the two equal.
const (
	AccountStatesMarker        = "account_states"
	AccountStatesLockVersion   = 1
	AccountStatesMarkerVersion = AccountStatesTenantVersion
)

// accountLockColumns are the columns migration 261 adds to users, in order,
// each with its part of the table's constraints (ADR 0100 decision 2):
// locked_at and lock_reason are empty together, locked_until is empty or
// after locked_at, and lock_reason is admin, policy or security. The types
// are the ones GORM gives the entity's fields. A CHECK added with a column
// is tested against the rows already there; every row has the three empty,
// which passes.
var accountLockColumns = []struct{ name, definition string }{
	{"locked_at", "`locked_at` datetime"},
	{"locked_until", "`locked_until` datetime CONSTRAINT `chk_users_locked_until` CHECK (locked_until IS NULL OR (locked_at IS NOT NULL AND locked_until > locked_at))"},
	{"lock_reason", "`lock_reason` text CONSTRAINT `chk_users_lock_reason` CHECK ((locked_at IS NULL) = (lock_reason IS NULL) AND (lock_reason IS NULL OR lock_reason IN ('admin', 'policy', 'security')))"},
}

// addAccountLock adds the lock to users (ADR 0100 decision 2): three
// nullable columns, no row changed, and the account_states marker in the
// same transaction. A column already there was added by an earlier run and
// is left alone; a database without users has nothing to lock.
func addAccountLock(db *gorm.DB) error {
	m := db.Migrator()
	if !m.HasTable("users") {
		return writeCoreMarker(db, AccountStatesMarker, AccountStatesLockVersion)
	}
	for _, c := range accountLockColumns {
		if m.HasColumn("users", c.name) {
			continue
		}
		if err := db.Exec("ALTER TABLE `users` ADD COLUMN " + c.definition).Error; err != nil {
			return err
		}
	}
	return writeCoreMarker(db, AccountStatesMarker, AccountStatesLockVersion)
}
