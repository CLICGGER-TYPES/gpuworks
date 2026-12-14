package api

import (
	"errors"
	"net/http"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/benchexec"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// GatewayCredentialCheck returns benchexec's Deps.GatewayCredential: it asks
// the gateway's own authentication about a credential stored for a later
// call to the playground gateway (ADR 0124, 2026-12-04 amendment). It runs
// authenticateIdentity, the step the gateway's route takes like every
// management route, on a request carrying only that credential, so it
// answers as the gateway would: nil when accepted, a
// *benchexec.CredentialRefused naming why when refused, and any other error,
// returned as it is, when the credential cannot be checked now.
func GatewayCredentialCheck(st *store.Store, signer *auth.TokenSigner) func(bearer string) error {
	a := &apiHandlers{d: Deps{Store: st, AuthSigner: signer}}
	return func(bearer string) error {
		r, err := http.NewRequest(http.MethodGet, "/api/v1/playground/v1/models", nil)
		if err != nil {
			return err
		}
		r.Header.Set("Authorization", "Bearer "+bearer)
		if _, err := a.authenticateIdentity(r); err != nil {
			if reason, refused := credentialRefusal(bearer, err); refused {
				return &benchexec.CredentialRefused{Reason: reason}
			}
			return err
		}
		return nil
	}
}

// credentialRefusal names authenticateIdentity's definite refusals of
// bearer, one reason each; refused is false for anything else, a check not
// made.
func credentialRefusal(bearer string, err error) (reason string, refused bool) {
	var locked *platformTokenOwnerLocked
	switch {
	case errors.Is(err, errPlatformTokenTenantDisabled), errors.Is(err, store.ErrTenantDisabled):
		return benchexec.CredentialTenantDisabled, true
	case errors.Is(err, errPlatformTokenOwnerDisabled), errors.Is(err, store.ErrUserDisabled):
		return benchexec.CredentialAccountDisabled, true
	case errors.As(err, &locked), errors.Is(err, store.ErrAccountLocked):
		return benchexec.CredentialAccountLocked, true
	case auth.IsPlatformToken(bearer) && errors.Is(err, auth.ErrInvalidToken):
		// The verifier answers an expired and a deleted token alike.
		return benchexec.CredentialPlatformTokenInvalid, true
	case errors.Is(err, auth.ErrExpiredToken):
		return benchexec.CredentialTokenExpired, true
	case errors.Is(err, auth.ErrInvalidToken):
		return benchexec.CredentialTokenInvalid, true
	case errors.Is(err, store.ErrNotFound):
		// The session lookup finds no live session for the token.
		return benchexec.CredentialSessionEnded, true
	}
	return "", false
}

// credentialRefusalEnglish is the English fallback of
// store.BenchmarkErrorCredentialExpired for each reason; the client's own
// copy is keyed by the same reasons.
var credentialRefusalEnglish = map[string]string{
	benchexec.CredentialTokenExpired:         "The sign-in the evaluation was created with expired while it was queued. Sign in again and run it again.",
	benchexec.CredentialTokenInvalid:         "The sign-in the evaluation was created with no longer verifies. Sign in again and run it again.",
	benchexec.CredentialSessionEnded:         "The sign-in session the evaluation was created in ended while it was queued (signed out, timed out, or the account was disabled or locked). Sign in again and run it again.",
	benchexec.CredentialPlatformTokenInvalid: "The platform token the evaluation was created with expired or was deleted while it was queued. Run it again with a valid token.",
	benchexec.CredentialAccountDisabled:      "The account that created the evaluation was disabled while it was queued. Ask an administrator to enable it, then run it again.",
	benchexec.CredentialAccountLocked:        "The account that created the evaluation was locked while it was queued. Ask an administrator to unlock it, then run it again.",
	benchexec.CredentialTenantDisabled:       "The tenant of the account that created the evaluation was disabled while it was queued. Ask a platform administrator to enable it, then run it again.",
}

func credentialRefusalFallback(reason any) string {
	if text, ok := reason.(string); ok && credentialRefusalEnglish[text] != "" {
		return credentialRefusalEnglish[text]
	}
	return "The credential the evaluation was created with was refused while it was queued. Sign in again and run it again."
}
