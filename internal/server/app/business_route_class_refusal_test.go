//go:build linux && dqlite

package app

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// A member that does not serve business refuses every class of business the
// same way (ADR 0109 decision 3): 503, the refusal code, Retry-After and
// Cache-Control: no-store, before any router is reached, so nothing is
// committed and the client may send it again. The states are those the
// cluster's faults put a member in, as member 1 of a three-member chain
// (member_chain_contract_test.go) sees them:
//
//   - no leader observed (an election; a member cut off from the others):
//     no_known_leader;
//   - a member cut off from the others whose proof is inside its readiness
//     margin: readyz proof_headroom, business no_known_leader;
//   - the route to the leader judged down (a member cut off from the leader
//     alone): leader_unreachable;
//   - the leader's route gone before the probes judge it (the leader's
//     process ended): the forward itself fails, leader_unreachable;
//   - a forward that reaches a member no longer leading: not_the_leader;
//   - the proof lapsed (a member that lost the majority): proof_expired on
//     the request that notices, proof_missing on every one after;
//   - the proof-expiry grace window (ADR 0109 decision 9): proof_expired,
//     on the member in it and relayed by a member that follows it;
//   - no business generation (a member starting again): no_business_generation;
//   - business closed for a cluster upgrade: cluster_upgrade with the
//     upgrade's JSON body, and for a console navigation its progress page.
//
// The member that a fault leaves alone (member 3) keeps serving through the
// leader meanwhile. proof_headroom is a readiness answer only (ADR 0109
// decisions 3 and 10): readyz refuses with it while business is answered as
// the leader state allows, so the margin is checked on readyz beside the
// business answers. The open leader and follower are the control: the same
// requests reach their routes on the router.
//
// The lapse, grace, no-generation and headroom codes are those outside a
// cluster upgrade with migrations: in one, ADR 0109 decision 13 answers them
// with cluster_upgrade instead. The proofs here never report peers waiting
// for a migration, so no state meets that rule. A leader unknown here is the
// member forward's observation; the readiness a member derives from its own
// database node's state (ADR 0109 decision 14) is outside this harness, so
// the readyz answers checked are those of the margin alone.
//
//	GPUWORKS_DQLITE_BIN=<gpuworks-dqlite> GPUWORKS_TEST_STRICT=1 CGO_ENABLED=0 \
//	  go test -tags=dqlite,nosqlite3 ./internal/server/app -count=1 -run '^TestEveryBusinessRouteClassRefusesRetryablyOnAClosedMember$'
func TestEveryBusinessRouteClassRefusesRetryablyOnAClosedMember(t *testing.T) {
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
	signer, session := memberAdminSession(t, st, "route-class-refusal")
	key, err := st.InTenant(store.DefaultTenantID).CreateAPIKey("route-class-refusal", 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, state := range routeClassStates {
		t.Run(state.name, func(t *testing.T) {
			c := newChainClusterOf(t, st, signer, state.base, chainShape{members: []uint64{1, 2, 3}, unprobed: state.unprobed, deps: withEveryBusinessMount})
			if state.setup != nil {
				state.setup(t, c)
			}
			for _, class := range businessRouteClasses {
				t.Run(class.name, func(t *testing.T) {
					for _, req := range class.requests {
						t.Run(req.name, func(t *testing.T) {
							t.Parallel()
							state.check(t, c, req, session, key)
						})
					}
				})
			}
			for _, after := range state.after {
				var problems []string
				resp, body := c.send(t, session, after.path)
				checkAnswer(resp, body, after.want, func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) })
				if len(problems) != 0 {
					t.Errorf("%s %s after the classes:\n%s", after.path.method, after.path.path, strings.Join(problems, "\n"))
				}
			}
		})
	}
}

// routeClassState is one state of member 1 and the answer every business
// request gets in it.
type routeClassState struct {
	name string
	// base is the chain state the cluster is built in, and setup what is
	// changed after.
	base     string
	unprobed bool
	setup    func(t *testing.T, c *chainCluster)
	// served is, in an open state, the member whose router serves business;
	// 0 refuses it with refusal.
	served  uint64
	refusal string
	// upgrade refuses with the cluster upgrade's answer instead.
	upgrade bool
	// peer is what member 3, which the fault leaves alone, answers
	// meanwhile; the zero value does not ask member 3.
	peer peerAnswer
	// after are answers member 1 gives once every class was sent.
	after []afterAnswer
}

// peerAnswer is member 3's answer: served by a member's router, or refused.
type peerAnswer struct {
	served  uint64
	refusal string
}

type afterAnswer struct {
	path chainPath
	want chainWant
}

var (
	readyzPath   = chainPath{method: http.MethodGet, path: "/api/v1/readyz"}
	businessRead = chainPath{method: http.MethodGet, path: "/api/v1/nodes", auth: true}
	// headroomReadyz: readiness refused while business is answered.
	headroomReadyz = afterAnswer{readyzPath, closedAnswer(refusalProofHeadroom)}

	routeClassStates = []routeClassState{
		{name: "open leader", base: stateLeader, served: 1},
		{name: "open follower", base: stateFollower, served: 2},
		{name: "no leader observed", base: stateLeaderUnknown, refusal: refusalNoKnownLeader, peer: peerAnswer{served: 2}},
		{name: "cut off in its readiness margin", base: stateLeaderUnknown, setup: enterReadinessMargin, refusal: refusalNoKnownLeader,
			peer: peerAnswer{served: 2}, after: []afterAnswer{headroomReadyz}},
		{name: "follower in its readiness margin", base: stateFollower, setup: enterReadinessMargin, served: 2,
			after: []afterAnswer{headroomReadyz, {businessRead, listed(2)}}},
		{name: "route to the leader judged down", base: stateForwardUnreachable, refusal: refusalLeaderUnreachable, peer: peerAnswer{served: 2}},
		{name: "leader's route gone before a verdict", base: stateForwardUnreachable, unprobed: true, refusal: refusalLeaderUnreachable, peer: peerAnswer{served: 2}},
		{name: "forwarded to a member that no longer leads", base: stateFollower, setup: leaderStepsAside, refusal: refusalNotTheLeader},
		// Which class request notices the lapse first is up to the
		// scheduler; every request after it finds the admission closed.
		{name: "proof lapsed", base: stateProofLapsed, refusal: refusalProofExpired + "|" + refusalProofMissing, peer: peerAnswer{served: 2},
			after: []afterAnswer{{businessRead, closedAnswer(refusalProofMissing)}}},
		{name: "proof-expiry grace window", base: stateProofGrace, refusal: refusalProofExpired, peer: peerAnswer{served: 2},
			after: []afterAnswer{{businessRead, closedAnswer(refusalProofExpired)}}},
		{name: "leader in its grace window", base: stateLeaderInGrace, refusal: refusalProofExpired, peer: peerAnswer{refusal: refusalProofExpired}},
		{name: "no business generation", base: stateNoGeneration, refusal: refusalNoGeneration, peer: peerAnswer{served: 2}},
		{name: "closed for a cluster upgrade", base: stateClusterUpgrade, upgrade: true, peer: peerAnswer{served: 2}},
	}
)

// closedAnswer is a closed member's refusal on the wire: the coded
// CLUSTER_MEMBER_NOT_READY body, the refusal code, and when to ask again
// (ADR 0147 decision 2).
func closedAnswer(refusal string) chainWant {
	return notReady(refusal)
}

// The cluster upgrade's answers: a coded JSON body in the refusal's shape
// (ADR 0147 decision 3 A: the body gains retry), and for a browser that
// opens the console the page that follows the upgrade's progress, byte for
// byte the one the member embeds.
var (
	upgradeAnswer = chainWant{status: http.StatusServiceUnavailable, refusal: refusalClusterUpgrade, noStore: true, retryAfter: "5", contentType: "application/json",
		body: `{"code":"CLUSTER_UPGRADE_IN_PROGRESS","error":"the control-plane cluster is being upgraded; the request was not processed","retry":true}` + "\n"}
	upgradeNavigation = func() chainWant { want := upgradePage; want.body = string(clusterUpgradePage); return want }()
)

func (s routeClassState) check(t *testing.T, c *chainCluster, req classRequest, session, key string) {
	var problems []string
	report := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	// served sends req without credentials, so that no handler acts on the
	// shared store, and requires that it reached its route on by's router:
	// any answer of the route, but not the router's own 404 or 405, which
	// say only the status text (api's routingError). A route may answer 404
	// itself, as an enrolment script without its token does.
	served := func(m *chainMember, by uint64) {
		resp, body := c.sendTo(t, m, "", classPath(req, "", ""))
		if got := resp.Header.Get(chainServedByHeader); got != fmt.Sprint(by) {
			report("member %d: served by member %q, want %d (status %d, refusal %q, body %.200q)", m.id, got, by, resp.StatusCode, resp.Header.Get(businessRefusalHeader), body)
		}
		if got := resp.Header.Get(businessRefusalHeader); got != "" {
			report("member %d: refusal %q on a request a router answered", m.id, got)
		}
		if routerMiss(resp.StatusCode, body) {
			report("member %d: status %d, the request did not reach its route (body %.200q)", m.id, resp.StatusCode, body)
		}
	}
	refused := func(m *chainMember, refusal string) {
		want := closedAnswer(refusal)
		switch {
		case s.upgrade && m.id == 1 && req.name == consoleNavigation.name:
			want = upgradeNavigation
		case s.upgrade && m.id == 1:
			want = upgradeAnswer
		}
		resp, body := c.sendTo(t, m, session, classPath(req, session, key))
		var own []string
		checkAnswer(resp, body, want, func(format string, args ...any) { own = append(own, fmt.Sprintf(format, args...)) })
		for _, problem := range own {
			report("member %d: %s", m.id, problem)
		}
	}
	switch {
	case s.peer.served != 0:
		served(c.member(3), s.peer.served)
	case s.peer.refusal != "":
		refused(c.member(3), s.peer.refusal)
	}
	if s.served != 0 {
		served(c.member(1), s.served)
	} else {
		refused(c.member(1), s.refusal)
	}
	if len(problems) != 0 {
		t.Errorf("%s %s:\n%s", req.method, req.path, strings.Join(problems, "\n"))
	}
}

// classPath is req as the chain sends it, with its credential when session
// or key is given.
func classPath(req classRequest, session, key string) chainPath {
	header := map[string]string{}
	for name, value := range req.header {
		header[name] = value
	}
	switch req.credential {
	case credentialKey:
		if key != "" {
			header["Authorization"] = "Bearer " + key
		}
	case credentialBadKey:
		if key != "" {
			header["Authorization"] = "Bearer gw-not-a-key-of-this-store"
		}
	}
	return chainPath{name: req.name, method: req.method, path: req.path, body: req.body, header: header,
		auth: req.credential == credentialSession && session != ""}
}

// enterReadinessMargin gives member 1 a proof that is valid with less than
// the readiness margin left, as a member whose renewals stopped succeeding
// has W - M after its last success (ADR 0109 decision 10).
func enterReadinessMargin(t *testing.T, c *chainCluster) {
	t.Helper()
	m := c.member(1)
	var offset atomic.Int64
	started := time.Now()
	proof := newMaterialEligibility(func() time.Time { return started.Add(time.Duration(offset.Load())) },
		func(context.Context) (bool, error) { return true, nil }, time.Hour)
	if ready, err := proof.Reprove(t.Context()); !ready || err != nil {
		t.Fatalf("member 1's proof: %t %v", ready, err)
	}
	_, _, remaining := proof.eligibleForResult(0)
	offset.Store(int64(remaining - proof.readinessMargin()/2))
	if ready, reason, _ := proof.readiness(); ready || reason != "headroom" || !proof.Eligible() {
		t.Fatalf("member 1's proof is not in its readiness margin: ready %t (%s), eligible %t", ready, reason, proof.Eligible())
	}
	m.proof = proof
	m.gate.setMaterialEligibility(proof)
	business := m.runtime.business
	business.materialEligibilityMu.Lock()
	business.materialEligibility = proof
	business.materialEligibilityMu.Unlock()
}

// leaderStepsAside has member 2 see member 1 lead while member 1 still sees
// member 2: what member 1 forwards reaches a member that no longer leads.
func leaderStepsAside(t *testing.T, c *chainCluster) {
	t.Helper()
	m := c.member(2)
	m.leader.Store(1)
	until(t, "member 2 observing member 1 lead", func() bool {
		leader, known := m.runtime.forward.observedLeader()
		return known && leader == 1
	})
}
