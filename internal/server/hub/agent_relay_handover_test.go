package hub

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	yamux "github.com/libp2p/go-yamux/v5"

	"gpuworks.ai/gpuworks/internal/proto"
)

// Reproduces GWKS-894 (agent connects across election): while the relay's
// first attachOnce is blocked waiting for Registered from a stalled old leader,
// a new leader is elected (e.g., the relaying member itself). The relay must
// abort the stalled old-leader handshake and register the same agent on the
// new leader without closing the agent's connection or making it back off.
func TestAgentRelayFirstHandshakeSurvivesLeaderChangeWithoutDroppingAgent(t *testing.T) {
	var leader atomic.Uint64
	leader.Store(1)

	oldEntered := make(chan struct{}, 1)
	oldClosed := make(chan struct{}, 1)
	newLeader := newRelayMember(t, 2)

	attach := func(_ context.Context, _, sessionID, remote string) (net.Conn, uint64, bool, error) {
		cur := leader.Load()
		near, far := net.Pipe()
		if cur == 1 {
			go func() {
				defer close(oldClosed)
				defer far.Close()
				sess, err := yamux.Server(far, laneYamuxConfig(proto.LaneCtrl, nil), nil)
				if err != nil {
					return
				}
				defer sess.Close()
				ctrl, err := sess.AcceptStream()
				if err != nil {
					return
				}
				in := bufio.NewReader(ctrl)
				_, _ = in.ReadString('\n')
				_, _ = in.ReadString('\n')
				select {
				case oldEntered <- struct{}{}:
				default:
				}
				// Stall without answering, as a dying or DB-stalled old leader does.
				<-sess.CloseChan()
			}()
			return near, 1, true, nil
		}
		go newLeader.serve(far, sessionID, remote)
		return near, 2, true, nil
	}

	relay := NewAgentRelay(nil, attach, func() (uint64, bool) { cur := leader.Load(); return cur, cur != 0 })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		relay.ServeWS(w, r, "198.51.100.11:5000")
	}))
	t.Cleanup(func() { relay.Close(); srv.Close() })

	f := &relayFixture{t: t, server: srv}
	agent := f.dial(relayHello)

	select {
	case <-oldEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("relay never reached old leader")
	}

	// Election completes: member 2 leads.
	leader.Store(2)

	registered := agent.expectType(proto.TRegistered)
	var reg proto.Registered
	if err := json.Unmarshal(registered.D, &reg); err != nil {
		t.Fatalf("decode registered: %v", err)
	}
	agent.expectType(proto.THello)

	select {
	case <-oldClosed:
	case <-time.After(5 * time.Second):
		t.Fatal("relay did not close stalled old-leader connection on leader change")
	}
	if newLeader.attachments() != 1 {
		t.Fatalf("new leader attachments = %d, want 1", newLeader.attachments())
	}
	if agent.sess.IsClosed() {
		t.Fatal("agent connection closed during leader handover")
	}
	fmt.Fprintf(agent.ctrl, `{"t":"status","d":"after-election"}`+"\n")
	newLeader.expect(`{"t":"status","d":"after-election"}` + "\n")
}

// Reproduces GWKS-894 (stepping-down leader / transient handshake EOF): when
// the target closes a first handshake without sending TReject (e.g. leader
// stopped sessions or hit a transient storage error), the relay must keep the
// agent's connection open and retry on the serving member rather than dropping
// the agent into reconnect backoff.
func TestAgentRelayFirstHandshakeRetriesWhenTargetClosesWithoutReject(t *testing.T) {
	var leader atomic.Uint64
	leader.Store(1)
	var oldDropped atomic.Int32
	newLeader := newRelayMember(t, 2)

	attach := func(_ context.Context, _, sessionID, remote string) (net.Conn, uint64, bool, error) {
		cur := leader.Load()
		near, far := net.Pipe()
		if cur == 1 {
			go func() {
				defer far.Close()
				sess, err := yamux.Server(far, laneYamuxConfig(proto.LaneCtrl, nil), nil)
				if err != nil {
					return
				}
				ctrl, err := sess.AcceptStream()
				if err != nil {
					_ = sess.Close()
					return
				}
				in := bufio.NewReader(ctrl)
				_, _ = in.ReadString('\n')
				_, _ = in.ReadString('\n')
				// Close without sending TReject, then switch leader to 2.
				_ = sess.Close()
				if oldDropped.Add(1) == 1 {
					leader.Store(2)
				}
			}()
			return near, 1, true, nil
		}
		go newLeader.serve(far, sessionID, remote)
		return near, 2, true, nil
	}

	relay := NewAgentRelay(nil, attach, func() (uint64, bool) { cur := leader.Load(); return cur, cur != 0 })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		relay.ServeWS(w, r, "198.51.100.12:5000")
	}))
	t.Cleanup(func() { relay.Close(); srv.Close() })

	f := &relayFixture{t: t, server: srv}
	agent := f.dial(relayHello)
	agent.expectType(proto.TRegistered)
	agent.expectType(proto.THello)
	if oldDropped.Load() < 1 {
		t.Fatal("test did not exercise the closed first-handshake path")
	}
	if newLeader.attachments() != 1 {
		t.Fatalf("new leader attachments = %d, want 1", newLeader.attachments())
	}
	if agent.sess.IsClosed() {
		t.Fatal("agent connection closed after transient first-handshake EOF")
	}
}

// Reproduces GWKS-894 (blackholed dead leader during dial): if attach() is
// blocked dialing a dead old leader when leadership moves to a new member, the
// relay must cancel the old dial promptly and attach to the new leader without
// waiting for the full dial timeout.
func TestAgentRelayFirstHandshakeCancelsStalledDialOnLeaderChange(t *testing.T) {
	var leader atomic.Uint64
	leader.Store(1)
	dialEntered := make(chan struct{}, 1)
	dialCancelled := make(chan struct{}, 1)
	newLeader := newRelayMember(t, 2)

	attach := func(ctx context.Context, _, sessionID, remote string) (net.Conn, uint64, bool, error) {
		cur := leader.Load()
		if cur == 1 {
			select {
			case dialEntered <- struct{}{}:
			default:
			}
			<-ctx.Done()
			select {
			case dialCancelled <- struct{}{}:
			default:
			}
			return nil, 0, false, ctx.Err()
		}
		near, far := net.Pipe()
		go newLeader.serve(far, sessionID, remote)
		return near, 2, true, nil
	}

	relay := NewAgentRelay(nil, attach, func() (uint64, bool) { cur := leader.Load(); return cur, cur != 0 })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		relay.ServeWS(w, r, "198.51.100.13:5000")
	}))
	t.Cleanup(func() { relay.Close(); srv.Close() })

	f := &relayFixture{t: t, server: srv}
	agent := f.dial(relayHello)

	select {
	case <-dialEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("relay never entered attach dial")
	}

	started := time.Now()
	leader.Store(2)

	select {
	case <-dialCancelled:
	case <-time.After(3 * time.Second):
		t.Fatal("stalled dial to old leader was not cancelled after leader change")
	}
	agent.expectType(proto.TRegistered)
	agent.expectType(proto.THello)
	if took := time.Since(started); took > 3*time.Second {
		t.Fatalf("registration after leader change took %s, want < 3s", took)
	}
}

// Reproduces GWKS-894 / GWKS-952 (agent disconnects while leader handshake is
// stalled): the relay must close the leader-side connection immediately when
// the agent leaves rather than holding it open until the DB stall finishes and
// creating a phantom registration.
func TestAgentRelayAbortsInFlightAttachWhenAgentDisconnects(t *testing.T) {
	handshakeEntered := make(chan struct{}, 1)
	leaderEndClosed := make(chan struct{}, 1)

	attach := func(_ context.Context, _, _, _ string) (net.Conn, uint64, bool, error) {
		near, far := net.Pipe()
		go func() {
			defer close(leaderEndClosed)
			defer far.Close()
			sess, err := yamux.Server(far, laneYamuxConfig(proto.LaneCtrl, nil), nil)
			if err != nil {
				return
			}
			defer sess.Close()
			ctrl, err := sess.AcceptStream()
			if err != nil {
				return
			}
			in := bufio.NewReader(ctrl)
			_, _ = in.ReadString('\n')
			_, _ = in.ReadString('\n')
			select {
			case handshakeEntered <- struct{}{}:
			default:
			}
			<-sess.CloseChan()
		}()
		return near, 1, true, nil
	}

	relay := NewAgentRelay(nil, attach, func() (uint64, bool) { return 1, true })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		relay.ServeWS(w, r, "198.51.100.14:5000")
	}))
	t.Cleanup(func() { relay.Close(); srv.Close() })

	f := &relayFixture{t: t, server: srv}
	agent := f.dial(relayHello)

	select {
	case <-handshakeEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("relay never reached leader handshake")
	}

	// Agent disconnects while waiting for Registered.
	_ = agent.sess.Close()

	select {
	case <-leaderEndClosed:
	case <-time.After(3 * time.Second):
		t.Fatal("relay did not close in-flight leader connection when agent disconnected")
	}
	waitFor(t, 3*time.Second, func() bool { return relay.Count() == 0 }, "relay to unwind disconnected agent")
}
