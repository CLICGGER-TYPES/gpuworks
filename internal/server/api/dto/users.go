package dto

import "time"

// User is an account as an administrator manages it (ADR 0085, ADR 0100
// decision 1). The password hash is never part of any DTO. Everything about
// the account's state is the server's: the console shows it as it is.
type User struct {
	ID       uint   `json:"id"`
	Username string `json:"username"`
	// DisplayName is what the person is called (ADR 0135), "" for none. It
	// is not unique: the console shows the username beside it.
	DisplayName string     `json:"display_name"`
	Role        string     `json:"role"`        // admin | user
	LocalAdmin  bool       `json:"local_admin"` // the floor of ADR 0071 decision 11
	Disabled    bool       `json:"disabled"`
	DisabledAt  *time.Time `json:"disabled_at"`
	// State is enabled, locked or disabled; a disabled account that is also
	// locked is disabled.
	State string `json:"state"`
	// Lock is the lock in force, also on a disabled account; null when
	// there is none, an expired one included.
	Lock *UserLock `json:"lock"`
	// APIKeysActive is the number of the account's unrevoked API keys, and
	// APIKeysUsable whether they can call the gateway now: true for a
	// locked account, whose keys keep working, false for a disabled one.
	APIKeysActive int  `json:"api_keys_active"`
	APIKeysUsable bool `json:"api_keys_usable"`
	// MFAMethods are the methods of the account's second factors (ADR
	// 0143), in the order of the server's methods; empty for none.
	MFAMethods []string `json:"mfa_methods"`
	// Actions are the state changes the administrator can make now.
	Actions   UserActions `json:"actions"`
	CreatedAt time.Time   `json:"created_at"`
	UpdatedAt time.Time   `json:"updated_at"`
}

// DisplayNameRequest is PUT /api/v1/users/{id}/display-name and PUT
// /api/v1/auth/display-name (ADR 0135 decision 3): display_name is
// required; surrounding white space is trimmed and "" clears it.
type DisplayNameRequest struct {
	DisplayName *string `json:"display_name"`
}

// Me is GET /api/v1/auth/me and the answer of PUT /api/v1/auth/display-name:
// the caller's own account. LocalAdmin is the effective floor of ADR 0071
// decision 11, for display only. CanSetDisplayName says whether the caller
// may set its own display name now: a login session of an account linked to
// no external identity (ADR 0135 decision 3).
type Me struct {
	TemplateMarketLocal  bool           `json:"template_market_local,omitempty"`
	TemplateMarketOnline bool           `json:"template_market_online,omitempty"`
	ID                   uint           `json:"id"`
	Username             string         `json:"username"`
	DisplayName          string         `json:"display_name"`
	Role                 string         `json:"role"`
	LocalAdmin           bool           `json:"local_admin"`
	CanSetDisplayName    bool           `json:"can_set_display_name"`
	PasswordPolicy       PasswordPolicy `json:"password_policy"`
	// MFAMethods are the methods of the caller's second factors (ADR 0143);
	// empty for none, and for a platform token.
	MFAMethods []string `json:"mfa_methods"`
	// Tenant is the tenant the caller's account is in, which the session
	// signed in to whatever page it started from (ADR 0136 decisions 3.1
	// and 4).
	Tenant MeTenant `json:"tenant"`
}

// MeTenant is the caller's tenant, with the page its users sign in on
// (/login, or /t/<slug>/login), where the console goes after signing out.
type MeTenant struct {
	ID         uint64 `json:"id"`
	Slug       string `json:"slug"`
	Name       string `json:"name"`
	SignInPath string `json:"sign_in_path"`
}

// PasswordPolicy is the length a new password must have, in characters.
type PasswordPolicy struct {
	MinLength int `json:"min_length"`
	MaxLength int `json:"max_length"`
}

// UserLock is an account's lock in force (ADR 0100 decision 2).
type UserLock struct {
	// Reason is admin (an administrator locked it), policy (a site rule) or
	// security (suspected leaked credentials).
	Reason   string    `json:"reason"`
	LockedAt time.Time `json:"locked_at"`
	// Until is when the lock ends by itself; null when it lasts until it is
	// unlocked.
	Until *time.Time `json:"until"`
}

// UserActions are the state changes open on an account now. can_disable and
// can_lock count the last local administrator who can sign in (ADR 0100
// decision 4); can_lock stays true on a locked account, which can be locked
// again with another reason or end; can_revoke_api_keys is true while
// api_keys_active is above 0.
type UserActions struct {
	CanLock          bool `json:"can_lock"`
	CanUnlock        bool `json:"can_unlock"`
	CanDisable       bool `json:"can_disable"`
	CanEnable        bool `json:"can_enable"`
	CanRevokeAPIKeys bool `json:"can_revoke_api_keys"`
	// CanGrantAdmin and CanRevokeAdmin (ADR 0136 decision 1): never in the
	// default tenant, whose roles are fixed; elsewhere grant for a member
	// and revoke for an administrator.
	CanGrantAdmin  bool `json:"can_grant_admin"`
	CanRevokeAdmin bool `json:"can_revoke_admin"`
	// CanResetMFA: the account has second factors and is not a local
	// administrator (ADR 0143 decision 6).
	CanResetMFA bool `json:"can_reset_mfa"`
}

// CreateUserRequest is POST /api/v1/users (ADR 0136 decision 1.3):
// username is required; password, when not empty, is the account's local
// password; display_name, when given, as PUT …/display-name takes it.
type CreateUserRequest struct {
	Username    string `json:"username"`
	Password    string `json:"password,omitempty"`
	DisplayName string `json:"display_name,omitempty"`
}

// ResetPasswordRequest is POST /api/v1/users/{id}/password: the account's
// new local password.
type ResetPasswordRequest struct {
	Password string `json:"password"`
}

// LockUserRequest is POST /api/v1/users/{id}/lock: reason is admin, policy
// or security; until, when given, is when the lock ends by itself and must
// be after now.
type LockUserRequest struct {
	Reason string     `json:"reason"`
	Until  *time.Time `json:"until,omitempty"`
}

// RevokedAPIKeys is POST /api/v1/users/{id}/revoke-api-keys: how many keys
// it revoked and the account after it.
type RevokedAPIKeys struct {
	Revoked int  `json:"revoked"`
	User    User `json:"user"`
}

// ExternalIdentity is one link from an account to an outside identity source
// (ADR 0085).
type ExternalIdentity struct {
	ID           uint       `json:"id"`
	Source       string     `json:"source"`
	Subject      string     `json:"subject"`
	CreatedAt    time.Time  `json:"created_at"`
	LastSignInAt *time.Time `json:"last_sign_in_at"`
}

// ExternalIdentityRequest links an account to (source, subject).
type ExternalIdentityRequest struct {
	Source  string `json:"source"`
	Subject string `json:"subject"`
}

// SignInOptions is GET /api/v1/auth/sign-in-options (ADR 0085 decision 6):
// how this server signs people in, for the sign-in page to render as is.
type SignInOptions struct {
	// LocalPassword is server.yaml's auth.local_password: "all", or
	// "local_admin" when only local administrators use the password form.
	LocalPassword string `json:"local_password"`
	// PasswordForm is how the sign-in page shows the password form: "shown",
	// or "folded" behind a local administrator's link when only local
	// administrators use a password and an identity source is offered, or
	// "hidden" on the page of a tenant besides the default when only local
	// administrators use a password: they are the default tenant's.
	PasswordForm string `json:"password_form"`
	// Entries are the identity sources a user can sign in through now on
	// this page, in the order the extensions offered them; empty for none.
	Entries []SignInEntry `json:"entries"`
	// Refusal is the refusal of this browser's last sign-in through an
	// identity source, for the sign-in page to show, from its one-time
	// cookie (ADR 0085 decision 6); absent when there is none.
	Refusal *ProductMessage `json:"refusal,omitempty"`
	// ReturnPath is the sign-in page of the tenant that refused sign-in began
	// on, when an identity source's callback left the browser on /login: the
	// page goes there, and that page shows the refusal. Absent otherwise
	// (ADR 0136 decision 4).
	ReturnPath string `json:"return_path,omitempty"`
	// Notice says why the page offers most people no way in, when only
	// local administrators use a password and no identity source can sign
	// anyone in: IDENTITY_SOURCES_UNAVAILABLE when sources are
	// offered on this page but withdrawn for now,
	// IDENTITY_SOURCES_NOT_CONFIGURED when none is offered on it; absent
	// otherwise.
	Notice *ProductMessage `json:"notice,omitempty"`
	// Tenant is the tenant the page signs in to, when it names one by slug
	// (?tenant=, the page /t/<slug>/login); absent on the default tenant's
	// /login (ADR 0136 decision 3.1).
	Tenant *SignInTenant `json:"tenant,omitempty"`
}

// SignInTenant is the tenant a sign-in page names: its slug and its name,
// shown to whoever knows the slug.
type SignInTenant struct {
	Slug string `json:"slug"`
	Name string `json:"name"`
}

// SignInEntry is one "sign in with ..." button: URL is the core's
// /api/v1/auth/sign-in/start for the source, naming the page's tenant when it
// is not the default one.
type SignInEntry struct {
	Source string `json:"source"`
	Label  string `json:"label"`
	Icon   string `json:"icon,omitempty"`
	URL    string `json:"url"`
}
