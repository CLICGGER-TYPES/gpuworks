//go:build linux && dqlite

package app

import (
	"fmt"
	"os"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster/identity"
)

// statusJoinGrace is how long after its transport policy last changed a
// cluster is still read as being formed. An admission changes the policy; the
// admitted member reaches the membership, and then its vote, some seconds
// later, and an installation goes on to restart each joined member under its
// service. Nothing this report can read tells an admitted member that has not
// arrived yet from one that left and kept its admission, so the age of the
// policy decides. Installations observed on fast disks took six to eight
// seconds from the last admission to membership and up to 105 seconds to the
// last restart; the bound is kept well above that for slow storage.
const statusJoinGrace = 5 * time.Minute

// observeTransportPolicy reads what this member's transport policy says about
// the cluster's admissions: how many member keys it names, how many of them
// are revoked, and when it last changed. The policy keeps the key of a member
// that left. An unreadable policy leaves all three zero.
func (s *clusterStatus) observeTransportPolicy(cfg Config) {
	path, _, err := ClusterTransportPolicyPath(cfg)
	if err != nil {
		return
	}
	policy, err := identity.LoadTransportPolicy(path)
	if err != nil {
		return
	}
	info, err := os.Lstat(path)
	if err != nil {
		return
	}
	s.enrolledKeys = len(policy.AllowedKeys) + len(policy.RevokedKeys)
	s.revokedKeys = len(policy.RevokedKeys)
	s.policyChanged = info.ModTime()
}

// liveMembers counts the members the leader reported. The cluster.yaml cache
// can trail a cluster that has since changed, so it is never counted.
func (s clusterStatus) liveMembers() int {
	live := 0
	for _, member := range s.members {
		if member.source == "live raft" {
			live++
		}
	}
	return live
}

// forming reports a cluster whose newest admission may still be on its way
// into the membership, or whose installation may still be starting its
// members: no member key was ever revoked, and the policy changed within
// statusJoinGrace of now. Once a key is revoked a member has left, and what
// the cluster lacks is no longer an installation in progress.
func (s clusterStatus) forming(now time.Time) bool {
	return s.enrolledKeys > 0 && s.revokedKeys == 0 && !s.policyChanged.IsZero() && now.Sub(s.policyChanged) < statusJoinGrace
}

// voterAnswers classifies the other voters the leader reported by what their
// database port did when this member connected to it. unreachable are the
// ones that said no: the connection was refused, or the network reported the
// host as unreachable. silent are the ones that gave no answer within the
// command's timeout. That is what a host that is down looks like, since the
// kernel keeps retrying such a connection, but it is weaker evidence: the
// packets may have been lost. The kernel of a running member completes the
// connection whatever its disk is doing, so a storage stall puts a voter in
// neither group; a member whose processes are frozen still answers.
func (s clusterStatus) voterAnswers() (unreachable, silent int) {
	database := make(map[uint64]string, len(s.peers))
	for _, peer := range s.peers {
		database[peer.id] = peer.database
	}
	for _, member := range s.members {
		if member.source != "live raft" || member.role != "voter" || member.id == s.id {
			continue
		}
		switch database[member.id] {
		case "connection refused", "unreachable":
			unreachable++
		case "timed out":
			silent++
		}
	}
	return unreachable, silent
}

// toleratesLosing reports that the voters left after missing of them are gone
// would still hold a majority once one more stopped.
func (s clusterStatus) toleratesLosing(missing int) bool {
	return (s.voters-missing-1)*2 > s.voters
}

// faultToleranceVerdict is the verdict behind the "Fault tolerant" line. A
// voter that is unreachable cannot be the one the cluster loses next; one
// that only gave no answer in time leaves the question open.
func (s clusterStatus) faultToleranceVerdict() ClusterFaultTolerance {
	unreachable, silent := s.voterAnswers()
	routeDown := len(s.routeDownVoters())
	if !s.faultTolerant || !s.toleratesLosing(unreachable+routeDown) {
		return ClusterNotTolerant
	}
	if !s.toleratesLosing(unreachable + routeDown + silent) {
		return ClusterToleranceUnverified
	}
	return ClusterTolerant
}

// faultTolerance words the "Fault tolerant" line from its verdict.
func (s clusterStatus) faultTolerance() string {
	switch s.faultToleranceVerdict() {
	case ClusterTolerant:
		return "true"
	case ClusterToleranceUnverified:
		_, silent := s.voterAnswers()
		return "unverified (" + s.silentVoters(silent) + ")"
	default:
		return "false"
	}
}

func (s clusterStatus) silentVoters(silent int) string {
	return fmt.Sprintf("%d of %d voters did not answer within %s", silent, s.voters, s.probeTimeout)
}

// shortfall says why a cluster whose business answers is still not at full
// strength; its kind is ClusterShortfallNone when it is, or when that cannot
// be told.
//
// Only the membership the leader reported counts. A single member is not a
// cluster yet, and a cluster that is still being formed is not short of
// anything (see forming). Otherwise fewer than three voters is short, except
// in a cluster of two with no more keys enrolled than it has members: an
// installation between its second and third member. With three voters or
// more it is short when one of them is unreachable or gave no answer in
// time (see voterAnswers).
func (s clusterStatus) shortfall(now time.Time) ClusterShortfall {
	live := s.liveMembers()
	if live < 2 || s.forming(now) {
		return ClusterShortfall{}
	}
	if s.voters < 3 {
		if live == 2 && s.enrolledKeys <= live {
			return ClusterShortfall{}
		}
		return ClusterShortfall{Kind: ClusterShortfallFewVoters, Voters: s.voters, Members: live}
	}
	unreachable, silent := s.voterAnswers()
	routeDown := len(s.routeDownVoters())
	if unreachable == 0 && silent == 0 && routeDown == 0 {
		return ClusterShortfall{}
	}
	return ClusterShortfall{Kind: ClusterShortfallVotersMissing, Voters: s.voters, Members: live, Unreachable: unreachable, Silent: silent, RouteDown: routeDown}
}

// membershipShortfall words shortfall for the report's "Overall" line, or
// returns "" when the cluster is short of nothing.
func (s clusterStatus) membershipShortfall(now time.Time) string {
	short := s.shortfall(now)
	switch short.Kind {
	case ClusterShortfallFewVoters:
		voters := "voters"
		if short.Voters == 1 {
			voters = "voter"
		}
		return fmt.Sprintf("%d %s among %d members, not fault tolerant", short.Voters, voters, short.Members)
	case ClusterShortfallVotersMissing:
		var reasons []string
		if short.Unreachable > 0 {
			reasons = append(reasons, fmt.Sprintf("%d of %d voters unreachable", short.Unreachable, short.Voters))
		}
		if short.RouteDown > 0 {
			downVoters := s.routeDownVoters()
			if len(downVoters) > 0 {
				names := make([]string, 0, len(downVoters))
				for _, m := range downVoters {
					names = append(names, formatStatusVoter(m))
				}
				reasons = append(reasons, fmt.Sprintf("%d of %d voters member route down (%s)", short.RouteDown, short.Voters, strings.Join(names, ", ")))
			} else {
				reasons = append(reasons, fmt.Sprintf("%d of %d voters member route down", short.RouteDown, short.Voters))
			}
		}
		if short.Silent > 0 {
			reasons = append(reasons, s.silentVoters(short.Silent))
		}
		switch {
		case !s.toleratesLosing(short.Unreachable + short.RouteDown):
			reasons = append(reasons, "not fault tolerant")
		case !s.toleratesLosing(short.Unreachable + short.RouteDown + short.Silent):
			reasons = append(reasons, "fault tolerance unverified")
		}
		return strings.Join(reasons, ", ")
	default:
		return ""
	}
}

// handoverDegradedReason reports why a listening member whose business probe
// returned a transient leadership-handover refusal is degraded rather than
// not ready (GWKS-1028). It requires a reachable voting majority so a member
// that has lost quorum or whose own gate is closed still reports not ready.
func (s clusterStatus) handoverDegradedReason() string {
	if s.selfMemberRouteDownToLeader() {
		return ""
	}
	if s.httpAddr == "" || (s.business != "member business service is not ready" && s.business != "HTTP 503") || s.httpState != "listening" || s.database != "listening" || s.sync == "not replicating" {
		return ""
	}
	cause := s.handoverRefusalCause()
	if cause == "" {
		return ""
	}
	live := s.liveMembers() > 0
	if live && s.roleSource != "live raft" {
		return ""
	}
	peerDB := make(map[uint64]string, len(s.peers))
	for _, peer := range s.peers {
		peerDB[peer.id] = peer.database
	}
	totalVoters, reachableVoters := 0, 0
	var unreachable, silent []string
	for _, member := range s.members {
		if live && member.source != "live raft" {
			continue
		}
		if member.role != "voter" {
			continue
		}
		totalVoters++
		if member.id == s.id {
			reachableVoters++
			continue
		}
		switch peerDB[member.id] {
		case "open":
			reachableVoters++
		case "connection refused", "unreachable":
			unreachable = append(unreachable, formatStatusVoter(member))
		case "timed out":
			silent = append(silent, formatStatusVoter(member))
		}
	}
	if totalVoters < 2 || reachableVoters*2 <= totalVoters {
		return ""
	}
	parts := []string{cause}
	if len(unreachable) > 0 || len(silent) > 0 {
		var missing []string
		if len(unreachable) > 0 {
			missing = append(missing, fmt.Sprintf("%d of %d voters unreachable (%s)", len(unreachable), totalVoters, strings.Join(unreachable, ", ")))
		}
		if len(silent) > 0 {
			if s.probeTimeout > 0 {
				missing = append(missing, fmt.Sprintf("%d of %d voters did not answer within %s (%s)", len(silent), totalVoters, s.probeTimeout, strings.Join(silent, ", ")))
			} else {
				missing = append(missing, fmt.Sprintf("%d of %d voters did not answer (%s)", len(silent), totalVoters, strings.Join(silent, ", ")))
			}
		}
		switch {
		case (totalVoters-len(unreachable)-1)*2 <= totalVoters:
			missing = append(missing, "not fault tolerant")
		case (totalVoters-len(unreachable)-len(silent)-1)*2 <= totalVoters:
			missing = append(missing, "fault tolerance unverified")
		}
		parts = append(parts, strings.Join(missing, ", "))
	} else if shortfall := s.membershipShortfall(s.observedAt); shortfall != "" {
		parts = append(parts, shortfall)
	}
	return strings.Join(parts, "; ")
}

func (s clusterStatus) handoverRefusalCause() string {
	switch s.businessRefusal {
	case refusalNoKnownLeader:
		return "leadership handover: no known leader"
	case refusalLeaderUnreachable:
		return "leadership handover: leader unreachable"
	case refusalNotTheLeader:
		return "leadership handover: member is no longer the leader"
	case refusalBusinessReadsUnavailable, refusalRequestDeadline:
		if s.leader == "not observed" {
			return "leadership handover: no known leader"
		}
		return ""
	default:
		return ""
	}
}

func formatStatusVoter(member statusMember) string {
	if member.address == "" {
		return fmt.Sprintf("%d", member.id)
	}
	return fmt.Sprintf("%d %s", member.id, member.address)
}
