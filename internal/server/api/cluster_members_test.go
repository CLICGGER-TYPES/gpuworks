package api

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/bus"
	clusteridentity "gpuworks.ai/gpuworks/internal/server/cluster/identity"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/rpccontext"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// fakeMembership answers as the server's clustermembers.Service does: the
// list, or a ProductError with the code the change was refused with. With
// changed, a removal or replacement got as far as sending the membership
// change, which the Service marks on the request's write ledger before it
// sends it (clustermembers TestTheMembershipChangeIsMarkedBeforeItIsSent).
type fakeMembership struct {
	list     dto.ClusterMembersResponse
	result   dto.ClusterMembershipChangeResponse
	err      error
	changed  bool
	removed  []dto.ClusterMemberRemoveRequest
	replaced []dto.ClusterMemberReplaceRequest
}

func (f *fakeMembership) Members(context.Context) (dto.ClusterMembersResponse, error) {
	return f.list, f.err
}

func (f *fakeMembership) Remove(ctx context.Context, req dto.ClusterMemberRemoveRequest) (dto.ClusterMembershipChangeResponse, error) {
	f.removed = append(f.removed, req)
	if f.changed {
		rpccontext.Sending(ctx, rpccontext.CallSend)
	}
	return f.result, f.err
}

func (f *fakeMembership) Replace(ctx context.Context, req dto.ClusterMemberReplaceRequest) (dto.ClusterMembershipChangeResponse, error) {
	f.replaced = append(f.replaced, req)
	if f.changed {
		rpccontext.Sending(ctx, rpccontext.CallSend)
	}
	return f.result, f.err
}

var membershipRigs atomic.Int64

type membershipRig struct {
	h       http.Handler
	st      *store.Store
	session string
	member  string
	fake    *fakeMembership
}

func newMembershipRig(t *testing.T, membership ClusterMembership) membershipRig {
	t.Helper()
	// Each rig has a database of its own: one test builds several, each
	// with its own authority.
	st, err := store.Open(memdb.DSN(t, fmt.Sprintf("%s-rig-%d", t.Name(), membershipRigs.Add(1))), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return newMembershipRigOn(t, st, membership)
}

func newMembershipRigOn(t *testing.T, st *store.Store, membership ClusterMembership, with ...func(*ClusterEnrollmentDeps)) membershipRig {
	t.Helper()
	now := time.Now()
	clusterID := strings.Repeat("c", 32)
	ca, caKey, err := clusteridentity.NewAuthority(clusterID, now)
	if err != nil {
		t.Fatal(err)
	}
	pin, err := clusteridentity.CertificateFingerprint(ca)
	if err != nil {
		t.Fatal(err)
	}
	authority, err := clusteridentity.LoadAuthority(ca, caKey, clusterID, pin, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.InitializeClusterIdentity(t.Context(), store.ClusterIdentity{ClusterID: clusterID, CAFingerprint: pin, Protocol: store.ClusterProtocolVersion}); err != nil {
		t.Fatal(err)
	}
	signer, err := auth.NewTokenSigner("cluster-members-test-secret", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	session, err := managementSessionTestToken(t, st, signer, auth.Claims{Username: "members-admin", Role: auth.RoleAdmin})
	if err != nil {
		t.Fatal(err)
	}
	member, err := managementSessionTestToken(t, st, signer, auth.Claims{Username: "members-user", Role: "user"})
	if err != nil {
		t.Fatal(err)
	}
	deps := ClusterEnrollmentDeps{Store: st, Signer: signer, Issuer: authority, PublicURL: "https://127.0.0.1:9910", Membership: membership}
	for _, f := range with {
		f(&deps)
	}
	h, err := ClusterEnrollmentRouter(t.Context(), deps)
	if err != nil {
		t.Fatal(err)
	}
	fake, _ := membership.(*fakeMembership)
	return membershipRig{h: h, st: st, session: session, member: member, fake: fake}
}

func (r membershipRig) do(t *testing.T, method, path, bearer, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.TLS = &tls.ConnectionState{HandshakeComplete: true}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	r.h.ServeHTTP(rec, req)
	return rec
}

func memberKey(c string) string { return strings.Repeat(c, 64) }

// The membership routes exist only where the member has a database node of
// its own, and each asks the platform administrator's server.configure.
func TestClusterMembershipRoutesAreRegisteredWithTheMembershipOnly(t *testing.T) {
	with, err := RouteInventory(newMembershipRig(t, &fakeMembership{}).h)
	if err != nil {
		t.Fatal(err)
	}
	without, err := RouteInventory(newMembershipRig(t, nil).h)
	if err != nil {
		t.Fatal(err)
	}
	added := slices.DeleteFunc(slices.Clone(with), func(line string) bool { return slices.Contains(without, line) })
	want := []string{"GET /api/v1/cluster/members", "POST /api/v1/cluster/members/remove", "POST /api/v1/cluster/members/replace"}
	if !slices.Equal(added, want) || len(with) != len(without)+3 {
		t.Fatalf("membership routes = %v (with %v, without %v)", added, with, without)
	}

	rig := newMembershipRig(t, &fakeMembership{})
	for _, route := range []struct{ method, path, body string }{
		{http.MethodGet, "/api/v1/cluster/members", ""},
		{http.MethodPost, "/api/v1/cluster/members/remove", `{"key_fingerprint":"` + memberKey("a") + `"}`},
		{http.MethodPost, "/api/v1/cluster/members/replace", `{"key_fingerprint":"` + memberKey("a") + `","replacement_key_fingerprint":"` + memberKey("b") + `"}`},
	} {
		for _, tc := range []struct {
			name, bearer string
			status       int
			code         string
		}{
			{"anonymous", "", http.StatusUnauthorized, ErrorAuthenticationRequired},
			{"not a session", "not-a-token", http.StatusUnauthorized, ErrorAuthenticationRequired},
			{"member", rig.member, http.StatusForbidden, ErrorAdministratorRequired},
		} {
			rec := rig.do(t, route.method, route.path, tc.bearer, route.body)
			if code, _ := refusalOf(t, rec); rec.Code != tc.status || code != tc.code {
				t.Fatalf("%s %s as %s: %d %s, want %d %s", route.method, route.path, tc.name, rec.Code, rec.Body, tc.status, tc.code)
			}
		}
		if rec := rig.do(t, route.method, route.path+"?force=true", rig.session, route.body); rec.Code != http.StatusBadRequest {
			t.Fatalf("%s %s with a query: %d %s", route.method, route.path, rec.Code, rec.Body)
		}
		req := httptest.NewRequest(route.method, route.path, strings.NewReader(route.body))
		req.Header.Set("Authorization", "Bearer "+rig.session)
		rec := httptest.NewRecorder()
		rig.h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUpgradeRequired {
			t.Fatalf("%s %s without TLS: %d", route.method, route.path, rec.Code)
		}
	}
	if len(rig.fake.removed) != 0 || len(rig.fake.replaced) != 0 {
		t.Fatalf("a refused request reached the membership: %v %v", rig.fake.removed, rig.fake.replaced)
	}
	if rec := rig.do(t, http.MethodDelete, "/api/v1/cluster/members/remove", rig.session, ""); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("DELETE on the removal: %d", rec.Code)
	}
}

func TestClusterMembershipWireFormat(t *testing.T) {
	fake := &fakeMembership{
		list: dto.ClusterMembersResponse{ClusterID: "c1", Leader: "2", Voters: 3, AnsweringVoters: 2, Members: []dto.ClusterMember{
			{ID: "2", Address: "10.0.0.2:9001", Role: "voter", Answers: true, KeyFingerprint: memberKey("a"), Admission: "active"},
			{ID: "7", Address: "10.0.0.7:9001", Role: "spare", Answers: false, KeyFingerprint: "", Admission: "none"},
		}, AdmissionsOutsideMembership: []dto.ClusterAdmissionOutsideMembership{}},
	}
	fake.result = dto.ClusterMembershipChangeResponse{Steps: []string{"left_membership", "admission_revoked"}, RevocationUndelivered: []string{"7"}, Members: fake.list}
	rig := newMembershipRig(t, fake)

	listJSON := `{"cluster_id":"c1","leader":"2","voters":3,"answering_voters":2,"members":[` +
		`{"id":"2","address":"10.0.0.2:9001","role":"voter","answers":true,"key_fingerprint":"` + memberKey("a") + `","admission":"active"},` +
		`{"id":"7","address":"10.0.0.7:9001","role":"spare","answers":false,"key_fingerprint":"","admission":"none"}],"admissions_outside_membership":[]}`
	rec := rig.do(t, http.MethodGet, "/api/v1/cluster/members", rig.session, "")
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != listJSON {
		t.Fatalf("list: %d %s\nwant %s", rec.Code, rec.Body, listJSON)
	}

	rec = rig.do(t, http.MethodPost, "/api/v1/cluster/members/remove", rig.session, `{"key_fingerprint":"`+memberKey("a")+`","force":true}`)
	if want := `{"steps":["left_membership","admission_revoked"],"revocation_undelivered":["7"],"members":` + listJSON + `}`; rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != want {
		t.Fatalf("removal: %d %s\nwant %s", rec.Code, rec.Body, want)
	}
	if !slices.Equal(fake.removed, []dto.ClusterMemberRemoveRequest{{KeyFingerprint: memberKey("a"), Force: true}}) {
		t.Fatalf("removal decoded as %+v", fake.removed)
	}
	// force is optional and false by default.
	rig.do(t, http.MethodPost, "/api/v1/cluster/members/remove", rig.session, `{"key_fingerprint":"`+memberKey("a")+`"}`)
	if fake.removed[1].Force {
		t.Fatal("a removal without force was forced")
	}

	rec = rig.do(t, http.MethodPost, "/api/v1/cluster/members/replace", rig.session,
		`{"key_fingerprint":"`+memberKey("a")+`","replacement_key_fingerprint":"`+memberKey("b")+`"}`)
	if rec.Code != http.StatusOK || !slices.Equal(fake.replaced, []dto.ClusterMemberReplaceRequest{{KeyFingerprint: memberKey("a"), ReplacementKeyFingerprint: memberKey("b")}}) {
		t.Fatalf("replacement: %d %s, decoded as %+v", rec.Code, rec.Body, fake.replaced)
	}

	// An answer without steps or members to wait for still carries the
	// arrays.
	empty, err := json.Marshal(dto.ClusterMembershipChangeResponse{Steps: []string{}, RevocationUndelivered: []string{}})
	if err != nil || !strings.HasPrefix(string(empty), `{"steps":[],"revocation_undelivered":[],`) {
		t.Fatalf("no steps encode as %s", empty)
	}

	for _, tc := range []struct{ path, body string }{
		{"/api/v1/cluster/members/remove", `{"key_fingerprint":"` + memberKey("a") + `","unknown":1}`},
		{"/api/v1/cluster/members/remove", `{"key_fingerprint":"` + strings.ToUpper(memberKey("a")) + `"}`},
		{"/api/v1/cluster/members/remove", `{"key_fingerprint":"abc"}`},
		{"/api/v1/cluster/members/remove", `{}`},
		{"/api/v1/cluster/members/remove", `[]`},
		{"/api/v1/cluster/members/remove", `{"key_fingerprint":"` + memberKey("a") + `"}{}`},
		{"/api/v1/cluster/members/replace", `{"key_fingerprint":"` + memberKey("a") + `"}`},
		{"/api/v1/cluster/members/replace", `{"key_fingerprint":"` + memberKey("a") + `","replacement_key_fingerprint":"x"}`},
	} {
		rec := rig.do(t, http.MethodPost, tc.path, rig.session, tc.body)
		if code, _ := refusalOf(t, rec); rec.Code != http.StatusBadRequest || code != ErrorClusterRequestInvalid {
			t.Fatalf("%s %s: %d %s", tc.path, tc.body, rec.Code, rec.Body)
		}
	}
	if len(fake.removed) != 2 || len(fake.replaced) != 1 {
		t.Fatalf("an invalid request reached the membership: %d removals, %d replacements", len(fake.removed), len(fake.replaced))
	}
}

// Each membership code that refuses the request answers with its status,
// its code and its params. The membership being unavailable, an error
// without a code and a pending revocation are answered by whether the change
// was sent (TestClusterMembershipUnavailableIsARefusalOnlyBeforeTheChange).
func TestClusterMembershipRefusalsKeepTheirCodes(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
		code   string
		params map[string]any
	}{
		{messages.NewProductError(messages.ErrorClusterMemberNotFound, "not found", map[string]any{"key_fingerprint": memberKey("a")}), http.StatusNotFound, messages.ErrorClusterMemberNotFound, map[string]any{"key_fingerprint": memberKey("a")}},
		{messages.NewProductError(messages.ErrorClusterMemberRemovalBreaksQuorum, "quorum", map[string]any{"voters": 2, "answering_voters": 1}), http.StatusConflict, messages.ErrorClusterMemberRemovalBreaksQuorum, map[string]any{"voters": float64(2), "answering_voters": float64(1)}},
		{messages.NewProductError(messages.ErrorClusterMemberRemovalTooFewMembers, "few", map[string]any{"members_after": 2}), http.StatusConflict, messages.ErrorClusterMemberRemovalTooFewMembers, map[string]any{"members_after": float64(2)}},
		{messages.NewProductError(messages.ErrorClusterMemberReplacementRefused, "refused", map[string]any{"reason": "not_a_voter", "replacement_key_fingerprint": memberKey("b")}), http.StatusConflict, messages.ErrorClusterMemberReplacementRefused, map[string]any{"reason": "not_a_voter", "replacement_key_fingerprint": memberKey("b")}},
		{messages.NewProductError(messages.ErrorClusterMemberRemovalSelf, "self", nil), http.StatusConflict, messages.ErrorClusterMemberRemovalSelf, nil},
	} {
		rig := newMembershipRig(t, &fakeMembership{err: tc.err})
		for _, call := range []struct{ method, path, body string }{
			{http.MethodGet, "/api/v1/cluster/members", ""},
			{http.MethodPost, "/api/v1/cluster/members/remove", `{"key_fingerprint":"` + memberKey("a") + `"}`},
			{http.MethodPost, "/api/v1/cluster/members/replace", `{"key_fingerprint":"` + memberKey("a") + `","replacement_key_fingerprint":"` + memberKey("b") + `"}`},
		} {
			rec := rig.do(t, call.method, call.path, rig.session, call.body)
			code, params := refusalOf(t, rec)
			if rec.Code != tc.status || code != tc.code || len(params) != len(tc.params) {
				t.Fatalf("%v on %s: %d %s, want %d %s %v", tc.err, call.path, rec.Code, rec.Body, tc.status, tc.code, tc.params)
			}
			for k, v := range tc.params {
				if params[k] != v {
					t.Fatalf("%v on %s: param %s = %v, want %v", tc.err, call.path, k, params[k], v)
				}
			}
		}
	}
}
