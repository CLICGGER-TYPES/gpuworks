package app

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	agentconn "gpuworks.ai/gpuworks/internal/agent/conn"
	"gpuworks.ai/gpuworks/internal/agent/gpu"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// runProxyApp runs a server with cfg's PROXY protocol entries on addr and
// returns it once it is listening.
func runProxyApp(t *testing.T, addr, entries string, logs io.Writer) *App {
	t.Helper()
	return runProxyAppWith(t, addr, entries, "", logs)
}

// runProxyAppWith is runProxyApp that also trusts proxies.
func runProxyAppWith(t *testing.T, addr, entries, proxies string, logs io.Writer) *App {
	t.Helper()
	dir := t.TempDir()
	a, err := New(Config{Addr: addr, ProxyProtocolFrom: entries, TrustedProxies: proxies, DataDir: dir, DBPath: filepath.Join(dir, "gpuworks.db"),
		AdminUser: "admin", AdminPassword: "gpuworks-test-password-2026"}, slog.New(slog.NewTextHandler(logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Run: %v", err)
			}
		case <-time.After(60 * time.Second):
			t.Error("server did not stop")
		}
		if err := a.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	deadline := time.Now().Add(10 * time.Second)
	for strings.HasSuffix(a.Addr(), ":0") {
		if time.Now().After(deadline) {
			t.Fatal("server did not bind")
		}
		select {
		case err := <-done:
			t.Fatalf("Run: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
	}
	return a
}

func entryLogin(t *testing.T, base, username, password string) int {
	t.Helper()
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 30 * time.Second}
	resp, err := client.Post(base+"/api/v1/auth/login", "application/json",
		strings.NewReader(`{"username":"`+username+`","password":"`+password+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode
}

// Behind a TCP-mode entry that is listed in proxy_protocol_from, every part
// of the server that names a client names the one the entry's header named:
// the login throttle keeps one client's failures to that client, the access
// log writes the client with the entry as the peer, and an agent's session
// records the agent's address.
func TestATCPEntrysHeaderNamesTheClientEverywhere(t *testing.T) {
	entryIP := testEntryAddress(t)
	logs := &lockedBuffer{}
	a := runProxyApp(t, netip.AddrPortFrom(entryIP, 0).String(), entryIP.String(), logs)
	entry := startTCPEntry(t, a.Addr(), entryIP)

	// One client fails until it is throttled. Each attempt names a different
	// account, so only the client's own budget is spent.
	entry.names("198.51.100.7")
	throttled := false
	for i := range 20 {
		if status := entryLogin(t, entry.url(), "nobody-"+string(rune('a'+i)), "wrong"); status == http.StatusTooManyRequests {
			throttled = true
			break
		} else if status != http.StatusUnauthorized {
			t.Fatalf("failed login %d = %d", i, status)
		}
	}
	if !throttled {
		t.Fatal("a client that kept failing was never throttled")
	}
	// Another client behind the same entry still signs in at once.
	entry.names("198.51.100.8")
	if status := entryLogin(t, entry.url(), "admin", "gpuworks-test-password-2026"); status != http.StatusOK {
		t.Fatalf("the other client's login = %d: the throttle shared one budget behind the entry", status)
	}
	var line string
	for _, l := range strings.Split(logs.String(), "\n") {
		if strings.Contains(l, `msg="http request"`) && strings.Contains(l, "path=/api/v1/auth/login") && strings.Contains(l, "status=200") {
			line = l
		}
	}
	if !strings.Contains(line, "client_addr=198.51.100.8") || !strings.Contains(line, "peer_addr="+entryIP.String()) {
		t.Fatalf("login line does not name the client and the entry:\n%s", line)
	}

	// An agent behind the entry is recorded at its own address.
	entry.names("198.51.100.9")
	node, token, err := a.store.CreateNodePending("behind-entry")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	agentDone := make(chan struct{})
	go func() {
		defer close(agentDone)
		_ = agentconn.New(agentconn.Credentials{ServerURL: entry.url(), NodeToken: token}, nil, nil, gpu.NoAccelerator{}, slog.New(slog.NewTextHandler(io.Discard, nil))).Run(ctx)
	}()
	defer func() {
		cancel()
		<-agentDone
	}()
	deadline := time.Now().Add(30 * time.Second)
	for {
		got, err := a.store.NodeByUUID(node.UUID)
		if err == nil && got.State == store.NodeStateOnline {
			if host, _, _ := net.SplitHostPort(got.LastRemoteAddr); host != "198.51.100.9" {
				t.Fatalf("last_remote_addr = %q, want the agent behind the entry", got.LastRemoteAddr)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("agent behind the entry never came online: %+v %v", got, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if strings.Contains(logs.String(), "proxy_protocol_from") {
		t.Fatalf("a relayed connection was refused:\n%s", logs.String())
	}
}

// gpuworks install trusts 127.0.0.1/32 and ::1/128 as proxies. A header
// that names a loopback client, or names none, makes no client a trusted
// proxy: changing X-Forwarded-For on every attempt still runs into the
// throttle, and the access log names what the header named.
func TestARelayedClientIsNeverATrustedProxy(t *testing.T) {
	entryIP := testEntryAddress(t)
	// The entry's own address is a trusted proxy too, as an entry on this
	// host would be under same-host trust: a header that names no client
	// leaves it as the request's address.
	for _, tc := range []struct{ named, want string }{{"127.0.0.1", "127.0.0.1"}, {"", entryIP.String()}} {
		logs := &lockedBuffer{}
		a := runProxyAppWith(t, netip.AddrPortFrom(entryIP, 0).String(), entryIP.String(), "127.0.0.1/32,::1/128,"+entryIP.String(), logs)
		entry := startTCPEntry(t, a.Addr(), entryIP)
		entry.names(tc.named)
		throttled := false
		for i := range 20 {
			client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 30 * time.Second}
			req, _ := http.NewRequest(http.MethodPost, entry.url()+"/api/v1/auth/login",
				strings.NewReader(`{"username":"nobody","password":"wrong"}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Forwarded-For", "203.0.113."+strconv.Itoa(i+1))
			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusTooManyRequests {
				throttled = true
				break
			}
		}
		if !throttled {
			t.Fatalf("header naming %q: a forged X-Forwarded-For on each attempt escaped the throttle", tc.named)
		}
		var line string
		for _, l := range strings.Split(logs.String(), "\n") {
			if strings.Contains(l, `msg="http request"`) && strings.Contains(l, "path=/api/v1/auth/login") {
				line = l
			}
		}
		if !strings.Contains(line+" ", "client_addr="+tc.want+" ") || strings.Contains(line, "203.0.113.") {
			t.Fatalf("header naming %q: login line does not name %s:\n%s", tc.named, tc.want, line)
		}
	}
}

// A listed entry must send the header: a connection from it without one is
// closed unanswered, and the log says why and what to change.
func TestAListedEntryWithoutAHeaderIsClosedUnanswered(t *testing.T) {
	entryIP := testEntryAddress(t)
	logs := &lockedBuffer{}
	a := runProxyApp(t, netip.AddrPortFrom(entryIP, 0).String(), entryIP.String(), logs)
	dialer := net.Dialer{LocalAddr: &net.TCPAddr{IP: entryIP.AsSlice()}, Timeout: 5 * time.Second}
	c, err := dialer.Dial("tcp", a.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(20 * time.Second))
	if _, err := c.Write([]byte("GET /api/v1/healthz HTTP/1.1\r\nHost: x\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	if answer, _ := io.ReadAll(c); len(answer) != 0 {
		t.Fatalf("answered without a header: %q", answer)
	}
	if !strings.Contains(logs.String(), "did not begin with a valid PROXY protocol header") || !strings.Contains(logs.String(), "send-proxy-v2") {
		t.Fatalf("no warning for the listed entry:\n%s", logs.String())
	}
}

// Loopback is never listed, so this host's own commands reach a server whose
// entries must send headers without one. A header on such a connection, or
// from any address not listed, closes it: nobody else may name a client.
func TestLoopbackNeedsNoHeaderAndMaySendNone(t *testing.T) {
	logs := &lockedBuffer{}
	a := runProxyApp(t, "127.0.0.1:0", "192.0.2.10, 198.51.100.0/24", logs)
	resp, err := http.Get("http://" + a.Addr() + "/api/v1/healthz")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("healthz over loopback = %d, want an answer (401 without a session)", resp.StatusCode)
	}
	c, err := net.Dial("tcp", a.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(20 * time.Second))
	header := proxyV2(netip.MustParseAddrPort("198.51.100.7:40000"), netip.MustParseAddrPort(a.Addr()))
	if _, err := c.Write(append(header, "GET /api/v1/healthz HTTP/1.1\r\nHost: x\r\n\r\n"...)); err != nil {
		t.Fatal(err)
	}
	if answer, _ := io.ReadAll(c); len(answer) != 0 {
		t.Fatalf("a header from loopback was served: %q", answer)
	}
	if !strings.Contains(logs.String(), "from an address not in proxy_protocol_from") {
		t.Fatalf("no warning for the unlisted header:\n%s", logs.String())
	}
}

// A list that would let anyone name a client stops the server at start,
// before it opens anything.
func TestAnUnusableEntryListStopsTheServer(t *testing.T) {
	for _, entries := range []string{"127.0.0.1", "0.0.0.0/0", "haproxy.example", "192.0.2.10,::1/128"} {
		dir := filepath.Join(t.TempDir(), "data")
		a, err := New(Config{Addr: "127.0.0.1:0", ProxyProtocolFrom: entries, DataDir: dir, DBPath: filepath.Join(dir, "gpuworks.db"),
			AdminUser: "admin", AdminPassword: "gpuworks-test-password-2026"}, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if a != nil || err == nil || !strings.Contains(err.Error(), "proxy_protocol_from") {
			t.Fatalf("New with %q = %v, %v", entries, a, err)
		}
		if _, statErr := os.Stat(dir); !os.IsNotExist(statErr) {
			t.Fatalf("New with %q created the data directory: %v", entries, statErr)
		}
	}
}
