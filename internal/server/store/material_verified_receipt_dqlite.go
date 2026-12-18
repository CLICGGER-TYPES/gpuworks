//go:build linux && dqlite

package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/cluster"
)

// materialReceiptGrantPurpose labels the group grant's write transaction in
// the cluster grant diagnostics, beside the transport and private grants.
const materialReceiptGrantPurpose = "material_receipt_grant"

// observeAndRecordVerifiedMaterialReceipts is the group grant with the
// membership grant's retry rule: an attempt the database did not answer is
// repeated as a complete observe-write-observe sequence, and a verdict is
// returned as it is.
func (s *Store) observeAndRecordVerifiedMaterialReceipts(ctx context.Context, bound ClusterIdentity, live func(context.Context) ([]cluster.Member, error), expected ClusterIdentity, key string, peer ClusterTransportMember, rows []MaterialRemoteReceipt) (ClusterMembershipGrant, error) {
	if live == nil {
		return ClusterMembershipGrant{}, errors.New("live native cluster membership is unavailable")
	}
	if expected.ClusterID != bound.ClusterID || expected.CAFingerprint != bound.CAFingerprint || expected.Protocol != bound.Protocol {
		return ClusterMembershipGrant{}, ErrClusterIdentityConflict
	}
	phase := "validation"
	var grant ClusterMembershipGrant
	err := repeatInterruptedClusterGrant(ctx, time.Now().UTC(), &phase, func(observeLimit func() time.Duration) error {
		var err error
		grant, err = s.attemptVerifiedMaterialReceipts(ctx, live, expected, key, peer, rows, observeLimit, &phase)
		return err
	})
	if err != nil {
		return ClusterMembershipGrant{}, err
	}
	return grant, nil
}

func (s *Store) attemptVerifiedMaterialReceipts(ctx context.Context, live func(context.Context) ([]cluster.Member, error), expected ClusterIdentity, key string, peer ClusterTransportMember, rows []MaterialRemoteReceipt, observeLimit func() time.Duration, phase *string) (ClusterMembershipGrant, error) {
	*phase = "live_before"
	before, err := observeLiveClusterMembers(ctx, live, observeLimit())
	if err != nil {
		return ClusterMembershipGrant{}, err
	}
	before, err = normalizeLiveClusterMembers(before)
	if err != nil {
		return ClusterMembershipGrant{}, err
	}
	*phase = "receipt_grant"
	grant, err := s.recordVerifiedMaterialReceiptGroup(ctx, expected, key, peer, rows, before)
	if err != nil {
		return ClusterMembershipGrant{}, err
	}
	if err := ctx.Err(); err != nil {
		return ClusterMembershipGrant{}, err
	}
	*phase = "live_after"
	after, err := observeLiveClusterMembers(ctx, live, observeLimit())
	if err != nil {
		return ClusterMembershipGrant{}, err
	}
	after, err = normalizeLiveClusterMembers(after)
	if err != nil {
		return ClusterMembershipGrant{}, err
	}
	if !slices.Equal(before, after) {
		return ClusterMembershipGrant{}, errClusterMembershipChanged
	}
	return grant, ctx.Err()
}

// recordVerifiedMaterialReceiptGroup is the guarded write of one group: this
// member's grant, the exact peer bound against the observed membership, the
// group's receipts, and the final checks that nothing the grant rests on moved.
// The writer guard checks it like every material fact a serving member records.
func (s *Store) recordVerifiedMaterialReceiptGroup(ctx context.Context, expected ClusterIdentity, key string, peer ClusterTransportMember, rows []MaterialRemoteReceipt, live []cluster.Member) (ClusterMembershipGrant, error) {
	var grant ClusterMembershipGrant
	err := s.servingClusterWriteTransaction(context.WithValue(ctx, clusterGrantPurposeKey{}, materialReceiptGrantPurpose), func(tx *gorm.DB) error {
		phase, actual, current, err := readClusterMaterialGrantInput(tx, key)
		if err != nil {
			return err
		}
		if actual.ClusterID != expected.ClusterID || actual.CAFingerprint != expected.CAFingerprint || actual.Protocol != expected.Protocol {
			return ErrClusterIdentityConflict
		}
		granted, err := grantClusterMaterials(tx, current)
		if err != nil {
			return err
		}
		revision, admissions, err := readClusterTransportGrantSnapshot(tx)
		if err != nil {
			return err
		}
		bound, peerBefore, err := bindVerifiedMaterialPeer(live, admissions, peer)
		if err != nil {
			return err
		}
		if err := recordMissingMaterialReceipts(tx, rows); err != nil {
			return err
		}
		finalRevision, finalAdmissions, err := readClusterTransportGrantSnapshot(tx)
		if err != nil {
			return err
		}
		_, peerAfter, err := bindVerifiedMaterialPeer(live, finalAdmissions, peer)
		if err != nil {
			return err
		}
		if finalRevision != revision || requireClusterMaterialGrantValue(peerBefore, peerAfter) != nil {
			return materialPeerChanged(peer)
		}
		if err := requireClusterMaterialGrantRecordedAndPhase(tx, ctx, granted, phase); err != nil {
			return err
		}
		grant = bound
		return nil
	})
	if err != nil {
		return ClusterMembershipGrant{}, err
	}
	return grant, nil
}

// bindVerifiedMaterialPeer binds the observed membership and returns it with
// the peer's admission, when the binding holds the peer's exact identity,
// public key and enrollment origin.
func bindVerifiedMaterialPeer(live []cluster.Member, admissions []ClusterAdmission, peer ClusterTransportMember) (ClusterMembershipGrant, ClusterAdmission, error) {
	members, err := bindLiveClusterAdmissions(live, admissions)
	if err != nil {
		return ClusterMembershipGrant{}, ClusterAdmission{}, err
	}
	if !slices.ContainsFunc(members, func(member ClusterTransportMember) bool {
		return member.ID == peer.ID && member.KeyFingerprint == peer.KeyFingerprint && member.EnrollmentOrigin == peer.EnrollmentOrigin
	}) {
		return ClusterMembershipGrant{}, ClusterAdmission{}, materialPeerChanged(peer)
	}
	for _, admission := range admissions {
		if admission.KeyFingerprint == peer.KeyFingerprint && admission.RevokedAt == nil {
			return NewClusterMembershipGrant(members, live), admission, nil
		}
	}
	return ClusterMembershipGrant{}, ClusterAdmission{}, materialPeerChanged(peer)
}

func materialPeerChanged(peer ClusterTransportMember) error {
	return fmt.Errorf("material member %d changed during transfer", peer.ID)
}

// recordMissingMaterialReceipts writes the group's receipts that are not
// recorded yet and reads the whole group back. A recorded receipt whose size
// differs from the group's fails the transaction.
func recordMissingMaterialReceipts(tx *gorm.DB, rows []MaterialRemoteReceipt) error {
	digests := make([]string, 0, len(rows))
	sizes := make(map[string]int64, len(rows))
	for _, row := range rows {
		digests = append(digests, row.Digest)
		sizes[row.Digest] = row.Bytes
	}
	read := func() ([]MaterialRemoteReceipt, error) {
		var existing []MaterialRemoteReceipt
		if err := tx.Where("member_id = ? AND digest IN ?", rows[0].MemberID, digests).Find(&existing).Error; err != nil {
			return nil, err
		}
		for _, row := range existing {
			if row.Bytes != sizes[row.Digest] {
				return nil, errors.New("remote material receipt contradicts recorded size")
			}
		}
		return existing, nil
	}
	existing, err := read()
	if err != nil {
		return err
	}
	present := make(map[string]bool, len(existing))
	for _, row := range existing {
		present[row.Digest] = true
	}
	missing := make([]MaterialRemoteReceipt, 0, len(rows))
	for _, row := range rows {
		if !present[row.Digest] {
			missing = append(missing, row)
		}
	}
	if len(missing) != 0 {
		if err := tx.Create(&missing).Error; err != nil {
			return err
		}
	}
	existing, err = read()
	if err != nil {
		return err
	}
	if len(existing) != len(rows) {
		return errors.New("remote material receipt batch is incomplete")
	}
	return nil
}
