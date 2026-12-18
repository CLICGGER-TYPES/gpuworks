//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"gpuworks.ai/gpuworks/internal/server/clustermembers"
	"gpuworks.ai/gpuworks/internal/server/enrollment"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// revocationDelivery confirms a revocation on every member of the database
// membership (GWKS-1009). Each member answers on its enrollment listener,
// bound to its key (enrollment.TransportAuthorizationPath): it reads the
// committed admissions and confirms that the policy its transport and its
// database process use, published durably, is that snapshot. This member
// confirms its own the same way, without the network. An answer whose
// source revision is older than the admissions this call read first does
// not count, so a confirmation always includes the revocation that came
// before the call.
func revocationDelivery(st *store.Store, bundle *enrollmentBundle) clustermembers.Delivery {
	return func(ctx context.Context) ([]uint64, error) {
		if st == nil || bundle == nil || bundle.trust == nil {
			return nil, errors.New("revocation delivery requires this member's identity")
		}
		leaf := bundle.leaf()
		if leaf == nil {
			return nil, errors.New("revocation delivery requires this member's certificate")
		}
		localKey, err := bundle.trust.VerifyMember(leaf, time.Now().UTC())
		if err != nil {
			return nil, err
		}
		expected := store.ClusterIdentity{ClusterID: bundle.info.ClusterID, CAFingerprint: bundle.info.CAFingerprint, Protocol: bundle.info.Protocol}
		revision, _, err := st.GrantClusterTransportAdmissions(ctx, expected, localKey)
		if err != nil {
			return nil, err
		}
		_, grant, err := st.GrantClusterMembership(ctx, expected, localKey)
		if err != nil {
			return nil, err
		}
		members := grant.Authorized()
		certificate, err := os.ReadFile(filepath.Join(bundle.dataDir, enrollmentDirectory, "server.pem"))
		if err != nil {
			return nil, err
		}
		key, err := os.ReadFile(filepath.Join(bundle.dataDir, enrollmentDirectory, "server.key"))
		if err != nil {
			return nil, err
		}
		ids := make([]uint64, 0, len(members))
		byID := make(map[uint64]store.ClusterTransportMember, len(members))
		for _, member := range members {
			ids = append(ids, member.ID)
			byID[member.ID] = member
		}
		return clustermembers.ConfirmEach(ctx, revision, ids, func(ctx context.Context, id uint64) (uint64, error) {
			member := byID[id]
			if member.KeyFingerprint == localKey {
				policy, err := st.ConfirmTransportAuthorization(ctx, localKey, localKey)
				return policy.SourceRevision, err
			}
			return askTransportAuthorization(ctx, bundle, member, certificate, key)
		}), nil
	}
}

// askTransportAuthorization asks member, on the enrollment listener it
// published, which committed source revision its transport applies.
func askTransportAuthorization(ctx context.Context, bundle *enrollmentBundle, member store.ClusterTransportMember, certificate, key []byte) (uint64, error) {
	if !enrollment.CanonicalEnrollmentOrigin(member.EnrollmentOrigin) {
		return 0, errors.New("the member published no enrollment listener")
	}
	client, err := enrollment.NewClient(member.EnrollmentOrigin+enrollmentCertificatePath, bundle.info.ClusterID, bundle.info.CAFingerprint, bundle.info.Protocol)
	if err != nil {
		return 0, err
	}
	defer client.Close()
	receipt, err := client.FetchTransportAuthorization(ctx, certificate, key, member.KeyFingerprint)
	if err != nil {
		return 0, err
	}
	return receipt.SourceRevision, nil
}
