package store

import "gorm.io/gorm"

// MFAMarker is the core version marker of second factors (ADR 0143).
// Migration 319 writes it at MFAMarkerVersion in the transaction that
// creates the tables, so a release that does not know second factors, and
// would let an account that has one sign in with its password alone,
// refuses the database (PLUGIN_STATE_TOO_NEW) instead. It is a marker of
// its own rather than a version of account_states so that a release line
// that takes second factors without the later account states reads it the
// same way. It is never deleted or lowered, even once no account has a
// factor. compat.CoreMarkers lists it at the same version, and a test keeps
// the two equal.
const (
	MFAMarker        = "mfa"
	MFAMarkerVersion = 1
)

// The tables as migration 319 creates them, written out so their DDL is the
// same on every run (GORM orders several CHECKs of one table by map order).
// The entities (MFAFactor, TOTPFactor, MFAChallenge) describe the same
// columns.
var mfaTablesV319 = []string{
	"CREATE TABLE `mfa_factors` (`id` integer PRIMARY KEY AUTOINCREMENT,`tenant_id` integer NOT NULL,`user_id` integer NOT NULL,`method` text NOT NULL,`created_at` datetime,`last_used_at` datetime,CONSTRAINT `chk_mfa_factors_tenant_id` CHECK (tenant_id > 0))",
	"CREATE INDEX `idx_mfa_factors_tenant_user` ON `mfa_factors`(`tenant_id`,`user_id`)",
	"CREATE TABLE `mfa_totp_factors` (`factor_id` integer,`tenant_id` integer NOT NULL,`secret` text NOT NULL,`last_step` integer NOT NULL DEFAULT 0,PRIMARY KEY (`factor_id`),CONSTRAINT `chk_mfa_totp_factors_tenant_id` CHECK (tenant_id > 0),CONSTRAINT `chk_mfa_totp_factors_last_step` CHECK (last_step >= 0))",
	"CREATE TABLE `mfa_challenges` (`id` integer PRIMARY KEY AUTOINCREMENT,`tenant_id` integer NOT NULL,`user_id` integer NOT NULL,`token_hash` text NOT NULL,`attempts` integer NOT NULL DEFAULT 0,`created_at` datetime,`expires_at` datetime NOT NULL,CONSTRAINT `chk_mfa_challenges_tenant_id` CHECK (tenant_id > 0))",
	"CREATE UNIQUE INDEX `idx_mfa_challenges_tenant_token` ON `mfa_challenges`(`tenant_id`,`token_hash`)",
}

// addMFA creates the second factors of a password sign-in (ADR 0143
// decisions 2 to 4): mfa_factors, one row per factor; mfa_totp_factors, what
// a TOTP factor keeps; and mfa_challenges, the sign-ins waiting for their
// second factor. All are new, so nothing is backfilled and every account
// signs in as before until it adds a factor. MFAMarker is written in the
// same transaction; tables already there were created by an earlier run.
func addMFA(db *gorm.DB) error {
	if !db.Migrator().HasTable("mfa_factors") {
		for _, stmt := range mfaTablesV319 {
			if err := db.Exec(stmt).Error; err != nil {
				return err
			}
		}
	}
	return writeCoreMarker(db, MFAMarker, MFAMarkerVersion)
}
