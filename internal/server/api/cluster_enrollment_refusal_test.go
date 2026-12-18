package api

import (
	"crypto/tls"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/bus"
	clusteridentity "gpuworks.ai/gpuworks/internal/server/cluster/identity"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// A joining member's certificate request claims its one-use invitation and
// commits the admission, then reads the committed binding back before it
// signs. When the database leader moves between the two, the read is
// refused (CLUSTER_LEADER_CHANGING), but the claim has committed: the
// answer is 500 CLUSTER_WRITE_OUTCOME_UNKNOWN, never a 503 the joining
// member would send again with a bearer that is already spent (ADR 0147
// decision 3 B; the enrollment listener opens a write ledger where each
// handler begins, as the core router does).
func TestEnrollmentRefusedAfterTheClaimCommittedIsAnUnknownOutcome(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, t.Name()), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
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
	signer, err := auth.NewTokenSigner("cluster-enrollment-refusal-test-secret", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	session, err := managementSessionTestToken(t, st, signer, auth.Claims{Username: "enrollment-admin", Role: auth.RoleAdmin})
	if err != nil {
		t.Fatal(err)
	}
	h, err := ClusterEnrollmentRouter(t.Context(), ClusterEnrollmentDeps{Store: st, Signer: signer, Issuer: authority, PublicURL: "https://127.0.0.1:9910"})
	if err != nil {
		t.Fatal(err)
	}
	do := func(path, bearer, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.TLS = &tls.ConnectionState{HandshakeComplete: true}
		req.Header.Set("Authorization", "Bearer "+bearer)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	rec := do("/api/v1/cluster/invitations", session, `{}`)
	var invitation dto.ClusterInvitationResponse
	if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &invitation) != nil || invitation.Token == "" {
		t.Fatalf("invitation: %d %s", rec.Code, rec.Body)
	}
	key, err := clusteridentity.NewMemberKey()
	if err != nil {
		t.Fatal(err)
	}
	csr, err := clusteridentity.NewMemberCSR(key)
	if err != nil {
		t.Fatal(err)
	}

	// Once the claim has created the admission, the next read of the
	// admissions (the binding read back after the commit) is refused the
	// way a member's store refuses a read cut off by a leader change.
	var claimed, refused atomic.Bool
	name := "test:" + t.Name()
	db := st.DB()
	if err := db.Callback().Create().After("gorm:create").Register(name+":claim", func(tx *gorm.DB) {
		if tx.Statement.Table == "cluster_admissions" && tx.Error == nil {
			claimed.Store(true)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Callback().Query().Before("gorm:query").Register(name+":read", func(tx *gorm.DB) {
		if claimed.Load() && tx.Statement.Table == "cluster_admissions" {
			refused.Store(true)
			_ = tx.AddError(storeLeaderChanging())
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = db.Callback().Create().Remove(name + ":claim")
		_ = db.Callback().Query().Remove(name + ":read")
	})

	body, err := json.Marshal(dto.ClusterCertificateRequest{ClusterID: clusterID, Protocol: store.ClusterProtocolVersion, Address: "192.0.2.10:9001", CSRPEM: string(csr)})
	if err != nil {
		t.Fatal(err)
	}
	rec = do("/api/v1/cluster/enrollment/certificate", invitation.Token, string(body))
	if !refused.Load() {
		t.Fatalf("the read after the claim was not refused: %d %s", rec.Code, rec.Body)
	}
	assertAnswer(t, "certificate request", rec, http.StatusInternalServerError,
		`{"code":"CLUSTER_WRITE_OUTCOME_UNKNOWN","error":"the request may have taken effect before the cluster refused it (CLUSTER_LEADER_CHANGING); read the result back before doing it again","params":{"refused_code":"CLUSTER_LEADER_CHANGING"}}`+"\n", "", "")

	// The claim did commit: the invitation is spent, which is why the
	// answer may not invite the same request again.
	var spent store.ClusterInvitation
	if err := db.Where("cluster_id = ?", clusterID).First(&spent).Error; err != nil {
		t.Fatal(err)
	}
	if spent.ConsumedAt == nil {
		t.Fatal("the invitation was not claimed before the refusal")
	}
}
