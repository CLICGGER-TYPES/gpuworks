package outbound

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"sync"
	"time"
)

// Hostname CONNECT is only worth remembering for a while and for a few proxies:
// an administrator fixing the proxy's ACL should not stay on the fallback
// forever, and the table must not grow with every proxy URL ever configured.
const (
	maxHostnameProxies = 16
	hostnameProxyTTL   = 15 * time.Minute
)

// hostnameProxies is the small per-transport memory of HTTP proxies that
// refused CONNECT to an IP address. The zero value is ready to use.
type hostnameProxies struct {
	mu    sync.Mutex
	until map[string]time.Time
	now   func() time.Time // tests only; time.Now when nil
}

func (h *hostnameProxies) clock() time.Time {
	if h.now != nil {
		return h.now()
	}
	return time.Now()
}

// proxyIdentity names a proxy without its credentials.
func proxyIdentity(proxy *url.URL) string { return proxy.Scheme + "://" + proxy.Host }

func (h *hostnameProxies) needed(proxy *url.URL) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	key := proxyIdentity(proxy)
	until, ok := h.until[key]
	if ok && !h.clock().Before(until) {
		delete(h.until, key)
		return false
	}
	return ok
}

func (h *hostnameProxies) remember(proxy *url.URL) {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.clock()
	for key, until := range h.until {
		if !now.Before(until) {
			delete(h.until, key)
		}
	}
	if h.until == nil {
		h.until = make(map[string]time.Time)
	}
	key := proxyIdentity(proxy)
	if _, ok := h.until[key]; !ok && len(h.until) >= maxHostnameProxies {
		// Evict the entry closest to expiry.
		var oldest string
		var oldestUntil time.Time
		for k, u := range h.until {
			if oldest == "" || u.Before(oldestUntil) {
				oldest, oldestUntil = k, u
			}
		}
		delete(h.until, oldest)
	}
	h.until[key] = now.Add(hostnameProxyTTL)
}

func (h *hostnameProxies) forget(proxy *url.URL) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.until, proxyIdentity(proxy))
}

// hostnameFallbackStatus reports whether a refused CONNECT to an IP looks like
// an ACL decision (domain allow-list proxies answer 403, some 400/404/451)
// rather than an authentication failure (407), throttling or a proxy fault.
func hostnameFallbackStatus(status int) bool {
	switch status {
	case http.StatusProxyAuthRequired, http.StatusRequestTimeout, http.StatusTooManyRequests:
		return false
	}
	return status >= 400 && status < 500
}

// dialHTTPProxy opens a CONNECT tunnel to the checked target.
//
// The first attempt is always CONNECT <ip>:<port> with an address from the
// validated DNS answer, so the proxy cannot rebind the target. Many corporate
// and cloud egress proxies allow-list by domain and refuse CONNECT to a raw IP;
// when the proxy answers such a request with a client error (not 407, not a
// network failure) the dial is retried once as CONNECT <hostname>:<port> and
// the proxy is remembered, so later dials go straight to the hostname.
//
// Trade-off: on the hostname path the proxy resolves the name itself, so DNS
// rebinding protection rests on the proxy the administrator configured as the
// egress point. The fallback is only taken for a hostname the server already
// resolved with every answer passing the target check (checkedPinnedTarget
// supplies only validated targets), so it is never a way to reach something
// the check rejected; an IP-literal URL never falls back. TLS to the origin is
// performed by the transport over the returned conn with the original request
// host as the server name, so the certificate is verified against the
// hostname on either path.
func (t *SafeTransport) dialHTTPProxy(ctx context.Context, proxy *url.URL, target pinnedTarget, tlsConfig *tls.Config) (net.Conn, error) {
	_, literalErr := netip.ParseAddr(target.host)
	tryName := literalErr != nil // a hostname, not an IP literal
	hostTarget := net.JoinHostPort(target.host, target.port)
	var refused proxyRefusal
	if tryName && t.proxyNames.needed(proxy) {
		conn, err := dialProxyTunnel(ctx, proxy, hostTarget, tlsConfig)
		if err == nil {
			return conn, nil
		}
		if !errors.As(err, &refused) || !hostnameFallbackStatus(refused.status) {
			return nil, requestFailure{err}
		}
		// The proxy's rules changed, or do not cover this name: the checked
		// addresses are still worth trying.
		t.proxyNames.forget(proxy)
		tryName = false
	}
	var last error
	for _, ip := range target.addresses {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		conn, err := dialProxyTunnel(ctx, proxy, net.JoinHostPort(ip.Unmap().String(), target.port), tlsConfig)
		if err == nil {
			return conn, nil
		}
		last = err
		if tryName && errors.As(err, &refused) && hostnameFallbackStatus(refused.status) {
			// Once per dial; a refused name leaves the remaining addresses.
			tryName = false
			conn, err := dialProxyTunnel(ctx, proxy, hostTarget, tlsConfig)
			if err == nil {
				t.proxyNames.remember(proxy)
				return conn, nil
			}
			last = err
		}
	}
	return nil, requestFailure{last}
}
