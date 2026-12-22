//go:build linux && dqlite

package app

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	agentconn "gpuworks.ai/gpuworks/internal/agent/conn"
	"gpuworks.ai/gpuworks/internal/agent/gpu"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// The proof-expiry grace window (ADR 0109 decision 9) through the real outer
// chain of member_chain_contract_test.go: the member's closed App holds the
// window, its gate and its generation's member route read it, and its proof
// is wired to the closed App as a closed member wires it.

// holdGrace puts a closed member around m's generation: the closed App
// retains it and owns the window. The generation is a real one around the
// chain's pieces (its gate's handler, its hub, its member route), so that a
// withdrawal would take them down as it does in a member.
func (m *chainMember) holdGrace(t *testing.T, st *store.Store, log *slog.Logger) *closedBusinessGeneration {
	t.Helper()
	closed := &App{store: st, log: log, memberState: memberState{businessHTTP: m.gate, materialEligibility: m.proof,
		enrollment: &enrollmentServer{handler: &enrollmentHandlerGate{}}}}
	setup := make(chan struct{})
	close(setup)
	generation := &closedBusinessGeneration{owner: closed, business: m.runtime.business, setupDone: setup, done: make(chan struct{}), started: true,
		stopSessions: func() error { return m.runtime.forward.CloseMemberSessions(context.Background()) }}
	if err := closed.retainClosedBusiness(generation); err != nil {
		t.Fatal(err)
	}
	m.proof.SetOnInvalidated(closed.closeBusinessAdmission)
	m.proof.SetOnOutcome(closed.proofOutcome)
	m.gate.grace = &closed.proofGrace
	m.runtime.grace = &closed.proofGrace
	m.closed = closed
	return generation
}

// lapse lets m's proof run out, as a renewal stuck on storage does, and has
// the proof notice it.
func (m *chainMember) lapse(t *testing.T) {
	t.Helper()
	m.lapsed.Store(true)
	if m.proof.Eligible() {
		t.Fatal("the proof is still valid after its window")
	}
}

// enterGrace is the chain's grace states: m's proof ran out with no verdict.
func (m *chainMember) enterGrace(t *testing.T, st *store.Store, log *slog.Logger) {
	t.Helper()
	m.holdGrace(t, st, log)
	m.lapse(t)
	if !m.closed.proofGrace.Active() {
		t.Fatalf("member %d is not in its grace window", m.id)
	}
}

// agentLog counts what an agent logged, by message.
type agentLog struct {
	mu     sync.Mutex
	counts map[string]int
}

func (l *agentLog) Enabled(context.Context, slog.Level) bool { return true }
func (l *agentLog) WithAttrs([]slog.Attr) slog.Handler       { return l }
func (l *agentLog) WithGroup(string) slog.Handler            { return l }
func (l *agentLog) Handle(_ context.Context, r slog.Record) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.counts == nil {
		l.counts = map[string]int{}
	}
	l.counts[r.Message]++
	return nil
}

func (l *agentLog) count(message string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.counts[message]
}

// chainAgent is an agent with a data lane connected to one member, kept
// connected (and reconnecting) for the test's lifetime.
type chainAgent struct {
	uuid string
	log  *agentLog
}

func (c *chainCluster) connectAgent(t *testing.T, to *chainMember) *chainAgent {
	t.Helper()
	node, token, err := c.st.CreateNodePending(fmt.Sprintf("grace-%d", c.nodes.Add(1)))
	if err != nil {
		t.Fatal(err)
	}
	a := &chainAgent{uuid: node.UUID, log: &agentLog{}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			conn := agentconn.New(agentconn.Credentials{ServerURL: to.public.URL, NodeUUID: node.UUID, NodeToken: token, DataLane: true}, nil, nil, gpu.NoAccelerator{}, slog.New(a.log))
			_ = conn.Run(ctx)
			select {
			case <-ctx.Done():
			case <-time.After(100 * time.Millisecond):
			}
		}
	}()
	t.Cleanup(func() { cancel(); <-done })
	return a
}

// until polls a condition the hub does not announce, against the test's
// deadline.
func until(t *testing.T, what string, cond func() bool) {
	t.Helper()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for !cond() {
		select {
		case <-tick.C:
		case <-t.Context().Done():
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// The soak's same-leader re-election on slow storage (run 4, item f): the
// leader's proof runs out in a storage stall with no verdict, and the next
// renewal succeeds. The leader keeps its generation through the window:
//   - its agent sessions stay in its hub with their data lanes attached,
//     neither ended nor retired: the agents neither reconnect nor see a
//     lane.retire; the agent attached through the follower's relay too;
//   - its member route stays up: the follower's forwarded request gets the
//     leader's own refusal, proof_expired, never leader_unreachable;
//   - nothing is admitted: business, readiness and a new agent connection
//     get 503 proof_expired on the leader, and business through the
//     follower too.
//
// One renewal later, with no reassembly and no wait, the same generation
// serves: on the leader and through the follower. The test runs no clock
// of its own: the proof's clock jumps, and the renewal is one call.
func TestALeaderWhoseProofRanOutServesAgainOnOneRenewal(t *testing.T) {
	requireChainDatabaseHelper(t)
	st, err := store.OpenRuntimeWith(t.Context(), filepath.Join(t.TempDir(), "gpuworks.db"), bus.New(), store.OpenOptions{Backend: store.ReplicatedBackend()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Error(err)
		}
	})
	signer, token := memberAdminSession(t, st, "proof-grace")
	c := newChainCluster(t, st, signer, stateLeader)
	leader, follower := c.member(1), c.member(2)
	generation := leader.holdGrace(t, st, slog.New(slog.DiscardHandler))
	direct, relayed := c.connectAgent(t, leader), c.connectAgent(t, follower)
	for _, a := range []*chainAgent{direct, relayed} {
		until(t, "the agent's session and data lane on the leader", func() bool {
			return leader.hub.Online(a.uuid) && leader.hub.DataLaneState(a.uuid) == "attached"
		})
	}
	sessionsHeld := func(when string) {
		t.Helper()
		for name, a := range map[string]*chainAgent{"direct": direct, "relayed": relayed} {
			if !leader.hub.Online(a.uuid) || leader.hub.DataLaneState(a.uuid) != "attached" {
				t.Fatalf("%s: the %s agent's session or data lane left the leader's hub", when, name)
			}
			if n := a.log.count("connected to server"); n != 1 {
				t.Fatalf("%s: the %s agent connected %d times", when, name, n)
			}
			if n := a.log.count("the server retired the data lane; dialing a new one"); n != 0 {
				t.Fatalf("%s: the %s agent's data lane was retired %d times", when, name, n)
			}
		}
	}
	path := func(name string) chainPath {
		for _, p := range chainPaths {
			if p.name == name {
				return p
			}
		}
		t.Fatalf("no path %q", name)
		return chainPath{}
	}
	answer := func(m *chainMember, name string, want chainWant) {
		t.Helper()
		var problems []string
		resp, body := c.sendTo(t, m, token, path(name))
		checkAnswer(resp, body, want, func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) })
		if len(problems) != 0 {
			t.Fatalf("member %d, %s:\n%s", m.id, name, strings.Join(problems, "\n"))
		}
	}
	answer(leader, "business read", listed(1))
	answer(follower, "business read", listed(1))

	leader.lapse(t)
	if !leader.closed.proofGrace.Active() || generation.Stopping() || leader.closed.currentClosedBusiness() != generation {
		t.Fatal("the leader withdrew its generation when its proof ran out with no verdict")
	}
	expired := notReady(refusalProofExpired)
	for _, name := range []string{"readyz", "business read", "business write", "agent ctrl connect", "agent data connect"} {
		answer(leader, name, expired)
	}
	answer(follower, "business read", expired)
	answer(follower, "business write", expired)
	sessionsHeld("in the grace window")

	// The next renewal succeeds: the leader serves at once.
	if ready, err := leader.proof.Reprove(t.Context()); !ready || err != nil {
		t.Fatalf("the renewal: %t %v", ready, err)
	}
	if leader.closed.proofGrace.Active() || generation.Stopping() || leader.closed.currentClosedBusiness() != generation {
		t.Fatal("the renewal did not resume the same generation")
	}
	answer(leader, "readyz", ready(1))
	answer(leader, "business read", listed(1))
	answer(follower, "business read", listed(1))
	sessionsHeld("after the renewal")
	if !leader.closed.businessHTTP.businessOpen() {
		t.Fatal("upgrade progress does not say business is open")
	}
}
