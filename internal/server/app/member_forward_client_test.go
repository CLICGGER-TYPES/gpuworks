//go:build linux && dqlite

package app

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/proxyproto"
	"gpuworks.ai/gpuworks/internal/server/serverconfig"
)

func leaderSaw(t *testing.T, m *forwardMember) *http.Request {
	t.Helper()
	select {
	case r := <-m.seen:
		return r
	case <-time.After(10 * time.Second):
		t.Fatal("the leader served nothing")
		return nil
	}
}

// Behind an HTTP-mode entry (Nginx, an L7 balancer) a request that lands on
// a member that does not lead reaches the leader with the client, the peer
// and the origin that member resolved under its own trust. The route's
// ReverseProxy.Rewrite drops the X-Forwarded-* headers, and the leader does
// not believe any forwarded header again.
func TestAForwardKeepsTheClientAnHTTPEntryNamed(t *testing.T) {
	c := newUnprobedForwardCluster(t, 1, 2)
	c.lead(2)
	follower, leader := c.members[1], c.members[2]
	follower.forward.trust, _ = auth.NewProxyTrust("127.0.0.1", nil)
	req, _ := http.NewRequest(http.MethodPost, follower.public.URL+"/api/v1/settings/x", strings.NewReader("{}"))
	req.Host = "gpuworks.internal:8800"
	req.Header.Set("X-Forwarded-For", "203.0.113.66, 198.51.100.7")
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("X-Forwarded-Host", "console.example")
	req.Header.Set("X-Forwarded-Port", "8443")
	// What only a member may say is replaced, not passed on.
	req.Header.Set(memberForwardClientHeader, "192.0.2.66")
	req.Header.Set(memberForwardOriginHeader, "https://evil.example")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Served-By") != "2" {
		t.Fatalf("forwarded answer = %d served-by %q", resp.StatusCode, resp.Header.Get("X-Served-By"))
	}
	r := leaderSaw(t, leader)
	// The leader's own trust lists the same peer and trusts this host: it
	// still decides nothing again.
	leaderTrust, _ := auth.NewProxyTrust("127.0.0.1", func() bool { return true })
	if got := leaderTrust.ClientAddr(r); got != "198.51.100.7" {
		t.Fatalf("leader ClientAddr = %s, want the client the follower resolved", got)
	}
	if got := auth.PeerAddr(r); got != "127.0.0.1" {
		t.Fatalf("leader PeerAddr = %s", got)
	}
	if got := leaderTrust.Origin(r); got != "https://console.example:8443" {
		t.Fatalf("leader Origin = %s, want the origin the browser addressed", got)
	}
	if leaderTrust.Peer(r) || r.Host != "gpuworks.internal:8800" || !strings.HasPrefix(r.RemoteAddr, "127.0.0.1:") {
		t.Fatalf("leader request: peer=%t host=%s remote=%s", leaderTrust.Peer(r), r.Host, r.RemoteAddr)
	}
	for _, name := range append([]string{"X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto"}, memberForwardHeaders...) {
		if v := r.Header.Get(name); v != "" {
			t.Fatalf("the leader's request carries %s: %q", name, v)
		}
	}
}

// Behind a TCP-mode entry the member that accepted the connection read the
// PROXY protocol header; the leader, which never sees that header, serves
// the request as from the client it named, with the entry as the peer. The
// follower's public socket is assembled as Run assembles it: listenAll,
// connFunctions and publicHandler, so a production path that lost the
// header's mark would fail here.
func TestAForwardKeepsTheClientATCPEntryNamed(t *testing.T) {
	entryIP := testEntryAddress(t)
	c := newUnprobedForwardCluster(t, 1, 2)
	c.lead(2)
	follower, leader := c.members[1], c.members[2]
	// install's default list: a header naming a loopback client must not
	// make it a trusted proxy on the follower either.
	follower.forward.trust, _ = auth.NewProxyTrust("127.0.0.1/32,::1/128", nil)
	entries, err := proxyproto.ParseSources([]string{entryIP.String()})
	if err != nil {
		t.Fatal(err)
	}
	lns, err := listenAll([]serverconfig.Binding{{Addr: netip.AddrPortFrom(entryIP, 0).String(), Functions: serverconfig.Functions}}, entries, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer closeAll(lns)
	public := &http.Server{Handler: publicHandler(http.NotFoundHandler(), follower.forward.wrap, http.NotFoundHandler(), false), ConnContext: connFunctions}
	go func() { _ = public.Serve(lns[0]) }()
	defer public.Close()
	entry := startTCPEntry(t, lns[0].Addr().String(), entryIP)
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	for _, named := range []string{"198.51.100.20", "127.0.0.1"} {
		entry.names(named)
		req, _ := http.NewRequest(http.MethodGet, entry.url()+"/api/v1/nodes", nil)
		req.Header.Set("X-Forwarded-For", "203.0.113.66")
		req.Header.Set("X-Forwarded-Host", "evil.example")
		req.Header.Set("X-Forwarded-Proto", "https")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Served-By") != "2" {
			t.Fatalf("forwarded answer = %d served-by %q", resp.StatusCode, resp.Header.Get("X-Served-By"))
		}
		r := leaderSaw(t, leader)
		var leaderTrust *auth.ProxyTrust
		if host, _, _ := net.SplitHostPort(r.RemoteAddr); host != named || leaderTrust.ClientAddr(r) != named {
			t.Fatalf("leader remote %s client %s, want the client the header named, %s", r.RemoteAddr, leaderTrust.ClientAddr(r), named)
		}
		if got := auth.PeerAddr(r); got != entryIP.String() {
			t.Fatalf("leader PeerAddr = %s, want the entry %s", got, entryIP)
		}
		if got := leaderTrust.Origin(r); strings.Contains(got, "evil.example") || strings.HasPrefix(got, "https:") {
			t.Fatalf("leader Origin = %s: the relayed client's forwarded headers were believed", got)
		}
	}
}

// An origin that is not a plain scheme://host is not sent: the leader
// computes it from the request, as it would for the request sent to it
// directly, and still serves the request.
func TestAForwardOfANonPlainOriginIsServed(t *testing.T) {
	c := newUnprobedForwardCluster(t, 1, 2)
	c.lead(2)
	follower, leader := c.members[1], c.members[2]
	follower.forward.trust, _ = auth.NewProxyTrust("127.0.0.1", nil)
	leaderTrust, _ := auth.NewProxyTrust("127.0.0.1", nil)

	// A trusted proxy that lists several forwarded hosts.
	req, _ := http.NewRequest(http.MethodPost, follower.public.URL+"/api/v1/settings/x", strings.NewReader("{}"))
	req.Host = "gpuworks.internal:8800"
	req.Header.Set("X-Forwarded-Host", "a.example, b.example")
	req.Header.Set("X-Forwarded-Proto", "https")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Served-By") != "2" {
		t.Fatalf("comma-list forwarded host: %d served-by %q", resp.StatusCode, resp.Header.Get("X-Served-By"))
	}
	if got := leaderTrust.Origin(leaderSaw(t, leader)); got != "http://gpuworks.internal:8800" {
		t.Fatalf("leader Origin = %s, want its own from Host", got)
	}

	// HTTP/1.0 without a Host header.
	conn, err := net.Dial("tcp", strings.TrimPrefix(follower.public.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
	if _, err := conn.Write([]byte("GET /api/v1/nodes HTTP/1.0\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	answer, _ := io.ReadAll(conn)
	if !strings.HasPrefix(string(answer), "HTTP/1.0 200") || !strings.Contains(string(answer), "X-Served-By: 2") {
		t.Fatalf("HTTP/1.0 without Host: %q", answer)
	}
	r := leaderSaw(t, leader)
	if host, _, _ := net.SplitHostPort(r.RemoteAddr); host != "127.0.0.1" {
		t.Fatalf("leader remote = %s", r.RemoteAddr)
	}

	// A member-route origin header that is not plain is ignored, never 400.
	forwarded := httptest.NewRequest(http.MethodGet, "/api/v1/nodes", nil)
	forwarded.Host = "gpuworks.internal:8800"
	forwarded.Header.Set(memberForwardRemoteHeader, "198.51.100.7:1")
	forwarded.Header.Set(memberForwardOriginHeader, "https://a.example, b.example")
	served, err := forwardedRequest(forwarded)
	if err != nil || leaderTrust.Origin(served) != "http://gpuworks.internal:8800" || served.Header.Get(memberForwardOriginHeader) != "" {
		t.Fatalf("non-plain origin header: %v, origin %s", err, leaderTrust.Origin(served))
	}
}
