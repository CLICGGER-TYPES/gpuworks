package identity

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// issue signs a certificate for an existing member key, as a renewal does.
func (f identityFixture) issue(t *testing.T, key []byte, address string, now time.Time, lifetime time.Duration) []byte {
	t.Helper()
	csr, err := NewMemberCSR(key)
	if err != nil {
		t.Fatal(err)
	}
	fingerprint, err := CSRKeyFingerprint(csr)
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := f.authority.IssueMember(csr, fingerprint, address, now, lifetime)
	if err != nil {
		t.Fatal(err)
	}
	return certificate
}

func leafOf(t *testing.T, certificate []byte) *x509.Certificate {
	t.Helper()
	leaf, err := ParseMemberCertificate(certificate)
	if err != nil {
		t.Fatal(err)
	}
	return leaf
}

func TestMemberRenewalIsDueWhenAThirdOfTheLifetimeIsLeft(t *testing.T) {
	f := newIdentityFixture(t)
	_, key, _ := f.member(t, "127.0.0.1:9100")
	if MemberLifetime != 365*24*time.Hour || MemberRenewalWindow != MemberLifetime/3 {
		t.Fatalf("lifetime %s window %s", MemberLifetime, MemberRenewalWindow)
	}
	fresh := leafOf(t, f.issue(t, key, "127.0.0.1:9100", f.now, MemberLifetime))
	// The first certificate of a joined member before this change: thirty days.
	short := leafOf(t, f.issue(t, key, "127.0.0.1:9100", f.now, 30*24*time.Hour))
	edge := fresh.NotAfter.Add(-MemberRenewalWindow)
	for _, tc := range []struct {
		name string
		leaf *x509.Certificate
		now  time.Time
		due  bool
	}{
		{"just issued", fresh, f.now, false},
		{"a second before the window", fresh, edge.Add(-time.Second), false},
		{"at the window", fresh, edge, false},
		{"a second into the window", fresh, edge.Add(time.Second), true},
		{"expired", fresh, fresh.NotAfter.Add(time.Hour), true},
		{"thirty-day certificate just issued", short, f.now, true},
		{"no certificate", nil, f.now, false},
	} {
		if got := MemberRenewalDue(tc.leaf, tc.now); got != tc.due {
			t.Errorf("%s: due=%v want %v", tc.name, got, tc.due)
		}
	}
}

func TestMemberCertificateTakesOnlyAValidRenewalOfTheSameKey(t *testing.T) {
	f := newIdentityFixture(t)
	certificate, key, fingerprint := f.member(t, "127.0.0.1:9101")
	member, err := NewMemberCertificate(f.trust, certificate, key, f.now, MemberCertificateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if member.KeyFingerprint() != fingerprint {
		t.Fatalf("fingerprint %s want %s", member.KeyFingerprint(), fingerprint)
	}
	original := member.Leaf()
	_, otherKey, _ := f.member(t, "127.0.0.1:9101")
	for _, tc := range []struct {
		name        string
		certificate []byte
		now         time.Time
		want        string
	}{
		{"another key", f.issue(t, otherKey, "127.0.0.1:9101", f.now, MemberLifetime), f.now, "private key mismatch"},
		{"another host", f.issue(t, key, "127.0.0.2:9101", f.now, MemberLifetime), f.now, "drops host 127.0.0.1"},
		{"earlier expiry", f.issue(t, key, "127.0.0.1:9101", f.now, time.Minute), f.now, "expires before"},
		{"not valid at now", f.issue(t, key, "127.0.0.1:9101", f.now, MemberLifetime), f.now.Add(-time.Hour), "validity"},
		{"not a certificate", []byte("-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n"), f.now, ""},
	} {
		err := member.Replace(tc.certificate, tc.now)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err=%v want %q", tc.name, err, tc.want)
		}
		if member.Leaf() != original {
			t.Fatalf("%s: a refused renewal replaced the presented certificate", tc.name)
		}
	}
	renewed := f.issue(t, key, "127.0.0.1:9101", f.now, MemberLifetime)
	if err := member.Replace(renewed, f.now); err != nil {
		t.Fatal(err)
	}
	if !member.Leaf().NotAfter.After(original.NotAfter) || string(member.PEM()) != string(renewed) {
		t.Fatalf("renewal not presented: %s", member.Leaf().NotAfter)
	}
	if got := member.Certificate(); got.Leaf != member.Leaf() || len(got.Certificate) != 1 {
		t.Fatalf("presented pair %d certificates", len(got.Certificate))
	}
	chained, err := NewMemberCertificate(f.trust, renewed, key, f.now, MemberCertificateOptions{Chain: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := chained.Certificate(); len(got.Certificate) != 2 || string(got.Certificate[1]) != string(f.trust.certificate.Raw) {
		t.Fatalf("chained pair does not carry the pinned authority")
	}
}

func writePrivate(t *testing.T, path string, data []byte) {
	t.Helper()
	// Install as a renewal does: a complete new file renamed over the old one.
	temporary := path + ".next"
	if err := os.WriteFile(temporary, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(temporary, path); err != nil {
		t.Fatal(err)
	}
}

func TestMemberCertificateTakesTheInstalledFileOnItsNextUse(t *testing.T) {
	f := newIdentityFixture(t)
	certificate, key, _ := f.member(t, "127.0.0.1:9102")
	path := filepath.Join(t.TempDir(), "server.pem")
	writePrivate(t, path, certificate)
	member, err := NewMemberCertificate(f.trust, certificate, key, f.now, MemberCertificateOptions{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	original := member.Leaf()
	writePrivate(t, path, []byte("damaged"))
	if member.Leaf() != original || member.Rejected() == nil {
		t.Fatalf("a damaged installation was taken (rejected=%v)", member.Rejected())
	}
	renewed := f.issue(t, key, "127.0.0.1:9102", f.now, MemberLifetime)
	writePrivate(t, path, renewed)
	presented, err := member.GetClientCertificate(nil)
	if err != nil {
		t.Fatal(err)
	}
	if presented.Leaf.SerialNumber.Cmp(leafOf(t, renewed).SerialNumber) != 0 || member.Rejected() != nil {
		t.Fatalf("the installed renewal was not presented (rejected=%v)", member.Rejected())
	}
	// A reader constructed from content read before the renewal was
	// installed takes the installed file on first use.
	late, err := NewMemberCertificate(f.trust, certificate, key, f.now, MemberCertificateOptions{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	if late.Leaf().SerialNumber.Cmp(leafOf(t, renewed).SerialNumber) != 0 {
		t.Fatal("a reader built from stale content kept it after the file was renewed")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if member.Leaf().SerialNumber.Cmp(presented.Leaf.SerialNumber) != 0 || member.Rejected() == nil {
		t.Fatal("a missing installation changed the presented certificate or went unreported")
	}
}

// handshake runs one mutual TLS exchange and returns the certificate each side
// saw from the other. pause, when set, runs inside the client's verification
// of the server's certificate: the handshake is then in flight on both sides.
func handshake(t *testing.T, server, client *tls.Config, pause func()) (serverSaw, clientSaw *x509.Certificate, err error) {
	t.Helper()
	client = client.Clone()
	client.ServerName = "127.0.0.1"
	if pause != nil {
		verify := client.VerifyConnection
		client.VerifyConnection = func(state tls.ConnectionState) error {
			pause()
			return verify(state)
		}
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	type result struct {
		peer *x509.Certificate
		err  error
	}
	accepted := make(chan result, 1)
	go func() {
		raw, err := listener.Accept()
		if err != nil {
			accepted <- result{err: err}
			return
		}
		defer raw.Close()
		connection := tls.Server(raw, server)
		if err := connection.HandshakeContext(ctx); err != nil {
			accepted <- result{err: err}
			return
		}
		var request [1]byte
		if _, err := io.ReadFull(connection, request[:]); err != nil {
			accepted <- result{err: err}
			return
		}
		_, err = connection.Write([]byte{request[0] + 1})
		accepted <- result{peer: connection.ConnectionState().PeerCertificates[0], err: err}
	}()
	connection, err := (&tls.Dialer{Config: client}).DialContext(ctx, "tcp", listener.Addr().String())
	if err != nil {
		return nil, nil, errors.Join(err, (<-accepted).err)
	}
	defer connection.Close()
	tlsConnection := connection.(*tls.Conn)
	clientSaw = tlsConnection.ConnectionState().PeerCertificates[0]
	var reply [1]byte
	if _, err := connection.Write([]byte{41}); err != nil {
		return nil, nil, errors.Join(err, (<-accepted).err)
	}
	if _, err := io.ReadFull(connection, reply[:]); err != nil || reply[0] != 42 {
		return nil, nil, errors.Join(errors.New("no authenticated reply"), err, (<-accepted).err)
	}
	got := <-accepted
	return got.peer, clientSaw, got.err
}

func TestRenewedCertificateServesNewHandshakesWithoutBreakingOneInFlight(t *testing.T) {
	f := newIdentityFixture(t)
	address := "127.0.0.1:9103"
	// The server's certificate is near its end: one day left of a thirty-day
	// lifetime, the state a joined member is in before it renews. The clock
	// both sides verify at is injected.
	_, serverKey, _ := f.member(t, address)
	oldCertificate := f.issue(t, serverKey, address, f.now, 30*24*time.Hour)
	_, clientKey, _ := f.member(t, address)
	now := f.now.Add(29 * 24 * time.Hour)
	clock := func() time.Time { return now }
	server, err := NewMemberCertificate(f.trust, oldCertificate, serverKey, now, MemberCertificateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	client, err := NewMemberCertificate(f.trust, f.issue(t, clientKey, address, now, MemberLifetime), clientKey, now, MemberCertificateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	server.clock, client.clock = clock, clock
	permit := func(string) error { return nil }
	listen, _, err := f.trust.MemberTLSConfigs(server, permit)
	if err != nil {
		t.Fatal(err)
	}
	_, dial, err := f.trust.MemberTLSConfigs(client, permit)
	if err != nil {
		t.Fatal(err)
	}
	// Clones taken before the renewal must follow it: every listener and
	// client copies its configuration.
	listen = listen.Clone()
	old := leafOf(t, oldCertificate)
	renewed := f.issue(t, serverKey, address, now, MemberLifetime)

	inFlight := make(chan struct{})
	release := make(chan struct{})
	type outcome struct {
		serverSaw, clientSaw *x509.Certificate
		err                  error
	}
	first := make(chan outcome, 1)
	go func() {
		serverSaw, clientSaw, err := handshake(t, listen, dial, func() {
			close(inFlight)
			<-release
		})
		first <- outcome{serverSaw, clientSaw, err}
	}()
	select {
	case <-inFlight:
	case <-time.After(10 * time.Second):
		t.Fatal("the first handshake did not start")
	}
	if err := server.Replace(renewed, now); err != nil {
		t.Fatal(err)
	}
	close(release)
	got := <-first
	if got.err != nil {
		t.Fatalf("the handshake in flight during the renewal failed: %v", got.err)
	}
	if got.clientSaw.SerialNumber.Cmp(old.SerialNumber) != 0 {
		t.Fatal("the handshake in flight did not finish with the certificate it started with")
	}
	_, clientSaw, err := handshake(t, listen, dial, nil)
	if err != nil {
		t.Fatal(err)
	}
	if clientSaw.SerialNumber.Cmp(leafOf(t, renewed).SerialNumber) != 0 {
		t.Fatal("a handshake after the renewal did not present the renewed certificate")
	}

	// Past the old certificate's end the renewed one still connects, while a
	// member that kept the old one is refused by the same peer.
	now = old.NotAfter.Add(time.Hour)
	if _, _, err := handshake(t, listen, dial, nil); err != nil {
		t.Fatalf("renewed member refused after the old certificate expired: %v", err)
	}
	stale, err := NewMemberCertificate(f.trust, oldCertificate, serverKey, f.now.Add(time.Hour), MemberCertificateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	stale.clock = clock
	staleListen, _, err := f.trust.MemberTLSConfigs(stale, permit)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := handshake(t, staleListen, dial, nil); err == nil {
		t.Fatal("a member presenting its expired certificate was accepted")
	}
}

func TestMemberTLSConfigsRequireTheSameAuthorityAndAPolicy(t *testing.T) {
	f := newIdentityFixture(t)
	certificate, key, _ := f.member(t, "127.0.0.1:9104")
	member, err := NewMemberCertificate(f.trust, certificate, key, f.now, MemberCertificateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.trust.MemberTLSConfigs(member, nil); err == nil {
		t.Fatal("configurations without an authorization policy")
	}
	other := newIdentityFixture(t)
	if _, _, err := other.trust.MemberTLSConfigs(member, func(string) error { return nil }); err == nil {
		t.Fatal("configurations for a certificate of another authority")
	}
	if _, err := NewMemberCertificate(other.trust, certificate, key, f.now, MemberCertificateOptions{}); err == nil {
		t.Fatal("a certificate of another authority was accepted")
	}
	listen, dial, err := f.trust.MemberTLSConfigs(member, func(string) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if listen.ClientAuth != tls.RequireAndVerifyClientCert || listen.ClientCAs == nil || dial.ClientCAs != nil || len(listen.Certificates) != 0 || dial.InsecureSkipVerify {
		t.Fatal("member configurations lost mutual authentication or carry a fixed certificate")
	}
}
