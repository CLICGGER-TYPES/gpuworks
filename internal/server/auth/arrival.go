package auth

import (
	"context"
	"net/http"
)

// arrival is how a request reached this server when r.RemoteAddr alone does
// not say it (ADR 0117).
type arrival struct {
	// peer is the socket's peer when it is not r.RemoteAddr: the TCP entry
	// that relayed the connection, or the one another member saw.
	peer string
	// forwarded is a request another member forwarded: it already resolved
	// the client and the origin, and nothing r carries is believed again.
	forwarded      bool
	client, origin string
}

type arrivalKey struct{}

// WithRelayedPeer marks a request whose connection a listed TCP entry
// relayed with a PROXY protocol header: r.RemoteAddr is the client the
// header named (the entry, when it named none) and peer is the socket's own
// peer, the entry. Such a request has no direct peer: whatever either
// address is, it is neither a trusted proxy nor a connection from this
// host, because the bytes on it are the client's, not the entry's.
func WithRelayedPeer(ctx context.Context, peer string) context.Context {
	return context.WithValue(ctx, arrivalKey{}, arrival{peer: peer})
}

// WithForwardedClient marks a request another member forwarded. That member
// resolved it under its own trust: client is what ClientAddr answered
// there, peer what PeerAddr answered, and origin what Origin answered. Here
// they are taken as they are, and no forwarded header is believed again.
func WithForwardedClient(ctx context.Context, client, peer, origin string) context.Context {
	return context.WithValue(ctx, arrivalKey{}, arrival{peer: peer, forwarded: true, client: client, origin: origin})
}

func arrivalOf(r *http.Request) (arrival, bool) {
	a, ok := r.Context().Value(arrivalKey{}).(arrival)
	return a, ok
}
