package dto

import "time"

// The second factors of a password sign-in (ADR 0143). A method is one of
// the server's mfa.Methods; the console renders the methods it is sent and
// the actions each allows, and decides none itself.

// LoginStepMFA is LoginNextStep.NextStep when the sign-in needs a code of
// one of the account's second factors.
const LoginStepMFA = "mfa"

// LoginNextStep is POST /api/v1/auth/login when the password was right and
// the account has second factors: no session yet, but a ticket that POST
// /api/v1/auth/login/mfa takes with a code before expires_at. It is a step,
// not a failure, so it carries no code (ADR 0067).
type LoginNextStep struct {
	NextStep  string    `json:"next_step"`
	Methods   []string  `json:"methods"`
	Ticket    string    `json:"ticket"`
	ExpiresAt time.Time `json:"expires_at"`
}

// LoginMFARequest is POST /api/v1/auth/login/mfa: the ticket, the tenant
// slug the sign-in named (absent for the default tenant), and a code of one
// of the account's methods; an empty method is the account's first.
type LoginMFARequest struct {
	Tenant string `json:"tenant"`
	Ticket string `json:"ticket"`
	Method string `json:"method"`
	Code   string `json:"code"`
}

// MFAStatus is GET /api/v1/auth/mfa: every method the server supports, in
// the order a sign-in offers them, with the caller's factor of it.
type MFAStatus struct {
	Methods []MFAMethodStatus `json:"methods"`
}

// MFAMethodStatus is one method and the caller's factor of it.
type MFAMethodStatus struct {
	Method   string `json:"method"`
	Enrolled bool   `json:"enrolled"`
	// EnrolledAt and LastUsedAt are null without a factor; LastUsedAt is
	// when a code of it last passed.
	EnrolledAt *time.Time `json:"enrolled_at"`
	LastUsedAt *time.Time `json:"last_used_at"`
	// CanEnroll and CanRemove are the actions open now.
	CanEnroll bool `json:"can_enroll"`
	CanRemove bool `json:"can_remove"`
}

// TOTPEnrollment is POST /api/v1/auth/mfa/totp/enrollment: the new secret,
// as the otpauth:// URI an authenticator app scans and as text to type, and
// the token that POST /api/v1/auth/mfa/totp takes with a code before
// expires_at. Nothing is stored before then.
type TOTPEnrollment struct {
	Secret        string    `json:"secret"`
	OTPAuthURI    string    `json:"otpauth_uri"`
	Token         string    `json:"token"`
	ExpiresAt     time.Time `json:"expires_at"`
	Digits        int       `json:"digits"`
	PeriodSeconds int       `json:"period_seconds"`
}

// EnableTOTPRequest is POST /api/v1/auth/mfa/totp: the enrollment's token,
// a current code of its secret and the caller's password.
type EnableTOTPRequest struct {
	Token           string `json:"token"`
	Code            string `json:"code"`
	CurrentPassword string `json:"current_password"`
}

// RemoveMFARequest is POST /api/v1/auth/mfa/{method}/remove: a current code
// of the factor and the caller's password.
type RemoveMFARequest struct {
	Code            string `json:"code"`
	CurrentPassword string `json:"current_password"`
}
