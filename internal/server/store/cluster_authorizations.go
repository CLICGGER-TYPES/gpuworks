package store

import (
	"context"
	"errors"
	"math"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/cluster"
)

func advanceClusterAuthorization(tx *gorm.DB) error {
	result := tx.Exec(`UPDATE cluster_authorizations SET revision = revision + 1 WHERE id = 1 AND typeof(revision) = 'integer' AND revision >= 0 AND revision < ?`, int64(math.MaxInt64))
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return errors.New("cluster authorization revision is missing, invalid or exhausted")
	}
	return nil
}

// RevokeClusterAdmission retains a permanent key tombstone. This database
// transition alone does not disconnect existing TLS sessions, remove a Raft
// member, or install the new authorization policy on other members. The caller
// must separately authorize this administrative operation.
func (s *Store) RevokeClusterAdmission(ctx context.Context, clusterID, key string) (ClusterAdmission, error) {
	return s.RevokeClusterAdmissionClearingMemberID(ctx, clusterID, key, false)
}

// RevokeClusterAdmissionForLiveMembers revokes key and, in the same
// transaction, clears member_id to 0 only when the admission's recorded
// MemberID belongs to a live member at a demonstrably different address (an
// id_at_other_address row), while preserving member_id when no live member
// holds it or when a live member at the same address holds it (so a late Raft
// Add still binds to the revoked admission — ADR 0137 decision 19).
func (s *Store) RevokeClusterAdmissionForLiveMembers(ctx context.Context, clusterID, key string, live []cluster.Member) (ClusterAdmission, error) {
	if !validClusterDigest(key, 32) {
		return ClusterAdmission{}, ErrClusterAdmissionRejected
	}
	var admission ClusterAdmission
	err := s.membershipWriteTransaction(ctx, func(tx *gorm.DB) error {
		if err := requireClusterIdentity(tx, clusterID); err != nil {
			return err
		}
		err := tx.Where("key_fingerprint = ?", key).First(&admission).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrClusterAdmissionRejected
		}
		if err != nil {
			return err
		}
		clearMemberID := false
		if admission.MemberID != 0 {
			for _, m := range live {
				if m.ID == uint64(admission.MemberID) {
					if comparable, equal := cluster.CompareAddresses(admission.Address, m.Address); comparable && !equal {
						clearMemberID = true
					}
					break
				}
			}
		}
		if admission.RevokedAt != nil {
			if clearMemberID {
				if err := tx.Model(&ClusterAdmission{}).Where("key_fingerprint = ?", key).UpdateColumn("member_id", int64(0)).Error; err != nil {
					return err
				}
				admission.MemberID = 0
			}
			return nil
		}
		now := tx.NowFunc().UTC()
		updates := map[string]any{"revoked_at": now}
		if clearMemberID {
			updates["member_id"] = int64(0)
		}
		result := tx.Model(&ClusterAdmission{}).Where("key_fingerprint = ? AND revoked_at IS NULL", key).UpdateColumns(updates)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return ErrClusterAdmissionRejected
		}
		if err := advanceClusterAuthorization(tx); err != nil {
			return err
		}
		admission.RevokedAt = &now
		if clearMemberID {
			admission.MemberID = 0
		}
		return nil
	})
	if err != nil {
		return ClusterAdmission{}, err
	}
	s.ForgetConfirmedClusterMembership()
	return admission, nil
}

// RevokeClusterAdmissionClearingMemberID is RevokeClusterAdmission that also
// clears member_id to 0 in the same transaction when clearMemberID is true
// (used when revoking a mis-bound id_at_other_address row whose MemberID
// belongs to a live Raft member so that member can backfill its own row —
// ADR 0137 decision 19).
func (s *Store) RevokeClusterAdmissionClearingMemberID(ctx context.Context, clusterID, key string, clearMemberID bool) (ClusterAdmission, error) {
	if !validClusterDigest(key, 32) {
		return ClusterAdmission{}, ErrClusterAdmissionRejected
	}
	var admission ClusterAdmission
	err := s.membershipWriteTransaction(ctx, func(tx *gorm.DB) error {
		if err := requireClusterIdentity(tx, clusterID); err != nil {
			return err
		}
		err := tx.Where("key_fingerprint = ?", key).First(&admission).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrClusterAdmissionRejected
		}
		if err != nil {
			return err
		}
		if admission.RevokedAt != nil {
			if clearMemberID && admission.MemberID != 0 {
				if err := tx.Model(&ClusterAdmission{}).Where("key_fingerprint = ?", key).UpdateColumn("member_id", int64(0)).Error; err != nil {
					return err
				}
				admission.MemberID = 0
			}
			return nil
		}
		now := tx.NowFunc().UTC()
		updates := map[string]any{"revoked_at": now}
		if clearMemberID {
			updates["member_id"] = int64(0)
		}
		result := tx.Model(&ClusterAdmission{}).Where("key_fingerprint = ? AND revoked_at IS NULL", key).UpdateColumns(updates)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return ErrClusterAdmissionRejected
		}
		if err := advanceClusterAuthorization(tx); err != nil {
			return err
		}
		admission.RevokedAt = &now
		if clearMemberID {
			admission.MemberID = 0
		}
		return nil
	})
	if err != nil {
		return ClusterAdmission{}, err
	}
	// The member that committed a revocation knows it without asking: it
	// drops its confirmed list, so a connection from the revoked member is
	// decided by a fresh grant, or refused when none can be had.
	s.ForgetConfirmedClusterMembership()
	return admission, nil
}

// CommitMembershipTermBarrier commits a no-op replicated write on the current
// leader so that Raft has committed an entry in the current term before a
// single-server membership configuration change executes (ADR 0137 decision 23,
// GWKS-1011).
func (s *Store) CommitMembershipTermBarrier(ctx context.Context) error {
	return s.membershipWriteTransaction(ctx, func(tx *gorm.DB) error {
		return tx.Exec(`UPDATE cluster_authorizations SET revision = revision WHERE id = 1`).Error
	})
}

// GrantClusterTransportAdmissions requires proof of caller key possession at
// the transport boundary. A distinct replicated material grant and the complete
// versioned snapshot share one transaction; an unconfirmed commit returns no
// snapshot. The source revision is not a local policy-file CAS revision.
func (s *Store) GrantClusterTransportAdmissions(ctx context.Context, expected ClusterIdentity, key string) (uint64, []ClusterAdmission, error) {
	if !validClusterDigest(expected.ClusterID, 16) || !validClusterDigest(expected.CAFingerprint, 32) || expected.Protocol != ClusterProtocolVersion {
		return 0, nil, ErrClusterIdentityConflict
	}
	if !validClusterDigest(key, 32) {
		return 0, nil, ErrClusterAdmissionRejected
	}
	return s.grantClusterTransportAdmissionKeys(ctx, expected, []string{key})
}
