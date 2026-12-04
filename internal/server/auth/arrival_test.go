package auth

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
)

// A connection a TCP entry relayed with a PROXY protocol header is named by
// the header's client; same-host trust is decided by the socket, and a
// relayed connection never has it, whatever the header or the entry's
// address says.
func TestARelayedConnectionIsTheClientsAndNeverThisHosts(t *testing.T) {
	exposed, _ := NewProxyTrust("192.0.2.30", func() bool { return true })
	relayed := func(client, entry, local, xff string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", nil)
		r.RemoteAddr = client
		local4, err := net.ResolveTCPAddr("tcp", local)
		if err != nil {
			t.Fatal(err)
		}
		ctx := context.WithValue(r.Context(), http.LocalAddrContextKey, local4)
		r = r.WithContext(WithRelayedPeer(ctx, entry))
		if xff != "" {
			r.Header.Set("X-Forwarded-For", xff)
			r.Header.Set("X-Forwarded-Proto", "https")
		}
		return r
	}
	for _, tc := range []struct {
		name, client, entry, local string
	}{
		{"a header that claims loopback", "127.0.0.1:40000", "192.0.2.21:50000", "192.0.2.1:8800"},
		{"a header that claims this host's address", "192.0.2.1:40000", "192.0.2.21:50000", "192.0.2.1:8800"},
		// HAProxy on this host connects from this host's address.
		{"an entry on this host", "198.51.100.7:40000", "192.0.2.1:50000", "192.0.2.1:8800"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := relayed(tc.client, tc.entry, tc.local, "203.0.113.66")
			if exposed.Peer(r) {
				t.Fatal("a relayed connection was trusted as one from this host")
			}
			host, _, _ := net.SplitHostPort(tc.client)
			if got := exposed.ClientAddr(r); got != host {
				t.Fatalf("ClientAddr = %s, want the header's client %s (its X-Forwarded-For is the client's own)", got, host)
			}
			entry, _, _ := net.SplitHostPort(tc.entry)
			if got := PeerAddr(r); got != entry {
				t.Fatalf("PeerAddr = %s, want the entry %s", got, entry)
			}
			if got := exposed.Origin(r); got != "http://example.com" {
				t.Fatalf("Origin = %s, forwarded headers believed", got)
			}
		})
	}
	// A header naming an address trusted_proxies lists is still no direct
	// peer: its forwarded headers count for nothing.
	r := relayed("192.0.2.30:40000", "192.0.2.21:50000", "192.0.2.1:8800", "203.0.113.66")
	if exposed.Peer(r) || exposed.ClientAddr(r) != "192.0.2.30" || exposed.Origin(r) != "http://example.com" || PeerAddr(r) != "192.0.2.21" {
		t.Fatalf("header naming a listed proxy: peer=%t client=%s origin=%s peer_addr=%s", exposed.Peer(r), exposed.ClientAddr(r), exposed.Origin(r), PeerAddr(r))
	}
}

// gpuworks install writes trusted_proxies: 127.0.0.1/32, ::1/128. A header
// that names a loopback client (any local process on the entry's host, or a
// local forwarder in front of the entry) must not make that client a trusted
// proxy: its X-Forwarded-* headers would forge the client the login
// throttle, the access log and the node record name, and the origin.
func TestAHeaderNamingLoopbackIsNotATrustedProxyUnderTheInstallDefault(t *testing.T) {
	installDefault, invalid := NewProxyTrust("127.0.0.1/32,::1/128", nil)
	if len(invalid) != 0 {
		t.Fatal(invalid)
	}
	for _, client := range []string{"127.0.0.1:40000", "[::1]:40000", "127.0.0.9:40000"} {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", nil)
		r.RemoteAddr = client
		r = r.WithContext(WithRelayedPeer(r.Context(), "192.0.2.21:50000"))
		r.Header.Set("X-Forwarded-For", "203.0.113.66")
		r.Header.Set("X-Forwarded-Host", "evil.example")
		r.Header.Set("X-Forwarded-Proto", "https")
		r.Header.Set("X-Forwarded-Port", "8443")
		host, _, _ := net.SplitHostPort(client)
		if installDefault.Peer(r) || installDefault.ClientAddr(r) != host || installDefault.Origin(r) != "http://example.com" {
			t.Fatalf("header naming %s: peer=%t client=%s origin=%s", client, installDefault.Peer(r), installDefault.ClientAddr(r), installDefault.Origin(r))
		}
	}
	// The same loopback peer on a direct connection is still trusted.
	direct := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", nil)
	direct.RemoteAddr = "127.0.0.1:40000"
	direct.Header.Set("X-Forwarded-For", "203.0.113.66")
	if !installDefault.Peer(direct) || installDefault.ClientAddr(direct) != "203.0.113.66" {
		t.Fatal("a direct loopback proxy lost its trust")
	}
}

// A listed entry's PROXY command that names no client (v2 AF_UNSPEC, v1
// UNKNOWN) leaves the entry as RemoteAddr. When the entry runs on this host
// that address is a local one, yet the bytes are the client's: the request
// is neither from this host nor from a trusted proxy.
func TestAnUnnamedRelayIsNeitherSameHostNorATrustedProxy(t *testing.T) {
	both, _ := NewProxyTrust("192.0.2.1", func() bool { return true })
	r := httptest.NewRequest(http.MethodPost, "/api/v1/settings", nil)
	r.RemoteAddr = "192.0.2.1:50000"
	r = r.WithContext(context.WithValue(r.Context(), http.LocalAddrContextKey, &net.TCPAddr{IP: net.ParseIP("192.0.2.1"), Port: 8800}))
	r.Header.Set("X-Forwarded-For", "203.0.113.66")
	r.Header.Set("X-Forwarded-Proto", "https")
	if !both.Peer(r) {
		t.Fatal("the unmarked request should be trusted: the case would prove nothing")
	}
	r = r.WithContext(WithRelayedPeer(r.Context(), r.RemoteAddr))
	if both.Peer(r) || both.ClientAddr(r) != "192.0.2.1" || both.Origin(r) != "http://example.com" {
		t.Fatalf("unnamed relay: peer=%t client=%s origin=%s", both.Peer(r), both.ClientAddr(r), both.Origin(r))
	}
}

// A request another member forwarded keeps what that member resolved: the
// leader's own list, and anything the request carries, decide nothing.
func TestAForwardedRequestKeepsWhatTheMemberResolved(t *testing.T) {
	trust, _ := NewProxyTrust("192.0.2.0/24", func() bool { return true })
	forwarded := func(remote, client, peer, origin string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/settings", nil)
		r.Host = "console.example"
		r.RemoteAddr = remote
		r.Header.Set("X-Forwarded-For", "203.0.113.99")
		r.Header.Set("X-Forwarded-Port", "8443")
		r = r.WithContext(context.WithValue(r.Context(), http.LocalAddrContextKey, &net.TCPAddr{IP: net.ParseIP("192.0.2.5"), Port: 9002}))
		return r.WithContext(WithForwardedClient(r.Context(), client, peer, origin))
	}
	r := forwarded("192.0.2.40:41000", "198.51.100.7", "192.0.2.40", "https://console.example")
	if trust.Peer(r) {
		t.Fatal("a forwarded request was trusted again")
	}
	if got := trust.ClientAddr(r); got != "198.51.100.7" {
		t.Fatalf("ClientAddr = %s", got)
	}
	if got := PeerAddr(r); got != "192.0.2.40" {
		t.Fatalf("PeerAddr = %s", got)
	}
	if got := trust.Origin(r); got != "https://console.example" {
		t.Fatalf("Origin = %s", got)
	}
	var nobody *ProxyTrust
	if got := nobody.ClientAddr(r); got != "198.51.100.7" {
		t.Fatalf("nil trust ClientAddr = %s", got)
	}
	// A relayed agent session names only its address: that is the client,
	// and the origin is the request's own, with no forwarded header believed.
	r = forwarded("198.51.100.8:0", "", "", "")
	if got := trust.ClientAddr(r); got != "198.51.100.8" {
		t.Fatalf("relay ClientAddr = %s", got)
	}
	if got := PeerAddr(r); got != "198.51.100.8" {
		t.Fatalf("relay PeerAddr = %s", got)
	}
	if got := trust.Origin(r); got != "http://console.example" {
		t.Fatalf("relay Origin = %s", got)
	}
}
