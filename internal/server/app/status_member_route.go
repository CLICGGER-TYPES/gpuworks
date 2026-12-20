//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"sort"
	"time"

	"gpuworks.ai/gpuworks/internal/server/enrollment"
)

// statusMemberRoute is what one member answered the member route question
// (GWKS-932). unknown says why there is no answer; it is empty when the member
// answered (route may still be nil when the member leads or has no verdict).
type statusMemberRoute struct {
	route   *enrollment.ClusterMemberRoute
	unknown string
}

// statusMemberRouteAsk asks one member's enrollment listener; tests replace it.
var statusMemberRouteAsk = askClusterMemberRoute

func askClusterMemberRoute(ctx context.Context, s clusterStatus, origin, key string, timeout time.Duration) statusMemberRoute {
	if !enrollment.CanonicalEnrollmentOrigin(origin) || len(s.cert) == 0 || len(s.key) == 0 {
		return statusMemberRoute{unknown: "not asked"}
	}
	client, err := enrollment.NewClient(origin+enrollmentCertificatePath, s.clusterID, s.pin, s.protocol)
	if err != nil {
		return statusMemberRoute{unknown: "not asked"}
	}
	defer client.Close()
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	route, err := client.ClusterMemberRoute(callCtx, s.cert, s.key, key)
	switch {
	case errors.Is(err, enrollment.ErrMemberRouteQuestionUnknown):
		return statusMemberRoute{unknown: "its program does not know the question"}
	case err != nil:
		return statusMemberRoute{unknown: "no answer"}
	}
	return statusMemberRoute{route: route}
}

// observeMemberRoutes asks this member and each peer over its enrollment
// listener for its existing verdict on the member route to the leader.
func (s *clusterStatus) observeMemberRoutes(ctx context.Context, timeout time.Duration) {
	origin := s.publicURL
	if origin == "" && s.enrollmentListen != "" {
		origin = "https://" + s.enrollmentListen
	}
	own, err := statusMemberKeyFingerprint(s.cert, s.key)
	if err != nil {
		own = ""
	}
	s.memberRoute = statusMemberRouteAsk(ctx, *s, origin, own, timeout)
	for i := range s.peers {
		if ctx.Err() != nil {
			s.peers[i].memberRoute = statusMemberRoute{unknown: "not asked"}
			continue
		}
		if s.peers[i].origin == "" {
			s.peers[i].memberRoute = statusMemberRoute{unknown: "not asked"}
			continue
		}
		if db := s.peers[i].database; db != "" && db != "open" {
			s.peers[i].memberRoute = statusMemberRoute{unknown: "not asked: its database is " + db}
			continue
		}
		s.peers[i].memberRoute = statusMemberRouteAsk(ctx, *s, s.peers[i].origin, s.peers[i].key, timeout)
	}
}

func (s clusterStatus) memberRouteMatchesLeader(route *enrollment.ClusterMemberRoute) bool {
	if route == nil || !route.Down {
		return false
	}
	return s.leaderID != 0 && route.LeaderID == s.leaderID
}

// selfMemberRouteDownToLeader reports that this member's own member route to
// the observed leader is judged down (by its own memberReachVerdict, or by a
// leader_unreachable refusal while a remote live leader is observed). When no
// leader is observed (s.leaderID == 0), a stale verdict for a prior leader
// belongs to a leaderless handover, not a cut route to a live leader.
func (s clusterStatus) selfMemberRouteDownToLeader() bool {
	if s.leaderID == 0 || s.leaderID == s.id {
		return false
	}
	if s.memberRouteMatchesLeader(s.memberRoute.route) {
		return true
	}
	return s.businessRefusal == refusalLeaderUnreachable
}

// peerMemberRouteDown reports that peer's Reachability row should show the
// member route as down: either this member's own route to peer (the leader) is
// judged down, or peer itself reports its member route to the leader is down.
func (s clusterStatus) peerMemberRouteDown(peer statusPeer) bool {
	if s.selfMemberRouteDownToLeader() && s.leaderID != 0 && peer.id == s.leaderID {
		return true
	}
	return s.memberRouteMatchesLeader(peer.memberRoute.route)
}

// routeDownVoters lists live voters whose database port is open (not already
// counted as unreachable or silent) but whose member route to the live leader
// is judged down, including this member itself when its own route to the
// leader is judged down.
func (s clusterStatus) routeDownVoters() []statusMember {
	byID := make(map[uint64]statusPeer, len(s.peers))
	for _, peer := range s.peers {
		byID[peer.id] = peer
	}
	var down []statusMember
	for _, member := range s.members {
		if member.source != "live raft" || member.role != "voter" {
			continue
		}
		if member.id == s.id {
			if s.selfMemberRouteDownToLeader() {
				down = append(down, member)
			}
			continue
		}
		peer, ok := byID[member.id]
		if !ok {
			continue
		}
		if peer.database == "connection refused" || peer.database == "unreachable" || peer.database == "timed out" {
			continue
		}
		if s.memberRouteMatchesLeader(peer.memberRoute.route) {
			down = append(down, member)
		}
	}
	sort.Slice(down, func(i, j int) bool { return down[i].id < down[j].id })
	return down
}
