//go:build linux && dqlite

package app_test

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/app"
	"gpuworks.ai/gpuworks/internal/testenv"
)

// TestManagementPlaneAndAdminSessionWorkWhileBusinessIsClosed verifies ADR 0109
// decision 19 on real gpuworks-dqlite members: while joined member b is running
// with its business closed (readyz returns 503), an operator runs local
// admin-session on b to mint a 15-minute session cookie and uses it on b's
// enrollment listener to list members and issue an invitation.
func TestManagementPlaneAndAdminSessionWorkWhileBusinessIsClosed(t *testing.T) {
	requireServedDatabaseHelper(t)
	app.AllowCurrentUIDForAdminSessionTest(t)

	t.Setenv("GPUWORKS_MASTER_SECRET", "")
	start, end := testenv.ReserveEnginePorts(t)
	ports := proto.PortRange{Start: start, End: end}
	seed := newServedMember(t, "seed", ports)
	b := newServedMember(t, "b", ports)
	c := newServedMember(t, "c", ports)
	seed.seed(t)

	seed.start(t)
	sb := b.join(t, seed)
	sc := c.join(t, seed)
	if err := sb.Close(); err != nil {
		t.Fatal(err)
	}
	if err := sc.Close(); err != nil {
		t.Fatal(err)
	}
	// Start b and c without restarting seed yet: b and c classify their store
	// and open their management plane and admin-session socket while their
	// business remains closed (503 on public business routes / readyz).
	b.run(t)
	c.run(t)
	t.Cleanup(func() { seed.stop(t) })

	// Wait until b's admin-session socket accepts local root requests.
	var session app.LocalAdminSessionResult
	deadline := time.Now().Add(30 * time.Second)
	for {
		var err error
		session, err = app.RequestLocalAdminSession(t.Context(), b.cfg.DataDir, b.cfg.AdminUser, "root")
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("admin-session on closed member b never succeeded: %v", err)
		}
		time.Sleep(250 * time.Millisecond)
	}
	if session.Token == "" || session.CookieName != "gpuworks_session" {
		t.Fatalf("unexpected local admin session: %+v", session)
	}

	// Verify b's public business route is still closed (503).
	pubResp, err := (&http.Client{Timeout: 3 * time.Second}).Get(b.base() + "/api/v1/nodes")
	if err != nil {
		t.Fatal(err)
	}
	_ = pubResp.Body.Close()
	if pubResp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expected b's public business route to be 503 while closed, got %d", pubResp.StatusCode)
	}

	// Build HTTPS client trusting the cluster CA for b's enrollment listener.
	ca, err := os.ReadFile(filepath.Join(seed.cfg.DataDir, "cluster-enrollment", "ca.pem"))
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		t.Fatal("failed to parse cluster CA")
	}
	client := &http.Client{
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13}},
		Timeout:   10 * time.Second,
	}

	// 1. GET /api/v1/cluster/members on closed member b using the minted cookie.
	req, _ := http.NewRequest(http.MethodGet, "https://"+b.enroll+"/api/v1/cluster/members", nil)
	req.AddCookie(&http.Cookie{Name: session.CookieName, Value: session.Token})
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var members dto.ClusterMembersResponse
	err = json.NewDecoder(resp.Body).Decode(&members)
	_ = resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET members on closed member b: status=%d err=%v", resp.StatusCode, err)
	}
	if len(members.Members) != 3 {
		t.Fatalf("expected 3 cluster members, got %d", len(members.Members))
	}

	// 2. POST /api/v1/cluster/invitations on closed member b using the minted cookie.
	invBody, _ := json.Marshal(map[string]any{"valid_for_seconds": 600})
	invReq, _ := http.NewRequest(http.MethodPost, "https://"+b.enroll+"/api/v1/cluster/invitations", bytes.NewReader(invBody))
	invReq.Header.Set("Content-Type", "application/json")
	invReq.AddCookie(&http.Cookie{Name: session.CookieName, Value: session.Token})
	invResp, err := client.Do(invReq)
	if err != nil {
		t.Fatal(err)
	}
	var inv dto.ClusterInvitationResponse
	err = json.NewDecoder(invResp.Body).Decode(&inv)
	_ = invResp.Body.Close()
	if err != nil || invResp.StatusCode != http.StatusCreated || inv.Token == "" {
		t.Fatalf("POST invitations on closed member b: status=%d err=%v token=%q", invResp.StatusCode, err, inv.Token)
	}
}
