//go:build linux && dqlite

package app

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net"
	"net/http"
	"testing"
	"time"
)

// GWKS-971: a member configured to forward on the member route whose
// ServeMemberSessions has not registered f.server yet is not "not forwarding".
// Reopening must stay open until the route serves and counts its own probe to
// the observed leader (ADR 0109 decision 13 rule 3).
func TestReopeningWaitsWhenConfiguredMemberRouteHasNotStartedServing(t *testing.T) {
	t.Run("configured route with nil server does not end reopening", func(t *testing.T) {
		leader := newReopeningLeader(t)
		m := newReopeningMember(t, leader, true)
		// Simulate ServeMemberSessions not having registered f.server yet.
		m.forward.server = nil

		m.prove(t)
		m.install()

		if m.forward.routeReadyForReopening() {
			t.Fatal("routeReadyForReopening returned true while member route is configured but not yet serving")
		}
		if !m.hold.reopening() {
			t.Fatal("reopening ended before ServeMemberSessions registered the route or ran a single probe")
		}
	})

	t.Run("carried down verdict stays in upgrade reopening before and after route starts", func(t *testing.T) {
		leader := newReopeningLeader(t)
		member := &memberRuntime{
			refusals: newBusinessRefusals(),
			route:    &memberRoute{},
			clock:    new(memberClockVerdict),
			reach:    new(memberReachVerdict),
		}
		member.reach.Store(&memberReach{leader: reopeningL1, failures: 3, down: true, unrefused: true, failingSince: time.Now()})

		m := newReopeningMember(t, leader, true)
		member.upgradeHold = m.hold
		member.lendMemberState(m.forward)
		m.forward.server = nil

		m.prove(t)
		m.install()
		if !m.hold.reopening() {
			t.Fatal("reopening ended on a configured-but-unstarted route with a carried down verdict")
		}

		// Once the route starts serving and observes the leader, the carried
		// down verdict must still answer as the cluster upgrade (not
		// leader_unreachable) until this generation's own probe counts.
		m.forward.server = &http.Server{}
		m.observe(t, reopeningL1)
		if !m.hold.reopening() {
			t.Fatal("observing the leader ended reopening before a counted probe")
		}
		if code, refusal := m.business(t); code != http.StatusServiceUnavailable || refusal != refusalClusterUpgrade {
			t.Fatalf("business while reopening on carried down verdict = %d %q, want 503 %s", code, refusal, refusalClusterUpgrade)
		}

		m.probe(t, reopeningL1)
		if m.hold.reopening() {
			t.Fatal("first counted probe did not end reopening")
		}
		if code, refusal := m.business(t); code != http.StatusOK || refusal != "" {
			t.Fatalf("business after counted probe = %d %q, want 200", code, refusal)
		}
	})

	t.Run("blocked ServeMemberSessions goroutine cannot prematurely close reopening", func(t *testing.T) {
		leader := newReopeningLeader(t)
		m := newReopeningMember(t, leader, true)
		m.forward.server = nil
		m.forward.serverTLS = leader.server.TLS.Clone()
		m.forward.authorize = func(context.Context, *x509.Certificate) error { return nil }
		m.forward.withoutReach = true

		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()

		// Mirror routeClusterMemberSessions falling back to async
		// ServeMemberSessions while blocked before registering f.server.
		entered := make(chan struct{})
		release := make(chan struct{})
		serveDone := make(chan struct{})
		var hub memberSessionHub = &blockingServeSessionHub{
			inner:   m.forward,
			entered: entered,
			release: release,
		}
		go func() {
			defer close(serveDone)
			_ = hub.ServeMemberSessions(ln)
		}()
		t.Cleanup(func() {
			select {
			case <-release:
			default:
				close(release)
			}
			_ = m.forward.CloseMemberSessions(context.Background())
			_ = ln.Close()
			<-serveDone
		})

		<-entered
		m.prove(t)
		m.install()
		if !m.hold.reopening() {
			t.Fatal("reopening ended while ServeMemberSessions was still blocked before registering f.server")
		}

		close(release)
		deadline := time.Now().Add(5 * time.Second)
		for !m.forward.routed() {
			if time.Now().After(deadline) {
				t.Fatal("ServeMemberSessions did not register f.server after release")
			}
			time.Sleep(5 * time.Millisecond)
		}
		if !m.hold.reopening() {
			t.Fatal("reopening ended before leader observation and counted probe")
		}
		m.observe(t, reopeningL1)
		m.probe(t, reopeningL1)
		if m.hold.reopening() {
			t.Fatal("counted probe after route startup did not end reopening")
		}
	})

	t.Run("prepareMemberSessions registers routed state synchronously before Serve runs", func(t *testing.T) {
		leader := newReopeningLeader(t)
		m := newReopeningMember(t, leader, true)
		m.forward.server = nil
		m.forward.serverTLS = leader.server.TLS.Clone()
		m.forward.authorize = func(context.Context, *x509.Certificate) error { return nil }
		m.forward.withoutReach = true

		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		serve, err := m.forward.prepareMemberSessions(ln)
		if err != nil {
			_ = ln.Close()
			t.Fatalf("prepareMemberSessions: %v", err)
		}
		if !m.forward.routed() {
			_ = m.forward.CloseMemberSessions(context.Background())
			_ = ln.Close()
			t.Fatal("routed() is false immediately after prepareMemberSessions returned")
		}
		served := make(chan error, 1)
		go func() { served <- serve() }()
		if err := m.forward.CloseMemberSessions(context.Background()); err != nil {
			t.Fatalf("CloseMemberSessions: %v", err)
		}
		_ = ln.Close()
		if err := <-served; err != nil {
			t.Fatalf("serve returned error after close: %v", err)
		}
	})
}

type blockingServeSessionHub struct {
	inner   *memberForward
	entered chan struct{}
	release chan struct{}
}

func (b *blockingServeSessionHub) SetMemberIdentity(id uint64, key []byte) {
	b.inner.SetMemberIdentity(id, key)
}

func (b *blockingServeSessionHub) SetMemberSecureTransport(id uint64, server *tls.Config, peerTLS func(context.Context, uint64, string) (*tls.Config, error), authorize func(context.Context, *x509.Certificate) error) error {
	return b.inner.SetMemberSecureTransport(id, server, peerTLS, authorize)
}

func (b *blockingServeSessionHub) SetMemberRoute(id uint64, addr string) {
	b.inner.SetMemberRoute(id, addr)
}

func (b *blockingServeSessionHub) ServeMemberSessions(ln net.Listener) error {
	close(b.entered)
	<-b.release
	return b.inner.ServeMemberSessions(ln)
}

func (b *blockingServeSessionHub) CloseMemberSessions(ctx context.Context) error {
	return b.inner.CloseMemberSessions(ctx)
}
