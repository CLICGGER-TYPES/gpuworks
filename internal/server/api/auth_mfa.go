package api

import (
	"errors"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/mfa"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/usagereport"
)

// The second factors of a password sign-in (ADR 0143). The handlers here
// decode, call the store and map its errors to codes; which methods exist
// is mfa.Methods, what each does is the store's.

// The codes of the second factors.
const (
	ErrorMFAChallengeInvalid  = messages.ErrorMFAChallengeInvalid
	ErrorMFACodeInvalid       = messages.ErrorMFACodeInvalid
	ErrorMFAMethodUnknown     = messages.ErrorMFAMethodUnknown
	ErrorMFAAlreadyEnrolled   = messages.ErrorMFAAlreadyEnrolled
	ErrorMFANotEnrolled       = messages.ErrorMFANotEnrolled
	ErrorMFAEnrollmentInvalid = messages.ErrorMFAEnrollmentInvalid
	ErrorMFAUnavailable       = messages.ErrorMFAUnavailable
	ErrorOwnMFAReset          = messages.ErrorOwnMFAReset
	ErrorLocalAdminMFAReset   = messages.ErrorLocalAdminMFAReset
)

// defaultMFAIssuer names the server in an authenticator app when the
// branding sets no product name.
const defaultMFAIssuer = "GPUWorks"

// mfaRoutes mounts the second-factor routes on the core router r. The
// sign-in's second step is open like the first; the caller's own factors
// and an administrator's reset (users.manage, route_actions_table.go) take
// a login session.
func (a *apiHandlers) mfaRoutes(r chi.Router) {
	r.Post("/auth/login/mfa", a.loginMFA)
	own := r.With(a.managementAuth, sessionOnly)
	own.Get("/auth/mfa", a.mfaStatus)
	own.Post("/auth/mfa/totp/enrollment", a.beginTOTPEnrollment)
	own.Post("/auth/mfa/totp", a.enableTOTP)
	own.Post("/auth/mfa/{method}/remove", a.removeMFA)
	own.Post("/users/{id}/mfa/reset", a.resetUserMFA)
}

func mfaMethodNames(ms []mfa.Method) []string {
	out := make([]string, len(ms))
	for i, m := range ms {
		out[i] = string(m)
	}
	return out
}

// beginSecondStep starts the second step of a password sign-in of u, whose
// password was right (ADR 0143 decision 4). An account without factors has
// none: false, and the caller makes the session. Otherwise it answers 200
// with the next step, a ticket and the account's methods, and no session;
// the attempt ends with nothing judged, so a right password alone never
// clears the account's failures. It answers a store failure too; true
// whenever it answered.
func (a *apiHandlers) beginSecondStep(w http.ResponseWriter, tenant *store.TenantStore, u *store.User, finish func(store.CheckOutcome, time.Time)) bool {
	ticket, expires, methods, err := tenant.BeginMFAChallenge(u, a.clock())
	if err == nil && ticket == "" {
		return false
	}
	finish(store.CheckUnchecked, time.Now().UTC())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return true
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, dto.LoginNextStep{NextStep: dto.LoginStepMFA, Methods: mfaMethodNames(methods), Ticket: ticket, ExpiresAt: expires})
	return true
}

// loginMFA finishes a password sign-in with its ticket and a current code
// of one of the account's factors, and answers as a sign-in without a
// second step does. A wrong code counts as a failed sign-in of the account
// and against the ticket.
func (a *apiHandlers) loginMFA(w http.ResponseWriter, r *http.Request) {
	if !a.requireManagementOrigin(w, r) {
		return
	}
	if a.d.AuthSigner == nil || a.d.Store == nil {
		writeUnavailable(w, ErrorAuthNotConfigured, "management auth is not configured", nil)
		return
	}
	var req dto.LoginMFARequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	challengeInvalid := func() {
		writeProductError(w, http.StatusUnauthorized, ErrorMFAChallengeInvalid, "the sign-in expired; sign in again", nil)
	}
	summary, found, err := a.signInTenant(r.Context(), req.Tenant)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if !found {
		challengeInvalid()
		return
	}
	tenant := a.d.Store.InTenant(summary.ID)
	u, err := tenant.MFAChallengeAccount(req.Ticket, a.clock())
	if errors.Is(err, store.ErrMFAChallengeInvalid) || errors.Is(err, store.ErrNotFound) {
		challengeInvalid()
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	finish, wait := a.loginThrottle.begin(time.Now().UTC(), a.loginClientIP(r), tenantAccount(summary.ID, u.Username))
	if wait > 0 {
		loginThrottled(w, wait)
		return
	}
	u, method, err := tenant.CompleteMFAChallenge(req.Ticket, mfa.Method(req.Method), req.Code, a.clock())
	switch {
	case err == nil:
		finish(store.CheckAccepted, time.Now().UTC())
		a.startSession(w, r, u)
	case errors.Is(err, store.ErrMFAChallengeInvalid):
		finish(store.CheckUnchecked, time.Now().UTC())
		challengeInvalid()
	case errors.Is(err, store.ErrMFACodeInvalid), errors.Is(err, store.ErrMFANotEnrolled), errors.Is(err, store.ErrMFAMethodUnknown):
		finish(store.CheckRefused, time.Now().UTC())
		a.usageCounters().Inc(usagereport.KindLogin, "failed")
		writeProductError(w, http.StatusUnauthorized, ErrorMFACodeInvalid, "the second factor code is wrong", map[string]any{"method": string(method)})
	case errors.Is(err, store.ErrMFAUnavailable):
		finish(store.CheckUnchecked, time.Now().UTC())
		// The check rolled back with nothing written: a refusal before
		// work, until the server is configured (ADR 0147 decision 2).
		writeUnavailable(w, ErrorMFAUnavailable, "the server cannot check second factors", nil)
	default:
		finish(store.CheckUnchecked, time.Now().UTC())
		writeErr(w, http.StatusInternalServerError, err)
	}
}

// writeMFAError answers the store's refusals of a second-factor change; false
// for an error that is none of them.
func writeMFAError(w http.ResponseWriter, method mfa.Method, err error) bool {
	params := map[string]any{"method": string(method)}
	switch {
	case errors.Is(err, store.ErrMFAMethodUnknown):
		writeProductError(w, http.StatusBadRequest, ErrorMFAMethodUnknown, "unknown second factor method", params)
	case errors.Is(err, store.ErrMFACodeInvalid):
		writeProductError(w, http.StatusBadRequest, ErrorMFACodeInvalid, "the second factor code is wrong", params)
	case errors.Is(err, store.ErrMFAAlreadyEnrolled):
		writeProductError(w, http.StatusConflict, ErrorMFAAlreadyEnrolled, "the account already has a second factor of this method", params)
	case errors.Is(err, store.ErrMFANotEnrolled):
		writeProductError(w, http.StatusConflict, ErrorMFANotEnrolled, "the account has no second factor of this method", params)
	case errors.Is(err, store.ErrMFAEnrollmentInvalid):
		writeProductError(w, http.StatusBadRequest, ErrorMFAEnrollmentInvalid, "the enrollment expired; start it again", params)
	case errors.Is(err, store.ErrMFAUnavailable):
		// The store has no key to seal or open factors with and refuses
		// before it writes anything; it lasts until the server is
		// configured, so it is not retried (ADR 0147 decision 2).
		writeUnavailable(w, ErrorMFAUnavailable, "the server cannot seal second factors", nil)
	default:
		return false
	}
	return true
}

// mfaStatus answers the caller's second factors: every method the server
// supports, with the caller's factor of it and the actions open.
func (a *apiHandlers) mfaStatus(w http.ResponseWriter, r *http.Request) {
	claims, ok := a.claimsFromRequest(r)
	if !ok {
		writeProductError(w, http.StatusUnauthorized, ErrorAuthenticationRequired, "authentication required", nil)
		return
	}
	factors, err := a.callerTenant(r).MFAFactors(claims.UserID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, mfaStatusDTO(factors))
}

func mfaStatusDTO(factors []store.MFAFactor) dto.MFAStatus {
	out := dto.MFAStatus{Methods: []dto.MFAMethodStatus{}}
	for _, m := range mfa.Methods() {
		s := dto.MFAMethodStatus{Method: string(m), CanEnroll: true}
		for _, f := range factors {
			if mfa.Method(f.Method) == m {
				at := f.CreatedAt
				s = dto.MFAMethodStatus{Method: string(m), Enrolled: true, EnrolledAt: &at, LastUsedAt: f.LastUsedAt, CanRemove: true}
				break
			}
		}
		out.Methods = append(out.Methods, s)
	}
	return out
}

// beginTOTPEnrollment starts adding an authenticator app: the answer holds
// the new secret, which nothing stores until enableTOTP finishes it.
func (a *apiHandlers) beginTOTPEnrollment(w http.ResponseWriter, r *http.Request) {
	if !a.requireManagementOrigin(w, r) {
		return
	}
	claims, ok := a.claimsFromRequest(r)
	if !ok {
		writeProductError(w, http.StatusUnauthorized, ErrorAuthenticationRequired, "authentication required", nil)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	e, err := a.callerTenant(r).BeginTOTPEnrollment(claims.UserID, a.clock().UTC())
	if writeMFAError(w, mfa.MethodTOTP, err) {
		return
	}
	if err != nil {
		a.writeManagementAuthError(w, err)
		return
	}
	issuer := a.d.Store.Branding().ProductName
	if issuer == "" {
		issuer = defaultMFAIssuer
	}
	writeJSON(w, http.StatusOK, dto.TOTPEnrollment{
		Secret: e.Secret, OTPAuthURI: mfa.TOTPURI(issuer, claims.Username, e.Secret), Token: e.Token, ExpiresAt: e.ExpiresAt,
		Digits: mfa.TOTPDigits, PeriodSeconds: int(mfa.TOTPPeriod / time.Second),
	})
}

// checkCurrentPassword checks the caller's password under the login
// throttle, as a password change does, so a borrowed session can neither
// add a factor that locks its owner out nor remove one without it. It
// answers the request itself when the password is not right, and false.
//
// A right password does not end the throttle attempt: the change it
// guards also judges a code, and done ends the attempt with the change's
// outcome (codeOutcome), exactly once. A right password with a wrong code
// is then a failure of the account, as at the second step of a sign-in, so
// a session holder who knows the password cannot guess the code of a
// factor to remove at will, nor clear the failures that guesses built up.
func (a *apiHandlers) checkCurrentPassword(w http.ResponseWriter, r *http.Request, claims auth.Claims, password string) (done func(error), ok bool) {
	finish, wait := a.loginThrottle.begin(time.Now().UTC(), a.loginClientIP(r), throttledAccount(claims))
	if wait > 0 {
		loginThrottled(w, wait)
		return nil, false
	}
	_, err := a.callerTenant(r).AuthenticateUser(claims.Username, password)
	if err != nil {
		finish(store.PasswordCheckOutcome(err), time.Now().UTC())
		if errors.Is(err, store.ErrNotFound) {
			writeProductError(w, http.StatusBadRequest, ErrorCurrentPasswordInvalid, "the current password is wrong", nil)
		} else {
			a.writeManagementAuthError(w, err)
		}
		return nil, false
	}
	return func(changeErr error) { finish(codeOutcome(changeErr), time.Now().UTC()) }, true
}

// codeOutcome is the throttle outcome of a change that a right password
// let through to its code: accepted only when the change was made, refused
// for a wrong code, and nothing for any other refusal (an expired
// enrollment, a factor already there or not there) or a store error.
func codeOutcome(err error) store.CheckOutcome {
	switch {
	case err == nil:
		return store.CheckAccepted
	case errors.Is(err, store.ErrMFACodeInvalid):
		return store.CheckRefused
	}
	return store.CheckUnchecked
}

// enableTOTP finishes an enrollment with a current code of its secret and the
// caller's password, and answers the caller's second factors.
func (a *apiHandlers) enableTOTP(w http.ResponseWriter, r *http.Request) {
	if !a.requireManagementOrigin(w, r) {
		return
	}
	claims, ok := a.claimsFromRequest(r)
	if !ok {
		writeProductError(w, http.StatusUnauthorized, ErrorAuthenticationRequired, "authentication required", nil)
		return
	}
	var req dto.EnableTOTPRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	done, ok := a.checkCurrentPassword(w, r, claims, req.CurrentPassword)
	if !ok {
		return
	}
	tenant := a.callerTenant(r)
	err := tenant.EnableTOTP(claims.UserID, req.Token, req.Code, a.clock().UTC())
	done(err)
	if writeMFAError(w, mfa.MethodTOTP, err) {
		return
	}
	if err != nil {
		a.writeManagementAuthError(w, err)
		return
	}
	a.logOwnMFAChange(r, claims, "mfa_enroll", mfa.MethodTOTP)
	a.mfaStatus(w, r)
}

// removeMFA removes the caller's factor of the path's method with a current
// code of it and the caller's password, and answers the caller's second
// factors.
func (a *apiHandlers) removeMFA(w http.ResponseWriter, r *http.Request) {
	if !a.requireManagementOrigin(w, r) {
		return
	}
	claims, ok := a.claimsFromRequest(r)
	if !ok {
		writeProductError(w, http.StatusUnauthorized, ErrorAuthenticationRequired, "authentication required", nil)
		return
	}
	method := mfa.Method(chi.URLParam(r, "method"))
	var req dto.RemoveMFARequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if !mfa.Known(method) {
		writeMFAError(w, method, store.ErrMFAMethodUnknown)
		return
	}
	done, ok := a.checkCurrentPassword(w, r, claims, req.CurrentPassword)
	if !ok {
		return
	}
	err := a.callerTenant(r).RemoveMFA(claims.UserID, method, req.Code, a.clock().UTC())
	done(err)
	if writeMFAError(w, method, err) {
		return
	}
	if err != nil {
		a.writeManagementAuthError(w, err)
		return
	}
	a.logOwnMFAChange(r, claims, "mfa_remove", method)
	a.mfaStatus(w, r)
}

// logOwnMFAChange records a change of the caller's own second factors.
func (a *apiHandlers) logOwnMFAChange(r *http.Request, claims auth.Claims, action string, method mfa.Method) {
	if a.d.Log != nil {
		a.d.Log.Info("account second factor changed", "action", action, "method", string(method),
			"user_id", claims.UserID, "tenant_id", claims.TenantID, "client_ip", a.loginClientIP(r))
	}
}

// resetUserMFA removes every second factor of an account, for an
// administrator, when its owner lost them; its sessions end.
func (a *apiHandlers) resetUserMFA(w http.ResponseWriter, r *http.Request) {
	id, ok := a.userIDFromPath(w, r)
	if !ok {
		return
	}
	tenant, ok := a.accountTenant(w, r, auth.ActionUsersManage)
	if !ok {
		return
	}
	actor, _ := a.claimsFromRequest(r)
	u, err := tenant.ResetUserMFA(actor.UserID, id)
	switch {
	case errors.Is(err, store.ErrOwnMFAReset):
		writeProductError(w, http.StatusConflict, ErrorOwnMFAReset,
			"remove your own second factor with a current code (POST /api/v1/auth/mfa/{method}/remove)", nil)
		return
	case errors.Is(err, store.ErrLocalAdminMFAReset):
		writeProductError(w, http.StatusConflict, ErrorLocalAdminMFAReset,
			"a local administrator's second factors are reset with gpuworks reset-password", map[string]any{"id": id})
		return
	}
	if writeAccountWriteError(w, id, err) {
		return
	}
	a.logAccountChange(r, tenant, "reset_mfa", id, "")
	writeUser(w, tenant, u)
}
