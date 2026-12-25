//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/clustermembers"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// clusterMembershipService constructs the clustermembers.Service bound to this
// member's database node, admissions-with-windows reader, membership change,
// and revocation delivery confirmation.
func clusterMembershipService(st *store.Store, bundle *enrollmentBundle) *clustermembers.Service {
	node, ok := st.ClusterMembershipNode()
	if !ok || bundle == nil {
		return nil
	}
	clusterID := bundle.info.ClusterID
	admissions := func(ctx context.Context) ([]clustermembers.Admission, error) {
		rows, err := st.ClusterAdmissionsWithWindows(ctx, clusterID)
		if err != nil {
			return nil, err
		}
		out := make([]clustermembers.Admission, 0, len(rows))
		for _, row := range rows {
			out = append(out, clustermembers.Admission{
				KeyFingerprint:         row.KeyFingerprint,
				Address:                row.Address,
				MemberID:               uint64(row.MemberID),
				AdmittedAt:             row.AdmittedAt,
				ReadWindowEndsAt:       row.ReadWindowEndsAt,
				ReplacesKeyFingerprint: row.ReplacesKeyFingerprint,
				RevokedAt:              row.RevokedAt,
			})
		}
		return out, nil
	}
	return clustermembers.New(clusterID, node, admissions, newMembershipChangeOn(node, st, clusterID), revocationDelivery(st, bundle))
}

// isKeyLiveClusterMember reports whether the verified key fingerprint belongs
// to a live cluster member in Raft membership (or cannot be ruled out).
// First-time origin registration by a joining non-member returns false so it
// does not spuriously close an already-open member's business.
func isKeyLiveClusterMember(ctx context.Context, st *store.Store, clusterID, key string) bool {
	if st == nil || key == "" {
		return false
	}
	node, ok := st.ClusterMembershipNode()
	if !ok {
		return false
	}
	checkCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	members, err := node.Members(checkCtx)
	if err != nil {
		return true
	}
	rows, err := st.ClusterAdmissionsWithWindows(checkCtx, clusterID)
	if err != nil {
		return true
	}
	inputs := make([]cluster.AdmissionBindingInput, 0, len(rows))
	for _, row := range rows {
		inputs = append(inputs, cluster.AdmissionBindingInput{
			KeyFingerprint:   row.KeyFingerprint,
			Address:          row.Address,
			EnrollmentOrigin: row.EnrollmentOrigin,
			MemberID:         uint64(row.MemberID),
			RevokedAt:        row.RevokedAt,
		})
	}
	binding, err := cluster.BindMembers(members, inputs)
	if err != nil {
		return true
	}
	for _, bound := range binding.Bound {
		if bound.KeyFingerprint == key {
			return true
		}
	}
	return false
}

// clusterExpiredAddressReleaser adapts Service.ReleaseExpiredAtAddress to
// api.ClusterEnrollmentDeps so invitation claims release expired non-member
// admissions occupying the target address (ADR 0137 decision 19).
func clusterExpiredAddressReleaser(svc *clustermembers.Service) func(ctx context.Context, address string, now time.Time) error {
	if svc == nil {
		return nil
	}
	return func(ctx context.Context, address string, now time.Time) error {
		_, err := svc.ReleaseExpiredAtAddress(ctx, address, now)
		if errors.Is(err, clustermembers.ErrRevocationUndelivered) {
			return api.ErrClusterRevocationUndelivered
		}
		return err
	}
}
