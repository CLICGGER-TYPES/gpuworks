//go:build linux && dqlite

package app

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/cluster/identity"
	"gpuworks.ai/gpuworks/internal/server/enrollment"
)

// renewalPost sends body, as written, to the renewal route, authenticating
// with certificate, and returns the status and the raw answer.
func (c *renewalCluster) renewalPost(t *testing.T, certificate tls.Certificate, body string) (int, []byte) {
	t.Helper()
	config, err := identity.EnrollmentTLSConfig(c.clusterID, c.pin, "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	config.Certificates = []tls.Certificate{certificate}
	transport := &http.Transport{TLSClientConfig: config}
	defer transport.CloseIdleConnections()
	request, err := http.NewRequest(http.MethodPost, c.server.URL+enrollment.ClusterCertificateRenewalPath, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := (&http.Client{Transport: transport, Timeout: 10 * time.Second}).Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	answer, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	if got := response.Header.Get("Content-Type"); got != "application/json" {
		t.Fatalf("Content-Type %q", got)
	}
	return response.StatusCode, answer
}

func literalCSR(t *testing.T, key []byte) string {
	t.Helper()
	csr, err := identity.NewMemberCSR(key)
	if err != nil {
		t.Fatal(err)
	}
	quoted := strconv.Quote(string(csr))
	return `{"csr_pem":` + quoted + `}`
}

// The renewal route's bodies on the wire: the request is exactly
// {"csr_pem":...}, the answer exactly {"certificate_pem":...}, and each
// refusal is the product error document with its code.
func TestTheRenewalRouteSpeaksItsWireBodies(t *testing.T) {
	c := newRenewalCluster(t)
	member := c.join(t, "127.0.0.1:9921", "127.0.0.1:9921", 30*24*time.Hour)
	revoked := c.join(t, "127.0.0.1:9922", "127.0.0.1:9922", 30*24*time.Hour)
	if _, err := c.store.RevokeClusterAdmission(t.Context(), c.clusterID, revoked.member.KeyFingerprint()); err != nil {
		t.Fatal(err)
	}

	status, answer := c.renewalPost(t, member.member.Certificate(), literalCSR(t, member.member.KeyPEM()))
	if status != http.StatusOK {
		t.Fatalf("renewal %d %s", status, answer)
	}
	var wire map[string]string
	if err := json.Unmarshal(answer, &wire); err != nil {
		t.Fatalf("answer %s: %v", answer, err)
	}
	if keys := slices.Sorted(maps.Keys(wire)); !slices.Equal(keys, []string{"certificate_pem"}) {
		t.Fatalf("answer keys %v", keys)
	}
	leaf, err := identity.ParseMemberCertificate([]byte(wire["certificate_pem"]))
	if err != nil {
		t.Fatal(err)
	}
	if key, err := c.trust.VerifyMember(leaf, time.Now().UTC()); err != nil || key != member.member.KeyFingerprint() {
		t.Fatalf("renewed identity %v", err)
	}
	// Round trip through the declared types gives back the same bytes.
	var typed enrollment.ClusterCertificateRenewalResponse
	if err := json.Unmarshal(answer, &typed); err != nil || typed.CertificatePEM != wire["certificate_pem"] {
		t.Fatalf("typed answer %v", err)
	}
	if again, err := json.Marshal(typed); err != nil || !bytes.Equal(append(again, '\n'), answer) {
		t.Fatalf("answer does not round-trip: %s vs %s", again, answer)
	}
	request := literalCSR(t, member.member.KeyPEM())
	var typedRequest enrollment.ClusterCertificateRenewalRequest
	if err := json.Unmarshal([]byte(request), &typedRequest); err != nil || typedRequest.CSRPEM == "" {
		t.Fatalf("request does not decode into its type: %v", err)
	}
	if again, err := json.Marshal(typedRequest); err != nil || string(again) != request {
		t.Fatalf("request does not round-trip: %s vs %s", again, request)
	}

	refusal := func(code, text string) string {
		return `{"code":"` + code + `","error":"` + text + `"}` + "\n"
	}
	for _, tc := range []struct {
		name        string
		certificate tls.Certificate
		body        string
		status      int
		want        string
	}{
		{"a field the route does not take", member.member.Certificate(), `{"csr_pem":"x","lifetime_seconds":1}`, http.StatusBadRequest, refusal(api.ErrorClusterRequestInvalid, "invalid certificate renewal request")},
		{"the key under another name", member.member.Certificate(), strings.Replace(literalCSR(t, member.member.KeyPEM()), "csr_pem", "csr", 1), http.StatusBadRequest, refusal(api.ErrorClusterRequestInvalid, "invalid certificate renewal request")},
		{"another key's CSR", member.member.Certificate(), literalCSR(t, revoked.member.KeyPEM()), http.StatusBadRequest, refusal(api.ErrorClusterRequestInvalid, "the CSR is not for the key that authenticated this request")},
		{"revoked", revoked.member.Certificate(), literalCSR(t, revoked.member.KeyPEM()), http.StatusForbidden, refusal(api.ErrorClusterCertificateRenewalRefused, "the member is no longer admitted")},
	} {
		if status, answer := c.renewalPost(t, tc.certificate, tc.body); status != tc.status || string(answer) != tc.want {
			t.Errorf("%s: %d %q, want %d %q", tc.name, status, answer, tc.status, tc.want)
		}
	}

	// A cluster that cannot confirm the admission answers 503: retry.
	if err := c.store.Close(); err != nil {
		t.Fatal(err)
	}
	status, answer = c.renewalPost(t, member.member.Certificate(), literalCSR(t, member.member.KeyPEM()))
	if want := refusal(api.ErrorClusterUnavailable, "the member's admission could not be confirmed"); status != http.StatusServiceUnavailable || string(answer) != want {
		t.Fatalf("unavailable: %d %q, want %q", status, answer, want)
	}
}
