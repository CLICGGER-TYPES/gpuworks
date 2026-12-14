package benchexec

// The reasons a gateway refuses a stored credential (ADR 0124, 2026-12-04
// amendment), a closed set, one per answer of the gateway's authentication.
// They are the reason param of store.BenchmarkErrorCredentialExpired.
const (
	// CredentialTokenExpired: the session token is past its signed lifetime.
	CredentialTokenExpired = "token_expired"
	// CredentialTokenInvalid: the session token's signature or content no
	// longer verifies.
	CredentialTokenInvalid = "token_invalid"
	// CredentialSessionEnded: the sign-in session the token carries is gone:
	// signed out, timed out, or ended by disabling or locking the account.
	CredentialSessionEnded = "session_ended"
	// CredentialPlatformTokenInvalid: the platform token expired or was
	// deleted.
	CredentialPlatformTokenInvalid = "platform_token_invalid"
	// CredentialAccountDisabled: the credential's account is disabled.
	CredentialAccountDisabled = "account_disabled"
	// CredentialAccountLocked: the credential's account is locked.
	CredentialAccountLocked = "account_locked"
	// CredentialTenantDisabled: the credential's tenant is disabled.
	CredentialTenantDisabled = "tenant_disabled"
)

// CredentialReasons is every reason, for the copy that must cover each.
var CredentialReasons = []string{CredentialTokenExpired, CredentialTokenInvalid, CredentialSessionEnded, CredentialPlatformTokenInvalid, CredentialAccountDisabled, CredentialAccountLocked, CredentialTenantDisabled}

// CredentialRefused is Deps.GatewayCredential's answer that the gateway
// would refuse the credential. Any other error is a check not made now.
type CredentialRefused struct{ Reason string }

func (e *CredentialRefused) Error() string {
	return "the gateway would refuse the stored credential: " + e.Reason
}
