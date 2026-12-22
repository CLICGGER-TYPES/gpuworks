//go:build linux && dqlite

package materials

import (
	"slices"

	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
)

// SameMembersAsideFromRoles reports two observations of the same members,
// in the same order, with the same IDs, addresses, keys and source
// addresses, whatever database role each holds. Under ADR 0137 decision 21,
// a role-only change between a proof's opening and closing grants is an
// interruption (not a verdict and not a pass with a stale voter set).
func SameMembersAsideFromRoles(previous, current []materialmodel.ClusterTransportMember) bool {
	return slices.EqualFunc(previous, current, sameMemberAsideFromRole)
}

func sameMemberAsideFromRole(previous, current materialmodel.ClusterTransportMember) bool {
	previous.Role, current.Role = "", ""
	return previous == current
}

func SameCountedAsideFromRoles(previous, current []cluster.Member) bool {
	return slices.EqualFunc(previous, current, func(a, b cluster.Member) bool {
		a.Role, b.Role = "", ""
		return a == b
	})
}

func ObservedCountedOnlyShrinkOrGrow(previous, current []cluster.Member) bool {
	if len(previous) == 0 || len(current) == 0 || len(previous) == len(current) {
		return false
	}
	if len(current) < len(previous) {
		seen := make(map[uint64]struct{}, len(previous))
		for _, m := range previous {
			seen[m.ID] = struct{}{}
		}
		for _, m := range current {
			if _, ok := seen[m.ID]; !ok {
				return false
			}
		}
		return true
	}
	now := make(map[uint64]cluster.Member, len(current))
	for _, m := range current {
		now[m.ID] = m
	}
	for _, m := range previous {
		seen, ok := now[m.ID]
		if !ok || seen.Address != m.Address {
			return false
		}
	}
	return true
}

// ObservedMembersOnlyShrink reports a loss of previously observed members.
// A shorter set whose IDs all came from the previous observation is not a new
// publisher. Callers still run the next proof; a definitive failure can close.
func ObservedMembersOnlyShrink(previous, current []materialmodel.ClusterTransportMember) bool {
	if len(previous) == 0 || len(current) == 0 || len(current) >= len(previous) {
		return false
	}
	seen := make(map[uint64]struct{}, len(previous))
	for _, member := range previous {
		seen[member.ID] = struct{}{}
	}
	for _, member := range current {
		if _, ok := seen[member.ID]; !ok {
			return false
		}
	}
	return true
}

// ObservedMembersOnlyGrow reports members that joined around an unchanged
// observation: every previously observed member is still there with the same
// record, and there are more. A member that joins holds no material yet and
// publishes none that the proof read; it is no verdict on the proof
// (ADR 0095 decision 16). A changed record of a known member is not growth;
// a changed role alone is no change of the record.
func ObservedMembersOnlyGrow(previous, current []materialmodel.ClusterTransportMember) bool {
	if len(previous) == 0 || len(current) <= len(previous) {
		return false
	}
	now := make(map[uint64]materialmodel.ClusterTransportMember, len(current))
	for _, member := range current {
		now[member.ID] = member
	}
	for _, member := range previous {
		if seen, ok := now[member.ID]; !ok || !sameMemberAsideFromRole(member, seen) {
			return false
		}
	}
	return true
}

// ReplicationFailureInvalidates reports whether a failed pass, probe
// or check closes the member: its outcome is not pending
// (PassOutcomeOf). Background contention is not evidence that
// material changed; a pending failure grants no authority and does not
// change the finite lifetime of the last complete proof.
func ReplicationFailureInvalidates(err error) bool {
	return err != nil && PassOutcomeOf(err).closes()
}
