package auth

import (
	"net"
	"net/http"
	"strconv"
	"strings"
)

// ProxyTrust decides whose X-Forwarded-* headers the server believes: the
// proxies the operator listed, and, while sameHost says so, any connection
// made from this host. One value serves both the console's origin checks and
// the agent hub's source addresses, so the two never disagree about a proxy.
//
// sameHost is how the public entry point is trusted (ADR 0049): its connector
// always runs on the server's own host and forwards the browser's https
// origin, whichever local address it was pointed at.
type ProxyTrust struct {
	nets     []*net.IPNet
	sameHost func() bool
}

// NewProxyTrust parses comma-separated IPs and CIDRs and returns the entries it
// could not parse. sameHost may be nil: only the listed proxies are trusted.
func NewProxyTrust(list string, sameHost func() bool) (*ProxyTrust, []string) {
	p := &ProxyTrust{sameHost: sameHost}
	var invalid []string
	for _, raw := range strings.Split(list, ",") {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if ip := net.ParseIP(raw); ip != nil {
			bits := 128
			if v4 := ip.To4(); v4 != nil {
				ip, bits = v4, 32
			}
			p.nets = append(p.nets, &net.IPNet{IP: ip, Mask: net.CIDRMask(bits, bits)})
			continue
		}
		_, network, err := net.ParseCIDR(raw)
		if err != nil {
			invalid = append(invalid, raw)
			continue
		}
		p.nets = append(p.nets, network)
	}
	return p, invalid
}

// Peer reports whether the peer that sent r may supply forwarded headers. A
// nil ProxyTrust trusts nobody. Nobody is trusted for a request that did not
// come from a direct peer: one a TCP entry relayed (the address its header
// names is no socket, so trusted_proxies cannot apply to it, a loopback one
// least of all), or one another member forwarded (that member already
// decided).
func (p *ProxyTrust) Peer(r *http.Request) bool {
	if p == nil {
		return false
	}
	if _, ok := arrivalOf(r); ok {
		return false
	}
	ip := hostIP(r.RemoteAddr)
	if ip == nil {
		return false
	}
	if p.contains(ip) {
		return true
	}
	return p.sameHost != nil && fromThisHost(r, ip) && p.sameHost()
}

// Listed reports whether addr, an IP or host:port, is one of the listed
// proxies. A forwarded chain skips these hops to find the client.
func (p *ProxyTrust) Listed(addr string) bool {
	if p == nil {
		return false
	}
	ip := hostIP(addr)
	return ip != nil && p.contains(ip)
}

// ClientAddr is the address of the client that sent r, the one address the
// server names a request's sender by (the login throttle and the access
// log). A forwarded chain is believed only from a peer that may
// supply forwarded headers, and is walked from the nearest hop, skipping
// listed proxies: taking the first X-Forwarded-For value would trust a
// prefix an attacker wrote and the trusted edge merely appended to. A hop
// that is not an address ends the walk. "unknown" when even the peer is not
// an address. A nil ProxyTrust answers the socket peer. For a request another
// member forwarded it is the client that member resolved.
func (p *ProxyTrust) ClientAddr(r *http.Request) string {
	if a, ok := arrivalOf(r); ok && a.forwarded {
		if ip := hostIP(a.client); ip != nil {
			return ip.String()
		}
	}
	peer := r.RemoteAddr
	if host, _, err := net.SplitHostPort(peer); err == nil {
		peer = host
	}
	if p.Peer(r) {
		hops := strings.Split(r.Header.Get("X-Forwarded-For"), ",")
		for i := len(hops) - 1; i >= 0; i-- {
			ip := net.ParseIP(strings.TrimSpace(hops[i]))
			if ip == nil {
				break
			}
			peer = ip.String()
			if !p.Listed(peer) {
				break
			}
		}
	}
	if ip := net.ParseIP(peer); ip != nil {
		return ip.String()
	}
	return "unknown"
}

// PeerAddr is the socket peer of r without its port, as ClientAddr writes
// addresses; "unknown" when it is not an address. Behind a TCP entry that
// sent a PROXY protocol header it is the entry, not the client the header
// named; for a request another member forwarded, the peer that member saw.
func PeerAddr(r *http.Request) string {
	if a, ok := arrivalOf(r); ok && a.peer != "" {
		if ip := hostIP(a.peer); ip != nil {
			return ip.String()
		}
	}
	if ip := hostIP(r.RemoteAddr); ip != nil {
		return ip.String()
	}
	return "unknown"
}

func (p *ProxyTrust) contains(ip net.IP) bool {
	for _, network := range p.nets {
		if network.Contains(ip) {
			return true
		}
	}
	return false
}

// fromThisHost reports a connection made from this host: a loopback peer, or
// one whose address is the very address it reached. A connection to a local
// address leaves from that address, and the kernel drops a packet from outside
// that claims a local source, so a remote peer cannot pass for this host. Peer
// asks only for a direct peer's request: a relayed connection or a forwarded
// request never gets here.
func fromThisHost(r *http.Request, peer net.IP) bool {
	if peer.IsLoopback() {
		return true
	}
	local, ok := r.Context().Value(http.LocalAddrContextKey).(*net.TCPAddr)
	return ok && local.IP.Equal(peer)
}

// Origin is the scheme://host the client addressed, as the console's origin
// check and the session cookie's Secure flag see it: the forwarded proto,
// host and port count only from a peer that may supply forwarded headers. A
// request another member forwarded keeps the origin that member resolved.
func (p *ProxyTrust) Origin(r *http.Request) string {
	if a, ok := arrivalOf(r); ok && a.forwarded && a.origin != "" {
		return a.origin
	}
	scheme, host := "http", r.Host
	if r.TLS != nil {
		scheme = "https"
	}
	if p.Peer(r) {
		if strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
			scheme = "https"
		}
		if forwarded := strings.TrimSpace(r.Header.Get("X-Forwarded-Host")); forwarded != "" {
			host = forwarded
		}
		host = withForwardedPort(host, scheme, r.Header.Get("X-Forwarded-Port"))
	}
	return scheme + "://" + host
}

// withForwardedPort restores the port a proxy dropped from the host: nginx's
// $host carries no port, so behind "listen 8808" the browser's Origin has
// :8808 while the forwarded host does not. A host that names a port keeps it,
// and the scheme's default port is left implicit, as browsers write Origin.
func withForwardedPort(host, scheme, forwardedPort string) string {
	port, err := strconv.Atoi(strings.TrimSpace(forwardedPort))
	if err != nil || port < 1 || port > 65535 || host == "" {
		return host
	}
	if _, _, err := net.SplitHostPort(host); err == nil {
		return host
	}
	if (scheme == "https" && port == 443) || (scheme == "http" && port == 80) {
		return host
	}
	return net.JoinHostPort(strings.TrimSuffix(strings.TrimPrefix(host, "["), "]"), strconv.Itoa(port))
}

func hostIP(addr string) net.IP {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = strings.TrimSpace(addr)
	}
	return net.ParseIP(host)
}
