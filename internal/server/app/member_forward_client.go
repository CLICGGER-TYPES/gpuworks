//go:build linux && dqlite

package app

import (
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/url"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/hub"
)

// A forwarded request tells the leader who sent it as the member that
// accepted it resolved that, not the evidence it resolved it from (ADR
// 0117). The member route's ReverseProxy.Rewrite drops every Forwarded and
// X-Forwarded-For, -Host and -Proto header the client's request carried, and
// the leader trusts its own proxy list, not the forwarding member's; a
// PROXY protocol header was read on the member's socket and never reaches
// the leader at all.
const (
	// memberForwardClientHeader is the client as ClientAddr named it on
	// the forwarding member, memberForwardPeerHeader the socket peer it saw
	// (PeerAddr), and memberForwardOriginHeader the scheme://host the
	// client addressed (Origin).
	memberForwardClientHeader = "X-Gpuworks-Member-Client-Addr"
	memberForwardPeerHeader   = "X-Gpuworks-Member-Peer-Addr"
	memberForwardOriginHeader = "X-Gpuworks-Member-Client-Origin"
)

// memberForwardHeaders exist only on the member route: a member strips them
// from what a client sends before it serves or forwards the request, and
// the leader strips them before it serves a forwarded one.
var memberForwardHeaders = []string{memberForwardRemoteHeader, memberForwardTLSHeader, memberForwardSessionHeader,
	memberForwardClientHeader, memberForwardPeerHeader, memberForwardOriginHeader}

func stripMemberForwardHeaders(h http.Header) {
	for _, name := range memberForwardHeaders {
		h.Del(name)
	}
}

// setForwardedClient writes into out who sent in, resolved under trust: the
// connection's own remote address (a PROXY protocol header's client
// already), the client, the socket peer, the origin, and whether the client
// spoke TLS to this member. An origin that is not a plain scheme://host (an
// HTTP/1.0 request without Host, a forwarded host that lists several) is
// left out: the leader then computes it from the request's Host and TLS
// mark, as it would for the request sent to it directly, and a write fails
// the origin check there as it would have here.
func setForwardedClient(out http.Header, in *http.Request, trust *auth.ProxyTrust) {
	out.Set(memberForwardRemoteHeader, in.RemoteAddr)
	out.Set(memberForwardClientHeader, trust.ClientAddr(in))
	out.Set(memberForwardPeerHeader, auth.PeerAddr(in))
	if origin := trust.Origin(in); plainOrigin(origin) {
		out.Set(memberForwardOriginHeader, origin)
	}
	if in.TLS != nil {
		out.Set(memberForwardTLSHeader, "1")
	}
}

// forwardedRequest is a request a member forwarded, as the leader serves
// it: as if the client had connected here, named as the forwarding member
// named it. A relayed agent session (member_agent_relay.go) carries only
// the agent's address, which is then its client too.
func forwardedRequest(r *http.Request) (*http.Request, error) {
	remote := r.Header.Get(memberForwardRemoteHeader)
	if _, _, err := net.SplitHostPort(remote); err != nil {
		return nil, errors.New("forwarded request names no client address")
	}
	// Only a member sets the origin header, and only to a plain origin; an
	// origin that is not one is ignored rather than refused.
	origin := r.Header.Get(memberForwardOriginHeader)
	if !plainOrigin(origin) {
		origin = ""
	}
	ctx := auth.WithForwardedClient(r.Context(), r.Header.Get(memberForwardClientHeader), r.Header.Get(memberForwardPeerHeader), origin)
	if id := r.Header.Get(memberForwardSessionHeader); id != "" {
		ctx = hub.WithRelayedSessionID(ctx, id)
	}
	served := r.Clone(ctx)
	served.RemoteAddr = remote
	if r.Header.Get(memberForwardTLSHeader) == "" {
		served.TLS = nil
	} else {
		// The client's own TLS state stays with the member that accepted it;
		// the leader only needs to know the request arrived over TLS.
		served.TLS = &tls.ConnectionState{HandshakeComplete: true}
	}
	stripMemberForwardHeaders(served.Header)
	return served, nil
}

// plainOrigin reports an origin as Origin writes one: http or https and a
// host, nothing else.
func plainOrigin(origin string) bool {
	u, err := url.Parse(origin)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" &&
		u.User == nil && u.Path == "" && u.RawQuery == "" && u.Fragment == "" && !u.ForceQuery
}
