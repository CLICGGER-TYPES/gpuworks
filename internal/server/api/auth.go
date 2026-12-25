package api

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/aihelper"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/rpccontext"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/usagereport"
)

const (
	managementCookie = "gpuworks_session"
	// sessionRenewWaitBudget caps best-effort session renewal in managementAuth
	// so a saturated writer never blocks or fails read-only POST routes
	// (ADR 0147 decision 10.1).
	sessionRenewWaitBudget = 200 * time.Millisecond
)

// sessionCookie is the management session cookie's name (SessionPolicy.Cookie).
func (a *apiHandlers) sessionCookie() string {
	if a.sessionPolicy.Cookie != "" {
		return a.sessionPolicy.Cookie
	}
	return managementCookie
}

type loginRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
	// Tenant is the slug of the account's tenant, from the sign-in page's
	// path; absent or empty for the default tenant (ADR 0136 decision 3.1).
	Tenant string `json:"tenant"`
}

func (a *apiHandlers) login(w http.ResponseWriter, r *http.Request) {
	if !a.requireManagementOrigin(w, r) {
		return
	}
	if a.d.AuthSigner == nil || a.d.Store == nil {
		writeUnavailable(w, ErrorAuthNotConfigured, "management auth is not configured", nil)
		return
	}
	var req loginRequest
	if !decodeJSONBody(w, r, &req) || !validateTextField(w, "username", req.Username, deployment.MaxNameRunes) {
		return
	}
	username := strings.TrimSpace(req.Username)
	tenant, found, err := a.signInTenant(r.Context(), req.Tenant)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	account := tenantAccount(tenant.ID, username)
	if !found {
		account = unknownTenantAccount(req.Tenant, username)
	}
	finish, wait := a.loginThrottle.begin(time.Now().UTC(), a.loginClientIP(r), account)
	if wait > 0 {
		loginThrottled(w, wait)
		return
	}
	// A slug no tenant has is answered as a wrong password, after the same
	// password work as an unknown username in a tenant that exists: the
	// sign-in tells nobody, by its answer or its time, whether the tenant
	// exists.
	var u *store.User
	err = store.ErrNotFound
	if found {
		u, err = a.d.Store.InTenant(tenant.ID).AuthenticateUser(username, req.Password)
	} else {
		auth.RefusePassword(req.Password)
	}
	// A right password ends the attempt after the policy and the second
	// step are judged (beginSecondStep).
	if err != nil {
		finish(store.PasswordCheckOutcome(err), time.Now().UTC())
	}
	if errors.Is(err, store.ErrNotFound) {
		a.usageCounters().Inc(usagereport.KindLogin, "failed")
		writeProductError(w, http.StatusUnauthorized, ErrorInvalidCredentials, "invalid username or password", nil)
		return
	}
	if writeAccountRefusal(w, err) {
		// Only someone who proved the account's password learns this.
		a.usageCounters().Inc(usagereport.KindLogin, "failed")
		return
	}
	if err != nil {
		a.writeManagementAuthError(w, err)
		return
	}
	// auth.local_password: local_admin keeps the password form for the
	// administrators the platform cannot lose (ADR 0085 decision 8); checked
	// after the password, so it tells nothing to anyone else.
	if a.currentSessionPolicy().LocalPassword == auth.LocalPasswordLocalAdmin && !u.IsLocalAdmin() {
		finish(store.CheckAccepted, time.Now().UTC())
		a.usageCounters().Inc(usagereport.KindLogin, "failed")
		writeProductError(w, http.StatusForbidden, ErrorLocalPasswordDisabled,
			"this server signs users in through an identity source; local passwords are limited to local administrators", nil)
		return
	}
	// The second step, after the password and the policy, so only
	// someone who proved the password learns the account has factors.
	if a.beginSecondStep(w, a.d.Store.InTenant(tenant.ID), u, finish) {
		return
	}
	finish(store.CheckAccepted, time.Now().UTC())
	a.startSession(w, r, u)
}

// startSession makes the management session of u, whose sign-in is
// complete, and answers it: the opaque cookie for the browser and a Bearer
// token for other clients, bound to the same revocable session.
func (a *apiHandlers) startSession(w http.ResponseWriter, r *http.Request, u *store.User) {
	policy := a.currentSessionPolicy()
	credential, session, err := a.d.Store.CreateManagementSession(u, policy.IdleTimeout, policy.MaxLifetime)
	if err != nil {
		// Disabled or locked between the password check and the session.
		if writeAccountRefusal(w, err) {
			a.usageCounters().Inc(usagereport.KindLogin, "failed")
			return
		}
		a.writeManagementAuthError(w, err)
		return
	}
	// A refusal of an earlier sign-in through an identity source has
	// nothing left to say once a session exists.
	a.clearSignInRefusal(w, r)
	// Preserve the Bearer response for non-browser clients, bound to the same
	// revocable session. The browser receives only an opaque cookie.
	token, err := a.d.AuthSigner.Sign(auth.Claims{UserID: u.ID, Username: u.Username, Role: u.Role, SessionID: session.TokenHash})
	if err != nil {
		_ = a.d.Store.DeleteManagementSession(session.TokenHash)
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	a.setManagementCookie(w, r, credential, session.AbsoluteExpiresAt)
	noteCredential(w, auth.SessionRef(session.TokenHash), true)
	a.usageCounters().Inc(usagereport.KindLogin, "ok")
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"token": token, "user": map[string]any{
		"id": u.ID, "username": u.Username, "role": u.Role,
	}})
}

func (a *apiHandlers) logout(w http.ResponseWriter, r *http.Request) {
	if !a.requireManagementOrigin(w, r) {
		return
	}
	if a.d.Store == nil {
		writeUnavailable(w, ErrorAuthNotConfigured, "management auth is not configured", nil)
		return
	}
	// Revoke every presented credential, even if a stale Authorization header
	// would otherwise hide the browser cookie under normal Bearer precedence.
	hashes := []string{}
	if cookie, err := r.Cookie(a.sessionCookie()); err == nil && len(cookie.Value) == 64 {
		hashes = append(hashes, store.HashToken(cookie.Value))
	}
	if hash, err := a.managementSessionHash(r); err == nil && (len(hashes) == 0 || hashes[0] != hash) {
		hashes = append(hashes, hash)
	}
	if len(hashes) > 0 {
		noteCredential(w, auth.SessionRef(hashes[0]), false)
	}
	for _, hash := range hashes {
		if a.d.Store == nil {
			break
		}
		if err := a.d.Store.DeleteManagementSession(hash); err != nil {
			// An earlier credential may already be revoked: not a 503
			// (ADR 0147 decision 2).
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
	}
	http.SetCookie(w, &http.Cookie{Name: a.sessionCookie(), Value: "", Path: "/", HttpOnly: true, MaxAge: -1, SameSite: http.SameSiteLaxMode, Secure: a.managementCookieSecure(r)})
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]string{"status": "logged_out"})
}

func (a *apiHandlers) me(w http.ResponseWriter, r *http.Request) {
	id, ok := a.requestIdentity(w, r)
	if !ok {
		return
	}
	me, err := a.meOf(r, id.claims, id.token == nil)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, me)
}

// activity reports browser interaction. Passive GET polling and connection
// keepalives do not extend inactivity deadlines.
func (a *apiHandlers) activity(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNoContent)
}

func (a *apiHandlers) credentialNow() time.Time {
	if a.d.Health.ClusterClock != nil {
		if now := a.d.Health.ClusterClock(); !now.IsZero() {
			return now.UTC()
		}
	}
	return time.Now().UTC()
}

func (a *apiHandlers) managementSessionHash(r *http.Request) (string, error) {
	return a.managementSessionHashAt(r, a.credentialNow())
}

func (a *apiHandlers) managementSessionHashAt(r *http.Request, now time.Time) (string, error) {
	if bearer := auth.BearerToken(r.Header.Get("Authorization")); bearer != "" {
		if a.d.AuthSigner == nil {
			return "", auth.ErrInvalidToken
		}
		claims, err := a.d.AuthSigner.VerifyAt(bearer, now)
		if err != nil {
			return "", err
		}
		if claims.SessionID == "" {
			return "", auth.ErrInvalidToken
		}
		return claims.SessionID, nil
	}
	cookie, err := r.Cookie(a.sessionCookie())
	if err != nil || cookie.Value == "" || len(cookie.Value) != 64 {
		return "", auth.ErrInvalidToken
	}
	return store.HashToken(cookie.Value), nil
}

func (a *apiHandlers) authenticateManagement(r *http.Request) (auth.Claims, *store.ManagementSession, error) {
	if a.d.Store == nil {
		return auth.Claims{}, nil, auth.ErrInvalidToken
	}
	now := a.credentialNow()
	hash, err := a.managementSessionHashAt(r, now)
	if err != nil {
		return auth.Claims{}, nil, err
	}
	u, session, err := a.d.Store.ManagementSessionByHashAt(r.Context(), hash, now)
	if err != nil {
		return auth.Claims{}, nil, err
	}
	if bearer := auth.BearerToken(r.Header.Get("Authorization")); bearer != "" {
		claims, err := a.d.AuthSigner.VerifyAt(bearer, now)
		if err != nil {
			return auth.Claims{}, nil, err
		}
		if claims.UserID != u.ID {
			return auth.Claims{}, nil, auth.ErrInvalidToken
		}
	}
	return auth.Claims{UserID: u.ID, Username: u.Username, DisplayName: u.DisplayName, Role: u.Role, SessionID: hash, LocalAdmin: u.IsLocalAdmin(), TenantID: uint(u.TenantID)}, session, nil
}

// requestIdentity is the identity managementAuth resolved for r, before the
// route's write ledger opened, or r authenticated now when the handler is
// reached without it; with neither it writes the refusal itself. A handler
// reads the sign-in this way instead of checking it again: a second check
// inside the handler runs after the ledger opened, so a store refusal there
// would answer a read as an unknown outcome (ADR 0147 decision 3 B).
func (a *apiHandlers) requestIdentity(w http.ResponseWriter, r *http.Request) (identity, bool) {
	if id, ok := r.Context().Value(identityKey{}).(identity); ok {
		return id, true
	}
	id, err := a.authenticateIdentity(r)
	if err != nil {
		a.writeManagementAuthError(w, err)
		return identity{}, false
	}
	return id, true
}

func (a *apiHandlers) claimsFromRequest(r *http.Request) (auth.Claims, bool) {
	if id, ok := r.Context().Value(identityKey{}).(identity); ok {
		return id.claims, true
	}
	id, err := a.authenticateIdentity(r)
	return id.claims, err == nil
}

// errPlatformTokenOwnerDisabled is authenticateIdentity's answer for a whole
// platform token whose account is disabled. It is not store.ErrUserDisabled:
// a session of a disabled account reads as gone (401), while the token was
// kept and is refused with the reason (ADR 0085 decision 7).
var errPlatformTokenOwnerDisabled = errors.New("the platform token's account is disabled")

// errPlatformTokenTenantDisabled is authenticateIdentity's answer for a
// platform token of a disabled tenant: refused with TENANT_DISABLED (ADR
// 0100 decision 5), as a disabled owner's is with USER_DISABLED.
var errPlatformTokenTenantDisabled = errors.New("the platform token's tenant is disabled")

// platformTokenOwnerLocked is authenticateIdentity's answer for a whole
// platform token whose account is locked: refused with ACCOUNT_LOCKED and the
// lock, like a disabled owner's (ADR 0100 decision 1). err is the store's
// refusal, carrying the lock.
type platformTokenOwnerLocked struct{ err error }

func (e *platformTokenOwnerLocked) Error() string { return "the platform token's account is locked" }

// signInGone reports whether authenticateIdentity's err says the sign-in is
// gone (answered 401): the session or token is unknown, invalid or expired,
// or its account was disabled or locked.
func signInGone(err error) bool {
	return errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrTenantDisabled) || errors.Is(err, store.ErrUserDisabled) || errors.Is(err, store.ErrAccountLocked) ||
		errors.Is(err, auth.ErrInvalidToken) || errors.Is(err, auth.ErrExpiredToken)
}

// platformTokenRefused reports whether err refuses a platform token for its
// account's state (answered 403).
func platformTokenRefused(err error) bool {
	var locked *platformTokenOwnerLocked
	return errors.Is(err, errPlatformTokenTenantDisabled) || errors.Is(err, errPlatformTokenOwnerDisabled) || errors.As(err, &locked)
}

func (a *apiHandlers) writeManagementAuthError(w http.ResponseWriter, err error) {
	if errors.Is(err, errPlatformTokenTenantDisabled) {
		writeProductError(w, http.StatusForbidden, ErrorTenantDisabled, "this tenant is disabled; ask a platform administrator to enable it", nil)
		return
	}
	if errors.Is(err, errPlatformTokenOwnerDisabled) {
		writeProductError(w, http.StatusForbidden, ErrorUserDisabled, "this account is disabled; ask an administrator to enable it", nil)
		return
	}
	var locked *platformTokenOwnerLocked
	if errors.As(err, &locked) {
		writeAccountRefusal(w, locked.err)
		return
	}
	// A platform token the store could not check is answered 503 with
	// Retry-After, not 401: the client keeps its token and sends again.
	if a.writePlatformTokenUnchecked(w, err) {
		return
	}
	// A disabled or locked account's session is answered like a gone one:
	// it was deleted when the account was disabled or locked, and 401 is
	// what the console's session handling already means.
	if signInGone(err) {
		writeProductError(w, http.StatusUnauthorized, ErrorAuthenticationRequired, "authentication required", nil)
		return
	}
	// The session could not be checked. A cluster member's store answers a
	// refusal for what it did not run, which writeErr answers 503; anything
	// else is this server's failure (ADR 0147 decision 3).
	writeErr(w, http.StatusInternalServerError, err)
}

func (a *apiHandlers) managementAuth(next http.Handler) http.Handler {
	next = auditOutcome(a.d.Store, a.audit, next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, err := a.authenticateIdentity(r)
		if err != nil {
			a.writeManagementAuthError(w, err)
			return
		}
		noteCredential(w, id.credentialRef(), false)
		if id.token == nil && r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions {
			if !a.requireManagementOrigin(w, r) {
				return
			}
			renewCtx := rpccontext.WithAdmissionWait(rpccontext.WithoutWriteLedger(r.Context()), sessionRenewWaitBudget)
			session, err := a.d.Store.RenewManagementSessionContext(renewCtx, id.claims.SessionID, a.currentSessionPolicy().IdleTimeout)
			if err != nil {
				// Session renewal is best-effort: a cluster refusal must not
				// fail the request (ADR 0147 decision 10.1), while a revoked,
				// expired, disabled or locked session still answers 401.
				var refusal *messages.Refusal
				if !errors.As(err, &refusal) {
					a.writeManagementAuthError(w, err)
					return
				}
			} else if auth.BearerToken(r.Header.Get("Authorization")) == "" {
				cookie, _ := r.Cookie(a.sessionCookie())
				a.setManagementCookie(w, r, cookie.Value, session.AbsoluteExpiresAt)
			}
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), identityKey{}, id)))
	})
}

func (a *apiHandlers) requireManagementOrigin(w http.ResponseWriter, r *http.Request) bool {
	decision := a.sessionPolicy.CheckManagementOrigin(r)
	if !decision.Allowed {
		if a.d.Log != nil {
			a.d.Log.Warn("management request origin rejected", "browser_origin", decision.Browser, "observed_origin", decision.Observed)
		}
		writeProductError(w, http.StatusForbidden, ErrorManagementOriginRejected, "cross-origin management request rejected", nil)
	}
	return decision.Allowed
}

func (a *apiHandlers) managementCookieSecure(r *http.Request) bool {
	return a.sessionPolicy.CheckManagementOrigin(r).Secure
}

func (a *apiHandlers) setManagementCookie(w http.ResponseWriter, r *http.Request, value string, expires time.Time) {
	maxAge := int(time.Until(expires).Seconds())
	if maxAge <= 0 {
		maxAge = -1
	}
	http.SetCookie(w, &http.Cookie{Name: a.sessionCookie(), Value: value, Path: "/", HttpOnly: true,
		SameSite: http.SameSiteLaxMode, Secure: a.managementCookieSecure(r), Expires: expires, MaxAge: maxAge})
}

// identity is who a management request acts as, resolved once by
// managementAuth: a login session, or a platform token and its user.
type identity struct {
	claims auth.Claims
	token  *store.PlatformToken
}

// credentialRef names the credential of id in the logs: a platform token by
// its prefix, a session by auth.SessionRef; "" for neither.
func (id identity) credentialRef() string {
	if id.token != nil {
		return id.token.Prefix
	}
	if id.claims.SessionID != "" {
		return auth.SessionRef(id.claims.SessionID)
	}
	return ""
}

type identityKey struct{}

// requestToken is the platform token a request authenticated with, or nil
// for a login session.
func requestToken(r *http.Request) *store.PlatformToken {
	id, _ := r.Context().Value(identityKey{}).(identity)
	return id.token
}

// authenticateIdentity revalidates login sessions and uses the platform-token
// verifier, including on streams where a request's identity can be stale.
func (a *apiHandlers) authenticateIdentity(r *http.Request) (identity, error) {
	r, cancel := withHealthAuthBound(r)
	defer cancel()
	if bearer := auth.BearerToken(r.Header.Get("Authorization")); auth.IsPlatformToken(bearer) {
		if a.d.Store == nil {
			return identity{}, auth.ErrInvalidToken
		}
		token, user, err := a.d.Store.VerifyPlatformTokenAt(r.Context(), bearer, a.credentialNow())
		if errors.Is(err, store.ErrTenantDisabled) {
			return identity{}, errPlatformTokenTenantDisabled
		}
		if errors.Is(err, store.ErrUserDisabled) {
			return identity{}, errPlatformTokenOwnerDisabled
		}
		if errors.Is(err, store.ErrAccountLocked) {
			return identity{}, &platformTokenOwnerLocked{err: err}
		}
		if errors.Is(err, store.ErrInvalidPlatformToken) {
			return identity{}, auth.ErrInvalidToken
		}
		if err != nil {
			// Not a refusal: the store could not check the token, which may
			// well be valid. Never an identity either.
			return identity{}, &platformTokenUnchecked{err: err}
		}
		return identity{claims: auth.Claims{UserID: user.ID, Username: user.Username, DisplayName: user.DisplayName, Role: user.Role, TenantID: uint(user.TenantID),
			Restrictions: a.actionRestrictions(), Reach: newTokenReach(token, a.extensionRules)}, token: token}, nil
	}
	claims, _, err := a.authenticateManagement(r)
	if err == nil {
		claims.Restrictions = a.actionRestrictions()
	}
	return identity{claims: claims}, err
}

// actionRestrictions are the action restrictions in force now, which the
// identity of a request carries for every check of it (ADR 0101 decision
// 6): one atomic load, nil without a source.
func (a *apiHandlers) actionRestrictions() *auth.ActionRestrictions {
	if f := a.d.Extensions.Restrictions; f != nil {
		return f()
	}
	return nil
}

// sessionOnly refuses platform tokens: the routes it guards (the platform
// tokens themselves, accounts, plugins, a password change, ...) need a login
// session. The refusal says what the route needs, whichever route it is.
func sessionOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if t := requestToken(r); t != nil {
			writeErr(w, http.StatusForbidden, sessionRefusal(t))
			return
		}
		next.ServeHTTP(w, r)
	})
}

// tokenAllows reports whether t may make a request of effect: a read token
// reads and previews, a recoverable token also makes recoverable changes, a
// write token - and a request with no token - anything its user may.
func tokenAllows(t *store.PlatformToken, effect aihelper.Effect) bool {
	if t == nil {
		return true
	}
	switch t.Scope {
	case store.PlatformTokenWrite:
		return true
	case store.PlatformTokenRecoverable:
		return effect != aihelper.EffectIrreversible
	default:
		return effect == aihelper.EffectRead
	}
}

// tokenMayTake reports whether t may take act, judged by what act does
// (actionEffect, its declared effect): the projection DTO action fields
// need.
func tokenMayTake(t *store.PlatformToken, act auth.Action) bool {
	return tokenAllows(t, actionEffect(act))
}

// tokenRefusal is what t's request of effect is answered when t's scope
// does not reach it, nil when it does (tokenAllows). It and sessionRefusal
// are the one place a token's refusals - code and parameters - are written,
// for the routes' guards (tokensWithinScope, sessionOnly) and for the reach
// a DTO's refusal field asks (tokenReach.ExtensionRefusal) alike. The
// parameters are plain strings, in process as on the wire.
func tokenRefusal(t *store.PlatformToken, effect aihelper.Effect) *messages.ProductError {
	if tokenAllows(t, effect) {
		return nil
	}
	if t.Scope == store.PlatformTokenRecoverable {
		return messages.NewProductError(ErrorPlatformTokenRecoverableOnly, "a recoverable token cannot make irreversible changes", map[string]any{"scope": t.Scope, "effect": string(effect)})
	}
	return messages.NewProductError(ErrorPlatformTokenReadOnly, "a read token can only read", map[string]any{"scope": t.Scope})
}

// sessionRefusal is what t, a token of any scope, is answered on a route
// that needs a login session.
func sessionRefusal(t *store.PlatformToken) *messages.ProductError {
	return messages.NewProductError(ErrorPlatformTokenNotAllowed, "this route needs a login session; platform tokens cannot use it", map[string]any{"scope": t.Scope})
}

// tokensWithinScope lets a platform token make only requests its scope
// reaches, judged by the effect of the route matched (route_effects.go).
func tokensWithinScope(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if t := requestToken(r); t != nil && t.Scope != store.PlatformTokenWrite {
			if refusal := tokenRefusal(t, routeEffect(r.Method, matchedPattern(r), r.URL.Query())); refusal != nil {
				writeErr(w, http.StatusForbidden, refusal)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// matchedPattern is the route pattern the request matched, or its path when
// routing has not named one.
func matchedPattern(r *http.Request) string {
	if rc := chi.RouteContext(r.Context()); rc != nil {
		if p := rc.RoutePattern(); p != "" {
			return p
		}
	}
	return r.URL.Path
}

// withClaims hands the signed-in user's claims to next through the request
// context, so the playground's request records name the user.
func (a *apiHandlers) withClaims(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if claims, ok := a.claimsFromRequest(r); ok {
			r = r.WithContext(auth.WithClaims(r.Context(), claims))
		}
		next.ServeHTTP(w, r)
	})
}

// managementRequestOrigin trusts forwarded origin headers only from a
// trusted proxy peer, keeping cookie security and Origin checks aligned
// (auth.ProxyTrust.Origin).
func (a *apiHandlers) managementRequestOrigin(r *http.Request) string {
	return a.sessionPolicy.Proxies.Origin(r)
}
