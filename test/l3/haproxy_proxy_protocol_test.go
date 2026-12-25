//go:build docker

package l3

import (
	"context"
	_ "embed"
	"encoding/csv"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	agentconn "gpuworks.ai/gpuworks/internal/agent/conn"
	"gpuworks.ai/gpuworks/internal/agent/gpu"
	serverapp "gpuworks.ai/gpuworks/internal/server/app"
	"gpuworks.ai/gpuworks/internal/server/serverconfig"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// GitLab seeds the same digest into the job's Docker daemon. The bytes
// HAProxy writes are what the case checks the server against.
//
//go:embed testdata/haproxy.image
var haproxyImage string

// A real HAProxy in TCP mode with send-proxy-v2 in front of a server that
// lists it in proxy_protocol_from (ADR 0117): the server names every client
// by the header, HAProxy's health check (a LOCAL header) keeps the member up,
// and when only one end is switched on the check fails and requests are
// refused instead of being served under the wrong client.
//
// HAProxy runs on the host network, so it connects to the server from this
// host's own non-loopback address, which is listed. The clients dial
// HAProxy from different loopback addresses, which HAProxy writes into the
// header as theirs.
func TestHAProxySendProxyV2NamesTheClients(t *testing.T) {
	image := requireHAProxy(t)
	entryIP := hostEntryIP(t)
	logs := &l3LockedBuffer{}
	listed := startProxyServer(t, entryIP, entryIP, logs)
	unlisted := startProxyServer(t, entryIP, "", io.Discard)

	fe, feNoSend, feUnlisted, stats := freeLoopbackPort(t), freeLoopbackPort(t), freeLoopbackPort(t), freeLoopbackPort(t)
	cfg := fmt.Sprintf(`global
    log stdout format raw local0
defaults
    log global
    timeout connect 2s
    timeout client 30s
    timeout server 30s
frontend stats
    mode http
    bind 127.0.0.1:%d
    stats enable
    stats uri /stats
frontend members
    mode tcp
    bind 127.0.0.1:%d
    default_backend members
frontend members_without_header
    mode tcp
    bind 127.0.0.1:%d
    default_backend members_without_header
frontend member_not_listing
    mode tcp
    bind 127.0.0.1:%d
    default_backend member_not_listing
backend members
    mode tcp
    option httpchk GET /healthz
    http-check expect status 200
    server listed %s check send-proxy-v2 check-send-proxy inter 500ms fall 1 rise 1
backend members_without_header
    mode tcp
    option httpchk GET /healthz
    http-check expect status 200
    server listed %s check inter 500ms fall 1 rise 1
backend member_not_listing
    mode tcp
    option httpchk GET /healthz
    http-check expect status 200
    server unlisted %s check send-proxy-v2 check-send-proxy inter 500ms fall 1 rise 1
`, stats, fe, feNoSend, feUnlisted, listed.addr, listed.addr, unlisted.addr)
	startHAProxy(t, image, cfg)

	// Only the backend with both ends switched on is up.
	waitHAProxyStates(t, stats, map[string]string{"members/listed": "UP", "members_without_header/listed": "DOWN", "member_not_listing/unlisted": "DOWN"})

	// The login throttle keeps one client's failures to that client.
	first, second := clientFrom("127.0.0.2"), clientFrom("127.0.0.3")
	base := fmt.Sprintf("http://127.0.0.1:%d", fe)
	throttled := false
	for i := range 20 {
		status := postLogin(t, first, base, fmt.Sprintf("nobody-%d", i), "wrong")
		if status == http.StatusTooManyRequests {
			throttled = true
			break
		}
		if status != http.StatusUnauthorized {
			t.Fatalf("failed login %d through HAProxy = %d", i, status)
		}
	}
	if !throttled {
		t.Fatal("a client that kept failing through HAProxy was never throttled")
	}
	if status := postLogin(t, second, base, "admin", l3ProxyPassword); status != http.StatusOK {
		t.Fatalf("another client's login through the same HAProxy = %d: one budget was shared", status)
	}
	if line := lastLoginLine(logs.String()); !strings.Contains(line, "client_addr=127.0.0.3") || !strings.Contains(line, "peer_addr="+entryIP) {
		t.Fatalf("the access log does not name the client and HAProxy:\n%s", line)
	}

	// An agent's session through HAProxy is recorded at the agent's address
	// (it dials from 127.0.0.1), not HAProxy's.
	node, token, err := listed.app.Store().CreateNodePending("behind-haproxy")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	agentDone := make(chan struct{})
	go func() {
		defer close(agentDone)
		_ = agentconn.New(agentconn.Credentials{ServerURL: base, NodeToken: token}, nil, nil, gpu.NoAccelerator{}, slog.New(slog.NewTextHandler(io.Discard, nil))).Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-agentDone
	})
	deadline := time.Now().Add(60 * time.Second)
	for {
		got, err := listed.app.Store().NodeByUUID(node.UUID)
		if err == nil && got.State == store.NodeStateOnline {
			if host, _, _ := net.SplitHostPort(got.LastRemoteAddr); host != "127.0.0.1" {
				t.Fatalf("last_remote_addr = %q, want the agent's own address, not HAProxy's %s", got.LastRemoteAddr, entryIP)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the agent behind HAProxy never came online: %+v %v", got, err)
		}
		time.Sleep(100 * time.Millisecond)
	}

	// With only one end switched on, nothing is served.
	for name, port := range map[string]int{"HAProxy sends no header": feNoSend, "the server does not list HAProxy": feUnlisted} {
		resp, err := clientFrom("127.0.0.2").Get(fmt.Sprintf("http://127.0.0.1:%d/healthz", port))
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				t.Fatalf("%s: served %d", name, resp.StatusCode)
			}
		}
	}
	if !strings.Contains(logs.String(), "did not begin with a valid PROXY protocol header") {
		t.Fatalf("the listed server did not warn about HAProxy's connections without a header:\n%s", logs.String())
	}
}

const l3ProxyPassword = "gpuworks-test-password-2026"

type proxyServer struct {
	app  *serverapp.App
	addr string
}

func startProxyServer(t *testing.T, ip, entries string, logs io.Writer) proxyServer {
	t.Helper()
	port := freePortOn(t, ip)
	addr := net.JoinHostPort(ip, fmt.Sprint(port))
	dir := t.TempDir()
	a, err := serverapp.New(serverapp.Config{Listen: serverconfig.Listen{Console: []string{addr}}, ProxyProtocolFrom: entries,
		DataDir: dir, DBPath: filepath.Join(dir, "gpuworks.db"), AdminUser: "admin", AdminPassword: l3ProxyPassword},
		slog.New(slog.NewTextHandler(logs, nil)))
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
				t.Errorf("server Run: %v", err)
			}
		case <-time.After(60 * time.Second):
			t.Error("server did not stop")
		}
		_ = a.Close()
	})
	// The server also listens on loopback, without a header.
	deadline := time.Now().Add(60 * time.Second)
	for {
		resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/healthz", port))
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return proxyServer{app: a, addr: addr}
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("server on %s never answered /healthz over loopback: %v", addr, err)
		}
		select {
		case err := <-done:
			t.Fatalf("server Run: %v", err)
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func requireHAProxy(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("docker"); err != nil {
		skipDocker(t, err)
	}
	if err := exec.Command("docker", "info").Run(); err != nil {
		skipDocker(t, fmt.Errorf("docker daemon unavailable: %w", err))
	}
	image, cached := resolveHAProxyImage(os.Getenv("GPUWORKS_L3_HAPROXY_REPOSITORY"), func(ref string) bool {
		return exec.Command("docker", "image", "inspect", ref).Run() == nil
	})
	if cached {
		return image
	}
	if out, err := exec.Command("docker", "pull", image).CombinedOutput(); err != nil {
		if os.Getenv("GPUWORKS_TEST_STRICT") == "1" {
			t.Fatalf("pull %s: %v: %s", image, err, out)
		}
		t.Skipf("pull %s: %v: %s", image, err, out)
	}
	return image
}

func resolveHAProxyImage(repository string, present func(string) bool) (string, bool) {
	image := strings.TrimSpace(haproxyImage)
	_, digest, _ := strings.Cut(image, "@")
	if repository != "" {
		image = repository + "@" + digest
	}
	// Docker 29 save/load can keep the pinned index as the image ID
	// while dropping the repository name. Run the exact hit.
	for _, ref := range []string{image, digest} {
		if present(ref) {
			return ref, true
		}
	}
	return image, false
}

func TestResolveHAProxyImage(t *testing.T) {
	pinned := strings.TrimSpace(haproxyImage)
	_, digest, _ := strings.Cut(pinned, "@")
	if !strings.HasPrefix(digest, "sha256:") || len(digest) != len("sha256:")+64 {
		t.Fatalf("HAProxy fixture must pin a SHA-256 digest, got %q", pinned)
	}
	const mirror = "mirror.example/library/haproxy"
	for _, tc := range []struct {
		name, repo, local, want string
		cached                  bool
	}{
		{"default", "", pinned, pinned, true},
		{"cold mirror", mirror, "", mirror + "@" + digest, false},
		{"loaded without a name", mirror, digest, digest, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, hit := resolveHAProxyImage(tc.repo, func(ref string) bool { return ref == tc.local })
			if got != tc.want || hit != tc.cached {
				t.Fatalf("resolved (%q, %t), want (%q, %t)", got, hit, tc.want, tc.cached)
			}
		})
	}
}

// hostEntryIP is a non-loopback IPv4 address of this host: HAProxy on the
// host network connects from it to a server bound on it.
func hostEntryIP(t *testing.T) string {
	t.Helper()
	conn, err := net.Dial("udp", "192.0.2.1:9")
	if err == nil {
		ip := conn.LocalAddr().(*net.UDPAddr).IP
		_ = conn.Close()
		if ip.To4() != nil && !ip.IsLoopback() {
			return ip.String()
		}
	}
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && !n.IP.IsLoopback() && !n.IP.IsLinkLocalUnicast() {
			return n.IP.String()
		}
	}
	if os.Getenv("GPUWORKS_TEST_STRICT") == "1" {
		t.Fatal("no non-loopback IPv4 address for HAProxy to connect from")
	}
	t.Skip("no non-loopback IPv4 address for HAProxy to connect from")
	return ""
}

func freePortOn(t *testing.T, ip string) int {
	t.Helper()
	ln, err := net.Listen("tcp", net.JoinHostPort(ip, "0"))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port
	// The server binds loopback on the same port as well.
	lo, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return freePortOn(t, ip)
	}
	_ = lo.Close()
	return port
}

func freeLoopbackPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

func startHAProxy(t *testing.T, image, cfg string) {
	t.Helper()
	dir := t.TempDir()
	// HAProxy runs as its own user in the container and reads the file.
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "haproxy.cfg")
	if err := os.WriteFile(path, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("gpuworks-l3-haproxy-%d", time.Now().UnixNano())
	out, err := exec.Command("docker", "run", "-d", "--rm", "--pull=never", "--name", name, "--network", "host",
		"-v", path+":/usr/local/etc/haproxy/haproxy.cfg:ro", image).CombinedOutput()
	if err != nil {
		t.Fatalf("docker run haproxy: %v: %s", err, out)
	}
	t.Cleanup(func() {
		if t.Failed() {
			logs, _ := exec.Command("docker", "logs", name).CombinedOutput()
			t.Logf("haproxy log:\n%s", logs)
		}
		_ = exec.Command("docker", "rm", "-f", name).Run()
	})
}

// waitHAProxyStates waits until HAProxy's own health checks put each
// backend/server in the state given.
func waitHAProxyStates(t *testing.T, stats int, want map[string]string) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	var got map[string]string
	for time.Now().Before(deadline) {
		got = haproxyStates(stats)
		done := true
		for k, v := range want {
			if !strings.HasPrefix(got[k], v) {
				done = false
			}
		}
		if done {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("HAProxy states = %v, want %v", got, want)
}

func haproxyStates(stats int) map[string]string {
	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/stats;csv", stats))
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	rows, err := csv.NewReader(resp.Body).ReadAll()
	if err != nil || len(rows) == 0 {
		return nil
	}
	status := -1
	for i, h := range rows[0] {
		if h == "status" {
			status = i
		}
	}
	out := map[string]string{}
	for _, r := range rows[1:] {
		if status >= 0 && len(r) > status {
			out[r[0]+"/"+r[1]] = r[status]
		}
	}
	return out
}

func clientFrom(ip string) *http.Client {
	dialer := &net.Dialer{LocalAddr: &net.TCPAddr{IP: net.ParseIP(ip)}, Timeout: 5 * time.Second}
	return &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{DialContext: dialer.DialContext, DisableKeepAlives: true}}
}

func postLogin(t *testing.T, client *http.Client, base, username, password string) int {
	t.Helper()
	resp, err := client.Post(base+"/api/v1/auth/login", "application/json",
		strings.NewReader(`{"username":"`+username+`","password":"`+password+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode
}

func lastLoginLine(logs string) string {
	var line string
	for _, l := range strings.Split(logs, "\n") {
		if strings.Contains(l, `msg="http request"`) && strings.Contains(l, "path=/api/v1/auth/login") && strings.Contains(l, "status=200") {
			line = l
		}
	}
	return line
}

type l3LockedBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *l3LockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *l3LockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
