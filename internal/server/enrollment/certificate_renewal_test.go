package enrollment

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster/identity"
)

// renewalIssuer answers the renewal route the way a member does: it signs the
// CSR for the key the caller authenticated with, at the address given.
func renewalIssuer(t *testing.T, f **fixture, answer func(w http.ResponseWriter, csr []byte, callerKey string) bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != ClusterCertificateRenewalPath || r.TLS == nil || len(r.TLS.PeerCertificates) != 1 || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("renewal did not use the member-authenticated route: %s %s", r.Method, r.URL.Path)
			http.Error(w, "unexpected", http.StatusBadRequest)
			return
		}
		var request ClusterCertificateRenewalRequest
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxCertificateRenewalRequest))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&request); err != nil {
			t.Errorf("renewal request: %v", err)
		}
		sum := sha256.Sum256(r.TLS.PeerCertificates[0].RawSubjectPublicKeyInfo)
		callerKey := hex.EncodeToString(sum[:])
		if got, err := identity.CSRKeyFingerprint([]byte(request.CSRPEM)); err != nil || got != callerKey {
			t.Errorf("renewal CSR is not for the authenticated key: %v", err)
		}
		if answer(w, []byte(request.CSRPEM), callerKey) {
			return
		}
		certificate, err := (*f).issuer.IssueMember([]byte(request.CSRPEM), callerKey, "127.0.0.1:9910", time.Now(), identity.MemberLifetime)
		if err != nil {
			t.Error(err)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(ClusterCertificateRenewalResponse{CertificatePEM: string(certificate)})
	})
}

func TestRenewClusterCertificateReturnsOnlyAValidRenewalOfTheSameMember(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer func(f *fixture, w http.ResponseWriter, csr []byte, callerKey string) bool
		want   string
		refuse bool
	}{
		{name: "renewed"},
		{name: "revoked", refuse: true, want: "refused", answer: func(_ *fixture, w http.ResponseWriter, _ []byte, _ string) bool {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"code":"CLUSTER_CERTIFICATE_RENEWAL_REFUSED"}`))
			return true
		}},
		{name: "unavailable", want: "HTTP 503", answer: func(_ *fixture, w http.ResponseWriter, _ []byte, _ string) bool {
			http.Error(w, "no grant", http.StatusServiceUnavailable)
			return true
		}},
		{name: "another host", want: "drops host", answer: func(f *fixture, w http.ResponseWriter, csr []byte, callerKey string) bool {
			certificate, err := f.issuer.IssueMember(csr, callerKey, "127.0.0.2:9910", time.Now(), identity.MemberLifetime)
			if err != nil {
				panic(err)
			}
			_ = json.NewEncoder(w).Encode(ClusterCertificateRenewalResponse{CertificatePEM: string(certificate)})
			return true
		}},
		{name: "shorter lifetime", want: "expires before", answer: func(f *fixture, w http.ResponseWriter, csr []byte, callerKey string) bool {
			certificate, err := f.issuer.IssueMember(csr, callerKey, "127.0.0.1:9910", time.Now(), time.Minute)
			if err != nil {
				panic(err)
			}
			_ = json.NewEncoder(w).Encode(ClusterCertificateRenewalResponse{CertificatePEM: string(certificate)})
			return true
		}},
		{name: "another key", want: "exactly one certificate for this member's key", answer: func(f *fixture, w http.ResponseWriter, _ []byte, _ string) bool {
			other, _ := catalogMember(t, f)
			_ = json.NewEncoder(w).Encode(ClusterCertificateRenewalResponse{CertificatePEM: string(other)})
			return true
		}},
		{name: "unknown field", want: "invalid certificate renewal response", answer: func(_ *fixture, w http.ResponseWriter, _ []byte, _ string) bool {
			_, _ = w.Write([]byte(`{"certificate_pem":"x","lifetime":1}`))
			return true
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var f *fixture
			f = transportPolicyEndpoint(t, renewalIssuer(t, &f, func(w http.ResponseWriter, csr []byte, callerKey string) bool {
				if tc.answer == nil {
					return false
				}
				return tc.answer(f, w, csr, callerKey)
			}))
			trust, err := identity.NewTrust(f.ca, f.cluster, f.pin, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			certificate, key := catalogMember(t, f)
			serverKey := sha256.Sum256(f.server.Certificate().RawSubjectPublicKeyInfo)
			renewed, err := f.client(t).RenewClusterCertificate(t.Context(), certificate, key, trust, hex.EncodeToString(serverKey[:]), time.Now())
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				leaf, err := identity.ParseMemberCertificate(renewed)
				if err != nil || time.Until(leaf.NotAfter) < identity.MemberLifetime-time.Hour {
					t.Fatalf("renewal lifetime: %v %v", leaf, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) || renewed != nil {
				t.Fatalf("err=%v want %q (renewed %d bytes)", err, tc.want, len(renewed))
			}
			if refused := errors.Is(err, ErrCertificateRenewalRefused); refused != tc.refuse {
				t.Fatalf("refused=%v want %v: %v", refused, tc.refuse, err)
			}
		})
	}
}

func TestRenewClusterCertificateGoesOnlyToTheExpectedIssuer(t *testing.T) {
	asked := false
	var f *fixture
	f = transportPolicyEndpoint(t, renewalIssuer(t, &f, func(http.ResponseWriter, []byte, string) bool {
		asked = true
		return false
	}))
	trust, err := identity.NewTrust(f.ca, f.cluster, f.pin, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	certificate, key := catalogMember(t, f)
	if _, err := f.client(t).RenewClusterCertificate(t.Context(), certificate, key, trust, strings.Repeat("0", 64), time.Now()); err == nil || asked {
		t.Fatalf("renewal sent to an endpoint holding another key: asked=%v err=%v", asked, err)
	}
	// A member whose certificate already expired cannot authenticate and
	// does not try.
	if _, err := f.client(t).RenewClusterCertificate(t.Context(), certificate, key, trust, strings.Repeat("0", 64), time.Now().Add(2*time.Hour)); err == nil || asked {
		t.Fatalf("renewal attempted with an expired certificate: asked=%v err=%v", asked, err)
	}
}
