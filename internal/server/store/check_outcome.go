package store

import "errors"

// CheckOutcome is what a check of a presented credential decided. It has
// three values, not two: a check whose reads failed (the database did not
// answer, as while a control plane cluster has no leader) decided nothing
// about the credential, and is neither an acceptance nor a refusal. Whatever
// a caller does besides answering the request - counting failures, keeping a
// cache entry, voting - goes by this value, never by err == nil, so a store
// failure cannot pass for a wrong password or for a confirmed key.
type CheckOutcome int

const (
	// CheckUnchecked: the store could not check the credential. The zero
	// value, so an outcome that was never set decides nothing.
	CheckUnchecked CheckOutcome = iota
	// CheckAccepted: the credential is valid and its holder may use it.
	CheckAccepted
	// CheckRefused: the credential was checked and refused: no such account
	// or key, a wrong secret, or an account that refuses it (disabled or
	// locked, ADR 0100 decision 1).
	CheckRefused
)

func (o CheckOutcome) String() string {
	switch o {
	case CheckAccepted:
		return "accepted"
	case CheckRefused:
		return "refused"
	default:
		return "unchecked"
	}
}

// PasswordCheckOutcome is the outcome of an AuthenticateUser error: nil is
// accepted; rejected credentials (ErrNotFound) and an account refusal
// (ErrTenantDisabled, ErrUserDisabled, ErrAccountLocked) are refused; any
// other error is the store's, and decides nothing.
func PasswordCheckOutcome(err error) CheckOutcome {
	switch {
	case err == nil:
		return CheckAccepted
	case errors.Is(err, ErrNotFound), errors.Is(err, ErrTenantDisabled), errors.Is(err, ErrUserDisabled), errors.Is(err, ErrAccountLocked):
		return CheckRefused
	}
	return CheckUnchecked
}

// APIKeyCheckOutcome is the outcome of a ResolveAPIKey error, or of a
// re-read of a cached key: nil is accepted; ErrInvalidAPIKey (which a
// disabled owner's key also is) is refused; any other error is the
// store's, and decides nothing.
func APIKeyCheckOutcome(err error) CheckOutcome {
	switch {
	case err == nil:
		return CheckAccepted
	case errors.Is(err, ErrInvalidAPIKey):
		return CheckRefused
	}
	return CheckUnchecked
}
