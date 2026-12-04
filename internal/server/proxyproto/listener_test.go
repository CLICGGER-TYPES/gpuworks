package proxyproto

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"io"
	"math/big"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// Loopback cannot be listed through ParseSources; these tests list it
// directly so a real socket on this host can stand for an entry.
var loopbackListed = Sources{prefixes: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}}

type refusals struct {
	mu  sync.Mutex
	got []Refusal
}

func (r *refusals) add(x Refusal) {
	r.mu.Lock()
	r.got = append(r.got, x)
	r.mu.Unlock()
}

func (r *refusals) list() []Refusal {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Refusal(nil), r.got...)
}

// pair returns the server end, wrapped, and the client end of one
// connection through a listener with sources.
func pair(t *testing.T, sources Sources, timeout time.Duration) (*Conn, net.Conn, *refusals) {
	t.Helper()
	raw, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	seen := &refusals{}
	ln := NewListener(raw, Config{Sources: sources, Timeout: timeout, Refused: seen.add})
	client, err := net.Dial("tcp", raw.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	accepted, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = accepted.Close() })
	return accepted.(*Conn), client, seen
}

func readAll(t *testing.T, c net.Conn, n int) string {
	t.Helper()
	buf := make([]byte, n)
	if _, err := io.ReadFull(c, buf); err != nil {
		t.Fatalf("read %d bytes: %v", n, err)
	}
	return string(buf)
}

func TestAListedEntryNamesTheClientAndKeepsTheSocketsOwnAddresses(t *testing.T) {
	src, dst := netip.MustParseAddrPort("198.51.100.7:40001"), netip.MustParseAddrPort("192.0.2.1:443")
	c, client, seen := pair(t, loopbackListed, time.Second)
	if _, err := client.Write(append(encodeV2(0x21, 0x11, v2Addresses(src, dst), nil), "hello"...)); err != nil {
		t.Fatal(err)
	}
	if got := c.RemoteAddr().String(); got != src.String() {
		t.Fatalf("RemoteAddr = %s, want the header's client %s", got, src)
	}
	if !c.Relayed() || c.SocketRemoteAddr().String() != client.LocalAddr().String() {
		t.Fatalf("relayed = %t, socket peer = %s, want the entry %s", c.Relayed(), c.SocketRemoteAddr(), client.LocalAddr())
	}
	// LocalAddr stays the socket's: the header's destination decides nothing.
	if c.LocalAddr().String() != client.RemoteAddr().String() {
		t.Fatalf("LocalAddr = %s, want the socket's %s", c.LocalAddr(), client.RemoteAddr())
	}
	if got := readAll(t, c, 5); got != "hello" {
		t.Fatalf("after the header = %q", got)
	}
	if len(seen.list()) != 0 {
		t.Fatalf("refusals = %+v", seen.list())
	}
}

func TestAListedEntryRelaysWhatHAProxyWrote(t *testing.T) {
	for _, file := range []string{"haproxy-send-proxy-tcp4.bin", "haproxy-send-proxy-v2-crc32c.bin"} {
		t.Run(file, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join("testdata", file))
			if err != nil {
				t.Fatal(err)
			}
			c, client, _ := pair(t, loopbackListed, time.Second)
			// One byte at a time, as a slow entry may send it.
			go func() {
				for i := range raw {
					if _, err := client.Write(raw[i : i+1]); err != nil {
						return
					}
				}
			}()
			if !c.Relayed() || c.RemoteAddr().(*net.TCPAddr).Port == 0 {
				t.Fatalf("RemoteAddr = %s", c.RemoteAddr())
			}
			request := "GET /capture HTTP/1.1\r\nHost: capture.test\r\n\r\n"
			if got := readAll(t, c, len(request)); got != request {
				t.Fatalf("request = %q", got)
			}
		})
	}
}

func TestAHealthCheckFromAListedEntryKeepsTheSocketPeer(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "haproxy-check-send-proxy-v2.bin"))
	if err != nil {
		t.Fatal(err)
	}
	c, client, seen := pair(t, loopbackListed, time.Second)
	if _, err := client.Write(append(raw, "GET /api/v1/readyz HTTP/1.1\r\n"...)); err != nil {
		t.Fatal(err)
	}
	if c.Relayed() || c.Proxied() || c.RemoteAddr().String() != client.LocalAddr().String() {
		t.Fatalf("LOCAL: relayed = %t, proxied = %t, RemoteAddr = %s", c.Relayed(), c.Proxied(), c.RemoteAddr())
	}
	if got := readAll(t, c, 4); got != "GET " || len(seen.list()) != 0 {
		t.Fatalf("after LOCAL = %q, refusals %+v", got, seen.list())
	}
}

func assertRefused(t *testing.T, c *Conn, seen *refusals, listed bool, want error) {
	t.Helper()
	_, err := c.Read(make([]byte, 16))
	var op *net.OpError
	if !errors.Is(err, want) || !errors.As(err, &op) || op.Op != "read" {
		t.Fatalf("Read = %v, want a read error wrapping %v", err, want)
	}
	// It stays refused.
	if _, again := c.Read(make([]byte, 16)); !errors.Is(again, want) {
		t.Fatalf("second Read = %v", again)
	}
	got := seen.list()
	if len(got) != 1 || got[0].Listed != listed || !errors.Is(got[0].Err, want) {
		t.Fatalf("refusals = %+v", got)
	}
}

func TestAListedEntryThatSendsNoHeaderIsClosed(t *testing.T) {
	c, client, seen := pair(t, loopbackListed, time.Second)
	if _, err := client.Write([]byte("GET / HTTP/1.1\r\nHost: x\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	// Nothing names the client: the socket's peer stands for the record.
	if c.RemoteAddr().String() != client.LocalAddr().String() {
		t.Fatalf("RemoteAddr = %s", c.RemoteAddr())
	}
	assertRefused(t, c, seen, true, ErrMissing)
}

func TestAListedEntryThatStaysSilentIsClosedAfterTheTimeout(t *testing.T) {
	c, _, seen := pair(t, loopbackListed, 100*time.Millisecond)
	started := time.Now()
	assertRefused(t, c, seen, true, ErrMissing)
	if waited := time.Since(started); waited < 100*time.Millisecond || waited > 5*time.Second {
		t.Fatalf("refused after %s", waited)
	}
}

func TestAListedEntryWithAnInvalidHeaderIsClosed(t *testing.T) {
	c, client, seen := pair(t, loopbackListed, time.Second)
	if _, err := client.Write([]byte("PROXY TCP4 198.51.100.7 192.0.2.1 99999 1\r\n")); err != nil {
		t.Fatal(err)
	}
	_, err := c.Read(make([]byte, 1))
	if err == nil || len(seen.list()) != 1 || !seen.list()[0].Listed {
		t.Fatalf("Read = %v, refusals %+v", err, seen.list())
	}
}

func TestAConnectionClosedBeforeAByteIsNotARefusal(t *testing.T) {
	for _, sources := range []Sources{loopbackListed, {}} {
		c, client, seen := pair(t, sources, time.Second)
		_ = client.Close()
		if _, err := c.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
			t.Fatalf("Read = %v, want EOF", err)
		}
		if len(seen.list()) != 0 {
			t.Fatalf("a plain TCP check was reported: %+v", seen.list())
		}
	}
}

func TestAHeaderFromAnAddressNotListedIsClosed(t *testing.T) {
	src, dst := netip.MustParseAddrPort("127.0.0.1:1"), netip.MustParseAddrPort("127.0.0.1:2")
	for name, header := range map[string][]byte{
		"v1": []byte("PROXY TCP4 127.0.0.1 127.0.0.1 1 2\r\n"),
		"v2": encodeV2(0x21, 0x11, v2Addresses(src, dst), nil),
	} {
		t.Run(name, func(t *testing.T) {
			c, client, seen := pair(t, Sources{}, time.Second)
			// Asking who the peer is reads nothing from it.
			if c.RemoteAddr().String() != client.LocalAddr().String() || c.Relayed() {
				t.Fatalf("RemoteAddr = %s", c.RemoteAddr())
			}
			if _, err := client.Write(header); err != nil {
				t.Fatal(err)
			}
			assertRefused(t, c, seen, false, ErrNotListed)
		})
	}
}

func TestAConnectionFromAnAddressNotListedPassesThroughUnchanged(t *testing.T) {
	c, client, seen := pair(t, Sources{}, time.Second)
	go func() {
		// "P" alone could start a header; the next bytes say it does not.
		_, _ = client.Write([]byte("P"))
		time.Sleep(20 * time.Millisecond)
		_, _ = client.Write([]byte("OST / HTTP/1.1\r\n"))
	}()
	if got := readAll(t, c, len("POST / HTTP/1.1\r\n")); got != "POST / HTTP/1.1\r\n" || len(seen.list()) != 0 {
		t.Fatalf("read %q, refusals %+v", got, seen.list())
	}
}

func selfSignedTLS(t *testing.T) *tls.Config {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "proxyproto test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), DNSNames: []string{"console.test"}}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}, MinVersion: tls.VersionTLS12}
}

// TLS starts after the header: the entry passes the client's handshake
// through, and the member terminates it.
func TestTLSAfterTheHeader(t *testing.T) {
	src, dst := netip.MustParseAddrPort("[2001:db8::7]:40001"), netip.MustParseAddrPort("[2001:db8::1]:443")
	c, client, _ := pair(t, loopbackListed, time.Second)
	serverTLS := selfSignedTLS(t)
	done := make(chan error, 1)
	go func() {
		if _, err := client.Write(encodeV2(0x21, 0x21, v2Addresses(src, dst), nil)); err != nil {
			done <- err
			return
		}
		secure := tls.Client(client, &tls.Config{ServerName: "console.test", InsecureSkipVerify: true}) //nolint:gosec // a test's self-signed certificate
		if _, err := secure.Write([]byte("ping")); err != nil {
			done <- err
			return
		}
		reply := make([]byte, 4)
		_, err := io.ReadFull(secure, reply)
		if err == nil && string(reply) != "pong" {
			err = errors.New("reply " + string(reply))
		}
		done <- err
	}()
	secure := tls.Server(c, serverTLS)
	if got := readAll(t, secure, 4); got != "ping" {
		t.Fatalf("over TLS: %q", got)
	}
	if _, err := secure.Write([]byte("pong")); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if secure.RemoteAddr().String() != src.String() || secure.LocalAddr().String() != client.RemoteAddr().String() {
		t.Fatalf("TLS conn: remote %s local %s", secure.RemoteAddr(), secure.LocalAddr())
	}
}

// A PROXY command that names no client still carries the client's bytes:
// the connection is proxied, though its RemoteAddr stays the entry's.
func TestAProxyCommandThatNamesNoClientIsStillProxied(t *testing.T) {
	for name, header := range map[string][]byte{
		"v1 UNKNOWN":     []byte("PROXY UNKNOWN\r\n"),
		"v2 AF_UNSPEC":   encodeV2(0x21, 0x00, nil, nil),
		"v2 UNSPEC+TLVs": encodeV2(0x21, 0x00, nil, []byte{0x04, 0x00, 0x01, 'x'}),
	} {
		t.Run(name, func(t *testing.T) {
			c, client, seen := pair(t, loopbackListed, time.Second)
			if _, err := client.Write(append(header, "GET "...)); err != nil {
				t.Fatal(err)
			}
			if !c.Proxied() || c.Relayed() || c.RemoteAddr().String() != client.LocalAddr().String() {
				t.Fatalf("proxied = %t, relayed = %t, RemoteAddr = %s", c.Proxied(), c.Relayed(), c.RemoteAddr())
			}
			if got := readAll(t, c, 4); got != "GET " || len(seen.list()) != 0 {
				t.Fatalf("after the header = %q, refusals %+v", got, seen.list())
			}
		})
	}
	// A connection from an address not listed is never proxied.
	c, client, _ := pair(t, Sources{}, time.Second)
	if _, err := client.Write([]byte("GET ")); err != nil {
		t.Fatal(err)
	}
	if c.Proxied() {
		t.Fatal("an unlisted connection is proxied")
	}
}

// A caller's read deadline earlier than the header's own is in force while
// the header is read, and its timeout is no refusal of the entry.
func TestAnEarlierCallerDeadlineEndsTheHeaderRead(t *testing.T) {
	c, _, seen := pair(t, loopbackListed, 10*time.Second)
	if err := c.SetReadDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	_, err := c.Read(make([]byte, 1))
	var timeout net.Error
	if !errors.As(err, &timeout) || !timeout.Timeout() || time.Since(started) > 5*time.Second {
		t.Fatalf("Read = %v after %s, want the caller's deadline", err, time.Since(started))
	}
	if len(seen.list()) != 0 {
		t.Fatalf("the caller's own deadline was reported as the entry's fault: %+v", seen.list())
	}
}

// A deadline the caller sets while the header is read is the one in force
// afterwards, never replaced by an older one.
func TestADeadlineSetWhileTheHeaderIsReadStands(t *testing.T) {
	c, client, _ := pair(t, loopbackListed, 5*time.Second)
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.Proxied()
	}()
	time.Sleep(50 * time.Millisecond)
	// As net/http aborts a read: a deadline in the past.
	if err := c.SetReadDeadline(time.Unix(1, 0)); err != nil {
		t.Fatal(err)
	}
	<-done
	if _, err := client.Write([]byte("PROXY UNKNOWN\r\nGET ")); err != nil {
		t.Fatal(err)
	}
	_, err := c.Conn.Read(make([]byte, 1))
	var timeout net.Error
	if !errors.As(err, &timeout) || !timeout.Timeout() {
		t.Fatalf("after the header read the socket deadline is not the caller's: %v", err)
	}
}

// A header cut short is told apart from no header at all.
func TestAHeaderCutShortIsNotReportedAsMissing(t *testing.T) {
	c, client, seen := pair(t, loopbackListed, time.Second)
	if _, err := client.Write([]byte("PROXY TCP4 198.51.100.7")); err != nil {
		t.Fatal(err)
	}
	_ = client.(*net.TCPConn).CloseWrite()
	if _, err := c.Read(make([]byte, 1)); err == nil {
		t.Fatal("a cut-short header was accepted")
	}
	got := seen.list()
	if len(got) != 1 || errors.Is(got[0].Err, ErrMissing) || !strings.Contains(got[0].Err.Error(), "cut short") {
		t.Fatalf("refusals = %+v", got)
	}
}

// A read deadline set before the header is read is the one in force once
// it is: the header's own deadline does not replace it.
func TestADeadlineSetBeforeTheHeaderStands(t *testing.T) {
	c, client, _ := pair(t, loopbackListed, 5*time.Second)
	if err := c.SetReadDeadline(time.Now().Add(150 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Write([]byte("PROXY UNKNOWN\r\n")); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	_, err := c.Read(make([]byte, 1))
	var timeout net.Error
	if !errors.As(err, &timeout) || !timeout.Timeout() || time.Since(started) > 3*time.Second {
		t.Fatalf("Read = %v after %s, want the caller's deadline", err, time.Since(started))
	}
	if c.Relayed() {
		t.Fatal("UNKNOWN names a client")
	}
}

// Accept reads nothing: a silent peer does not hold up the next one.
func TestAcceptDoesNotWaitForAHeader(t *testing.T) {
	raw, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	ln := NewListener(raw, Config{Sources: loopbackListed})
	silent, err := net.Dial("tcp", raw.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	talker, err := net.Dial("tcp", raw.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer talker.Close()
	if _, err := talker.Write([]byte("PROXY TCP4 198.51.100.8 192.0.2.1 1 2\r\n")); err != nil {
		t.Fatal(err)
	}
	accepted := make(chan net.Conn, 2)
	go func() {
		for range 2 {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			accepted <- c
		}
	}()
	for range 2 {
		select {
		case c := <-accepted:
			defer c.Close()
			if c.(*Conn).SocketRemoteAddr().String() == talker.LocalAddr().String() && c.RemoteAddr().String() != "198.51.100.8:1" {
				t.Fatalf("talker named %s", c.RemoteAddr())
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Accept waited on a silent peer")
		}
	}
}
