package api

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/auditlog"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// The three administrator routes of the enrollment listener record what a
// signed-in caller is refused or fails with. What arrives before the session is
// known and the two certificate routes leave nothing, and a server without
// audit events answers the same.
func TestRefusedMemberChangesAreRecorded(t *testing.T) {
	st, memory := auditedStore(t)
	audited, plain := newMembershipRigOn(t, st, &fakeMembership{}), newMembershipRig(t, &fakeMembership{})
	unavailable := messages.NewProductError(messages.ErrorClusterMembershipUnavailable, "away", nil)
	audited.fake.err, plain.fake.err = unavailable, unavailable
	audited.fake.changed, plain.fake.changed = true, true
	for _, rig := range []membershipRig{audited, plain} {
		// Inviting fails, and nothing says that it may have worked.
		if err := rig.st.DB().Exec(`CREATE TRIGGER fail_invitations BEFORE INSERT ON cluster_invitations BEGIN SELECT RAISE(ABORT, 'injected'); END`).Error; err != nil {
			t.Fatal(err)
		}
	}
	const invite, remove, replace = "/api/v1/cluster/invitations", "/api/v1/cluster/members/remove", "/api/v1/cluster/members/replace"
	const certificate = "/api/v1/cluster/enrollment/certificate"
	removal := `{"key_fingerprint":"` + memberKey("a") + `"}`
	replacement := `{"key_fingerprint":"` + memberKey("a") + `","replacement_key_fingerprint":"` + memberKey("b") + `"}`

	event := func(bearer, name, result, code string) auditlog.Event {
		signer, err := auth.NewTokenSigner("cluster-members-test-secret", time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		claims, err := signer.Verify(bearer)
		if err != nil {
			t.Fatal(err)
		}
		return auditlog.Event{TenantID: 1, ActorKind: auditlog.ActorSession, ActorUserID: claims.UserID, ActorName: name, Action: "server.configure",
			Result: result, Code: code, ClientAddr: "192.0.2.1", CredentialRef: auth.SessionRef(claims.SessionID)}
	}
	var direct, waiting []auditlog.Event
	for _, c := range []struct {
		name, method, path, body string
		bearer                   func(membershipRig) string
		status                   int
		result, code             string // none for a request that leaves nothing
	}{
		{"invite as a member", "POST", invite, `{}`, func(r membershipRig) string { return r.member }, 403, auditlog.ResultRefused, ErrorAdministratorRequired},
		{"remove as a member", "POST", remove, removal, func(r membershipRig) string { return r.member }, 403, auditlog.ResultRefused, ErrorAdministratorRequired},
		{"replace as a member", "POST", replace, replacement, func(r membershipRig) string { return r.member }, 403, auditlog.ResultRefused, ErrorAdministratorRequired},
		{"a bad removal", "POST", remove, `{}`, func(r membershipRig) string { return r.session }, 400, auditlog.ResultRefused, ErrorClusterRequestInvalid},
		{"an invitation that fails", "POST", invite, `{}`, func(r membershipRig) string { return r.session }, 500, auditlog.ResultFailed, ErrorClusterUnavailable},
		{"a removal that may have happened", "POST", remove, removal, func(r membershipRig) string { return r.session }, 500, auditlog.ResultFailed, messages.ErrorClusterWriteOutcomeUnknown},
		{"a replacement that may have happened", "POST", replace, replacement, func(r membershipRig) string { return r.session }, 500, auditlog.ResultFailed, messages.ErrorClusterWriteOutcomeUnknown},

		{"the list as a member", "GET", "/api/v1/cluster/members", "", func(r membershipRig) string { return r.member }, 403, "", ""},
		{"nobody", "POST", remove, removal, func(membershipRig) string { return "" }, 401, "", ""},
		{"not a session", "POST", invite, `{}`, func(membershipRig) string { return "nonsense" }, 401, "", ""},
		{"a query", "POST", remove + "?token=x", removal, func(r membershipRig) string { return r.member }, 400, "", ""},
		{"a certificate", "POST", certificate, `{`, func(r membershipRig) string { return r.member }, 400, "", ""},
		{"a certificate again", "POST", certificate + "/recover", `{`, func(r membershipRig) string { return r.member }, 400, "", ""},
	} {
		rec, same := audited.do(t, c.method, c.path, c.bearer(audited), c.body), plain.do(t, c.method, c.path, c.bearer(plain), c.body)
		if rec.Code != c.status || rec.Code != same.Code || rec.Body.String() != same.Body.String() {
			t.Fatalf("%s: %d %s, without audit events %d %s, want %d", c.name, rec.Code, rec.Body, same.Code, same.Body, c.status)
		}
		if c.result == "" {
			continue
		}
		name := "members-admin"
		if c.bearer(audited) == audited.member {
			name = "members-user"
		}
		e := event(c.bearer(audited), name, c.result, c.code)
		if c.code == messages.ErrorClusterWriteOutcomeUnknown {
			direct = append(direct, e)
		} else {
			waiting = append(waiting, e)
		}
	}
	req := httptest.NewRequest("POST", remove, strings.NewReader(removal))
	req.Header.Set("Authorization", "Bearer "+audited.member)
	rec := httptest.NewRecorder()
	if audited.h.ServeHTTP(rec, req); rec.Code != http.StatusUpgradeRequired {
		t.Errorf("without TLS: %d %s", rec.Code, rec.Body)
	}
	wantEvents(t, recorded(t, st, memory), append(direct, waiting...))
}

// The event has the client's address as the listener's proxies name it, and
// the proxy's beside it.
func TestEnrollmentEventsNameTheClientBehindAProxy(t *testing.T) {
	proxies, invalid := auth.NewProxyTrust("192.0.2.0/24", nil)
	if len(invalid) != 0 {
		t.Fatal(invalid)
	}
	for _, c := range []struct {
		trust        *auth.ProxyTrust
		client, peer string
	}{{proxies, "198.51.100.9", "192.0.2.1"}, {nil, "192.0.2.1", ""}} {
		req := httptest.NewRequest("POST", "/api/v1/cluster/invitations", nil)
		req.TLS = &tls.ConnectionState{HandshakeComplete: true}
		req.Header.Set("X-Forwarded-For", "198.51.100.9")
		got := enrollmentAudit(c.trust, auth.ActionServerConfigure)(req)
		if got.ClientAddr != c.client || got.PeerAddr != c.peer || got.Action != "server.configure" {
			t.Errorf("%+v, want %s behind %q", got, c.client, c.peer)
		}
	}
}
