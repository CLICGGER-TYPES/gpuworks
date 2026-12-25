//go:build !dqlite

package app

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// offlineGuard keeps a test binary's requests on the machine without a
// change to the code under test. The servers this package's tests build
// (New with a Config of their own) read the community edition's public
// release channel, the community registries and whatever else a server asks
// outside, on its real transports. Those honour the proxy environment and
// resolve names with net.DefaultResolver, so the guard is both: a proxy on
// loopback that records what it is asked for and answers 502, and a
// resolver that records and refuses every query it would send to a name
// server (names in the hosts file, localhost among them, still resolve).
// Requests to loopback addresses and to this machine's own addresses never
// go to the proxy and are untouched.
//
// The build with the cluster runtime (the dqlite tag) is left as it is: its
// tests start database helpers and members that talk to each other over the
// machine's addresses, and are run on their own hosts.
type offlineGuard struct {
	listener net.Listener
	mu       sync.Mutex
	asked    []string
}

var errOfflineGuard = errors.New("a test of this package asked outside the machine; give its server a local stand-in")

func newOfflineGuard() (*offlineGuard, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	g := &offlineGuard{listener: listener}
	go g.serve()
	return g, nil
}

func (g *offlineGuard) record(what string) {
	g.mu.Lock()
	g.asked = append(g.asked, what)
	g.mu.Unlock()
	if g == packageOffline {
		// Under -v this line follows the === RUN of the test that asked.
		fmt.Fprintln(os.Stderr, "asked outside the machine by a test:", what)
	}
}

// requested is everything refused so far, sorted.
func (g *offlineGuard) requested() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := append([]string(nil), g.asked...)
	sort.Strings(out)
	return out
}

// serve answers every proxied request 502 after recording its request line
// ("CONNECT host:443 HTTP/1.1", or "GET http://host/path HTTP/1.1").
func (g *offlineGuard) serve() {
	for {
		conn, err := g.listener.Accept()
		if err != nil {
			return
		}
		go func() {
			defer conn.Close()
			line, _ := bufio.NewReader(conn).ReadString('\n')
			if line = strings.TrimSpace(line); line != "" {
				g.record("proxy: " + line)
			}
			_, _ = conn.Write([]byte("HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"))
		}()
	}
}

// proxyURL is the guard as a proxy environment value.
func (g *offlineGuard) proxyURL() string { return "http://" + g.listener.Addr().String() }

// resolver refuses and records every query that would go to a name server,
// by the name asked for.
func (g *offlineGuard) resolver() *net.Resolver {
	return &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {
		return &refusedDNS{guard: g}, nil
	}}
}

// refusedDNS is the connection to a name server that is never made: it
// reads the name out of the query written to it, records it, and fails. It
// is not a net.PacketConn, so the resolver writes the query as it would on
// TCP: two bytes of length, the twelve-byte header, then the name as
// length-prefixed labels.
type refusedDNS struct {
	net.Conn
	guard *offlineGuard
}

func (c *refusedDNS) Write(query []byte) (int, error) {
	var labels []string
	for at := 14; at < len(query) && query[at] != 0 && at+1+int(query[at]) <= len(query); at += 1 + int(query[at]) {
		labels = append(labels, string(query[at+1:at+1+int(query[at])]))
	}
	c.guard.record("DNS query for " + strings.Join(labels, "."))
	return 0, errOfflineGuard
}

func (c *refusedDNS) Read([]byte) (int, error)         { return 0, errOfflineGuard }
func (c *refusedDNS) Close() error                     { return nil }
func (c *refusedDNS) SetDeadline(time.Time) error      { return nil }
func (c *refusedDNS) SetReadDeadline(time.Time) error  { return nil }
func (c *refusedDNS) SetWriteDeadline(time.Time) error { return nil }

// packageOffline is the guard of every test of this package.
var packageOffline *offlineGuard

// TestMain runs the package behind the guard and fails it, whatever the
// tests said, when one of them asked outside the machine.
func TestMain(m *testing.M) {
	guard, err := newOfflineGuard()
	if err != nil {
		fmt.Fprintln(os.Stderr, "offline guard:", err)
		os.Exit(1)
	}
	packageOffline = guard
	for _, name := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy"} {
		_ = os.Setenv(name, guard.proxyURL())
	}
	// This machine's own addresses are not outside it: a test that serves
	// on one is reached directly, as on loopback.
	var own []string
	if addrs, err := net.InterfaceAddrs(); err == nil {
		for _, addr := range addrs {
			if ipnet, ok := addr.(*net.IPNet); ok {
				own = append(own, ipnet.IP.String())
			}
		}
	}
	for _, name := range []string{"NO_PROXY", "no_proxy"} {
		_ = os.Setenv(name, strings.Join(own, ","))
	}
	net.DefaultResolver = guard.resolver()
	code := m.Run()
	if asked := guard.requested(); len(asked) > 0 {
		fmt.Fprintf(os.Stderr, "FAIL: tests of this package asked outside the machine %d time(s):\n  %s\n", len(asked), strings.Join(asked, "\n  "))
		if code == 0 {
			code = 1
		}
	}
	os.Exit(code)
}

// The guard is in place for the whole binary, and it refuses and records as
// it says: a request for a public host through the proxy environment, and a
// name no hosts file holds. The requests here go to a guard of the test's
// own, so they do not fail the package.
func TestThePackageRunsBehindTheOfflineGuard(t *testing.T) {
	req, _ := http.NewRequest(http.MethodGet, "https://dl.gpuworks.ai/release/index.json", nil)
	if proxy, err := http.ProxyFromEnvironment(req); err != nil || proxy == nil || proxy.Host != packageOffline.listener.Addr().String() {
		t.Fatalf("a public host is proxied through %v (%v), want the package's guard", proxy, err)
	}
	local, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:8800/healthz", nil)
	if proxy, err := http.ProxyFromEnvironment(local); err != nil || proxy != nil {
		t.Fatalf("a loopback address is proxied through %v (%v); tests' own servers must be reached directly", proxy, err)
	}
	if net.DefaultResolver.Dial == nil || !net.DefaultResolver.PreferGo {
		t.Fatal("the default resolver is not the guard's")
	}

	guard, err := newOfflineGuard()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = guard.listener.Close() })
	proxied := &http.Client{Transport: &http.Transport{Proxy: func(*http.Request) (*url.URL, error) {
		return &url.URL{Scheme: "http", Host: guard.listener.Addr().String()}, nil
	}}}
	if resp, err := proxied.Get("https://dl.gpuworks.ai/release/index.json"); err == nil {
		resp.Body.Close()
		t.Fatal("a request for a public host was answered")
	}
	if resp, err := proxied.Get("http://registry-1.docker.io/v2/"); err != nil || resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("a plain request through the guard = %v, %v, want 502", resp, err)
	} else {
		resp.Body.Close()
	}
	if _, err := guard.resolver().LookupNetIP(t.Context(), "ip", "no-such-host.gpuworks.test"); err == nil {
		t.Fatal("a name no hosts file holds resolved")
	}
	if addrs, err := guard.resolver().LookupNetIP(t.Context(), "ip", "localhost"); err != nil || len(addrs) == 0 {
		t.Fatalf("localhost = %v, %v; the hosts file still resolves", addrs, err)
	}
	asked := strings.Join(guard.requested(), "\n")
	for _, want := range []string{"proxy: CONNECT dl.gpuworks.ai:443 HTTP/1.1", "proxy: GET http://registry-1.docker.io/v2/ HTTP/1.1", "DNS query for no-such-host.gpuworks.test"} {
		if !strings.Contains(asked, want) {
			t.Fatalf("recorded:\n%s\nwant %q among it", asked, want)
		}
	}
}
