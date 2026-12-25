package api

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/bus"
	clusterid "gpuworks.ai/gpuworks/internal/server/cluster/identity"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestClusterMembershipDecimalStringWireJSONAndRemoveValidation(t *testing.T) {
	// Literal wire JSON round-trip for high-bit uint64 decimal strings (> 2^53).
	const highID = "18446744073709551615"
	rawReq := `{"member_id":"` + highID + `","force":true}`
	var decoded dto.ClusterMemberRemoveRequest
	if err := json.Unmarshal([]byte(rawReq), &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.MemberID != highID || !decoded.Force || decoded.KeyFingerprint != "" {
		t.Fatalf("decoded = %+v", decoded)
	}
	out, err := json.Marshal(dto.ClusterMemberLeaveRequest{OwnID: highID})
	if err != nil || string(out) != `{"own_id":"18446744073709551615"}` {
		t.Fatalf("leave wire JSON = %s (%v)", out, err)
	}
	out, err = json.Marshal(dto.ClusterClearAddressRequest{MemberID: highID})
	if err != nil || string(out) != `{"member_id":"18446744073709551615"}` {
		t.Fatalf("clear-address wire JSON = %s (%v)", out, err)
	}
	out, err = json.Marshal(dto.ClusterAdmissionMemberIDRequest{MemberID: highID})
	if err != nil || string(out) != `{"member_id":"18446744073709551615"}` {
		t.Fatalf("admission/member-id wire JSON = %s (%v)", out, err)
	}

	windowEnd := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	respJSON, err := json.Marshal(dto.ClusterMembersResponse{
		ClusterID: "c1",
		Leader:    highID,
		Members: []dto.ClusterMember{{
			ID:                     highID,
			Address:                "10.0.0.1:9001",
			Role:                   "voter",
			KeyFingerprint:         strings.Repeat("a", 64),
			Admission:              "active",
			ReplacesKeyFingerprint: strings.Repeat("b", 64),
		}},
		AdmissionsOutsideMembership: []dto.ClusterAdmissionOutsideMembership{{
			KeyFingerprint:         strings.Repeat("c", 64),
			Address:                "10.0.0.2:9001",
			ReplacesKeyFingerprint: strings.Repeat("d", 64),
			ReadWindowEndsAt:       &windowEnd,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	wire := string(respJSON)
	for _, want := range []string{
		`"leader":"18446744073709551615"`,
		`"id":"18446744073709551615"`,
		`"replaces_key_fingerprint":"` + strings.Repeat("b", 64) + `"`,
		`"admissions_outside_membership":[{`,
		`"read_window_ends_at":"2026-12-18T12:00:00Z"`,
	} {
		if !strings.Contains(wire, want) {
			t.Fatalf("wire JSON missing %s:\n%s", want, wire)
		}
	}

	// Handler validation: both or neither of key_fingerprint and member_id -> 400.
	var received []dto.ClusterMemberRemoveRequest
	h := &clusterMembers{membership: &removeStubClusterMembership{
		remove: func(_ context.Context, req dto.ClusterMemberRemoveRequest) (dto.ClusterMembershipChangeResponse, error) {
			received = append(received, req)
			return dto.ClusterMembershipChangeResponse{Steps: []string{"left_membership"}}, nil
		},
	}}
	post := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/cluster/members/remove", bytes.NewBufferString(body))
		req.TLS = &tls.ConnectionState{HandshakeComplete: true}
		rec := httptest.NewRecorder()
		h.remove(rec, req)
		return rec
	}
	for _, bad := range []string{
		`{}`,
		`{"key_fingerprint":"` + strings.Repeat("a", 64) + `","member_id":"1"}`,
		`{"member_id":"0"}`,
		`{"member_id":"01"}`,
		`{"member_id":"not-a-number"}`,
	} {
		if rec := post(bad); rec.Code != http.StatusBadRequest {
			t.Errorf("remove %s: status=%d want 400 body=%s", bad, rec.Code, rec.Body.String())
		}
	}
	if rec := post(`{"member_id":"` + highID + `"}`); rec.Code != http.StatusOK || len(received) != 1 || received[0].MemberID != highID {
		t.Fatalf("valid member_id remove: status=%d received=%+v body=%s", rec.Code, received, rec.Body.String())
	}

	// Error mapping: CLUSTER_MEMBER_REMOVE_BY_ID_REFUSED -> 409 Conflict.
	rec := httptest.NewRecorder()
	writeClusterMembershipError(rec, messages.NewProductError(messages.ErrorClusterMemberRemoveByIDRefused, "use key", map[string]any{"reason": messages.RemoveByIDUseKey}))
	if rec.Code != http.StatusConflict {
		t.Fatalf("remove_by_id_refused status = %d, want 409", rec.Code)
	}
}

type removeStubClusterMembership struct {
	remove func(context.Context, dto.ClusterMemberRemoveRequest) (dto.ClusterMembershipChangeResponse, error)
}

func (s *removeStubClusterMembership) Members(context.Context) (dto.ClusterMembersResponse, error) {
	return dto.ClusterMembersResponse{}, nil
}

func (s *removeStubClusterMembership) Remove(ctx context.Context, req dto.ClusterMemberRemoveRequest) (dto.ClusterMembershipChangeResponse, error) {
	return s.remove(ctx, req)
}

func (s *removeStubClusterMembership) Replace(context.Context, dto.ClusterMemberReplaceRequest) (dto.ClusterMembershipChangeResponse, error) {
	return dto.ClusterMembershipChangeResponse{}, nil
}

func TestClusterEnrollmentReplacementBindingRecoverAndRevocationUndelivered(t *testing.T) {
	ctx := t.Context()
	st, err := store.Open(filepath.Join(t.TempDir(), "gpuworks.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if _, _, _, err := st.EnsureAdmin("admin", "gpuworks-test-password-2026"); err != nil {
		t.Fatal(err)
	}
	admin, err := st.InTenant(store.DefaultTenantID).UserByUsernameContext(ctx, "admin")
	if err != nil {
		t.Fatal(err)
	}
	rawCookie, _, err := st.CreateManagementSessionContext(ctx, admin, 15*time.Minute, 15*time.Minute)
	if err != nil {
		t.Fatal(err)
	}

	clusterID := strings.Repeat("b", 32)
	now := time.Now().UTC()
	ca, caKey, err := clusterid.NewAuthority(clusterID, now)
	if err != nil {
		t.Fatal(err)
	}
	pin, err := clusterid.CertificateFingerprint(ca)
	if err != nil {
		t.Fatal(err)
	}
	authority, err := clusterid.LoadAuthority(ca, caKey, clusterID, pin, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.InitializeClusterIdentity(ctx, store.ClusterIdentity{ClusterID: clusterID, CAFingerprint: pin, Protocol: store.ClusterProtocolVersion}); err != nil {
		t.Fatal(err)
	}
	seedKey := strings.Repeat("a", 64)
	if _, err := st.InitializeClusterSeedAdmission(ctx, clusterID, seedKey, "10.0.0.1:9001"); err != nil {
		t.Fatal(err)
	}
	if err := st.SetClusterAdmissionMemberID(ctx, clusterID, seedKey, 1, nil); err != nil {
		t.Fatal(err)
	}
	signer, err := auth.NewTokenSigner("cluster-binding-test-secret", time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	live := []store.ClusterLiveMember{{ID: 1, Address: "10.0.0.1:9001", Role: "voter"}}
	var releaseErr error
	checkInUse := func(context.Context, string, time.Time) (bool, error) { return true, nil }

	router, err := ClusterEnrollmentRouter(ctx, ClusterEnrollmentDeps{
		Store:      st,
		Signer:     signer,
		Issuer:     authority,
		PublicURL:  "https://127.0.0.1:9911",
		Membership: stubClusterMembership{},
		LiveMembers: func(context.Context) ([]store.ClusterLiveMember, error) {
			return live, nil
		},
		ReleaseExpiredAtAddress: func(context.Context, string, time.Time) error {
			return releaseErr
		},
		CheckAdmissionInUse: func(c context.Context, k string, ts time.Time) (bool, error) {
			return checkInUse(c, k, ts)
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	call := func(method, path, body, bearer string, withCookie bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
		req.TLS = &tls.ConnectionState{HandshakeComplete: true}
		req.Header.Set("Content-Type", "application/json")
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		if withCookie {
			req.AddCookie(&http.Cookie{Name: managementCookie, Value: rawCookie})
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	// 1. Invalid replaces_key_fingerprint -> 400.
	if rec := call(http.MethodPost, "/api/v1/cluster/invitations", `{"replaces_key_fingerprint":"bad"}`, "", true); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid replaces_key_fingerprint status=%d want 400 body=%s", rec.Code, rec.Body.String())
	}

	// 2. Non-member replaces_key_fingerprint -> 409 CLUSTER_MEMBER_REPLACEMENT_REFUSED.
	rec := call(http.MethodPost, "/api/v1/cluster/invitations", `{"replaces_key_fingerprint":"`+strings.Repeat("f", 64)+`"}`, "", true)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), messages.ErrorClusterMemberReplacementRefused) {
		t.Fatalf("non-member replacement status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 3. Valid replacement invitation targeting seedKey -> 201 with replaces_key_fingerprint echoed.
	rec = call(http.MethodPost, "/api/v1/cluster/invitations", `{"replaces_key_fingerprint":"`+seedKey+`"}`, "", true)
	if rec.Code != http.StatusCreated {
		t.Fatalf("valid replacement invite status=%d body=%s", rec.Code, rec.Body.String())
	}
	var inv dto.ClusterInvitationResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &inv); err != nil || inv.ReplacesKeyFingerprint != seedKey {
		t.Fatalf("invite=%+v err=%v", inv, err)
	}

	// Create joiner CSR.
	keyDir := t.TempDir()
	_ = os.Chmod(keyDir, 0o700)
	joinKey, err := clusterid.CreateMemberKey(filepath.Join(keyDir, "join.key"))
	if err != nil {
		t.Fatal(err)
	}
	joinCSR, err := clusterid.NewMemberCSR(joinKey)
	if err != nil {
		t.Fatal(err)
	}
	claimPayload, _ := json.Marshal(dto.ClusterCertificateRequest{
		ClusterID: clusterID,
		Protocol:  store.ClusterProtocolVersion,
		Address:   "10.0.0.2:9001",
		CSRPEM:    string(joinCSR),
	})

	// 4. ReleaseExpiredAtAddress returning ErrClusterRevocationUndelivered -> 503 retryable without consuming token!
	releaseErr = ErrClusterRevocationUndelivered
	rec = call(http.MethodPost, "/api/v1/cluster/enrollment/certificate", string(claimPayload), inv.Token, false)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), messages.ClusterUnavailableRevocationUndelivered) {
		t.Fatalf("revocation_undelivered status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 5. After revocation delivery succeeds, the SAME token still claims cleanly and echoes replaces_key_fingerprint!
	releaseErr = nil
	rec = call(http.MethodPost, "/api/v1/cluster/enrollment/certificate", string(claimPayload), inv.Token, false)
	if rec.Code != http.StatusCreated {
		t.Fatalf("claim after retryable 503 status=%d body=%s", rec.Code, rec.Body.String())
	}
	var certResp dto.ClusterCertificateResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &certResp); err != nil || certResp.ReplacesKeyFingerprint != seedKey {
		t.Fatalf("certResp=%+v err=%v", certResp, err)
	}

	recoverPayload, _ := json.Marshal(dto.ClusterCertificateRecoveryRequest{
		ClusterID: clusterID,
		Protocol:  store.ClusterProtocolVersion,
		CSRPEM:    string(joinCSR),
	})

	// 6. Recover when CheckAdmissionInUse reports (false, nil) -> 403 CLUSTER_ADMISSION_REJECTED.
	checkInUse = func(context.Context, string, time.Time) (bool, error) { return false, nil }
	rec = call(http.MethodPost, "/api/v1/cluster/enrollment/certificate/recover", string(recoverPayload), "", false)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), ErrorClusterAdmissionRejected) {
		t.Fatalf("expired recover status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 7. Recover when CheckAdmissionInUse returns an error -> conservatively treated as in-use -> 200 OK!
	checkInUse = func(context.Context, string, time.Time) (bool, error) {
		return true, errors.New("membership unavailable")
	}
	rec = call(http.MethodPost, "/api/v1/cluster/enrollment/certificate/recover", string(recoverPayload), "", false)
	if rec.Code != http.StatusOK {
		t.Fatalf("conservative recover on check error status=%d body=%s", rec.Code, rec.Body.String())
	}
}
