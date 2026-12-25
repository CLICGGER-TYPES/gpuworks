//go:build linux && dqlite

package app

import (
	"context"
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/hub"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// reopeningLeader is a leader's member route over TLS: it answers the reach
// probe and forwarded business as a test sets, the way serveReach and
// serveForwarded do.
type reopeningLeader struct {
	server *httptest.Server
	mu     sync.Mutex
	// reach is the probe's answer: 204 when the member leads; a refusal
	// code answers 503 with it.
	reachRefusal string
	// business is the refusal forwarded business gets; "" serves 200.
	businessRefusal string
}

func newReopeningLeader(t *testing.T) *reopeningLeader {
	t.Helper()
	l := &reopeningLeader{}
	l.server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		l.mu.Lock()
		reach, business := l.reachRefusal, l.businessRefusal
		l.mu.Unlock()
		refusal := business
		if r.URL.Path == memberReachPath {
			if reach == "" {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			refusal = reach
		}
		if refusal != "" {
			w.Header().Set(businessRefusalHeader, refusal)
			http.Error(w, refusal, http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(l.server.Close)
	return l
}

func (l *reopeningLeader) answer(reach, business string) {
	l.mu.Lock()
	l.reachRefusal, l.businessRefusal = reach, business
	l.mu.Unlock()
}

// reopeningMember is member 2 wired as production wires it
// (newWaitingClosedMemberApp, memberRuntime.handler): one hold shared by the
// gate and the forwarder, the gate's businessOpen and the forwarder's route
// as the two halves of the clear, and the forwarder behind the gate.
type reopeningMember struct {
	gate        *businessHandlerGate
	forward     *memberForward
	hold        *clusterUpgradeHold
	eligibility *materialEligibility
	leader      atomic.Uint64
}

const reopeningSelf, reopeningL1, reopeningL2 = 2, 1, 3

func newReopeningMember(t *testing.T, leader *reopeningLeader, routed bool) *reopeningMember {
	t.Helper()
	m := &reopeningMember{hold: newClusterUpgradeHold(nil)}
	m.gate = newBusinessHandlerGate()
	m.gate.refusals = newBusinessRefusals()
	m.gate.hold = m.hold
	m.hold.setBusinessOpen(m.gate.openUnrecorded)
	m.gate.requireMaterialEligibility()
	m.eligibility = newMaterialEligibility(nil, func(context.Context) (bool, error) { return true, nil }, time.Hour)
	m.gate.setMaterialEligibility(m.eligibility)

	m.forward = newMemberForward(nil, m.gate.refusals, func(context.Context) (uint64, error) { return m.leader.Load(), nil }, nil, nil)
	m.forward.hold = m.hold
	m.hold.setRouteReady(m.forward.routeReadyForReopening)
	m.forward.id = reopeningSelf
	if routed && leader != nil {
		clientTLS := leader.server.Client().Transport.(*http.Transport).TLSClientConfig
		m.forward.server = &http.Server{}
		m.forward.peerTLS = func(context.Context, uint64, string) (*tls.Config, error) { return clientTLS, nil }
		address := leader.server.Listener.Addr().String()
		m.forward.routes[reopeningL1] = address
		m.forward.routes[reopeningL2] = address
	}
	m.hold.awaitSchema()
	m.hold.observePhase(store.MaintenanceServing, time.Minute)
	return m
}

func (m *reopeningMember) prove(t *testing.T) {
	t.Helper()
	if ready, err := m.eligibility.Reprove(t.Context()); !ready || err != nil {
		t.Fatal(ready, err)
	}
	(&App{memberState: memberState{businessHTTP: m.gate}}).proofOutcome(true)
}

func (m *reopeningMember) install() {
	m.gate.setBusinessHandler(m.forward.wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})))
}

func (m *reopeningMember) observe(t *testing.T, leader uint64) {
	t.Helper()
	m.leader.Store(leader)
	m.forward.observeLeaderOnce(t.Context())
}

func (m *reopeningMember) probe(t *testing.T, leader uint64) {
	t.Helper()
	m.forward.probeLeaderOnce(t.Context(), leader)
}

// business sends one public request and returns its refusal code, "" when
// served.
func (m *reopeningMember) business(t *testing.T) (int, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	m.gate.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/nodes", nil))
	return rec.Code, rec.Header().Get(businessRefusalHeader)
}

// Rule 3 as revised (ADR 0109 decision 13): a reopening ends when business
// really opens, judged as a state whichever of its inputs changes last. For
// a member that forwards, that also takes its route to the leader it
// observes, up on a counted answer.
func TestReopeningEndsWhenBusinessAndTheRouteToTheLeaderAreUp(t *testing.T) {
	t.Run("the probe judges the route up before the generation is installed", func(t *testing.T) {
		leader := newReopeningLeader(t)
		m := newReopeningMember(t, leader, true)
		m.prove(t)
		m.observe(t, reopeningL1)
		m.probe(t, reopeningL1)
		if !m.hold.reopening() {
			t.Fatal("the reopening ended before business opened")
		}
		m.install()
		if m.hold.reopening() {
			t.Fatal("the reopening outlived the generation installed after the route was judged up")
		}
		if code, refusal := m.business(t); code != http.StatusOK || refusal != "" {
			t.Fatalf("business: %d %q", code, refusal)
		}
	})
	t.Run("the generation is installed before the route has a counted answer", func(t *testing.T) {
		leader := newReopeningLeader(t)
		m := newReopeningMember(t, leader, true)
		m.prove(t)
		m.observe(t, reopeningL1)
		m.install()
		if !m.hold.reopening() {
			t.Fatal("the reopening ended with no counted answer on the route")
		}
		// The leader has not installed its generation: its route is not
		// listening, as in the S10 tail.
		leader.server.Listener.Close()
		m.probe(t, reopeningL1)
		m.probe(t, reopeningL1)
		if code, refusal := m.business(t); code != http.StatusServiceUnavailable || refusal != refusalClusterUpgrade {
			t.Fatalf("the route judged down while reopening: %d %q", code, refusal)
		}
		if !m.hold.reopening() {
			t.Fatal("a failed probe ended the reopening")
		}
	})
	t.Run("a probe answered by a member that does not lead yet does not count", func(t *testing.T) {
		leader := newReopeningLeader(t)
		leader.answer(refusalNotTheLeader, "")
		m := newReopeningMember(t, leader, true)
		m.prove(t)
		m.observe(t, reopeningL1)
		m.install()
		m.probe(t, reopeningL1)
		if !m.hold.reopening() {
			t.Fatal("a refusal-coded probe ended the reopening")
		}
		leader.answer("", "")
		m.probe(t, reopeningL1)
		if m.hold.reopening() {
			t.Fatal("the first counted answer did not end the reopening")
		}
	})
	t.Run("one failure after a success is not up here", func(t *testing.T) {
		leader := newReopeningLeader(t)
		m := newReopeningMember(t, leader, true)
		m.prove(t)
		m.observe(t, reopeningL1)
		m.forward.reach.Store(&memberReach{leader: reopeningL1, failures: 1})
		m.install()
		if !m.hold.reopening() {
			t.Fatal("a route with a failure since its last success ended the reopening")
		}
	})
	t.Run("the member becomes the leader during the reopening", func(t *testing.T) {
		leader := newReopeningLeader(t)
		m := newReopeningMember(t, leader, true)
		m.prove(t)
		m.observe(t, reopeningL1)
		m.install()
		if !m.hold.reopening() {
			t.Fatal("the reopening ended with no counted answer on the route")
		}
		m.observe(t, reopeningSelf)
		if m.hold.reopening() {
			t.Fatal("a member that leads with business open is still reopening")
		}
	})
	t.Run("the observed leader changes to one with no verdict yet", func(t *testing.T) {
		leader := newReopeningLeader(t)
		m := newReopeningMember(t, leader, true)
		m.observe(t, reopeningL1)
		m.probe(t, reopeningL1)
		m.observe(t, reopeningL2)
		m.prove(t)
		m.install()
		if !m.hold.reopening() {
			t.Fatal("L1's verdict ended the reopening while L2 leads")
		}
		m.probe(t, reopeningL2)
		if m.hold.reopening() {
			t.Fatal("L2's counted answer did not end the reopening")
		}
	})
	t.Run("no fresh observation", func(t *testing.T) {
		leader := newReopeningLeader(t)
		m := newReopeningMember(t, leader, true)
		m.prove(t)
		m.install()
		if !m.hold.reopening() {
			t.Fatal("a member with no leader observation ended the reopening")
		}
		if code, refusal := m.business(t); code != http.StatusServiceUnavailable || refusal != refusalClusterUpgrade {
			t.Fatalf("no_known_leader while reopening: %d %q", code, refusal)
		}
	})
	t.Run("a member that does not forward", func(t *testing.T) {
		m := newReopeningMember(t, newReopeningLeader(t), false)
		m.prove(t)
		m.install()
		if m.hold.reopening() {
			t.Fatal("a member with no member route waits for a route verdict it never gets")
		}
	})
}

// A forwarded request the leader serves ends the reopening; the leader's
// own settling refusals answer as the upgrade while the member reopens,
// and every other relayed code reaches the client as the leader gave it.
func TestRelayedAnswersDuringAReopening(t *testing.T) {
	for _, settling := range []string{refusalNoKnownLeader, refusalNotTheLeader, refusalPeerUndecided} {
		leader := newReopeningLeader(t)
		m := newReopeningMember(t, leader, true)
		m.prove(t)
		m.observe(t, reopeningL1)
		m.install()
		leader.answer(refusalNotTheLeader, settling)
		if code, refusal := m.business(t); code != http.StatusServiceUnavailable || refusal != refusalClusterUpgrade {
			t.Fatalf("relayed %s while reopening: %d %q", settling, code, refusal)
		}
		// The leader's own proof refusal is not the settling of a leader:
		// it reaches the client as the leader gave it.
		leader.answer(refusalNotTheLeader, refusalProofMissing)
		if code, refusal := m.business(t); code != http.StatusServiceUnavailable || refusal != refusalProofMissing {
			t.Fatalf("relayed proof_missing while reopening: %d %q", code, refusal)
		}
		if !m.hold.reopening() {
			t.Fatalf("a relayed refusal ended the reopening")
		}
		// A refusal that describes the leader keeps its code and does not
		// end this member's reopening.
		leader.answer(refusalNotTheLeader, refusalMemberRevoked)
		if code, refusal := m.business(t); code != http.StatusServiceUnavailable || refusal != refusalMemberRevoked || !m.hold.reopening() {
			t.Fatalf("relayed member_revoked while reopening: %d %q reopening=%t", code, refusal, m.hold.reopening())
		}
		leader.answer(refusalNotTheLeader, "")
		if code, refusal := m.business(t); code != http.StatusOK || refusal != "" {
			t.Fatalf("served through the leader: %d %q", code, refusal)
		}
		if m.hold.reopening() {
			t.Fatal("business served through the leader did not end the reopening")
		}
		leader.answer(refusalNotTheLeader, settling)
		if code, refusal := m.business(t); code != http.StatusServiceUnavailable || refusal != settling {
			t.Fatalf("relayed %s after the reopening: %d %q", settling, code, refusal)
		}
	}
}

// The member handler wires what rule 3 reads: the forwarder that serves now
// answers by the member's hold, and is the hold's route half. A forwarder
// without the hold would answer no_known_leader and leader_unreachable with
// their own codes while the member reopens.
func TestMemberHandlerWiresTheUpgradeHold(t *testing.T) {
	st, err := store.Open(t.TempDir()+"/wire.db", bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	hold := newClusterUpgradeHold(nil)
	business := &App{store: st, hub: hub.New(st, nil)}
	runtime := &memberRuntime{business: business, borrowed: true, refusals: newBusinessRefusals(), upgradeHold: hold, route: &memberRoute{},
		clock: new(memberClockVerdict), reach: new(memberReachVerdict)}
	business.ha = runtime
	business.memberHandler(http.NotFoundHandler())
	forward := runtime.forward
	if forward == nil || forward.hold != hold {
		t.Fatal("the member's forwarder does not answer by its upgrade hold")
	}
	// The verdicts are the member's too: a business stack rebuilt in the
	// process keeps them (GWKS-958, GWKS-959).
	if forward.clock != runtime.clock || forward.reach != runtime.reach {
		t.Fatal("the member's forwarder judges the clock or the route on its own")
	}
	hold.mu.Lock()
	route := hold.routeReady
	hold.mu.Unlock()
	if route == nil {
		t.Fatal("the hold has no route half")
	}
	// A routed forwarder that observes another leader and has no verdict
	// on it: the hold's route half must be this forwarder's.
	forward.id, forward.server = reopeningSelf, &http.Server{}
	forward.peerTLS = func(context.Context, uint64, string) (*tls.Config, error) { return &tls.Config{}, nil }
	forward.observed.Store(&memberLeaderObservation{leader: reopeningL1, at: time.Now()})
	if route() {
		t.Fatal("the route half is not the forwarder serving now")
	}
	forward.reach.Store(&memberReach{leader: reopeningL1})
	forward.counted.Store(reopeningL1) // as this generation's own probe records it
	if !route() {
		t.Fatal("the route half ignores the forwarder's verdict")
	}
}

// Activation installs the generation under its phaseMu, and the hold asks
// the gate there. The proof's deadline passing between activation's last
// check and the install must not run a close from inside that lock: the
// close (closeBusinessAdmission) takes phaseMu too, and the member would
// stay closed until restarted.
func TestInstallingDuringAReopeningRunsNoClose(t *testing.T) {
	m := newReopeningMember(t, nil, false)
	clock := &upgradeClock{at: time.Now()}
	eligibility := newMaterialEligibility(clock.now, func(context.Context) (bool, error) { return true, nil }, time.Hour)
	if ready, err := eligibility.Reprove(t.Context()); !ready || err != nil {
		t.Fatal(ready, err)
	}
	m.gate.setMaterialEligibility(eligibility)
	var closes []admissionCloseCause
	var mu sync.Mutex
	eligibility.SetOnInvalidated(func(cause admissionCloseCause) {
		mu.Lock()
		closes = append(closes, cause)
		mu.Unlock()
	})
	clock.set(clock.now().Add(2 * time.Hour))
	m.install()
	mu.Lock()
	defer mu.Unlock()
	if len(closes) != 0 {
		t.Fatalf("installing the generation ran closes %v from inside the activation lock", closes)
	}
	if !m.hold.reopening() {
		t.Fatal("an expired proof counted as business open")
	}
}

// A renewal with no answer is no verdict, even when it is this process'
// first (no earlier proof to carry): the reopening holds. An answer that
// refuses this member ends it.
func TestAnUnansweredProofDoesNotEndAReopening(t *testing.T) {
	for _, c := range []struct {
		name    string
		answer  func() (bool, error)
		reopens bool
	}{
		{"no answer", func() (bool, error) { return false, context.DeadlineExceeded }, true},
		{"a negative answer", func() (bool, error) { return false, nil }, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := newReopeningMember(t, nil, false)
			a := &App{memberState: memberState{businessHTTP: m.gate}}
			eligibility := newMaterialEligibility(nil, func(context.Context) (bool, error) { return c.answer() }, time.Hour)
			eligibility.SetOnInvalidated(a.closeBusinessAdmission)
			eligibility.SetUpgradeHold(m.hold)
			m.gate.setMaterialEligibility(eligibility)
			_, _ = eligibility.Reprove(t.Context())
			if got := m.hold.reopening(); got != c.reopens {
				t.Fatalf("reopening = %t, want %t", got, c.reopens)
			}
		})
	}
}

// The leader saying it does not admit this member is about this member: it
// ends the reopening at once and reaches the client as the leader gave it.
func TestARelayedRefusalOfThisMemberEndsAReopening(t *testing.T) {
	leader := newReopeningLeader(t)
	m := newReopeningMember(t, leader, true)
	m.prove(t)
	m.observe(t, reopeningL1)
	m.install()
	leader.answer(refusalNotTheLeader, refusalPeerNotAdmitted)
	if code, refusal := m.business(t); code != http.StatusServiceUnavailable || refusal != refusalPeerNotAdmitted {
		t.Fatalf("relayed forward_peer_not_admitted: %d %q", code, refusal)
	}
	if m.hold.reopening() {
		t.Fatal("the leader refusing this member did not end the reopening")
	}
}
