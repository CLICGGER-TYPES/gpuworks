package messages

import "time"

// Codes of accounts and external identities (ADR 0085): what an identity
// connector, the sign-in routes and the account administration refuse with.
const (
	// ErrorAuthenticationRequired: the request names no caller whose sign-in
	// or token holds.
	ErrorAuthenticationRequired = "AUTHENTICATION_REQUIRED"
	// ErrorUserDisabled: the account is disabled; sign-in, sign-in tickets,
	// platform tokens and inference API keys of the user are refused.
	ErrorUserDisabled = "USER_DISABLED"
	// ErrorTenantDisabled: the account's tenant is disabled; sign-in,
	// management sessions, platform tokens and inference API keys of its
	// accounts are refused, and so is its new work (ADR 0100 decision 5).
	ErrorTenantDisabled = "TENANT_DISABLED"
	// ErrorTenantNotFound: no tenant has the slug or the id given.
	ErrorTenantNotFound = "TENANT_NOT_FOUND"
	// ErrorAccountLocked: the account is locked ({reason}: admin, policy or
	// security; {until}, when set, is when the lock ends by itself); sign-in,
	// management sessions and platform tokens of the user are refused, its
	// inference API keys are not (ADR 0100 decision 1).
	ErrorAccountLocked = "ACCOUNT_LOCKED"
	// ErrorAccountLockUntilInvalid: a lock's end ({until}) is not after now.
	ErrorAccountLockUntilInvalid = "ACCOUNT_LOCK_UNTIL_INVALID"
	// ErrorStateReasonInvalid: the reason ({reason}) of a lock is not one
	// this caller may write: admin, policy or security from an
	// administrator, policy or security from an extension, which also
	// cannot change a lock an administrator wrote ({reason} is then admin).
	ErrorStateReasonInvalid = "STATE_REASON_INVALID"
	// ErrorExternalIdentityInvalid: a source name, subject or profile does
	// not have the shape of an external identity.
	ErrorExternalIdentityInvalid = "EXTERNAL_IDENTITY_INVALID"
	// ErrorExternalIdentityTaken: the (source, subject) pair is already
	// linked to an account.
	ErrorExternalIdentityTaken = "EXTERNAL_IDENTITY_TAKEN"
	// ErrorExternalIdentityNotFound: no account is linked to the external
	// identity, or the link named is not the account's.
	ErrorExternalIdentityNotFound = "EXTERNAL_IDENTITY_NOT_FOUND"
	// ErrorAccountsPageLimitInvalid: a page of an identity source's accounts
	// asked for {limit} accounts, outside 1 to {max}.
	ErrorAccountsPageLimitInvalid = "ACCOUNTS_PAGE_LIMIT_INVALID"

	// ErrorIdentityTicketInvalid: a sign-in ticket does not exist, expired,
	// was used, belongs to another identity source, or does not match the
	// browser that started the sign-in.
	ErrorIdentityTicketInvalid = "IDENTITY_TICKET_INVALID"
	// ErrorIdentityProtectedUser: an identity connector tried to disable,
	// enable, lock, unlock, rename, set the display name of or sign out an
	// administrator.
	ErrorIdentityProtectedUser = "IDENTITY_PROTECTED_USER"
	// ErrorIdentityNotProvisioned: no account is linked to the external
	// identity and none is created for it now: the site creates none
	// (auth.external.provision: existing), or the connector completed the
	// sign-in without provisioning (ADR 0135 decision 6).
	ErrorIdentityNotProvisioned = "IDENTITY_NOT_PROVISIONED"
	// ErrorIdentityUsernameTaken: another account already has the username
	// ({username}) an identity connector asked for.
	ErrorIdentityUsernameTaken = "IDENTITY_USERNAME_TAKEN"
	// ErrorIdentitySourceConflict: the identity source ({source}) is owned
	// by another extension, or is not one this extension owns.
	ErrorIdentitySourceConflict = "IDENTITY_SOURCE_CONFLICT"
	// ErrorIdentitySourceUnavailable: the identity source ({source}) cannot
	// be used now: no extension of this server offers a sign-in through it,
	// or its feature is locked or hidden.
	ErrorIdentitySourceUnavailable = "IDENTITY_SOURCE_UNAVAILABLE"
	// ErrorIdentitySourcesUnavailable: only local administrators sign in
	// with a password (auth.local_password: local_admin), and no identity
	// source can sign anyone else in now. The sign-in page shows it as a
	// notice, not a refusal.
	ErrorIdentitySourcesUnavailable = "IDENTITY_SOURCES_UNAVAILABLE"
	// ErrorIdentitySourcesNotConfigured: only local administrators sign in
	// with a password, and no extension of this server offers a sign-in
	// through an identity source on this sign-in page, so waiting does not
	// help. The sign-in page shows it as a notice.
	ErrorIdentitySourcesNotConfigured = "IDENTITY_SOURCES_NOT_CONFIGURED"
	// ErrorIdentitySignInFailed: an identity connector could not verify the
	// sign-in at its identity source ({source}, shown as {label}): the
	// source refused it, or what came back did not check out.
	ErrorIdentitySignInFailed = "IDENTITY_SIGN_IN_FAILED"
)

// SignInRefusals are the refusals of a sign-in through an identity source
// that the sign-in page shows the person signing in (ADR 0085 decision 6):
// a closed set, each with text that speaks to that person. A sign-in refused
// with any other code is logged and shown as ErrorServiceUnavailable.
// ErrorExternalIdentityInvalid is not among them: it is a profile the
// connector built wrong, which the person cannot fix, and its text describes
// the source and subject format.
var SignInRefusals = []string{
	ErrorIdentityTicketInvalid,
	ErrorIdentitySourceUnavailable,
	ErrorTenantDisabled,
	ErrorUserDisabled,
	ErrorAccountLocked,
	ErrorIdentityNotProvisioned,
	ErrorIdentityUsernameTaken,
	ErrorIdentitySignInFailed,
	ErrorServiceUnavailable,
}

// IsSignInRefusal reports whether code is one of SignInRefusals.
func IsSignInRefusal(code string) bool {
	for _, c := range SignInRefusals {
		if c == code {
			return true
		}
	}
	return false
}

// TenantDisabled is the ErrorTenantDisabled refusal.
func TenantDisabled() *ProductError {
	return NewProductError(ErrorTenantDisabled, "this tenant is disabled; ask a platform administrator to enable it", nil)
}

// UserDisabled is the ErrorUserDisabled refusal.
func UserDisabled() *ProductError {
	return NewProductError(ErrorUserDisabled, "this account is disabled; ask an administrator to enable it", nil)
}

// AccountLocked is the ErrorAccountLocked refusal of a lock with reason that
// ends at until, or only when it is unlocked when until is nil. until is
// given as RFC 3339 in UTC, to the nanosecond like every time the API
// answers.
func AccountLocked(reason string, until *time.Time) *ProductError {
	params := map[string]any{"reason": reason}
	if until != nil {
		params["until"] = until.UTC().Format(time.RFC3339Nano)
	}
	return NewProductError(ErrorAccountLocked, "this account is locked; ask an administrator to unlock it", params)
}
