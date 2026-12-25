//go:build linux && dqlite

package app

import (
	"crypto/tls"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Direct HA-N31 repro (GWKS-735): a 95 s session is issued on the leader; a
// follower whose wall clock runs +112 s ahead of the leader closes /api/v1/readyz
// and business routes with 503 clock_skew, yet authenticated GET /api/v1/healthz
// on that follower evaluates credentials against the leader-adjusted clock:
//   - returns 200 with business_ready=false and clock_offset.state="closed"
//     while the session is still valid at the leader's clock (bearer JWT,
//     cookie, and platform token alike);
//   - returns 401 once real leader time passes the session's expiry;
//   - returns 401 on a -112 s slow follower once real leader time passes expiry
//     (never extending expired sessions);
//   - returns 401 immediately if a fast follower's wall clock is stepped back
//     after expiry before the median window flips (monotonic probe floor).
func TestClockSkewFollowerHealthzAuthenticatesAgainstLeaderClock(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "clock-healthz.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if _, _, _, err := st.EnsureAdmin("admin", "gpuworks-test-password-2026"); err != nil {
		t.Fatal(err)
	}
	admin, ok := st.VerifyUser("admin", "gpuworks-test-password-2026")
	if !ok {
		t.Fatal("verify admin")
	}
	signer, err := auth.NewTokenSigner("clock-healthz-secret", 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	// Leader (member 1) runs behind the OS clock by -112 s, so follower
	// (member 2, at zero shift) is +112 s ahead of the leader — reproducing a
	// real fast follower host in-process. Both shifts use atomics so the
	// background reach probe loop stays race-free under -race.
	var leaderShift, followerShift atomic.Int64
	leaderShift.Store(int64(-112 * time.Second))
	c := newForwardClusterWith(t, func(m *forwardMember) {
		switch m.id {
		case 1:
			m.forward.now = func() time.Time { return time.Now().Add(time.Duration(leaderShift.Load())) }
		case 2:
			m.forward.now = func() time.Time { return time.Now().Add(time.Duration(followerShift.Load())) }
		}
	}, 1, 2)
	c.lead(1)

	leader, follower := c.members[1], c.members[2]
	waitReadyz(t, follower, http.StatusServiceUnavailable, refusalClockSkew, 20*time.Second)

	buildMemberRouter := func(m *forwardMember) http.Handler {
		rt := &memberRuntime{
			borrowed: true,
			refusals: newBusinessRefusals(),
			forward:  m.forward,
			clock:    m.forward.clock,
			reach:    m.forward.reach,
		}
		a := &App{store: st, ha: rt}
		router := api.Router(api.Deps{
			Store:      st,
			AuthSigner: signer,
			Health: api.HealthHooks{
				MemberAnswers: a.memberHealthAnswers(),
				ClusterClock:  a.memberClusterClock(),
			},
		})
		return memberServiceHandler(m.forward.wrap(router), a, rt.refusals)
	}

	followerHandler := buildMemberRouter(follower)
	leaderHandler := buildMemberRouter(leader)

	// Session with 95 s absolute TTL issued 37 s ago at leader time:
	// 58 s remain at leader time, yet it is 54 s in the past on follower's
	// local wall clock (time.Now()).
	cookieVal, session, err := st.CreateManagementSession(admin, 300*time.Second, 95*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	liveExpiry := now.Add(-54 * time.Second)
	if err := st.DB().Model(&store.ManagementSession{}).Where("token_hash = ?", session.TokenHash).
		Updates(map[string]any{"created_at": now.Add(-149 * time.Second), "expires_at": liveExpiry, "absolute_expires_at": liveExpiry}).Error; err != nil {
		t.Fatal(err)
	}
	bearer, err := signer.Sign(auth.Claims{UserID: admin.ID, Username: admin.Username, Role: admin.Role, SessionID: session.TokenHash})
	if err != nil {
		t.Fatal(err)
	}
	ptFull, _, err := st.InTenant(store.DefaultTenantID).CreatePlatformToken(admin.ID, "ha-n31", store.PlatformTokenRead, &liveExpiry)
	if err != nil {
		t.Fatal(err)
	}

	// Readyz and forwarded business routes on the skewed follower still refuse
	// with 503 clock_skew.
	for _, path := range []string{"/api/v1/readyz", "/api/v1/auth/me"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+bearer)
		rec := httptest.NewRecorder()
		followerHandler.ServeHTTP(rec, req)
		if rec.Code != http.StatusServiceUnavailable || rec.Header().Get(proto.RefusalHeader) != refusalClockSkew {
			t.Fatalf("%s on skewed follower = %d %q, want 503 clock_skew", path, rec.Code, rec.Header().Get(proto.RefusalHeader))
		}
	}

	// Direct authenticated GET /api/v1/healthz on the skewed follower returns
	// 200 with the member's snapshot and clock_offset for bearer, cookie, and
	// platform token alike.
	assertHealthOK := func(label string, h http.Handler, req *http.Request, wantClosedOffset bool) {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status = %d body = %q, want 200", label, rec.Code, rec.Body.String())
		}
		var payload dto.MemberHealth
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatalf("%s: decode %q: %v", label, rec.Body.String(), err)
		}
		if !payload.Live {
			t.Fatalf("%s: live = false", label)
		}
		if wantClosedOffset {
			if payload.BusinessReady {
				t.Fatalf("%s: business_ready = true while clock skewed", label)
			}
			if payload.ClockOffset == nil || payload.ClockOffset.State != memberClockClosed || payload.ClockOffset.Leader != 1 ||
				payload.ClockOffset.OffsetMS < 110_000 || payload.ClockOffset.OffsetMS > 114_000 {
				t.Fatalf("%s: clock_offset = %+v, want closed near +112000 ms against leader 1", label, payload.ClockOffset)
			}
		} else if payload.ClockOffset != nil {
			t.Fatalf("%s: leader clock_offset = %+v, want nil", label, payload.ClockOffset)
		}
	}

	bearerHealthReq := func(tok string) *http.Request {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/healthz", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		return req
	}
	cookieHealthReq := func() *http.Request {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/healthz", nil)
		req.AddCookie(&http.Cookie{Name: "gpuworks_session", Value: cookieVal})
		return req
	}

	assertHealthOK("fast follower bearer", followerHandler, bearerHealthReq(bearer), true)
	assertHealthOK("fast follower cookie", followerHandler, cookieHealthReq(), true)
	assertHealthOK("fast follower platform token", followerHandler, bearerHealthReq(ptFull), true)
	assertHealthOK("leader bearer", leaderHandler, bearerHealthReq(bearer), false)

	// Once real leader time passes T + 95 s (expiry = now - 115 s < leaderNow = now - 112 s),
	// the skewed follower rejects the expired session with 401.
	expiredAtLeader := now.Add(-115 * time.Second)
	if err := st.DB().Model(&store.ManagementSession{}).Where("token_hash = ?", session.TokenHash).
		Updates(map[string]any{"expires_at": expiredAtLeader, "absolute_expires_at": expiredAtLeader}).Error; err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		req  *http.Request
	}{
		{"fast follower expired bearer", bearerHealthReq(bearer)},
		{"fast follower expired cookie", cookieHealthReq()},
		{"leader expired bearer", bearerHealthReq(bearer)},
	} {
		h := followerHandler
		if tc.name == "leader expired bearer" {
			h = leaderHandler
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, tc.req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s: status = %d body = %q, want 401", tc.name, rec.Code, rec.Body.String())
		}
	}

	// Backward wall-clock restoration right after expiry (before 3 probes flip
	// the median): even if follower's local wall clock jumps backward by -112 s
	// while the verdict still holds +112 s, the monotonic probe floor keeps the
	// expired session rejected with 401.
	followerShift.Store(int64(-112 * time.Second))
	rec := httptest.NewRecorder()
	followerHandler.ServeHTTP(rec, bearerHealthReq(bearer))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("after backward clock step before median flips: status = %d body = %q, want 401", rec.Code, rec.Body.String())
	}
	followerShift.Store(0)

	// Slow follower (-112 s): leader runs +112 s ahead of follower's OS clock.
	leaderShift.Store(int64(112 * time.Second))
	deadline := time.Now().Add(20 * time.Second)
	for {
		if ans := follower.forward.clockAnswer(); ans != nil && ans.State == memberClockClosed && ans.OffsetMS < -100_000 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("slow follower never measured -112 s offset: %+v", follower.forward.clockAnswer())
		}
		time.Sleep(50 * time.Millisecond)
	}
	// Session expired 62 s ago at leader time (now + 50 s is in the future on
	// follower's local clock, yet < leaderNow = now + 112 s): must return 401.
	slowExpired := time.Now().UTC().Add(50 * time.Second)
	if err := st.DB().Model(&store.ManagementSession{}).Where("token_hash = ?", session.TokenHash).
		Updates(map[string]any{"expires_at": slowExpired, "absolute_expires_at": slowExpired}).Error; err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	followerHandler.ServeHTTP(rec, bearerHealthReq(bearer))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("slow follower with session expired at leader time: status = %d body = %q, want 401", rec.Code, rec.Body.String())
	}
	// Session still valid at leader time (+150 s > +112 s): returns 200.
	slowValid := time.Now().UTC().Add(150 * time.Second)
	if err := st.DB().Model(&store.ManagementSession{}).Where("token_hash = ?", session.TokenHash).
		Updates(map[string]any{"expires_at": slowValid, "absolute_expires_at": slowValid}).Error; err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	followerHandler.ServeHTTP(rec, bearerHealthReq(bearer))
	if rec.Code != http.StatusOK {
		t.Fatalf("slow follower with valid session: status = %d body = %q, want 200", rec.Code, rec.Body.String())
	}
}

// Regression test: an expanded single-member seed whose enrollment server is
// built via prepareEnrollmentServerWithClosure (memberRuntime.assemble when
// !borrowed) also wires ClusterClock so, once it later becomes a follower with
// a measured clock skew (e.g. warn state at +20 s), its enrollment management
// routes judge session expiry against the leader-adjusted clock rather than
// its local wall clock.
func TestExpandedSeedEnrollmentServerUsesClusterClock(t *testing.T) {
	bundle, st, signer, _ := newEnrollmentFixture(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if _, _, _, err := st.EnsureAdmin("admin", "gpuworks-test-password-2026"); err != nil {
		t.Fatal(err)
	}
	admin, ok := st.VerifyUser("admin", "gpuworks-test-password-2026")
	if !ok {
		t.Fatal("verify admin")
	}

	rt := &memberRuntime{
		bundle:   bundle,
		refusals: newBusinessRefusals(),
		clock:    new(memberClockVerdict),
		reach:    new(memberReachVerdict),
		route:    &memberRoute{},
	}
	// Put the member in warn state (+20 s fast against leader 2): management
	// plane stays open (<= 30 s hard limit), and leaderNow = localNow - 20 s.
	rt.clock.Store(feedMemberClock(t, nil, 2, repeatOffset(20*time.Second, 3)...))

	srv, err := prepareEnrollmentServerWithClosure(bundle, st, signer, log, nil, nil, nil, rt.managementClosure, rt.clusterClock, nil)
	if err != nil {
		t.Fatal(err)
	}

	_, session, err := st.CreateManagementSession(admin, 300*time.Second, 95*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	bearer, err := signer.Sign(auth.Claims{UserID: admin.ID, Username: admin.Username, Role: admin.Role, SessionID: session.TokenHash})
	if err != nil {
		t.Fatal(err)
	}

	invite := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/cluster/invitations", strings.NewReader(`{"valid_for_seconds":60}`))
		req.TLS = &tls.ConnectionState{HandshakeComplete: true}
		req.Header.Set("Authorization", "Bearer "+bearer)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.handler.ServeHTTP(rec, req)
		return rec
	}

	// Session expires 10 s ago on local wall clock, yet has 10 s left at leader
	// clock (localNow - 20 s): must succeed (201) rather than 401.
	now := time.Now().UTC()
	validAtLeader := now.Add(-10 * time.Second)
	if err := st.DB().Model(&store.ManagementSession{}).Where("token_hash = ?", session.TokenHash).
		Updates(map[string]any{"expires_at": validAtLeader, "absolute_expires_at": validAtLeader}).Error; err != nil {
		t.Fatal(err)
	}
	if rec := invite(); rec.Code != http.StatusCreated {
		t.Fatalf("enrollment invite before leader expiry = %d %q, want 201", rec.Code, rec.Body.String())
	}

	// Once expired at leader clock (localNow - 25 s < localNow - 20 s): 401.
	expiredAtLeader := now.Add(-25 * time.Second)
	if err := st.DB().Model(&store.ManagementSession{}).Where("token_hash = ?", session.TokenHash).
		Updates(map[string]any{"expires_at": expiredAtLeader, "absolute_expires_at": expiredAtLeader}).Error; err != nil {
		t.Fatal(err)
	}
	if rec := invite(); rec.Code != http.StatusUnauthorized {
		t.Fatalf("enrollment invite after leader expiry = %d %q, want 401", rec.Code, rec.Body.String())
	}
}
