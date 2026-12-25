package api

import (
	"errors"
	"net/http"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/store"
)

type changePasswordRequest struct {
	CurrentPassword string `json:"current_password"`
	NewPassword     string `json:"new_password"`
}

// changePassword replaces the signed-in user's own password, in the
// tenant of the user's account. The current password is checked under the
// login throttle, so a borrowed session cannot be used to guess it faster
// than the sign-in page allows. Every session of the user ends, this one
// included; API keys and platform tokens stay.
func (a *apiHandlers) changePassword(w http.ResponseWriter, r *http.Request) {
	if !a.requireManagementOrigin(w, r) {
		return
	}
	claims, ok := a.claimsFromRequest(r)
	if !ok {
		writeProductError(w, http.StatusUnauthorized, ErrorAuthenticationRequired, "authentication required", nil)
		return
	}
	var req changePasswordRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	// Both passwords are judged on every submission, so the form can mark
	// both fields at once instead of revealing one problem per attempt.
	policyErr := auth.ValidatePassword(req.NewPassword)
	account := a.callerTenant(r)
	finish, wait := a.loginThrottle.begin(time.Now().UTC(), a.loginClientIP(r), throttledAccount(claims))
	if wait > 0 {
		loginThrottled(w, wait)
		return
	}
	_, err := account.AuthenticateUser(claims.Username, req.CurrentPassword)
	// A wrong password is a failure now. A right one clears the account's
	// failures only with the change made, which ends every session, this
	// one included: a refused change (policy, unchanged) judges nothing,
	// else a session holder who knows the password could clear at will the
	// failures that wrong codes of a second factor built up.
	outcome := store.PasswordCheckOutcome(err)
	if outcome == store.CheckAccepted {
		outcome = store.CheckUnchecked
	}
	defer func() { finish(outcome, time.Now().UTC()) }()
	if errors.Is(err, store.ErrNotFound) {
		var params map[string]any
		if policyErr != nil {
			params = passwordPolicyParams()
			params["new_password"] = passwordPolicyCode(policyErr)
		}
		writeProductError(w, http.StatusBadRequest, ErrorCurrentPasswordInvalid, "the current password is wrong", params)
		return
	}
	if err != nil {
		a.writeManagementAuthError(w, err)
		return
	}
	if policyErr != nil {
		writePasswordPolicyError(w, policyErr)
		return
	}
	// Judged after the current password is known to be right, so a typo there
	// is reported as such rather than as an unchanged password.
	if req.NewPassword == req.CurrentPassword {
		writeProductError(w, http.StatusBadRequest, ErrorPasswordUnchanged, "the new password is the current password", nil)
		return
	}
	if err := account.SetUserPassword(claims.Username, req.NewPassword); err != nil {
		if errors.Is(err, auth.ErrPasswordPolicy) {
			writePasswordPolicyError(w, err)
			return
		}
		a.writeManagementAuthError(w, err)
		return
	}
	outcome = store.CheckAccepted
	// The install-time record now holds a password that no longer works. It
	// names an account of the default tenant only.
	if a.d.ForgetInitialCredentials != nil && claims.InDefaultTenant() {
		if err := a.d.ForgetInitialCredentials(claims.Username); err != nil && a.d.Log != nil {
			a.d.Log.Warn("initial admin credentials file not removed after a password change; delete it by hand", "err", err)
		}
	}
	http.SetCookie(w, &http.Cookie{Name: a.sessionCookie(), Value: "", Path: "/", HttpOnly: true, MaxAge: -1, SameSite: http.SameSiteLaxMode, Secure: a.managementCookieSecure(r)})
	writeJSON(w, http.StatusOK, map[string]string{"status": "password_changed"})
}

// throttledAccount is the account name the login throttle counts a
// password check against: the username in the default tenant, as the sign-in
// page counts it, and the username qualified by its tenant elsewhere, so the
// failures of another tenant's account never hold back a default-tenant
// account of the same name. Usernames carry no control characters
// (accounts refuse them), so the NUL keeps the two apart.
func throttledAccount(claims auth.Claims) string {
	return tenantAccount(claimsTenant(claims), claims.Username)
}

// passwordPolicy is the rule a new password must meet, for the change form
// to state before the server is asked.
func passwordPolicy() dto.PasswordPolicy {
	return dto.PasswordPolicy{MinLength: auth.MinPasswordRunes, MaxLength: auth.MaxPasswordRunes}
}

// passwordPolicyErrors names each policy reason's product error.
var passwordPolicyErrors = map[string]string{
	auth.PolicyLength:     ErrorPasswordLength,
	auth.PolicyCharacters: ErrorPasswordCharacters,
	auth.PolicyGuessable:  ErrorPasswordGuessable,
}

// passwordPolicyCode is the product error naming why err rejected a password.
func passwordPolicyCode(err error) string {
	var policy *auth.PolicyError
	if errors.As(err, &policy) && passwordPolicyErrors[policy.Reason] != "" {
		return passwordPolicyErrors[policy.Reason]
	}
	return ErrorPasswordGuessable
}

func passwordPolicyParams() map[string]any {
	return map[string]any{"min": auth.MinPasswordRunes, "max": auth.MaxPasswordRunes}
}

func writePasswordPolicyError(w http.ResponseWriter, err error) {
	writeProductError(w, http.StatusBadRequest, passwordPolicyCode(err), err.Error(), passwordPolicyParams())
}
