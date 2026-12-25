package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// A follower whose wall clock differs from the leader's supplies its
// leader-adjusted clock via HealthHooks.ClusterClock so authenticated
// /api/v1/healthz judges replicated sessions, bearer JWTs and platform tokens
// against the leader's time frame instead of its own skewed wall clock.
func TestManagementHealthUsesClusterClockForCredentials(t *testing.T) {
	var leaderNow atomic.Int64
	base := time.Now().UTC()
	leaderNow.Store(base.Add(-112 * time.Second).UnixNano())

	r := newTokenRig(t, func(d *Deps) {
		d.Health.MemberAnswers = func(context.Context) dto.MemberAnswers {
			return dto.MemberAnswers{
				Live:          true,
				BusinessReady: false,
				ClockOffset:   &dto.MemberClockOffset{OffsetMS: 112_000, UncertaintyMS: 2, Leader: 1, State: "closed", MeasuredAt: base},
			}
		}
		d.Health.ClusterClock = func() time.Time { return time.Unix(0, leaderNow.Load()).UTC() }
	})

	// Create a management session whose expiry is 54 s in the past on the local
	// wall clock (i.e. +58 s remaining at leaderNow = base - 112 s, matching a
	// 95 s session checked 37 s after login on a +112 s fast follower).
	admin, ok := r.st.VerifyUser("admin", "gpuworks-test-password-2026")
	if !ok {
		t.Fatal("verify admin")
	}
	cookieVal, session, err := r.st.CreateManagementSession(admin, 300*time.Second, 95*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	sessionExpiry := base.Add(-54 * time.Second)
	if err := r.st.DB().Model(&store.ManagementSession{}).Where("token_hash = ?", session.TokenHash).
		Updates(map[string]any{"expires_at": sessionExpiry, "absolute_expires_at": sessionExpiry}).Error; err != nil {
		t.Fatal(err)
	}
	bearer, err := r.signer.Sign(auth.Claims{UserID: admin.ID, Username: admin.Username, Role: admin.Role, SessionID: session.TokenHash})
	if err != nil {
		t.Fatal(err)
	}

	// Platform token with the same leader-frame expiry.
	ptFull, _, err := r.st.InTenant(store.DefaultTenantID).CreatePlatformToken(admin.ID, "health-skew", store.PlatformTokenRead, &sessionExpiry)
	if err != nil {
		t.Fatal(err)
	}

	check := func(name string, req *http.Request, want int) {
		t.Helper()
		rec := httptest.NewRecorder()
		r.h.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("%s: status=%d body=%q, want %d", name, rec.Code, rec.Body.String(), want)
		}
	}
	cookieReq := func() *http.Request {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/healthz", nil)
		req.AddCookie(&http.Cookie{Name: managementCookie, Value: cookieVal})
		return req
	}
	bearerReq := func(tok string) *http.Request {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/healthz", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		return req
	}

	// Before real expiry at leader clock (base - 112 s < base - 54 s): all 3 succeed.
	check("cookie before leader expiry", cookieReq(), http.StatusOK)
	check("bearer before leader expiry", bearerReq(bearer), http.StatusOK)
	check("platform token before leader expiry", bearerReq(ptFull), http.StatusOK)

	// Once real leader time passes sessionExpiry (base - 53 s > base - 54 s): all 3 return 401.
	leaderNow.Store(base.Add(-53 * time.Second).UnixNano())
	check("cookie after leader expiry", cookieReq(), http.StatusUnauthorized)
	check("bearer after leader expiry", bearerReq(bearer), http.StatusUnauthorized)
	check("platform token after leader expiry", bearerReq(ptFull), http.StatusUnauthorized)

	// Large fast skew (+25 h, past JWT 24 h TTL): JWT signed with the same
	// secret whose exp is already past on local time still succeeds when
	// ClusterClock returns leader time before exp.
	shortSigner, err := auth.NewTokenSigner("platform-token-test-secret", time.Nanosecond)
	if err != nil {
		t.Fatal(err)
	}
	expiredLocalJWT, err := shortSigner.Sign(auth.Claims{UserID: admin.ID, Username: admin.Username, Role: admin.Role, SessionID: session.TokenHash})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond)
	farLeader := base.Add(-25 * time.Hour)
	if err := r.st.DB().Model(&store.ManagementSession{}).Where("token_hash = ?", session.TokenHash).
		Updates(map[string]any{"expires_at": base, "absolute_expires_at": base}).Error; err != nil {
		t.Fatal(err)
	}
	leaderNow.Store(farLeader.UnixNano())
	check("bearer jwt with >24h fast skew", bearerReq(expiredLocalJWT), http.StatusOK)

	// Enrollment action with ClusterClock honors the same leader-adjusted clock.
	leaderNow.Store(base.Add(-112 * time.Second).UnixNano())
	if err := r.st.DB().Model(&store.ManagementSession{}).Where("token_hash = ?", session.TokenHash).
		Updates(map[string]any{"expires_at": sessionExpiry, "absolute_expires_at": sessionExpiry}).Error; err != nil {
		t.Fatal(err)
	}
	guard := enrollmentActionWithClock(r.st, r.signer, auth.ActionServerConfigure, func() time.Time {
		return time.Unix(0, leaderNow.Load()).UTC()
	}, nil)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))

	rec := httptest.NewRecorder()
	guard.ServeHTTP(rec, bearerReq(bearer))
	if rec.Code != http.StatusOK {
		t.Fatalf("enrollmentAction before leader expiry: %d %q, want 200", rec.Code, rec.Body.String())
	}
	leaderNow.Store(base.Add(-53 * time.Second).UnixNano())
	rec = httptest.NewRecorder()
	guard.ServeHTTP(rec, bearerReq(bearer))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("enrollmentAction after leader expiry: %d %q, want 401", rec.Code, rec.Body.String())
	}
}
