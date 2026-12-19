package hub

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/libp2p/go-yamux/v5"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/wsconn"
)

// slowLink is a TCP path from the agent to the server whose agent-to-server
// direction the test can hold: what the agent sends is kept, not dropped,
// until the test lets it go, as on an uplink slower than a ping's timeout.
// The other direction always carries.
type slowLink struct {
	ln     net.Listener
	target string
	mu     sync.Mutex
	gate   chan struct{} // nil while carrying; closed on release
	conns  []net.Conn
}

func newSlowLink(t *testing.T, target string) *slowLink {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	l := &slowLink{ln: ln, target: target}
	go l.serve()
	t.Cleanup(func() {
		_ = ln.Close()
		l.release()
		l.mu.Lock()
		defer l.mu.Unlock()
		for _, conn := range l.conns {
			_ = conn.Close()
		}
	})
	return l
}

func (l *slowLink) serve() {
	for {
		agent, err := l.ln.Accept()
		if err != nil {
			return
		}
		server, err := net.Dial("tcp", l.target)
		if err != nil {
			_ = agent.Close()
			continue
		}
		l.mu.Lock()
		l.conns = append(l.conns, agent, server)
		l.mu.Unlock()
		go l.up(server, agent)
		go func() { _, _ = io.Copy(agent, server); _ = agent.Close() }()
	}
}

// up copies the agent's bytes to the server, waiting at each write while the
// link is held.
func (l *slowLink) up(server, agent net.Conn) {
	defer server.Close()
	buf := make([]byte, 32<<10)
	for {
		n, err := agent.Read(buf)
		if n > 0 {
			l.mu.Lock()
			gate := l.gate
			l.mu.Unlock()
			if gate != nil {
				<-gate
			}
			if _, werr := server.Write(buf[:n]); werr != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

func (l *slowLink) hold() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.gate == nil {
		l.gate = make(chan struct{})
	}
}

func (l *slowLink) release() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.gate != nil {
		close(l.gate)
		l.gate = nil
	}
}

// A data lane that reached the leader directly, over the agent's own network,
// retires as ADR 0096 says: without a time limit, however slowly the agent
// answers. Its uplink is held for longer than any ping timeout (every
// liveness timer for the lane lapses at once), and the stream on it still runs
// to its end; no liveness check ever asked for a timer on the lane. Only a
// lane another member forwarded is pinged (ADR 0110 decision 10.4).
//
//	go test ./internal/server/hub -count=1 -run '^TestADirectRetiringLaneIsNotClosedForASlowAnswer$'
func TestADirectRetiringLaneIsNotClosedForASlowAnswer(t *testing.T) {
	c := newRouteCut(t)
	c.via.Store(nil)
	link := newSlowLink(t, strings.TrimPrefix(c.entry.URL, "http://"))
	c.dial = "http://" + link.ln.Addr().String()
	c.startAgent()
	old, oldLane := c.session(nil)
	c.clock.mu.Lock()
	c.clock.lapse = func(k *livenessTick) bool { return k.checked == oldLane }
	c.clock.mu.Unlock()
	engine := newChainEngine(t)
	inFlight := c.request(engine)

	link.hold()
	c.h.DropSessions()
	waitFor(t, sessionEndWait, func() bool { return len(c.log.lines("data lane retiring")) == 1 }, "the retirement to start")
	if got := old.endedFor(); got != retireLeaderChanged {
		t.Fatalf("the session ended as %q, want %q", got, retireLeaderChanged)
	}
	link.release()

	close(engine.release)
	inFlight.finish(t, "the stream on the slow direct lane")
	waitFor(t, sessionEndWait, func() bool { return len(c.log.lines("data lane retired")) == 1 }, "the retirement to end")
	if lines := c.log.lines("retiring data lane stopped answering"); len(lines) != 0 {
		t.Fatalf("a direct retiring lane was closed for silence: %q", lines)
	}
	if n := c.clock.timers(oldLane); n != 0 {
		t.Fatalf("a liveness check asked for %d timers on a direct retiring lane", n)
	}
}

// dialDirectDataLane opens a real ?lane=data WebSocket directly to baseURL
// for sessionID and returns the agent-side yamux session once the server acks.
func dialDirectDataLane(t *testing.T, baseURL, token, sessionID string) *yamux.Session {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), sessionEndWait)
	defer cancel()
	wsURL := "ws" + strings.TrimPrefix(baseURL, "http") + "/api/v1/agent/connect?lane=" + proto.LaneData
	//nolint:bodyclose // coder/websocket.Dial owns handshake bodies; NetConn below owns the upgraded connection.
	ws, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial replacement data lane: %v", err)
	}
	nc := wsconn.WrapCloseNow(websocket.NetConn(context.Background(), ws, websocket.MessageBinary), ws.CloseNow)
	t.Cleanup(func() { _ = nc.Close() })
	hello, err := json.Marshal(proto.DataHello{NodeToken: token, SessionID: sessionID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := nc.Write(append(hello, '\n')); err != nil {
		t.Fatalf("write DataHello: %v", err)
	}
	line, err := readLine(nc)
	if err != nil {
		t.Fatalf("read DataAck: %v", err)
	}
	var env proto.Envelope
	if err := json.Unmarshal(line, &env); err != nil || env.T != proto.TDataAck {
		t.Fatalf("data lane reply = %q (%v), want %s", line, err, proto.TDataAck)
	}
	ysess, err := yamux.Client(nc, laneYamuxConfig(proto.LaneData, io.Discard), nil)
	if err != nil {
		t.Fatalf("yamux client on replacement lane: %v", err)
	}
	t.Cleanup(func() { _ = ysess.Close() })
	return ysess
}

// fireDirectRetiringSilence drives checkRetiringLane (with activity sampling)
// through one ping interval and one full unanswered timeout on oldLane using
// the race-free livenessWaitPing + fireUnansweredLaneSamples helpers.
func fireDirectRetiringSilence(t *testing.T, c *routeCut, sess *Session, oldLane *yamux.Session) {
	t.Helper()
	interval := c.clock.await(t, func(k *livenessTick) bool {
		return k.s == sess && k.checked == oldLane && k.check == checkRetiringLane && k.wait == livenessWaitPing && k.d == time.Duration(livenessPingInterval.Load())
	}, "the direct retiring lane's first ping")
	fireUnansweredLaneSamples(t, c.clock, sess, oldLane, checkRetiringLane, interval, nil)
}

// On a cluster member, a direct data lane that enters retirement is checked
// for liveness (checkRetiringLane) and closed once it stops answering pings
// and delivering bytes for the 3 s timeout, rather than hanging open until
// yamux keepalive (~31-39 s) — both on lane_replaced (direct ctrl + direct
// data, soak run8) and on session_replaced when ctrl was relayed by another
// member while the data lane reached the leader directly (soak run7,
// GWKS-885).
//
//	go test ./internal/server/hub -count=1 -run '^TestADirectRetiringLaneOnAClusterMemberClosesWhenSilent$'
func TestADirectRetiringLaneOnAClusterMemberClosesWhenSilent(t *testing.T) {
	t.Run("lane_replaced with direct control and direct data", func(t *testing.T) {
		c := newRouteCut(t)
		c.h.SetClusterMember()
		direct := c.directEntry(nil)
		link := c.behindSplice(direct)
		c.startAgent()
		sess, oldLane := c.session(nil)
		engine := newChainEngine(t)
		inFlight := c.request(engine)

		// Cut the old direct data lane path behind the proxy, then attach a
		// replacement direct lane directly to the leader so oldLane retires as
		// lane_replaced while inFlight is still open on it.
		link.cutDataLanes()
		_ = dialDirectDataLane(t, direct.URL, c.token, sess.sessionID)
		waitFor(t, sessionEndWait, func() bool {
			lines := c.log.lines("data lane retiring")
			return len(lines) == 1 && strings.Contains(lines[0], "reason="+retireLaneReplaced)
		}, "the direct lane retirement for lane_replaced to start")

		fireDirectRetiringSilence(t, c, sess, oldLane)

		if err := tunnelError(t, inFlight); !errors.Is(err, ErrDataLaneUnavailable) {
			t.Fatalf("the tunnel on the dead direct retiring lane failed with %v, want ErrDataLaneUnavailable", err)
		}
		waitFor(t, sessionEndWait, func() bool { return len(c.log.lines("data lane retired")) == 1 }, "the direct retirement to end")
		if lost := c.log.lines("retiring data lane stopped answering"); len(lost) != 1 || !strings.Contains(lost[0], "reason="+retireLaneReplaced) {
			t.Fatalf("want one silence close for %s, got %q", retireLaneReplaced, lost)
		}
		close(engine.release)
		link.release()
	})

	t.Run("session_replaced with relayed control and direct data", func(t *testing.T) {
		c := newRouteCut(t)
		c.h.SetClusterMember()
		direct := c.directEntry(func(w http.ResponseWriter, r *http.Request) {
			c.via.Load().relay.ServeWS(w, r, "198.51.100.7:4242")
		})
		link := c.behindSplice(direct)
		c.startAgent()
		old, oldLane := c.session(nil)
		if !old.path.memberRoute {
			t.Fatal("want relayed control session (relayed=true) paired with direct data lane")
		}
		engine := newChainEngine(t)
		inFlight := c.request(engine)

		// Cut the old direct data lane behind the proxy and move the relayed
		// control session from F to G so old ends as session_replaced.
		link.cutDataLanes()
		c.f.hole.setCut(true)
		c.moveToG()
		waitFor(t, sessionEndWait, func() bool { return old.endedFor() == retireSessionReplaced }, "old session to end as session_replaced")
		waitFor(t, sessionEndWait, func() bool {
			lines := c.log.lines("data lane retiring")
			return len(lines) == 1 && strings.Contains(lines[0], "reason="+retireSessionReplaced)
		}, "the direct lane retirement for session_replaced to start")

		fireDirectRetiringSilence(t, c, old, oldLane)

		if err := tunnelError(t, inFlight); !errors.Is(err, ErrDataLaneUnavailable) {
			t.Fatalf("the tunnel on the dead retiring lane failed with %v, want ErrDataLaneUnavailable", err)
		}
		waitFor(t, sessionEndWait, func() bool { return len(c.log.lines("data lane retired")) == 1 }, "the direct retirement to end")
		if lost := c.log.lines("retiring data lane stopped answering"); len(lost) != 1 || !strings.Contains(lost[0], "reason="+retireSessionReplaced) {
			t.Fatalf("want one silence close for %s, got %q", retireSessionReplaced, lost)
		}
		close(engine.release)
		link.release()
	})
}

// A direct retiring lane on a cluster member counts bytes delivered above the
// WebSocket as well as yamux pongs: bytes arriving from the agent reset the
// silence timer so an active streaming response is not cut short, and once
// bytes stop for a whole timeout without a pong the lane closes.
//
//	go test ./internal/server/hub -count=1 -run '^TestADirectRetiringLaneOnAClusterMemberStaysOpenWhileDelivering$'
func TestADirectRetiringLaneOnAClusterMemberStaysOpenWhileDelivering(t *testing.T) {
	activity := &laneActivity{}
	l := newSilentLane(t, activity, laneVia{id: "lane-885", activity: activity, checkedDirect: true}, checkRetiringLane)
	l.s.caps = []string{proto.CapDataLaneRetire}
	// Take the lane off as current (ending checkDirectLane) and retire it.
	l.s.dataMu.Lock()
	l.s.takeOffLocked(l.lane)
	l.s.data = nil
	l.s.dataMu.Unlock()
	l.s.retireLane(l.lane, retireLaneReplaced)

	sample := l.firstSample(t)
	for i := 1; i < samplesPerTimeout(); i++ {
		sample = l.fireOpen(t, sample, "a direct retiring lane not yet a whole timeout without an answer")
	}
	update := []byte{0, 1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}
	if _, err := l.agentRaw.Write(update); err != nil {
		t.Fatal(err)
	}
	waitFor(t, sessionEndWait, func() bool { return l.activity.load().read >= uint64(len(update)) }, "the bytes to arrive on the retiring lane")
	sample = l.fireOpen(t, sample, "a direct retiring lane that delivered during the timeout")
	l.fireUntilDead(t, sample, samplesPerTimeout())
}
