package api

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/usagereport"
)

const managementCookie = "gpuworks_session"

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
}

func (a *apiHandlers) login(w http.ResponseWriter, r *http.Request) {
	if !a.managementOriginAllowed(r) {
		writeProductError(w, http.StatusForbidden, ErrorManagementOriginRejected, "cross-origin management request rejected", nil)
		return
	}
	if a.d.AuthSigner == nil || a.d.Store == nil {
		writeProductError(w, http.StatusServiceUnavailable, ErrorAuthNotConfigured, "management auth is not configured", nil)
		return
	}
	var req loginRequest
	if !decodeJSONBody(w, r, &req) || !validateTextField(w, "username", req.Username, deployment.MaxNameRunes) {
		return
	}
	finish, wait := a.loginThrottle.begin(time.Now().UTC(), a.loginClientIP(r), req.Username)
	if wait > 0 {
		loginThrottled(w, wait)
		return
	}
	u, err := a.d.Store.AuthenticateUser(strings.TrimSpace(req.Username), req.Password)
	finish(err == nil, time.Now().UTC())
	if errors.Is(err, store.ErrNotFound) {
		a.usageCounters().Inc(usagereport.KindLogin, "failed")
		writeProductError(w, http.StatusUnauthorized, ErrorInvalidCredentials, "invalid username or password", nil)
		return
	}
	if errors.Is(err, store.ErrUserDisabled) {
		// Only someone who proved the account's password learns this.
		a.usageCounters().Inc(usagereport.KindLogin, "failed")
		writeProductError(w, http.StatusForbidden, ErrorUserDisabled, "this account is disabled; ask an administrator to enable it", nil)
		return
	}
	if err != nil {
		a.writeManagementAuthError(w, err)
		return
	}
	// auth.local_password: local_admin keeps the password form for the
	// administrators the platform cannot lose (ADR 0085 decision 8); checked
	// after the password, so it tells nothing to anyone else.
	if a.sessionPolicy.LocalPassword == auth.LocalPasswordLocalAdmin && !u.IsLocalAdmin() {
		a.usageCounters().Inc(usagereport.KindLogin, "failed")
		writeProductError(w, http.StatusForbidden, ErrorLocalPasswordDisabled,
			"this server signs users in through an identity source; local passwords are limited to local administrators", nil)
		return
	}
	policy := a.sessionPolicy.Normalized()
	credential, session, err := a.d.Store.CreateManagementSession(u, policy.IdleTimeout, policy.MaxLifetime)
	if err != nil {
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
	if !a.managementOriginAllowed(r) {
		writeProductError(w, http.StatusForbidden, ErrorManagementOriginRejected, "cross-origin management request rejected", nil)
		return
	}
	if a.d.Store == nil {
		writeProductError(w, http.StatusServiceUnavailable, ErrorAuthNotConfigured, "management auth is not configured", nil)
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
			writeErr(w, http.StatusServiceUnavailable, err)
			return
		}
	}
	http.SetCookie(w, &http.Cookie{Name: a.sessionCookie(), Value: "", Path: "/", HttpOnly: true, MaxAge: -1, SameSite: http.SameSiteLaxMode, Secure: a.managementCookieSecure(r)})
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]string{"status": "logged_out"})
}

func (a *apiHandlers) me(w http.ResponseWriter, r *http.Request) {
	id, err := a.authenticateIdentity(r)
	if err != nil {
		a.writeManagementAuthError(w, err)
		return
	}
	claims := id.claims
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"id": claims.UserID, "username": claims.Username, "role": claims.Role, "local_admin": claims.LocalAdmin, "password_policy": passwordPolicy()})
}

// activity reports browser interaction. Passive GET polling and connection
// keepalives do not extend inactivity deadlines.
func (a *apiHandlers) activity(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNoContent)
}

func (a *apiHandlers) managementSessionHash(r *http.Request) (string, error) {
	if bearer := auth.BearerToken(r.Header.Get("Authorization")); bearer != "" {
		if a.d.AuthSigner == nil {
			return "", auth.ErrInvalidToken
		}
		claims, err := a.d.AuthSigner.Verify(bearer)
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
	hash, err := a.managementSessionHash(r)
	if err != nil {
		return auth.Claims{}, nil, err
	}
	u, session, err := a.d.Store.ManagementSessionByHash(hash)
	if err != nil {
		return auth.Claims{}, nil, err
	}
	if bearer := auth.BearerToken(r.Header.Get("Authorization")); bearer != "" {
		claims, err := a.d.AuthSigner.Verify(bearer)
		if err != nil {
			return auth.Claims{}, nil, err
		}
		if claims.UserID != u.ID {
			return auth.Claims{}, nil, auth.ErrInvalidToken
		}
	}
	return auth.Claims{UserID: u.ID, Username: u.Username, Role: u.Role, SessionID: hash, LocalAdmin: u.IsLocalAdmin(), TenantID: uint(u.TenantID)}, session, nil
}

func (a *apiHandlers) claimsFromRequest(r *http.Request) (auth.Claims, bool) {
	if id, ok := r.Context().Value(identityKey{}).(identity); ok {
		return id.claims, true
	}
	id, err := a.authenticateIdentity(r)
	return id.claims, err == nil
}

// managementStreamAllowed authenticates a long-lived stream's request
// again, as its route's checks did when it opened, and asks the role
// ceiling for act again with the identity read now; auth.NoAction for a
// stream that takes none.
func (a *apiHandlers) managementStreamAllowed(r *http.Request, act auth.Action) bool {
	id, err := a.authenticateIdentity(r)
	return err == nil && streamMay(id.claims, act)
}

// streamMay reports whether a stream's caller, re-read, may still take act:
// always for auth.NoAction, else what the role ceiling says.
func streamMay(claims auth.Claims, act auth.Action) bool {
	return act == auth.NoAction || claims.May(act)
}

// errPlatformTokenOwnerDisabled is authenticateIdentity's answer for a whole
// platform token whose account is disabled. It is not store.ErrUserDisabled:
// a session of a disabled account reads as gone (401), while the token was
// kept and is refused with the reason (ADR 0085 decision 7).
var errPlatformTokenOwnerDisabled = errors.New("the platform token's account is disabled")

func (a *apiHandlers) writeManagementAuthError(w http.ResponseWriter, err error) {
	if errors.Is(err, errPlatformTokenOwnerDisabled) {
		writeProductError(w, http.StatusForbidden, ErrorUserDisabled, "this account is disabled; ask an administrator to enable it", nil)
		return
	}
	// A platform token the store could not check is answered 503 with
	// Retry-After, not 401: the client keeps its token and sends again.
	if a.writePlatformTokenUnchecked(w, err) {
		return
	}
	// A disabled account's session is answered like a gone one: it was
	// deleted when the account was disabled, and 401 is what the console's
	// session handling already means.
	if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrUserDisabled) ||
		errors.Is(err, auth.ErrInvalidToken) || errors.Is(err, auth.ErrExpiredToken) {
		writeProductError(w, http.StatusUnauthorized, ErrorAuthenticationRequired, "authentication required", nil)
		return
	}
	writeErr(w, http.StatusServiceUnavailable, err)
}

func (a *apiHandlers) managementAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, err := a.authenticateIdentity(r)
		if err != nil {
			a.writeManagementAuthError(w, err)
			return
		}
		noteCredential(w, id.credentialRef(), false)
		if id.token == nil && r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions {
			if !a.managementOriginAllowed(r) {
				writeProductError(w, http.StatusForbidden, ErrorManagementOriginRejected, "cross-origin management request rejected", nil)
				return
			}
			session, err := a.d.Store.RenewManagementSession(id.claims.SessionID, a.sessionPolicy.Normalized().IdleTimeout)
			if err != nil {
				a.writeManagementAuthError(w, err)
				return
			}
			if auth.BearerToken(r.Header.Get("Authorization")) == "" {
				cookie, _ := r.Cookie(a.sessionCookie())
				a.setManagementCookie(w, r, cookie.Value, session.AbsoluteExpiresAt)
			}
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), identityKey{}, id)))
	})
}

func (a *apiHandlers) managementOriginAllowed(r *http.Request) bool {
	if r.Header.Get("Sec-Fetch-Site") == "cross-site" {
		return false
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	} // Non-browser clients do not send Origin.
	u, err := url.Parse(origin)
	base, baseErr := url.Parse(a.managementRequestOrigin(r))
	return err == nil && baseErr == nil && u.Scheme == base.Scheme && strings.EqualFold(u.Host, base.Host) &&
		u.User == nil && u.RawQuery == "" && u.Fragment == "" && (u.Path == "" || u.Path == "/")
}

func (a *apiHandlers) managementCookieSecure(r *http.Request) bool {
	base, err := url.Parse(a.managementRequestOrigin(r))
	return r.TLS != nil || (err == nil && base.Scheme == "https")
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
	if bearer := auth.BearerToken(r.Header.Get("Authorization")); auth.IsPlatformToken(bearer) {
		if a.d.Store == nil {
			return identity{}, auth.ErrInvalidToken
		}
		token, user, err := a.d.Store.VerifyPlatformToken(bearer)
		if errors.Is(err, store.ErrUserDisabled) {
			return identity{}, errPlatformTokenOwnerDisabled
		}
		if errors.Is(err, store.ErrInvalidPlatformToken) {
			return identity{}, auth.ErrInvalidToken
		}
		if err != nil {
			// Not a refusal: the store could not check the token, which may
			// well be valid. Never an identity either.
			return identity{}, &platformTokenUnchecked{err: err}
		}
		return identity{claims: auth.Claims{UserID: user.ID, Username: user.Username, Role: user.Role, TenantID: uint(user.TenantID)}, token: token}, nil
	}
	claims, _, err := a.authenticateManagement(r)
	return identity{claims: claims}, err
}

// sessionOnly refuses platform tokens: the routes it guards (the platform
// tokens themselves, accounts, plugins, a password change, ...) need a login
// session. The refusal says what the route needs, whichever route it is.
func sessionOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if t := requestToken(r); t != nil {
			writeProductError(w, http.StatusForbidden, ErrorPlatformTokenNotAllowed, "this route needs a login session; platform tokens cannot use it", map[string]any{"scope": t.Scope})
			return
		}
		next.ServeHTTP(w, r)
	})
}

func tokenAllowsWrite(t *store.PlatformToken) bool {
	return t == nil || t.Scope == store.PlatformTokenWrite
}

// readTokensRead lets a read token only read: GET, HEAD and OPTIONS.
func readTokensRead(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if t := requestToken(r); !tokenAllowsWrite(t) {
			switch r.Method {
			case http.MethodGet, http.MethodHead, http.MethodOptions:
			default:
				writeProductError(w, http.StatusForbidden, ErrorPlatformTokenReadOnly, "a read token can only read", map[string]any{"scope": t.Scope})
				return
			}
		}
		next.ServeHTTP(w, r)
	})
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
