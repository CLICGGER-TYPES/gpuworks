package enrollment

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/cluster/identity"
)

func TestBootstrapTransportPolicySkipsUnreachablePeerAndRejectsDowngrade(t *testing.T) {
	clusterID := strings.Repeat("a", 32)
	caPin := strings.Repeat("b", 64)
	keyA := strings.Repeat("1", 64)
	keyB := strings.Repeat("2", 64)
	keyD := strings.Repeat("4", 64)
	keyC := strings.Repeat("3", 64)

	var canceledUnreachable atomic.Bool
	unreachableStarted := make(chan struct{})
	got, from, err := BootstrapTransportPolicy(t.Context(), BootstrapTransportPolicyConfig{
		ClusterID:             clusterID,
		CAFingerprint:         caPin,
		Protocol:              proto.ClusterProtocolVersion,
		Origins:               []string{"https://10.0.0.3:9443", "https://10.0.0.2:9443", "https://10.0.0.1:9443"},
		CurrentSourceRevision: 5,
		Timeout:               2 * time.Second,
		Fetch: func(ctx context.Context, origin string) (TransportPolicySnapshot, error) {
			switch origin {
			case "https://10.0.0.3:9443":
				// Simulate a dead peer whose retry loop blocks until canceled.
				close(unreachableStarted)
				<-ctx.Done()
				canceledUnreachable.Store(true)
				return TransportPolicySnapshot{}, ctx.Err()
			case "https://10.0.0.2:9443":
				// Simulate a stale/downgraded snapshot.
				return TransportPolicySnapshot{
					ClusterID:      clusterID,
					CAFingerprint:  caPin,
					Protocol:       proto.ClusterProtocolVersion,
					SourceRevision: 4,
					AllowedKeys:    []string{keyA, keyB},
					RevokedKeys:    []string{},
				}, nil
			case "https://10.0.0.1:9443":
				select {
				case <-unreachableStarted:
				case <-ctx.Done():
					return TransportPolicySnapshot{}, ctx.Err()
				}
				return TransportPolicySnapshot{
					ClusterID:      clusterID,
					CAFingerprint:  caPin,
					Protocol:       proto.ClusterProtocolVersion,
					SourceRevision: 7,
					AllowedKeys:    []string{keyA, keyB, keyD},
					RevokedKeys:    []string{keyC},
				}, nil
			default:
				return TransportPolicySnapshot{}, errors.New("unexpected origin")
			}
		},
	})
	if err != nil {
		t.Fatalf("BootstrapTransportPolicy: %v", err)
	}
	if from != "https://10.0.0.1:9443" || got.SourceRevision != 7 || !slices.Equal(got.AllowedKeys, []string{keyA, keyB, keyD}) || !slices.Equal(got.RevokedKeys, []string{keyC}) {
		t.Fatalf("unexpected result: from=%q snap=%+v", from, got)
	}
	if !canceledUnreachable.Load() {
		t.Fatal("expected winning newer snapshot to cancel blocked peer poll before returning")
	}
}

func TestBootstrapTransportPolicyRejectsOnlyDowngradeSnapshot(t *testing.T) {
	clusterID := strings.Repeat("a", 32)
	caPin := strings.Repeat("b", 64)
	keyA := strings.Repeat("1", 64)

	_, _, err := BootstrapTransportPolicy(t.Context(), BootstrapTransportPolicyConfig{
		ClusterID:             clusterID,
		CAFingerprint:         caPin,
		Protocol:              proto.ClusterProtocolVersion,
		Origins:               []string{"https://10.0.0.1:9443"},
		CurrentSourceRevision: 10,
		Timeout:               time.Second,
		Fetch: func(ctx context.Context, origin string) (TransportPolicySnapshot, error) {
			return TransportPolicySnapshot{
				ClusterID:      clusterID,
				CAFingerprint:  caPin,
				Protocol:       proto.ClusterProtocolVersion,
				SourceRevision: 9,
				AllowedKeys:    []string{keyA},
				RevokedKeys:    []string{},
			}, nil
		},
	})
	if err == nil {
		t.Fatal("expected downgrade snapshot to be rejected")
	}
}

func TestFetchTransportPolicyRejectingPeersRefusesRevokedServerKey(t *testing.T) {
	now := time.Now().UTC()
	clusterID := strings.Repeat("c", 32)
	caCertPEM, caKeyPEM, err := identity.NewAuthority(clusterID, now)
	if err != nil {
		t.Fatal(err)
	}
	caPin, err := identity.CertificateFingerprint(caCertPEM)
	if err != nil {
		t.Fatal(err)
	}
	authority, err := identity.LoadAuthority(caCertPEM, caKeyPEM, clusterID, caPin, now)
	if err != nil {
		t.Fatal(err)
	}
	issue := func() ([]byte, []byte, string) {
		keyPEM, err := identity.NewMemberKey()
		if err != nil {
			t.Fatal(err)
		}
		csr, err := identity.NewMemberCSR(keyPEM)
		if err != nil {
			t.Fatal(err)
		}
		fp, err := identity.CSRKeyFingerprint(csr)
		if err != nil {
			t.Fatal(err)
		}
		certPEM, err := authority.IssueMember(csr, fp, "127.0.0.1:9444", now, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		return certPEM, keyPEM, fp
	}
	serverCertPEM, serverKeyPEM, serverFP := issue()
	clientCertPEM, clientKeyPEM, clientFP := issue()

	serverPair, err := tls.X509KeyPair(append(slices.Clone(serverCertPEM), caCertPEM...), serverKeyPEM)
	if err != nil {
		t.Fatal(err)
	}
	allowed := []string{serverFP, clientFP}
	slices.Sort(allowed)

	var served atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		served.Add(1)
		_ = json.NewEncoder(w).Encode(TransportPolicySnapshot{
			ClusterID:      clusterID,
			CAFingerprint:  caPin,
			Protocol:       proto.ClusterProtocolVersion,
			SourceRevision: 3,
			AllowedKeys:    allowed,
			RevokedKeys:    []string{},
		})
	}))
	srv.TLS = &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{serverPair},
		ClientAuth:   tls.RequestClientCert,
	}
	srv.StartTLS()
	defer srv.Close()

	client, err := NewClient(srv.URL+certificatePath, clusterID, caPin, proto.ClusterProtocolVersion)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	// When serverFP is in rejectedPeers, the TLS handshake must refuse before HTTP is sent.
	if _, err := client.FetchTransportPolicyRejectingPeers(t.Context(), clientCertPEM, clientKeyPEM, []string{serverFP}); err == nil {
		t.Fatal("expected revoked peer server key to be rejected")
	}
	if served.Load() != 0 {
		t.Fatalf("expected revoked peer not to receive HTTP request, got %d", served.Load())
	}

	// When serverFP is not rejected, the request succeeds.
	snap, err := client.FetchTransportPolicyRejectingPeers(t.Context(), clientCertPEM, clientKeyPEM, []string{strings.Repeat("f", 64)})
	if err != nil {
		t.Fatalf("expected non-revoked peer to succeed: %v", err)
	}
	if snap.SourceRevision != 3 || !slices.Equal(snap.AllowedKeys, allowed) {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}
}
