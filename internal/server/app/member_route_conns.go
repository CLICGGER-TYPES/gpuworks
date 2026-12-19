//go:build linux && dqlite

package app

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/hub"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// A connection on the member route carries business forwarded to the leader,
// a relay's agent session and the agent data lanes forwarded byte for byte.
// Each end gives its TCP connections keepalive with the database route's
// limit (cluster.ConfigureMemberRouteSocket): a connection that is idle when
// the path goes dark (a pooled one, one waiting for an answer whose request
// was acknowledged) is closed by the kernel within about one idle second
// plus cluster.PeerLivenessLimit, and the leader's end of a relayed session
// or lane with it (ADR 0110 decision 10.5). There is no TCP_USER_TIMEOUT:
// it would also cut a healthy connection whose reader pauses, which the
// uploads, downloads and model pushes on this route do. HTTP/2 PING is not an
// option either: the route stays on HTTP/1.1, which can hand a connection
// over to an upgrade.
//
// Keepalive does not bound a connection with data outstanding. The
// connections this member dialed to one member are kept in a set, so the
// verdict that the route is down (member_forward_reach.go) closes all of
// them, the ones carrying a request included.

// errMemberRouteDown is a dial refused while the route is judged down.
var errMemberRouteDown = errors.New("the member route to the leader is judged down")

type memberReachProbeKey struct{}

// withMemberReachProbe marks ctx as a probe of the route, which dials even
// while the route is judged down.
func withMemberReachProbe(ctx context.Context) context.Context {
	return context.WithValue(ctx, memberReachProbeKey{}, true)
}

func memberReachProbe(ctx context.Context) bool {
	probe, _ := ctx.Value(memberReachProbeKey{}).(bool)
	return probe
}

// memberRouteDialTimeout bounds the TCP connect and the TLS handshake of one
// dial on the member route.
const memberRouteDialTimeout = 5 * time.Second

// dialMemberRoute dials address over TCP with the route's keepalive and
// completes the member route's TLS handshake.
func dialMemberRoute(ctx context.Context, config *tls.Config, address string) (*tls.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, memberRouteDialTimeout)
	defer cancel()
	raw, err := (&net.Dialer{}).DialContext(ctx, "tcp", address)
	if err != nil {
		return nil, err
	}
	if err := cluster.ConfigureMemberRouteSocket(raw); err != nil {
		_ = raw.Close()
		return nil, err
	}
	if config.ServerName == "" {
		// As tls.Dialer does: the certificate is checked against the host
		// dialed.
		config = config.Clone()
		if host, _, err := net.SplitHostPort(address); err == nil {
			config.ServerName = host
		}
	}
	conn := tls.Client(raw, config)
	if err := conn.HandshakeContext(ctx); err != nil {
		_ = raw.Close()
		return nil, err
	}
	return conn, nil
}

// memberRouteListener gives every connection it accepts the route's
// keepalive. One that cannot take it is closed and the next one accepted.
type memberRouteListener struct {
	net.Listener
	log func(err error)
}

func (l memberRouteListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if err := cluster.ConfigureMemberRouteSocket(conn); err != nil {
			_ = conn.Close()
			if l.log != nil {
				l.log(err)
			}
			continue
		}
		return conn, nil
	}
}

// memberRouteConns are the open connections this member dialed to one other
// member.
type memberRouteConns struct {
	mu    sync.Mutex
	conns map[*memberRouteConn]struct{}
}

// memberRouteConn is one of them; closing it takes it out of the set.
type memberRouteConn struct {
	*tls.Conn
	set  *memberRouteConns
	once sync.Once
}

func (c *memberRouteConn) Close() error {
	c.once.Do(func() {
		c.set.mu.Lock()
		delete(c.set.conns, c)
		c.set.mu.Unlock()
	})
	return c.Conn.Close()
}

// track adds conn to the set.
func (s *memberRouteConns) track(conn *tls.Conn) net.Conn {
	tracked := &memberRouteConn{Conn: conn, set: s}
	s.mu.Lock()
	if s.conns == nil {
		s.conns = map[*memberRouteConn]struct{}{}
	}
	s.conns[tracked] = struct{}{}
	s.mu.Unlock()
	return tracked
}

// count reports how many dialed connections are currently tracked in the set.
func (s *memberRouteConns) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.conns)
}

// closeAll closes every connection in the set and reports how many.
func (s *memberRouteConns) closeAll() int {
	s.mu.Lock()
	conns := make([]*memberRouteConn, 0, len(s.conns))
	for conn := range s.conns {
		conns = append(conns, conn)
	}
	s.mu.Unlock()
	for _, conn := range conns {
		_ = conn.Close()
	}
	return len(conns)
}

// memberRouteConnContext starts the context of one connection the member
// route accepted: its authorization, decided once (memberPeer), and the
// connection itself, of which the leader's check of a data lane forwarded on
// it reads how much the forwarding member acknowledged, to tell a slow push
// from a cut path (ADR 0110 decision 10.6).
func memberRouteConnContext(ctx context.Context, conn net.Conn) context.Context {
	ctx = context.WithValue(ctx, memberPeerKey{}, &memberPeer{})
	return hub.WithRelayedConn(ctx, conn)
}

type memberPeerKey struct{}

// memberPeer is one member connection's authorization: decided once, by the
// first answer. An attempt that brought no answer decides nothing.
type memberPeer struct {
	mu      sync.Mutex
	decided bool
	err     error
}

func (p *memberPeer) authorize(decide func() error) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.decided {
		return p.err
	}
	err := decide()
	if err != nil && store.GrantUndecided.Unanswered(err) {
		return err
	}
	p.decided, p.err = true, err
	return err
}
