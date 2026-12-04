package app

import (
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"net/netip"
	"os"
	"sync"
	"testing"
)

// The PROXY protocol tests need a listed entry, and loopback cannot be
// listed. testEntryAddress is a non-loopback IPv4 address of this host that a
// test can bind and dial from: a connection from it to itself arrives with
// it as the peer, as HAProxy's connections arrive from its address.
func testEntryAddress(t *testing.T) netip.Addr {
	t.Helper()
	ifaces, err := net.Interfaces()
	if err == nil {
		for _, iface := range ifaces {
			if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
				continue
			}
			addrs, _ := iface.Addrs()
			for _, a := range addrs {
				prefix, err := netip.ParsePrefix(a.String())
				if err != nil {
					continue
				}
				ip := prefix.Addr()
				if !ip.Is4() || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
					continue
				}
				if ln, err := net.Listen("tcp", netip.AddrPortFrom(ip, 0).String()); err == nil {
					_ = ln.Close()
					return ip
				}
			}
		}
	}
	if os.Getenv("GPUWORKS_TEST_STRICT") == "1" {
		t.Fatalf("no non-loopback IPv4 address to stand for a TCP entry (%v)", err)
	}
	t.Skipf("no non-loopback IPv4 address to stand for a TCP entry (%v)", err)
	return netip.Addr{}
}

// proxyV2 is a version 2 PROXY command for TCP over IPv4, laid out as the
// specification gives it (and as the captures in internal/server/proxyproto
// show HAProxy writing it).
func proxyV2(client, server netip.AddrPort) []byte {
	out := []byte("\r\n\r\n\x00\r\nQUIT\n\x21\x11\x00\x0c")
	c, s := client.Addr().As4(), server.Addr().As4()
	out = append(append(out, c[:]...), s[:]...)
	out = binary.BigEndian.AppendUint16(out, client.Port())
	return binary.BigEndian.AppendUint16(out, server.Port())
}

// tcpEntry is a TCP-mode entry for tests: it passes each connection through
// to target from its own address and, like HAProxy with send-proxy-v2, puts
// a header first. The header names the client the test chose last, with
// the real client's port.
type tcpEntry struct {
	ln     net.Listener
	target string
	from   netip.Addr
	mu     sync.Mutex
	client netip.Addr
	open   map[net.Conn]struct{}
}

func startTCPEntry(t *testing.T, target string, from netip.Addr) *tcpEntry {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	e := &tcpEntry{ln: ln, target: target, from: from, open: map[net.Conn]struct{}{}}
	var conns sync.WaitGroup
	t.Cleanup(func() {
		_ = ln.Close()
		e.mu.Lock()
		for c := range e.open {
			_ = c.Close()
		}
		e.mu.Unlock()
		conns.Wait()
	})
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			conns.Go(func() { e.relay(c) })
		}
	}()
	return e
}

// names sets the client the next connections' headers name; "" sends a
// PROXY command that names none (AF_UNSPEC), as HAProxy does for a client
// on a UNIX socket.
func (e *tcpEntry) names(client string) {
	e.mu.Lock()
	e.client = netip.Addr{}
	if client != "" {
		e.client = netip.MustParseAddr(client)
	}
	e.mu.Unlock()
}

func (e *tcpEntry) url() string { return "http://" + e.ln.Addr().String() }

func (e *tcpEntry) relay(c net.Conn) {
	dialer := net.Dialer{LocalAddr: &net.TCPAddr{IP: e.from.AsSlice()}}
	up, err := dialer.Dial("tcp", e.target)
	if err != nil {
		_ = c.Close()
		return
	}
	e.mu.Lock()
	client := e.client
	e.open[c], e.open[up] = struct{}{}, struct{}{}
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		delete(e.open, c)
		delete(e.open, up)
		e.mu.Unlock()
		_ = c.Close()
		_ = up.Close()
	}()
	header := []byte("\r\n\r\n\x00\r\nQUIT\n\x21\x00\x00\x00")
	if client.IsValid() {
		header = proxyV2(netip.AddrPortFrom(client, uint16(c.RemoteAddr().(*net.TCPAddr).Port)), netip.MustParseAddrPort(e.target))
	}
	if _, err := up.Write(header); err != nil {
		return
	}
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(up, c); _ = up.(*net.TCPConn).CloseWrite(); done <- struct{}{} }()
	go func() { _, _ = io.Copy(c, up); _ = c.(*net.TCPConn).CloseWrite(); done <- struct{}{} }()
	<-done
	<-done
}

// lockedBuffer collects a server's log from its many goroutines.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
