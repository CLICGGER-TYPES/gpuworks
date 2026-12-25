package outbound

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"reflect"
	"strconv"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
)

// domainAllowListProxy mimics the egress proxies that allow-list by domain: it
// tunnels CONNECT <allowed hostname>:port to the origin and answers every other
// target, raw IPs included, with refuse (403 by default).
type domainAllowListProxy struct {
	server  *httptest.Server
	origin  string // host:port every allowed hostname tunnels to
	allowed map[string]bool
	refuse  int

	mu       sync.Mutex
	connects []string
}

func newDomainAllowListProxy(t *testing.T, origin string, allowedHosts ...string) *domainAllowListProxy {
	t.Helper()
	p := &domainAllowListProxy{origin: origin, allowed: map[string]bool{}, refuse: http.StatusForbidden}
	for _, host := range allowedHosts {
		p.allowed[host] = true
	}
	p.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.Host)
		p.mu.Lock()
		p.connects = append(p.connects, r.Host)
		permitted := p.allowed[host]
		p.mu.Unlock()
		if r.Method != http.MethodConnect || err != nil || !permitted {
			w.WriteHeader(p.refuse)
			return
		}
		upstream, err := net.Dial("tcp", p.origin)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer upstream.Close()
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n")
		done := make(chan struct{})
		go func() { _, _ = io.Copy(upstream, conn); upstream.Close(); close(done) }()
		_, _ = io.Copy(conn, upstream)
		conn.Close()
		<-done
	}))
	t.Cleanup(p.server.Close)
	return p
}

func (p *domainAllowListProxy) allow(host string, ok bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.allowed[host] = ok
}

func (p *domainAllowListProxy) seen() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.connects...)
}

type hostnameFixture struct {
	origin    *httptest.Server
	port      string
	transport *SafeTransport
	proxy     *domainAllowListProxy
	resolved  []netip.Addr
}

// newHostnameFixture serves TLS from the httptest origin (certificate valid for
// example.com) behind a domain allow-list proxy that only knows example.com.
// DNS for every name returns resolved, a public address the proxy never gets to
// tunnel to when the CONNECT names it by IP.
func newHostnameFixture(t *testing.T, resolved ...string) *hostnameFixture {
	t.Helper()
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "origin:"+r.Host)
	}))
	t.Cleanup(origin.Close)
	parsed, _ := url.Parse(origin.URL)
	f := &hostnameFixture{origin: origin, port: parsed.Port()}
	f.proxy = newDomainAllowListProxy(t, parsed.Host, "example.com")
	f.transport = Transport(func() (proto.NetworkConfig, error) {
		return proto.NetworkConfig{HTTPSProxy: f.proxy.server.URL}, nil
	})
	t.Cleanup(f.transport.CloseIdleConnections)
	f.transport.Transport.TLSClientConfig = origin.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	for _, address := range resolved {
		f.resolved = append(f.resolved, netip.MustParseAddr(address))
	}
	f.transport.policy.lookup = func(context.Context, string, string) ([]netip.Addr, error) { return f.resolved, nil }
	return f
}

// get sends one request that does not keep its connection, so the next call
// has to dial through the proxy again.
func (f *hostnameFixture) get(rawURL string) (string, error) {
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		return "", err
	}
	req.Close = true
	resp, err := (&http.Client{Transport: f.transport}).Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	return string(body), err
}

func TestDomainAllowListProxyFallsBackToHostnameConnect(t *testing.T) {
	f := newHostnameFixture(t, "93.184.216.34")
	body, err := f.get("https://example.com:" + f.port + "/")
	if err != nil {
		t.Fatal(err)
	}
	if body != "origin:example.com:"+f.port {
		t.Fatalf("the request did not reach the origin with its own Host: %q", body)
	}
	want := []string{"93.184.216.34:" + f.port, "example.com:" + f.port}
	if got := f.proxy.seen(); !reflect.DeepEqual(got, want) {
		t.Fatalf("CONNECT targets = %v, want IP first and then the hostname %v", got, want)
	}
}

func TestHostnameConnectIsRememberedPerProxy(t *testing.T) {
	f := newHostnameFixture(t, "93.184.216.34")
	for i := 0; i < 3; i++ {
		if _, err := f.get("https://example.com:" + f.port + "/"); err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
	}
	host := "example.com:" + f.port
	want := []string{"93.184.216.34:" + f.port, host, host, host}
	if got := f.proxy.seen(); !reflect.DeepEqual(got, want) {
		t.Fatalf("CONNECT targets = %v, want one refused IP attempt and then only the hostname %v", got, want)
	}
}

func TestFallbackStillVerifiesTheOriginHostname(t *testing.T) {
	f := newHostnameFixture(t, "93.184.216.34")
	f.proxy.allow("other.example", true)
	// The proxy happily tunnels other.example to the origin, whose certificate
	// is not valid for that name.
	if _, err := f.get("https://other.example:" + f.port + "/"); err == nil {
		t.Fatal("the origin certificate was accepted for a name it does not cover")
	}
}

func TestProxyThatAcceptsIPConnectNeverSeesHostname(t *testing.T) {
	f := newHostnameFixture(t, "127.0.0.1")
	f.proxy.allow("127.0.0.1", true)
	f.transport.policy.allowed = []string{"127.0.0.1"}
	if _, err := f.get("https://example.com:" + f.port + "/"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.get("https://example.com:" + f.port + "/"); err != nil {
		t.Fatal(err)
	}
	ip := "127.0.0.1:" + f.port
	if got := f.proxy.seen(); !reflect.DeepEqual(got, []string{ip, ip}) {
		t.Fatalf("CONNECT targets = %v, want only the pinned IP", got)
	}
}

func TestProxyAuthenticationFailureDoesNotFallBack(t *testing.T) {
	f := newHostnameFixture(t, "93.184.216.34")
	f.proxy.refuse = http.StatusProxyAuthRequired
	if _, err := f.get("https://example.com:" + f.port + "/"); err == nil {
		t.Fatal("a 407 from the proxy was treated as success")
	}
	if got := f.proxy.seen(); !reflect.DeepEqual(got, []string{"93.184.216.34:" + f.port}) {
		t.Fatalf("CONNECT targets = %v, want a single IP attempt", got)
	}
	// And nothing is remembered: the next request starts with the IP again.
	_, _ = f.get("https://example.com:" + f.port + "/")
	if got := f.proxy.seen(); len(got) != 2 || got[1] != got[0] {
		t.Fatalf("CONNECT targets = %v, want a second IP attempt", got)
	}
}

func TestProxyServerErrorDoesNotFallBack(t *testing.T) {
	f := newHostnameFixture(t, "93.184.216.34")
	f.proxy.refuse = http.StatusBadGateway
	if _, err := f.get("https://example.com:" + f.port + "/"); err == nil {
		t.Fatal("a 502 from the proxy was treated as success")
	}
	if got := f.proxy.seen(); len(got) != 1 {
		t.Fatalf("CONNECT targets = %v, want a single IP attempt", got)
	}
}

func TestProxyNetworkFailureDoesNotFallBack(t *testing.T) {
	f := newHostnameFixture(t, "93.184.216.34")
	f.proxy.server.Close()
	if _, err := f.get("https://example.com:" + f.port + "/"); err == nil {
		t.Fatal("a dead proxy was treated as success")
	}
	if got := f.proxy.seen(); len(got) != 0 {
		t.Fatalf("CONNECT targets = %v, want none", got)
	}
}

func TestBlockedResolutionIsRejectedBeforeAnyConnect(t *testing.T) {
	for name, answers := range map[string][]string{
		"private":     {"93.184.216.34", "10.0.0.5"},
		"link-local":  {"169.254.169.254", "93.184.216.34"},
		"private-one": {"192.168.1.10"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newHostnameFixture(t, answers...)
			if _, err := f.get("https://example.com:" + f.port + "/"); err == nil {
				t.Fatal("request to a name resolving to a blocked address succeeded")
			}
			if got := f.proxy.seen(); len(got) != 0 {
				t.Fatalf("the proxy received %v for a rejected target", got)
			}
		})
	}
}

func TestIPLiteralTargetNeverFallsBackToHostname(t *testing.T) {
	f := newHostnameFixture(t, "93.184.216.34")
	f.proxy.allow("93.184.216.34", false)
	if _, err := f.get("https://93.184.216.34:" + f.port + "/"); err == nil {
		t.Fatal("an IP literal reached the origin through a proxy that refuses IPs")
	}
	if got := f.proxy.seen(); !reflect.DeepEqual(got, []string{"93.184.216.34:" + f.port}) {
		t.Fatalf("CONNECT targets = %v, want a single IP attempt", got)
	}
}

func TestMemoryOfHostnameProxiesIsPerProxy(t *testing.T) {
	f := newHostnameFixture(t, "93.184.216.34")
	if _, err := f.get("https://example.com:" + f.port + "/"); err != nil {
		t.Fatal(err)
	}
	other := newDomainAllowListProxy(t, "127.0.0.1:1", "example.com")
	if f.transport.proxyNames.needed(mustParseURL(t, other.server.URL)) {
		t.Fatal("a different proxy inherited the hostname preference")
	}
	if !f.transport.proxyNames.needed(mustParseURL(t, f.proxy.server.URL)) {
		t.Fatal("the refusing proxy was not remembered")
	}
}

func TestHostnameProxyMemoryExpiresAndStaysBounded(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	var memory hostnameProxies
	memory.now = func() time.Time { return now }
	first := mustParseURL(t, "http://user:secret@proxy0.corp:3128")
	memory.remember(first)
	if !memory.needed(mustParseURL(t, "http://other-user@proxy0.corp:3128")) {
		t.Fatal("credentials must not be part of the remembered identity")
	}
	now = now.Add(hostnameProxyTTL)
	if memory.needed(first) {
		t.Fatal("the preference outlived its lifetime")
	}
	for i := 0; i < maxHostnameProxies*3; i++ {
		now = now.Add(time.Second)
		memory.remember(mustParseURL(t, "http://proxy"+strconv.Itoa(i)+".corp:3128"))
	}
	if len(memory.until) != maxHostnameProxies {
		t.Fatalf("memory holds %d proxies, want at most %d", len(memory.until), maxHostnameProxies)
	}
	if !memory.needed(mustParseURL(t, "http://proxy"+strconv.Itoa(maxHostnameProxies*3-1)+".corp:3128")) {
		t.Fatal("the newest proxy was evicted")
	}
}

func TestHostnameConnectRefusedAfterRememberingForgetsThePreference(t *testing.T) {
	f := newHostnameFixture(t, "93.184.216.34")
	if _, err := f.get("https://example.com:" + f.port + "/"); err != nil {
		t.Fatal(err)
	}
	proxyURL := mustParseURL(t, f.proxy.server.URL)
	f.proxy.allow("example.com", false) // the administrator tightened the ACL
	if _, err := f.get("https://example.com:" + f.port + "/"); err == nil {
		t.Fatal("request succeeded although the proxy now refuses the hostname")
	}
	if f.transport.proxyNames.needed(proxyURL) {
		t.Fatal("a refused hostname CONNECT left the preference in place")
	}
}

// A proxy that allow-lists some addresses and no names worked before the
// hostname fallback existed, one checked address after another.
func TestRefusedHostnameStillTriesTheRemainingAddresses(t *testing.T) {
	f := newHostnameFixture(t, "93.184.216.34", "93.184.216.35")
	f.proxy.allow("example.com", false)
	f.proxy.allow("93.184.216.35", true)
	want := []string{"93.184.216.34:" + f.port, "example.com:" + f.port, "93.184.216.35:" + f.port}
	if _, err := f.get("https://example.com:" + f.port + "/"); err != nil {
		t.Fatal(err)
	}
	if got := f.proxy.seen(); !reflect.DeepEqual(got, want) {
		t.Fatalf("CONNECT targets = %v, want %v", got, want)
	}
	// The same holds when the proxy is remembered as wanting hostnames.
	f.transport.proxyNames.remember(mustParseURL(t, f.proxy.server.URL))
	if _, err := f.get("https://example.com:" + f.port + "/"); err != nil {
		t.Fatal(err)
	}
	want = append(want, "example.com:"+f.port, "93.184.216.34:"+f.port, "93.184.216.35:"+f.port)
	if got := f.proxy.seen(); !reflect.DeepEqual(got, want) {
		t.Fatalf("CONNECT targets = %v, want %v", got, want)
	}
}

func TestFallbackStatuses(t *testing.T) {
	for status, want := range map[int]bool{
		http.StatusBadRequest: true, http.StatusForbidden: true, http.StatusNotFound: true,
		http.StatusUnavailableForLegalReasons: true,
		http.StatusProxyAuthRequired:          false, http.StatusRequestTimeout: false, http.StatusTooManyRequests: false,
		http.StatusBadGateway: false, http.StatusServiceUnavailable: false, http.StatusOK: false,
	} {
		if got := hostnameFallbackStatus(status); got != want {
			t.Errorf("hostnameFallbackStatus(%d) = %v, want %v", status, got, want)
		}
	}
}

func mustParseURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u
}
