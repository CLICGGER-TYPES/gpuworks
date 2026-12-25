package api

import (
	"context"
	"errors"
	"net/http"
	"time"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

type enrollmentClaimsContextKey struct{}

// enrollmentAction guards the standalone enrollment listener with the same
// live session check the main API uses, and the role ceiling for act. A
// signed token alone is not enough. Its claims carry no action
// restrictions: the one action it checks, server.configure, is a platform
// administrator's of platform scope, so only a platform administrator
// passes the ceiling, and no restriction binds one (ADR 0101 decision 5);
// TestEnrollmentActionIsAnExemptCallersAlone holds that.
//
// A storage failure while reading the session returns 503 CLUSTER_UNAVAILABLE
// with Retry-After rather than 401, so a client does not discard a valid
// session when the database loses majority (ADR 0109 decision 19).
func enrollmentAction(st *store.Store, signer *auth.TokenSigner, act auth.Action) func(http.Handler) http.Handler {
	return enrollmentActionWithClock(st, signer, act, nil, nil)
}

// enrollmentActionWithClock resolves the session first and checks the action
// after it, so that what a known caller is refused or fails with is recorded
// (auditOutcome) and what a stranger sends is not.
func enrollmentActionWithClock(st *store.Store, signer *auth.TokenSigner, act auth.Action, clock func() time.Time, proxies *auth.ProxyTrust) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		permitted := auditOutcome(st, enrollmentAudit(proxies, act), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			claims, _ := r.Context().Value(enrollmentClaimsContextKey{}).(auth.Claims)
			if writeCeilingRefusal(w, claims.Decide(act), act) {
				next.ServeHTTP(w, r)
			}
		}))
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			claims, unavailable, ok := claimsFromRequestWithClock(st, signer, clock, r)
			if unavailable {
				messages.WriteRefusal(w, messages.Retryable(ErrorClusterUnavailable, clusterMembershipRetry, nil, "cluster database is unavailable"))
				return
			}
			if !ok {
				writeProductError(w, http.StatusUnauthorized, ErrorAuthenticationRequired, "authentication required", nil)
				return
			}
			permitted.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), enrollmentClaimsContextKey{}, claims)))
		})
	}
}

func claimsFromRequestWithClock(st *store.Store, signer *auth.TokenSigner, clock func() time.Time, r *http.Request) (claims auth.Claims, unavailable bool, ok bool) {
	if cached, found := r.Context().Value(enrollmentClaimsContextKey{}).(auth.Claims); found {
		return cached, false, true
	}
	if st == nil || signer == nil {
		return auth.Claims{}, false, false
	}
	now := time.Now().UTC()
	if clock != nil {
		if adjusted := clock(); !adjusted.IsZero() {
			now = adjusted.UTC()
		}
	}
	hash, err := enrollmentSessionHashAt(signer, r, now)
	if err != nil {
		return auth.Claims{}, false, false
	}
	user, _, err := st.ManagementSessionByHashAt(r.Context(), hash, now)
	if err != nil {
		if sessionAuthRejection(err) {
			return auth.Claims{}, false, false
		}
		return auth.Claims{}, true, false
	}
	if user == nil {
		return auth.Claims{}, false, false
	}
	if bearer := auth.BearerToken(r.Header.Get("Authorization")); bearer != "" {
		verified, err := signer.VerifyAt(bearer, now)
		if err != nil || verified.UserID != user.ID {
			return auth.Claims{}, false, false
		}
	}
	return auth.Claims{
		UserID: user.ID, Username: user.Username, Role: user.Role,
		SessionID: hash, LocalAdmin: user.IsLocalAdmin(), TenantID: uint(user.TenantID),
	}, false, true
}

// sessionAuthRejection reports whether err from ManagementSessionByHashContext
// means the presented session does not exist or its account/tenant is refused
// (401), as opposed to the database being unavailable (503).
func sessionAuthRejection(err error) bool {
	if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrUserDisabled) || errors.Is(err, store.ErrTenantDisabled) {
		return true
	}
	if _, refused := store.AccountRefusalError(err); refused {
		return true
	}
	var locked *store.AccountLockedError
	return errors.As(err, &locked)
}

func enrollmentSessionHashAt(signer *auth.TokenSigner, r *http.Request, now time.Time) (string, error) {
	if bearer := auth.BearerToken(r.Header.Get("Authorization")); bearer != "" {
		claims, err := signer.VerifyAt(bearer, now)
		if err != nil {
			return "", err
		}
		if claims.SessionID == "" {
			return "", auth.ErrInvalidToken
		}
		return claims.SessionID, nil
	}
	cookie, err := r.Cookie(managementCookie)
	if err != nil || cookie.Value == "" || len(cookie.Value) != 64 {
		return "", auth.ErrInvalidToken
	}
	return store.HashToken(cookie.Value), nil
}
