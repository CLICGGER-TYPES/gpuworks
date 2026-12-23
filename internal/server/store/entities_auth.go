package store

import "time"

// User is an account. A single admin is bootstrapped at startup.
//
// Ownership: tenant.
type User struct {
	ID uint `gorm:"primaryKey"`
	// TenantID is the tenant the account belongs to (ADR 0094); the username
	// is unique within it. It has no default here on purpose (ADR 0094
	// decision 6): GORM would fill a default in on insert, so a forgotten
	// tenant would land in the default tenant. Without one it writes 0, which
	// the column's CHECK refuses. idx_users_tenant orders one tenant's
	// accounts by id (the rowid every SQLite index carries), so listing them
	// (TenantStore.ListUsers) needs no sort.
	TenantID     TenantID `gorm:"not null;check:tenant_id > 0;index:idx_users_tenant;uniqueIndex:idx_users_tenant_username,priority:1"`
	Username     string   `gorm:"size:64;uniqueIndex:idx_users_tenant_username,priority:2"`
	PasswordHash string   `gorm:"size:256"` // argon2id
	Role         string   `gorm:"size:16"`  // admin | user
	// LocalAdmin marks the break-glass floor of the plugin host (ADR 0071,
	// decision 11). It counts only while Role is admin and the request comes
	// from a login session (auth.Claims.LocalAdmin): a demoted user loses it
	// without a write, and a platform token never carries it. Migration 225
	// set it for every administrator; EnsureAdmin and reset-password set it
	// for theirs; users created later start without it.
	// Only an account of the default tenant can be a local administrator
	// (ADR 0094 decision 3); the CHECK holds it.
	LocalAdmin bool `gorm:"not null;default:false;check:chk_users_local_admin_tenant,local_admin = 0 OR tenant_id = 1"`
	// DisabledAt is when the account was disabled (ADR 0085): empty while the
	// user is enabled. A disabled user cannot sign in, and their platform
	// tokens and inference API keys are refused with USER_DISABLED. Sessions
	// are deleted when the account is disabled; their data and keys are kept,
	// so enabling the account again restores everything.
	DisabledAt *time.Time
	// LockedAt, LockedUntil and LockReason are the account's lock (ADR 0100
	// decision 2), independent of DisabledAt: a locked account cannot sign
	// in or be used to manage the platform, while its inference API keys
	// keep working. LockedAt is when it was locked, empty while it is not;
	// LockedUntil, when set, is when the lock ends by itself, judged on
	// every read against the server's UTC clock, so an expired lock stays on
	// the row until the next lock or unlock writes over it; LockReason is
	// admin, policy or security. Migration 261 adds the three columns with
	// the table's constraints: LockedAt and LockReason are empty together,
	// LockedUntil is empty or after LockedAt, and LockReason is one of the
	// three. Every read of the state, these columns and DisabledAt, is in
	// account_state.go (budget account_state_reads_outside_refusal).
	LockedAt    *time.Time
	LockedUntil *time.Time
	LockReason  *string `gorm:"size:16"`
	// DisplayName is what the person is called, shown beside the username
	// (ADR 0135): "" for none. It is not unique and never used to find,
	// link or judge an account; sign-in goes by the username and the
	// external identities. Every write goes through displayname.Clean
	// (trimmed, at most 128 characters, no control characters); migration
	// 295 adds the column with a CHECK on its length.
	DisplayName string `gorm:"not null;default:''"`
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// UserIdentity links a user to an identity in an outside identity source
// (ADR 0085): one row per (tenant, source, subject) (ADR 0094). Subject is the
// identity source's own immutable id, never a username or an email. The
// source is named by the extension (a plugin package or a compiled module)
// that owns it.
//
// Ownership: tenant.
type UserIdentity struct {
	ID     uint `gorm:"primaryKey"`
	UserID uint `gorm:"index;not null"`
	// TenantID is the tenant of the linked account (ADR 0094), copied from
	// the user's row on every insert, so a lookup by (source, subject) never
	// leaves the tenant. No default, as for User.TenantID (decision 6).
	// idx_user_identities_tenant_source orders one source's links by id (the
	// rowid every SQLite index carries), for the connector's paged reads
	// (TenantStore.AccountsBySource).
	TenantID TenantID `gorm:"not null;check:tenant_id > 0;uniqueIndex:idx_user_identities_tenant_source_subject,priority:1;index:idx_user_identities_tenant_source,priority:1"`
	// Source is the extension's source name, [a-z][a-z0-9_]{1,31}.
	Source string `gorm:"size:32;not null;uniqueIndex:idx_user_identities_tenant_source_subject,priority:2;index:idx_user_identities_tenant_source,priority:2"`
	// Subject is the identity source's id for this user.
	Subject string `gorm:"size:256;not null;uniqueIndex:idx_user_identities_tenant_source_subject,priority:3"`
	// CreatedAt is when the link was made; LastSignInAt the last sign-in
	// through it (empty before the first).
	CreatedAt    time.Time
	LastSignInAt *time.Time
}

func (UserIdentity) TableName() string { return "user_identities" }

// MFAFactor is one second factor of an account's password sign-in (ADR
// 0143 decision 2): that the account has a factor of Method, since when,
// and when it last passed a sign-in. It is the one fact of whether an
// account needs a second factor; what a method keeps to check a code lives
// in that method's own table, keyed by the factor's id (TOTPFactor). The
// methods are mfa.Methods; an account has at most one TOTP factor, checked
// when it is added, while the index leaves room for a method of which an
// account keeps several. Accounts are disabled, never deleted, so their
// factors stay until removed or reset. Migration 319 creates the table.
//
// Ownership: tenant.
type MFAFactor struct {
	ID uint `gorm:"primaryKey"`
	// TenantID is the account's tenant, copied from its row on insert, as
	// for UserIdentity (ADR 0094). idx_mfa_factors_tenant_user lists one
	// account's factors.
	TenantID TenantID `gorm:"not null;check:tenant_id > 0;index:idx_mfa_factors_tenant_user,priority:1"`
	UserID   uint     `gorm:"not null;index:idx_mfa_factors_tenant_user,priority:2"`
	// Method is an mfa.Method.
	Method     string `gorm:"size:16;not null"`
	CreatedAt  time.Time
	LastUsedAt *time.Time
}

func (MFAFactor) TableName() string { return "mfa_factors" }

// TOTPFactor is what a factor of method totp keeps (ADR 0143 decision 3):
// the shared secret of the authenticator app, sealed with the store's
// secretbox, and the time step of the last code accepted, so each code is
// accepted once (0 before the first). It is written with its factor and
// deleted with it.
//
// Ownership: tenant.
type TOTPFactor struct {
	FactorID uint     `gorm:"primaryKey;autoIncrement:false"`
	TenantID TenantID `gorm:"not null;check:tenant_id > 0"`
	Secret   string   `gorm:"not null"`
	LastStep int64    `gorm:"not null;default:0;check:last_step >= 0"`
}

func (TOTPFactor) TableName() string { return "mfa_totp_factors" }

// MFAChallenge is a password sign-in waiting for its second factor (ADR
// 0143 decision 4): the password was right and the account has factors, so
// no session exists yet. The client holds the ticket, a random secret of
// which only the hash is kept, and finishes the sign-in with it and a code
// before ExpiresAt; Attempts counts the wrong codes, and the challenge is
// deleted at the limit, when used, or after it expires. A method that keeps
// state per sign-in (a WebAuthn challenge) adds it here.
//
// Ownership: tenant.
type MFAChallenge struct {
	ID       uint     `gorm:"primaryKey"`
	TenantID TenantID `gorm:"not null;check:tenant_id > 0;uniqueIndex:idx_mfa_challenges_tenant_token,priority:1"`
	UserID   uint     `gorm:"not null"`
	// TokenHash is HashToken of the ticket.
	TokenHash string `gorm:"size:64;not null;uniqueIndex:idx_mfa_challenges_tenant_token,priority:2"`
	Attempts  int    `gorm:"not null;default:0"`
	CreatedAt time.Time
	ExpiresAt time.Time `gorm:"not null"`
}

func (MFAChallenge) TableName() string { return "mfa_challenges" }

// IsLocalAdmin reports whether the account holds the break-glass floor of
// ADR 0071 decision 11: the stored flag counts only while the role is admin,
// so a demoted user loses it without a write.
func (u User) IsLocalAdmin() bool { return u.LocalAdmin && u.Role == "admin" }

// IsAdmin reports whether the account is an administrator; the local
// administrators are among them. An administrator is out of an identity
// connector's reach (ADR 0085 decision 4).
func (u User) IsAdmin() bool { return u.Role == "admin" }

// SignInTicket is a one-time sign-in ticket an identity connector obtained for
// a user (ADR 0085 decision 3): the core redeems it at /api/v1/auth/complete in
// the browser that started the sign-in, then deletes it. Only the ticket's
// hash is kept. Rows live 60 seconds; every issue sweeps the expired ones, so
// the table holds the sign-ins of the last minute.
//
// Ownership: tenant.
type SignInTicket struct {
	// TokenHash is HashToken of the ticket the connector was handed.
	TokenHash string `gorm:"primaryKey;size:64"`
	// TenantID is the tenant of the ticket's account (ADR 0094 decision 4),
	// copied from the account's row when the ticket is issued, so the
	// redemption reads the account in that tenant. No default, as for
	// User.TenantID (decision 6).
	TenantID TenantID `gorm:"not null;check:tenant_id > 0"`
	UserID   uint     `gorm:"not null"`
	// IdentityID is the user_identities row the sign-in went through; its
	// last_sign_in_at is set when the ticket is redeemed.
	IdentityID uint `gorm:"not null"`
	// Source is the identity source the ticket was issued for, and Handle
	// the browser binding's handle it is bound to.
	Source string `gorm:"size:32;not null"`
	Handle string `gorm:"size:64;not null"`
	// ExpiresAt is the one time a ticket keeps: it lives a minute
	// (accounts.TicketTTL), so its creation time adds nothing.
	ExpiresAt time.Time `gorm:"not null;index"`
}

func (SignInTicket) TableName() string { return "sign_in_tickets" }

// APIKey authenticates data-plane (/v1) and API access. The prefix is stored in
// clear for O(1) lookup; the full key is verified against an argon2id hash.
// A revoked key stays, so its usage keeps a name; it never authenticates
// again and its prefix is never reused.
//
// Restricted false lets the key reach every deployment. True limits it to the
// deployments granted in api_key_deployments; a restricted key whose grants
// are all gone (the deployments were deleted) reaches none.
//
// Ownership: tenant.
type APIKey struct {
	ID uint `gorm:"primaryKey"`
	// TenantID is the tenant the key belongs to (ADR 0099 decision 1),
	// copied from its owner when it is made (the dynamic check compares
	// them); the default key, which has no owner, is the default tenant's.
	// No default, as for User.TenantID (ADR 0094 decision 6).
	// idx_api_keys_tenant lists one tenant's keys in id order, and
	// idx_api_keys_tenant_user counts an account's (ADR 0102).
	TenantID   TenantID `gorm:"not null;check:tenant_id > 0;index:idx_api_keys_tenant;index:idx_api_keys_tenant_user,priority:1"`
	Name       string   `gorm:"size:128"`
	Prefix     string   `gorm:"uniqueIndex;size:16"` // first chars, clear
	Hash       string   `gorm:"size:256"`            // argon2id of full key
	UserID     uint     `gorm:"index;index:idx_api_keys_tenant_user,priority:2"`
	CreatedAt  time.Time
	LastUsed   *time.Time
	RevokedAt  *time.Time
	Restricted bool
	// PriorityClassID is the priority class the key's requests run at (nil:
	// the default class), PriorityCeilingClassID the highest class a request
	// may ask for (nil: the key's own class), and PriorityPolicy how a
	// request may choose (package priority; empty is the default policy).
	PriorityClassID        *uint  `gorm:"index"`
	PriorityCeilingClassID *uint  `gorm:"index"`
	PriorityPolicy         string `gorm:"size:16;not null;default:''"`
}

// APIKeyDeployment grants a restricted API key one deployment. Rows go with
// the deployment when it is deleted, so a later deployment that happens to
// reuse its ID is never granted by accident.
//
// Ownership: tenant, from APIKey and Deployment.
type APIKeyDeployment struct {
	APIKeyID     uint `gorm:"primaryKey;autoIncrement:false"`
	DeploymentID uint `gorm:"primaryKey;autoIncrement:false;index"`
}

// ManagementSession stores only the hash of a browser or management credential.
// Deleting the row revokes every JWT or Cookie bound to that login.
//
// Ownership: tenant.
type ManagementSession struct {
	TokenHash string `gorm:"primaryKey;size:64"`
	// TenantID is the tenant of the session's account (ADR 0094 decision
	// 4), copied from the account's row when the session is made, so every
	// request reads the account in that tenant. No default, as for
	// User.TenantID (decision 6). idx_management_sessions_tenant serves
	// deleting a tenant's sessions at once.
	TenantID          TenantID `gorm:"not null;check:tenant_id > 0;index:idx_management_sessions_tenant"`
	UserID            uint     `gorm:"index"`
	CreatedAt         time.Time
	ExpiresAt         time.Time `gorm:"index"`
	AbsoluteExpiresAt time.Time `gorm:"index"`
}
