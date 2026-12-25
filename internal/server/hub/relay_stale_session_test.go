package hub

import (
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
)

// The shape of GWKS-807, with real components end to end (routeCut): the
// agent's control connection is relayed by F, its data lane forwarded by G.
// F's route to the leader is cut, and the entry layer marks F down, so new
// connections go to G; the one already on F stays there. The leader ends
// the relayed session as relay_lost (ADR 0110 decision 10.1) and closes its
// lane, which reaches the agent over G. The agent's redialled lane presents
// the ended session's id and is turned away as stale_session: the leader
// holds no session under it. The relay on F still holds the agent's control
// connection, and nothing F can say reaches the agent before F's own
// stretched floor (decision 10.3), which this hub never reaches.
//
// The agent takes the stale_session for what it says, ends its control
// connection and registers again through G (decision 10.9): the node is
// back on the leader within the hello's wait for the session plus the
// agent's reconnect delay. Without it the node stays without a session for
// as long as F holds the connection.
//
//	go test ./internal/server/hub -count=1 -run '^TestAStaleSessionOnTheDataLaneEndsTheAgentsControlConnection$'
func TestAStaleSessionOnTheDataLaneEndsTheAgentsControlConnection(t *testing.T) {
	c := newRouteCut(t)
	// The hello's wait for the session (dataHelloSessionWait) is the first
	// part of the bound; a short one keeps the test quick, the length is
	// lane_hello_wait_test.go's subject.
	c.h.waits.helloBudget = 300 * time.Millisecond
	c.dataVia.Store(c.g)
	c.startAgent()
	old, oldLane := c.session(nil)
	if !old.path.memberRoute {
		t.Fatal("the agent's control connection did not reach the leader over the member route")
	}

	c.f.hole.setCut(true)
	c.via.Store(c.g)
	ctrlTick := func(wait livenessWait, d int64) func(*livenessTick) bool {
		return func(k *livenessTick) bool {
			return k.s == old && k.checked == old.ysess && k.check == checkRelayedSession && k.wait == wait && k.d == time.Duration(d)
		}
	}
	c.clock.await(t, ctrlTick(livenessWaitPing, livenessPingInterval.Load()), "the next ping after the cut").fire()
	c.clock.await(t, ctrlTick(livenessWaitAnswer, livenessPingTimeout.Load()), "the unanswered ping's deadline").fire()
	waitFor(t, sessionEndWait, old.isClosed, "the leader to end the relayed session")
	ended := time.Now()
	if got := old.endedFor(); got != endRelayLost {
		t.Fatalf("the relayed session ended as %q, want %q", got, endRelayLost)
	}
	if !oldLane.IsClosed() {
		t.Fatal("the ended session's data lane is still open")
	}

	// The agent comes back through G: a new session with its lane on the
	// leader, and nothing left on F.
	fresh, _ := c.session(old)
	took := time.Since(ended)
	if fresh.sessionID == old.sessionID {
		t.Fatal("the node came back under the ended session's id")
	}
	// The hello's wait, then the reconnect delay of a session that served
	// briefly (the first step of 1 s), with room for a loaded machine.
	if bound := c.h.waits.helloBudget + time.Second + 3*time.Second; took > bound {
		t.Fatalf("the node was back on the leader %s after its session ended, want at most %s", took.Round(time.Millisecond), bound)
	}
	waitFor(t, sessionEndWait, func() bool { return c.f.relay.Count() == 0 }, "F to hold no agent connection")
	// The way back was the stale_session, not some other end of the
	// connection on F.
	stale := false
	for _, e := range c.h.RecentRejects() {
		stale = stale || e.Reason == proto.RejectStaleSession
	}
	if !stale {
		t.Fatal("the agent's lane was never turned away as stale_session: the test did not reach the case it is about")
	}
}
