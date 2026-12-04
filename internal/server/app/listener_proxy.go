package app

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/proxyproto"
)

// A TCP-mode entry (HAProxy "mode tcp" with send-proxy-v2, a cloud network
// load balancer) passes the client's bytes through and says who the client
// is in a PROXY protocol header ahead of them. Every public socket reads that
// header below TLS and HTTP: a connection from an address in
// proxy_protocol_from must begin with one, and a connection from anywhere
// else must not (ADR 0117). Loopback cannot be listed, so this host's own
// commands keep reaching the server over loopback without one.

// proxyRefusalLogInterval spaces the warnings about connections closed for
// their header, one kind at a time: a peer that keeps trying cannot flood
// the log, and one kind cannot hide the other.
const proxyRefusalLogInterval = 10 * time.Second

// listenPublic binds the configured addresses with the PROXY protocol rule.
func (a *App) listenPublic() ([]*trackingListener, error) {
	entries, err := a.cfg.proxyEntries()
	if err != nil {
		return nil, err
	}
	return listenAll(a.cfg.bindings(), entries, a.log)
}

// proxyEntries are the configured TCP entries. A list that cannot be used
// stops the server rather than leaving clients unnamed or nameable by anyone.
func (c Config) proxyEntries() (proxyproto.Sources, error) {
	entries, err := proxyproto.ParseSources(strings.Split(c.ProxyProtocolFrom, ","))
	if err != nil {
		return proxyproto.Sources{}, fmt.Errorf("proxy_protocol_from: %w", err)
	}
	return entries, nil
}

// proxyListener wraps one bound socket.
func proxyListener(raw net.Listener, entries proxyproto.Sources, refusals *proxyRefusalLog) net.Listener {
	return proxyproto.NewListener(raw, proxyproto.Config{Sources: entries, Refused: refusals.refused})
}

// proxyRefusalLog writes the warnings about connections closed for their
// header.
type proxyRefusalLog struct {
	log  *slog.Logger
	mu   sync.Mutex
	last map[bool]time.Time
	held map[bool]int
}

func newProxyRefusalLog(log *slog.Logger) *proxyRefusalLog {
	if log == nil {
		log = slog.Default()
	}
	return &proxyRefusalLog{log: log, last: map[bool]time.Time{}, held: map[bool]int{}}
}

func (l *proxyRefusalLog) refused(r proxyproto.Refusal) {
	now := time.Now()
	l.mu.Lock()
	if now.Sub(l.last[r.Listed]) < proxyRefusalLogInterval {
		l.held[r.Listed]++
		l.mu.Unlock()
		return
	}
	held := l.held[r.Listed]
	l.last[r.Listed], l.held[r.Listed] = now, 0
	l.mu.Unlock()
	message := "closed a connection from an address in proxy_protocol_from that did not begin with a valid PROXY protocol header"
	fix := "make the entry send the header (HAProxy: send-proxy-v2 and check-send-proxy on its server line), or remove its address from proxy_protocol_from"
	if !r.Listed {
		message = "closed a connection that began with a PROXY protocol header from an address not in proxy_protocol_from"
		fix = "list the address the entry connects from in proxy_protocol_from, or stop it sending the header"
	}
	attrs := []any{"peer", r.Peer.String(), "err", r.Err, "fix", fix}
	if held > 0 {
		attrs = append(attrs, "not_logged_since_last", held)
	}
	l.log.Warn(message, attrs...)
}

type proxyConnKey struct{}

// withProxyConn keeps the connection a request arrives on, so the request
// can tell whether a header named its client (withArrival).
func withProxyConn(ctx context.Context, c net.Conn) context.Context {
	if pc, ok := c.(*proxyproto.Conn); ok {
		return context.WithValue(ctx, proxyConnKey{}, pc)
	}
	return ctx
}

// withArrival marks a request whose connection a listed entry relayed for a
// client: its RemoteAddr is the client the header named, or the entry when
// the header named none (v2 AF_UNSPEC, v1 UNKNOWN), and the entry is the
// socket's peer. Either way the request is no direct peer's: neither
// trusted_proxies nor same-host trust applies to it. Only a LOCAL command,
// the entry's own connection, is left unmarked.
func withArrival(r *http.Request) *http.Request {
	pc, _ := r.Context().Value(proxyConnKey{}).(*proxyproto.Conn)
	if pc == nil || !pc.Proxied() {
		return r
	}
	return r.WithContext(auth.WithRelayedPeer(r.Context(), pc.SocketRemoteAddr().String()))
}
