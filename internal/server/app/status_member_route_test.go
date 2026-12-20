//go:build linux && dqlite

package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/enrollment"
)

func TestStatusSurfacesCutMemberRouteAcrossAllMembers(t *testing.T) {
	leaderDB, stopLeader := openStatusPort(t)
	t.Cleanup(stopLeader)
	cutDB, stopCut := openStatusPort(t)
	t.Cleanup(stopCut)
	otherDB, stopOther := openStatusPort(t)
	t.Cleanup(stopOther)

	const (
		leaderOrigin = "https://127.0.0.1:19441"
		cutOrigin    = "https://127.0.0.1:19442"
		otherOrigin  = "https://127.0.0.1:19443"
	)

	members := []enrollment.ClusterMember{
		{ID: 1, Address: leaderDB, Role: "voter", EnrollmentOrigin: leaderOrigin},
		{ID: 2, Address: cutDB, Role: "voter", EnrollmentOrigin: cutOrigin},
		{ID: 3, Address: otherDB, Role: "voter", EnrollmentOrigin: otherOrigin},
	}
	quorum := enrollment.ClusterQuorumFacts{
		LeaderID:           1,
		Term:               5,
		Index:              42,
		ConfigurationIndex: 3,
		Members:            members,
	}

	writeMemberRoot := func(t *testing.T, selfID int, selfDB, selfOrigin string) string {
		t.Helper()
		root := writeStatusRaft(t, statusIdentity(selfID, selfDB, 0), statusMembers(
			statusIdentity(1, leaderDB, 0),
			statusIdentity(2, cutDB, 0),
			statusIdentity(3, otherDB, 0),
		), map[string]string{"metadata1": "m", "0000000000000001-0000000000000001": "s"})
		writeStatusEnrollment(t, root, strings.TrimPrefix(selfOrigin, "https://"))
		return root
	}

	prevFetch, prevProof, prevRoute := statusQuorumFetch, statusQuorumProofRead, statusMemberRouteAsk
	t.Cleanup(func() {
		statusQuorumFetch, statusQuorumProofRead, statusMemberRouteAsk = prevFetch, prevProof, prevRoute
	})
	statusQuorumFetch = func(context.Context, clusterStatus, time.Duration) (enrollment.ClusterQuorumFacts, bool) {
		return quorum, true
	}
	statusQuorumProofRead = func(context.Context, Config, clusterStatus, time.Duration) (enrollment.ClusterQuorumFacts, bool) {
		return enrollment.ClusterQuorumFacts{}, false
	}

	cutDown := true
	since := time.Now().UTC().Add(-15 * time.Second)
	statusMemberRouteAsk = func(_ context.Context, _ clusterStatus, origin, _ string, _ time.Duration) statusMemberRoute {
		switch origin {
		case cutOrigin:
			if cutDown {
				return statusMemberRoute{route: &enrollment.ClusterMemberRoute{
					LeaderID:     1,
					Down:         true,
					Refusal:      refusalLeaderUnreachable,
					Failures:     4,
					FailingSince: &since,
				}}
			}
			return statusMemberRoute{route: &enrollment.ClusterMemberRoute{LeaderID: 1, Down: false}}
		case otherOrigin:
			return statusMemberRoute{route: &enrollment.ClusterMemberRoute{LeaderID: 1, Down: false}}
		case leaderOrigin:
			return statusMemberRoute{}
		default:
			return statusMemberRoute{unknown: "not asked"}
		}
	}

	cutReadyz := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if cutDown {
			w.Header().Set(businessRefusalHeader, refusalLeaderUnreachable)
			answerNotReady(w)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write([]byte(`{"status":"ready"}`))
	}))
	t.Cleanup(cutReadyz.Close)
	healthyReadyz := statusReadyServer(t)

	// 1. Cut follower reports not ready naming leader_unreachable and marks the
	//    leader's row in Reachability with member route: down (leader_unreachable).
	cutRoot := writeMemberRoot(t, 2, cutDB, cutOrigin)
	cutReport, err := ObserveClusterStatus(context.Background(), Config{DataDir: cutRoot}, cutReadyz.Listener.Addr().String(), time.Second)
	if !errors.Is(err, ErrBusinessStatusNotReady) {
		t.Fatalf("cut follower err = %v, want ErrBusinessStatusNotReady\n%s", err, cutReport)
	}
	for _, want := range []string{
		"Overall: not ready (business: member business service is not ready; leader_unreachable: member route to leader 1 " + leaderDB + " is down)\n",
		"Fault tolerant: false\n",
		"Business refusal: leader_unreachable\n",
		"  1 " + leaderDB + " database: open ",
		"member route: down (leader_unreachable)\n",
	} {
		if !strings.Contains(cutReport, want) {
			t.Fatalf("cut follower report missing %q:\n%s", want, cutReport)
		}
	}
	for _, line := range strings.Split(cutReport, "\n") {
		if strings.HasPrefix(line, "  3 "+otherDB) && strings.Contains(line, "member route: down") {
			t.Fatalf("healthy sibling falsely marked route down on cut follower:\n%s", cutReport)
		}
	}

	// 2. Leader sees cut follower's member-route verdict: degraded, not fault
	//    tolerant, and Reachability marks follower 2 as member route: down.
	leaderRoot := writeMemberRoot(t, 1, leaderDB, leaderOrigin)
	leaderReport, err := ObserveClusterStatus(context.Background(), Config{DataDir: leaderRoot}, healthyReadyz, time.Second)
	if err != nil {
		t.Fatalf("leader ObserveClusterStatus error: %v\n%s", err, leaderReport)
	}
	for _, want := range []string{
		"Overall: degraded (business reads verified; 1 of 3 voters member route down (2 " + cutDB + "), not fault tolerant)\n",
		"Fault tolerant: false\n",
	} {
		if !strings.Contains(leaderReport, want) {
			t.Fatalf("leader report missing %q:\n%s", want, leaderReport)
		}
	}
	foundCutPeer := false
	for _, line := range strings.Split(leaderReport, "\n") {
		if strings.HasPrefix(line, "  2 "+cutDB) && strings.Contains(line, "member route: down (leader_unreachable)") {
			foundCutPeer = true
		}
		if strings.HasPrefix(line, "  3 "+otherDB) && strings.Contains(line, "member route: down") {
			t.Fatalf("healthy follower 3 falsely marked route down on leader:\n%s", leaderReport)
		}
	}
	if !foundCutPeer {
		t.Fatalf("leader Reachability did not mark cut follower 2 as member route down:\n%s", leaderReport)
	}

	// 3. Other healthy follower sees the same verdict for cut follower 2.
	otherRoot := writeMemberRoot(t, 3, otherDB, otherOrigin)
	otherReport, err := ObserveClusterStatus(context.Background(), Config{DataDir: otherRoot}, healthyReadyz, time.Second)
	if err != nil {
		t.Fatalf("other follower ObserveClusterStatus error: %v\n%s", err, otherReport)
	}
	for _, want := range []string{
		"Overall: degraded (business reads verified; 1 of 3 voters member route down (2 " + cutDB + "), not fault tolerant)\n",
		"Fault tolerant: false\n",
	} {
		if !strings.Contains(otherReport, want) {
			t.Fatalf("other follower report missing %q:\n%s", want, otherReport)
		}
	}

	// 4. Once the member route recovers, all three members report ready and fault tolerant.
	cutDown = false
	for name, tc := range map[string]struct {
		root string
		addr string
	}{
		"leader":         {leaderRoot, healthyReadyz},
		"cut follower":   {cutRoot, cutReadyz.Listener.Addr().String()},
		"other follower": {otherRoot, healthyReadyz},
	} {
		recovered, err := ObserveClusterStatus(context.Background(), Config{DataDir: tc.root}, tc.addr, time.Second)
		if err != nil {
			t.Fatalf("%s after recovery error: %v\n%s", name, err, recovered)
		}
		if !strings.Contains(recovered, "Overall: ready (business reads verified)\n") || !strings.Contains(recovered, "Fault tolerant: true\n") || strings.Contains(recovered, "member route: down") {
			t.Fatalf("%s did not return to ready/fault-tolerant after recovery:\n%s", name, recovered)
		}
	}
}

func TestMemberRouteVerdictForOlderLeaderDoesNotDegradeCurrentLeader(t *testing.T) {
	s := clusterStatus{
		id:            1,
		address:       "127.0.0.1:9001",
		role:          "voter",
		roleSource:    "live raft",
		voters:        3,
		faultTolerant: true,
		leaderID:      3,
		business:      "open",
		httpAddr:      "127.0.0.1:8800",
		observedAt:    time.Now(),
		members: []statusMember{
			{id: 1, address: "127.0.0.1:9001", role: "voter", voter: true, source: "live raft"},
			{id: 2, address: "127.0.0.1:9002", role: "voter", voter: true, source: "live raft"},
			{id: 3, address: "127.0.0.1:9003", role: "voter", voter: true, source: "live raft"},
		},
		peers: []statusPeer{
			{id: 2, address: "127.0.0.1:9002", database: "open", memberRoute: statusMemberRoute{route: &enrollment.ClusterMemberRoute{LeaderID: 1, Down: true, Refusal: refusalLeaderUnreachable}}},
			{id: 3, address: "127.0.0.1:9003", database: "open"},
		},
	}
	if s.faultToleranceVerdict() != ClusterTolerant {
		t.Fatalf("stale leader route-down degraded fault tolerance: %v", s.faultToleranceVerdict())
	}
	if got := s.shortfall(s.observedAt); got != (ClusterShortfall{}) {
		t.Fatalf("stale leader route-down created shortfall: %+v", got)
	}
	if report := s.format(); strings.Contains(report, "member route: down") {
		t.Fatalf("stale leader route-down printed in Reachability:\n%s", report)
	}
}

func TestMemberRuntimeMemberRouteObservationAndListenerPath(t *testing.T) {
	if !listenerObservationPath(enrollment.ClusterMemberRoutePath) {
		t.Fatalf("listenerObservationPath(%q) = false, want true", enrollment.ClusterMemberRoutePath)
	}
	rt := &memberRuntime{reach: new(memberReachVerdict)}
	if got := rt.memberRouteObservation(); got != nil {
		t.Fatalf("initial observation = %+v, want nil", got)
	}
	since := time.Date(2026, 12, 8, 2, 30, 0, 0, time.UTC)
	rt.reach.Store(&memberReach{leader: 1, failures: 2, down: true, failingSince: since})
	got := rt.memberRouteObservation()
	if got == nil || got.LeaderID != 1 || !got.Down || got.Refusal != refusalLeaderUnreachable || got.Failures != 2 || got.FailingSince == nil || !got.FailingSince.Equal(since) {
		t.Fatalf("down observation = %+v", got)
	}
	raw, err := json.Marshal(enrollment.ClusterMemberRouteResponse{MemberRoute: got})
	if err != nil || !strings.Contains(string(raw), `"refusal":"leader_unreachable"`) {
		t.Fatalf("marshaled response = %s, err = %v", raw, err)
	}
}

func TestStatusHandoverWithStaleMemberRouteDownVerdictStaysDegraded(t *testing.T) {
	selfDB, stopSelf := openStatusPort(t)
	t.Cleanup(stopSelf)
	aliveDB, stopAlive := openStatusPort(t)
	t.Cleanup(stopAlive)
	deadDB := closedStatusPort(t)

	const selfOrigin = "https://127.0.0.1:19452"
	root := writeStatusRaft(t, statusIdentity(2, selfDB, 0), statusMembers(
		statusIdentity(1, deadDB, 0),
		statusIdentity(2, selfDB, 0),
		statusIdentity(3, aliveDB, 0),
	), map[string]string{"metadata1": "m", "0000000000000001-0000000000000001": "s"})
	writeStatusEnrollment(t, root, strings.TrimPrefix(selfOrigin, "https://"))

	prevFetch, prevProof, prevRoute := statusQuorumFetch, statusQuorumProofRead, statusMemberRouteAsk
	t.Cleanup(func() {
		statusQuorumFetch, statusQuorumProofRead, statusMemberRouteAsk = prevFetch, prevProof, prevRoute
	})
	// Transient leaderless handover: no leader observed (leaderID == 0), while
	// 2 of 3 voters remain reachable and this follower still holds the stale
	// down verdict for the prior leader (1) per ADR 0106 decision 5.
	statusQuorumFetch = func(context.Context, clusterStatus, time.Duration) (enrollment.ClusterQuorumFacts, bool) {
		return enrollment.ClusterQuorumFacts{}, false
	}
	statusQuorumProofRead = func(context.Context, Config, clusterStatus, time.Duration) (enrollment.ClusterQuorumFacts, bool) {
		return enrollment.ClusterQuorumFacts{}, false
	}
	since := time.Now().UTC().Add(-5 * time.Second)
	statusMemberRouteAsk = func(_ context.Context, _ clusterStatus, origin, _ string, _ time.Duration) statusMemberRoute {
		if origin == selfOrigin {
			return statusMemberRoute{route: &enrollment.ClusterMemberRoute{
				LeaderID:     1,
				Down:         true,
				Refusal:      refusalLeaderUnreachable,
				Failures:     2,
				FailingSince: &since,
			}}
		}
		return statusMemberRoute{unknown: "not asked"}
	}

	for _, tc := range []struct {
		name         string
		refusal      string
		wantHandover string
	}{
		{"no_known_leader", refusalNoKnownLeader, "leadership handover: no known leader"},
		{"leader_unreachable", refusalLeaderUnreachable, "leadership handover: leader unreachable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set(businessRefusalHeader, tc.refusal)
				answerNotReady(w)
			}))
			defer srv.Close()

			report, err := ObserveClusterStatus(context.Background(), Config{DataDir: root}, srv.Listener.Addr().String(), time.Second)
			if err != nil {
				t.Fatalf("leaderless handover with stale route-down verdict returned error: %v\n%s", err, report)
			}
			want := "Overall: degraded (" + tc.wantHandover + "; 1 of 3 voters unreachable (1 " + deadDB + "), not fault tolerant)\n"
			if !strings.Contains(report, want) {
				t.Fatalf("missing %q:\n%s", want, report)
			}
		})
	}
}
