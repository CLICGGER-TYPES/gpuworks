package app

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/expose"
	"gpuworks.ai/gpuworks/internal/server/proxy"
	"gpuworks.ai/gpuworks/internal/server/proxyproto"
	"gpuworks.ai/gpuworks/internal/server/serverconfig"
)

// trackingListener remembers accepted connections so shutdown can force-close
// them. WebSocket connections are hijacked, and neither http.Server.Shutdown
// nor Close closes hijacked connections — without this an agent's socket would
// survive a server stop, and in-process tests could never exercise the
// offline → reconnect path.
type trackingListener struct {
	net.Listener
	// functions are what this socket answers (serverconfig.Function*).
	functions []string
	mu        sync.Mutex
	conns     map[net.Conn]struct{}
}

func newTrackingListener(inner net.Listener, functions []string) *trackingListener {
	return &trackingListener{Listener: inner, functions: functions, conns: map[net.Conn]struct{}{}}
}

// listenAll opens every binding, or none: a server that could bind only some
// of its addresses would serve a subset of its functions without saying so.
// Each socket reads PROXY protocol headers by entries (listener_proxy.go).
func listenAll(bindings []serverconfig.Binding, entries proxyproto.Sources, log *slog.Logger) ([]*trackingListener, error) {
	var lns []*trackingListener
	refusals := newProxyRefusalLog(log)
	for _, b := range bindings {
		raw, err := net.Listen("tcp", b.Addr)
		if err != nil {
			closeAll(lns)
			return nil, fmt.Errorf("listen on %s: %w", b.Addr, err)
		}
		lns = append(lns, newTrackingListener(proxyListener(raw, entries, refusals), b.Functions))
	}
	return lns, nil
}

func closeAll(lns []*trackingListener) {
	for _, ln := range lns {
		ln.closeConns()
		_ = ln.Close()
	}
}

func closeConns(lns []*trackingListener) {
	for _, ln := range lns {
		ln.closeConns()
	}
}

// exposeOrigin is the local address a public tunnel forwards to. Loopback
// serves every function, so it is preferred over the first address.
func exposeOrigin(lns []*trackingListener) string {
	for _, ln := range lns {
		if tcp, ok := ln.Addr().(*net.TCPAddr); ok && serverconfig.ServesEverything(tcp.IP) {
			return ln.Addr().String()
		}
	}
	return lns[0].Addr().String()
}

type listenerFunctionsKey struct{}

// connFunctions tags each connection with the functions of the socket that
// accepted it; servedHere reads the tag. It runs on the accepting goroutine,
// so it reads nothing from the connection: what the socket's own local
// address says, never what a PROXY protocol header may say.
func connFunctions(ctx context.Context, c net.Conn) context.Context {
	if secure, ok := c.(*tls.Conn); ok {
		c = secure.NetConn()
	}
	if tc, ok := c.(*trackedConn); ok {
		fns := tc.l.functions
		if tcp, ok := c.LocalAddr().(*net.TCPAddr); ok && serverconfig.ServesEverything(tcp.IP) {
			// A wildcard socket also accepts loopback, which serves everything.
			fns = serverconfig.Functions
		}
		return context.WithValue(withProxyConn(ctx, tc.Conn), listenerFunctionsKey{}, fns)
	}
	return ctx
}

// servedHere classifies r by its path and reports whether the socket that
// accepted it serves that function. A request without a socket's tag, such as
// one another member forwarded, was classified where it arrived.
func servedHere(r *http.Request) (fn string, served bool) {
	fns, ok := r.Context().Value(listenerFunctionsKey{}).([]string)
	fn = serverconfig.FunctionOf(r.URL.Path)
	return fn, !ok || fn == "" || slices.Contains(fns, fn)
}

// listenerEntry is the outermost handler of a public listener: what the
// address serves is decided once, on the member that accepted the
// connection, before anything else. A path the address does not serve goes
// to refuse and never reaches next, which may forward the request to the
// leader, relay an agent's connection, or answer it as business, open or
// closed. The leader cannot decide it: a forwarded request no longer carries
// the address it arrived on.
func listenerEntry(refuse, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = withArrival(r)
		if _, served := servedHere(r); !served {
			refuse.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// businessChain is what every public answer passes through: the security
// headers and the access log around next.
func businessChain(proxies *auth.ProxyTrust, log *slog.Logger, dataDir string, next http.Handler) http.Handler {
	return api.WithSecurityHeaders(proxies, serverAccessLog(log, dataDir, proxies, next))
}

// notServedAnswer answers a path the address does not serve through the
// same chain as any business answer.
func notServedAnswer(proxies *auth.ProxyTrust, log *slog.Logger, dataDir string) http.Handler {
	return businessChain(proxies, log, dataDir, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fn, _ := servedHere(r)
		notServedHere(w, r, fn)
	}))
}

// publicProxyTrust is whom a server's public listeners trust to say who the
// client is: the listed proxies, and the public entry point's connector on
// this host while `gpuworks expose` has it enabled (ADR 0049).
func publicProxyTrust(cfg Config) (*auth.ProxyTrust, []string) {
	return auth.NewProxyTrust(cfg.TrustedProxies, expose.NewStore(cfg.DataDir).WatchEnabled().Enabled)
}

// publicHandler composes a business App's public handler: the member layer
// in front of the business chain, and the listener-function check in front
// of both. A generation of a closed member is installed behind that member's
// gate, whose listenerEntry has already decided, so it gets no second check.
func publicHandler(chain http.Handler, member func(http.Handler) http.Handler, refuse http.Handler, generation bool) http.Handler {
	if generation {
		return member(chain)
	}
	return listenerEntry(refuse, member(chain))
}

// notServedHere answers 404 for a path whose function this socket does not
// serve, in the shape its function answers errors with: the gateway's for
// /v1, the management API's for /api/, plain text for downloads and pages.
func notServedHere(w http.ResponseWriter, r *http.Request, fn string) {
	switch {
	case fn == serverconfig.FunctionGateway:
		proxy.WriteRouteNotFound(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/"):
		api.WriteError(w, http.StatusNotFound, fmt.Errorf("%s is not served on this address", r.URL.Path))
	default:
		http.NotFound(w, r)
	}
}

func (l *trackingListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	l.mu.Lock()
	l.conns[c] = struct{}{}
	l.mu.Unlock()
	return &trackedConn{Conn: c, l: l}, nil
}

func (l *trackingListener) closeConns() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for c := range l.conns {
		_ = c.Close()
	}
	l.conns = map[net.Conn]struct{}{}
}

func (l *trackingListener) forget(c net.Conn) {
	l.mu.Lock()
	delete(l.conns, c)
	l.mu.Unlock()
}

// trackedConn drops itself from the tracking set on Close so a long-running
// server does not accumulate an entry per connection ever accepted.
type trackedConn struct {
	net.Conn
	l    *trackingListener
	once sync.Once
}

func (c *trackedConn) Close() error {
	c.once.Do(func() { c.l.forget(c.Conn) })
	return c.Conn.Close()
}

// requestRestart stops Run shortly after the current response is written, so
// the service manager starts the process again with the saved configuration.
func (a *App) requestRestart() {
	stop := a.lifetime.stopper()
	if stop == nil {
		return
	}
	a.log.Warn("restarting on request from the console")
	time.AfterFunc(500*time.Millisecond, stop)
}

// Addr returns the address currently bound by the server. Before Run it
// returns the configured address; after Run starts it returns the concrete
// address (including the allocated port for "127.0.0.1:0").
func (a *App) Addr() string {
	a.lnMu.RLock()
	defer a.lnMu.RUnlock()
	if len(a.lns) > 0 {
		return a.lns[0].Addr().String()
	}
	return a.cfg.bindings()[0].Addr
}

// SetAddr changes the configured listener address while the app is stopped.
// It is primarily useful to restart an ephemeral test server on the same port
// so an already-running agent can exercise reconnect and adoption.
func (a *App) SetAddr(addr string) error {
	a.lifetime.mu.Lock()
	defer a.lifetime.mu.Unlock()
	if a.lifetime.closed != nil {
		return ErrClosed
	}
	if a.lifetime.run != nil {
		return errors.New("server app is running")
	}
	a.lnMu.Lock()
	defer a.lnMu.Unlock()
	if a.lns != nil {
		return errors.New("server app is running")
	}
	if !a.cfg.Listen.Empty() {
		return errors.New("server app binds its listen configuration, not a single address")
	}
	a.cfg.Addr = addr
	return nil
}
