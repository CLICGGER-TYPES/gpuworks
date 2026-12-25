package messages

// Codes of the second factors of a password sign-in (ADR 0143). {methods}
// is a list of mfa.Method, {method} one of them.
const (
	// ErrorMFAChallengeInvalid: the sign-in ticket is unknown, expired,
	// used or spent its attempts; the sign-in starts again with the
	// password.
	ErrorMFAChallengeInvalid = "MFA_CHALLENGE_INVALID"
	// ErrorMFACodeInvalid: the code of the factor ({method}) is wrong or was
	// already used.
	ErrorMFACodeInvalid = "MFA_CODE_INVALID"
	// ErrorMFAMethodUnknown: {method} is not a method this server supports.
	ErrorMFAMethodUnknown = "MFA_METHOD_UNKNOWN"
	// ErrorMFAAlreadyEnrolled: the account already has a factor of {method}.
	ErrorMFAAlreadyEnrolled = "MFA_ALREADY_ENROLLED"
	// ErrorMFANotEnrolled: the account has no factor of {method}.
	ErrorMFANotEnrolled = "MFA_NOT_ENROLLED"
	// ErrorMFAEnrollmentInvalid: the enrollment expired or is not this
	// account's; it is started again.
	ErrorMFAEnrollmentInvalid = "MFA_ENROLLMENT_INVALID"
	// ErrorMFAUnavailable: the server has no master secret to seal second
	// factors with.
	ErrorMFAUnavailable = "MFA_UNAVAILABLE"
	// ErrorOwnMFAReset: an administrator removes their own second factor
	// with a current code, not by resetting it.
	ErrorOwnMFAReset = "OWN_MFA_RESET"
	// ErrorLocalAdminMFAReset: a local administrator's second factors are
	// reset only by gpuworks reset-password on the server's host.
	ErrorLocalAdminMFAReset = "LOCAL_ADMIN_MFA_RESET"
)
