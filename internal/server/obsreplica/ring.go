package obsreplica

import "slices"

// RingTargets computes the deterministic ordered failover target list for
// sender selfID among cluster memberIDs (ADR 0155 decision 2).
//
// Given sorted unique positive member IDs [m_0, m_1, ..., m_{n-1}] (n >= 2):
//   - Primary buddy (targets[0]) is m_{(i+1)%n} (ring A->B, B->C, C->A), so
//     each member m_j holds a live replica of its predecessor m_{(j-1+n)%n}
//     for 2 total copies across the cluster.
//   - Subsequent targets are m_{(i+2)%n}, ..., m_{(i+n-1)%n} for automatic
//     failover on 507 OBSERVABILITY_REPLICA_STORAGE_LOW or >2m peer outage.
//   - For n <= 1 (or when selfID is not present), returns nil (zero replication).
func RingTargets(memberIDs []uint64, selfID uint64) []uint64 {
	if selfID == 0 || len(memberIDs) < 2 {
		return nil
	}
	sorted := normalizedMembers(memberIDs)
	if len(sorted) < 2 {
		return nil
	}
	idx := slices.Index(sorted, selfID)
	if idx < 0 {
		return nil
	}
	n := len(sorted)
	targets := make([]uint64, 0, n-1)
	for step := 1; step < n; step++ {
		targets = append(targets, sorted[(idx+step)%n])
	}
	return targets
}

// PrimaryBuddy returns the deterministic primary replication target for selfID
// in memberIDs, or 0 when no replication should occur (n <= 1 or selfID absent).
func PrimaryBuddy(memberIDs []uint64, selfID uint64) uint64 {
	targets := RingTargets(memberIDs, selfID)
	if len(targets) == 0 {
		return 0
	}
	return targets[0]
}

// Predecessor returns the origin member ID that selfID is the primary buddy
// for in memberIDs (m_{(i-1+n)%n}), or 0 when n <= 1 or selfID is absent.
func Predecessor(memberIDs []uint64, selfID uint64) uint64 {
	if selfID == 0 || len(memberIDs) < 2 {
		return 0
	}
	sorted := normalizedMembers(memberIDs)
	if len(sorted) < 2 {
		return 0
	}
	idx := slices.Index(sorted, selfID)
	if idx < 0 {
		return 0
	}
	n := len(sorted)
	return sorted[(idx-1+n)%n]
}

func normalizedMembers(memberIDs []uint64) []uint64 {
	out := make([]uint64, 0, len(memberIDs))
	for _, id := range memberIDs {
		if id != 0 {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}
