package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
)

// MaterialManifestRecord identifies an immutable path-to-digest inventory.
// The manifest bytes live in each member's content-addressed material store.
// This pointer alone is never evidence that a consumer path is ready.
//
// Ownership: platform.
type MaterialManifestRecord struct {
	SourceMemberID int64  `gorm:"primaryKey"`
	ClusterID      string `gorm:"size:64;not null"`
	SourceKey      string `gorm:"size:64;not null"`
	Digest         string `gorm:"size:64;not null"`
	Bytes          int64  `gorm:"not null"`
	RecordedAt     time.Time
}

// ErrMaterialManifestNoMajority reports a publication attempt in which too
// few members were freshly verified: the others could not be reached or did
// not answer. It says how many answered, nothing about this member's bytes;
// a peer that answered with a difference fails the attempt with its own
// error before the count is taken. A majority without the database leader,
// for a source that is not the leader, is too few as well.
var ErrMaterialManifestNoMajority = materialmodel.ErrMaterialManifestNoMajority

// ErrMaterialManifestMembershipChanged reports a publication attempt whose
// live membership no longer matches the peers it verified: a verified peer
// left, moved or changed role (a spare promoted), or too few members remain.
// The source itself is still a live admitted member; the attempt says
// nothing about its bytes, and the next pass starts from the new list.
var ErrMaterialManifestMembershipChanged = materialmodel.ErrMaterialManifestMembershipChanged

// publicationVerifiedPeers checks a publication's verified peers against the
// live members its grant observed. The source's own absence comes first: a
// source gone from the list is refused as such, whatever is left of the
// list, and never as a changed membership, which the pass takes for the
// next pass's work. Only then a verified peer that left, moved or changed
// role is a changed membership. The source alone is its own majority.
func publicationVerifiedPeers(grant ClusterMembershipGrant, sourceMemberID uint64, sourceKey string, verifiedPeers []ClusterTransportMember) (map[uint64]bool, error) {
	members := grant.Authorized()
	counted := grant.Counted()
	self := false
	currentPeers := make(map[uint64]ClusterTransportMember, len(members))
	for _, member := range members {
		if member.ID == sourceMemberID {
			self = member.KeyFingerprint == sourceKey
			continue
		}
		currentPeers[member.ID] = member
	}
	if !self {
		return nil, errors.New("material manifest source is not a live admitted member")
	}
	// Counting gate (ADR 0137 decision 21): a single-member cluster publishes
	// alone; a multi-member cluster where no peer is bound fails with
	// MATERIAL_PEERS_UNBOUND rather than silently publishing with zero peers.
	if len(counted) < 2 {
		return map[uint64]bool{}, nil
	}
	if len(members) < 2 {
		return nil, &MaterialPeersUnboundError{Configured: len(counted), Bound: len(members)}
	}
	seen := make(map[uint64]bool, len(verifiedPeers))
	for _, peer := range verifiedPeers {
		if seen[peer.ID] {
			return nil, errors.New("material manifest lists a verified peer twice")
		}
		current, ok := currentPeers[peer.ID]
		if !ok {
			return nil, ErrMaterialManifestMembershipChanged
		}
		// Role-only difference is an interrupt, never an untyped failure
		// (ADR 0137 decision 21); any other field change is also a membership
		// change interrupt.
		if current != peer {
			return nil, ErrMaterialManifestMembershipChanged
		}
		seen[peer.ID] = true
	}
	eligible, required := MaterialMajority(grant, sourceMemberID)
	eligibleIDs := make(map[uint64]bool, len(eligible))
	for _, m := range eligible {
		eligibleIDs[m.ID] = true
	}
	matched := 0
	for _, peer := range verifiedPeers {
		if eligibleIDs[peer.ID] {
			matched++
		}
	}
	if matched < required {
		return nil, ErrMaterialManifestNoMajority
	}
	return seen, nil
}

// PublishMaterialManifest follows a live membership grant and authenticated
// remote byte readback. verifiedPeers contains only members whose complete
// inventory and manifest were freshly verified in this publication attempt.
// Old receipts alone never contribute to the required membership majority.
// The final pointer update rechecks the serving phase in its own transaction;
// an unchanged pointer leaves its timestamp intact after the same proof checks.
func (s *Store) PublishMaterialManifest(ctx context.Context, expected ClusterIdentity, sourceMemberID uint64, sourceKey, digest string, size int64, verifiedPeers []ClusterTransportMember) error {
	if sourceMemberID == 0 || !validClusterDigest(sourceKey, 32) || !materialDigest(digest) || size <= 0 {
		return errors.New("material manifest requires a source, digest and size")
	}
	_, grant, err := s.GrantClusterMembership(ctx, expected, sourceKey)
	if err != nil {
		return err
	}
	seen, err := publicationVerifiedPeers(grant, sourceMemberID, sourceKey, verifiedPeers)
	if err != nil {
		return err
	}
	if err := s.requireLeaderVerifiedPublicationForGrant(ctx, sourceMemberID, grant.Authorized(), seen); err != nil {
		return err
	}
	// Acquire the writer before checking receipts. Concurrent publishers must
	// not upgrade a stale read snapshot into a write transaction.
	return s.servingClusterWriteTransaction(ctx, func(tx *gorm.DB) error {
		var local MaterialReplica
		if err := tx.Where("digest = ? AND member_id = ?", digest, int64(sourceMemberID)).First(&local).Error; err != nil {
			return err
		}
		if _, ok := readableMaterialID(ctx, local.Path, digest); !ok {
			if err := ctx.Err(); err != nil {
				return err
			}
			return errors.New("material manifest source bytes are unavailable")
		}
		info, err := os.Lstat(local.Path)
		if err != nil || !info.Mode().IsRegular() || info.Size() != size {
			return errors.New("material manifest source size differs")
		}
		for _, member := range verifiedPeers {
			var receipt MaterialRemoteReceipt
			if err := tx.Where("digest = ? AND member_id = ?", digest, int64(member.ID)).First(&receipt).Error; err != nil || receipt.Bytes != size {
				return errors.New("material manifest lacks a matching remote receipt")
			}
		}
		var current MaterialManifestRecord
		err = tx.Where("source_member_id = ?", int64(sourceMemberID)).Take(&current).Error
		if err == nil {
			if current.ClusterID == expected.ClusterID && current.SourceKey == sourceKey && current.Digest == digest && current.Bytes == size {
				return nil
			}
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		row := MaterialManifestRecord{SourceMemberID: int64(sourceMemberID), ClusterID: expected.ClusterID, SourceKey: sourceKey, Digest: digest, Bytes: size, RecordedAt: time.Now().UTC()}
		return tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "source_member_id"}},
			DoUpdates: clause.AssignmentColumns([]string{"cluster_id", "source_key", "digest", "bytes", "recorded_at"}),
		}).Create(&row).Error
	})
}

// requireLeaderVerifiedPublication refuses a publication by a source that is
// not the database leader unless the leader is among the members that
// verified it (ADR 0095 decision 15). Business is served through the leader,
// and every member's proof checks every source's published manifest on its
// own canonical bytes: a pointer the leader never received fails the
// leader's proof and so every member's business. The
// refusal is the same as too few answers, a pass that stays pending: the
// source's previous publication keeps standing until the leader answers.
//
// The leader is observed before the publishing transaction, not inside it,
// so that the writer is not held across the observation. A leader that
// changes in between is the window this check leaves: the new leader may
// lack the bytes until the source's next pass, as before this check.
// Stores without a live leader observation (SQL fixtures, a single member)
// have no other leader to wait for.
func (s *Store) requireLeaderVerifiedPublication(ctx context.Context, sourceMemberID uint64, verified map[uint64]bool) error {
	return s.requireLeaderVerifiedPublicationForGrant(ctx, sourceMemberID, nil, verified)
}

func (s *Store) requireLeaderVerifiedPublicationForGrant(ctx context.Context, sourceMemberID uint64, authorized []ClusterTransportMember, verified map[uint64]bool) error {
	if s.currentClusterLeader == nil {
		return nil
	}
	leader, err := s.ObservedActionLeader(ctx)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return fmt.Errorf("%w: no database leader is observed (%v)", ErrMaterialManifestNoMajority, err)
	}
	if leader == sourceMemberID || verified[leader] {
		return nil
	}
	// When an authorized membership grant is supplied, a leader absent from it
	// (such as a revoked voter still in Raft before removal) cannot serve
	// business and is excluded from material replication; requiring its receipt
	// would deadlock the remaining admitted members.
	if len(authorized) > 0 {
		leaderAuthorized := false
		for _, member := range authorized {
			if member.ID == leader {
				leaderAuthorized = true
				break
			}
		}
		if !leaderAuthorized {
			return nil
		}
	}
	return fmt.Errorf("%w: the database leader, member %d, has not verified it", ErrMaterialManifestNoMajority, leader)
}

func migrateMaterialManifests(db *gorm.DB) error { return db.AutoMigrate(&MaterialManifestRecord{}) }

// CountMaterialManifests reports how many source pointers this member has stored.
func (s *Store) CountMaterialManifests(ctx context.Context) (int64, error) {
	var n int64
	err := s.db.WithContext(ctx).Model(&MaterialManifestRecord{}).Count(&n).Error
	return n, err
}

// AdmittedMaterialManifestSourceKeys lists the source keys of this cluster's
// published pointers whose admission is still live. A revoked or
// never-admitted source key is left out. The read grants nothing.
func (s *Store) AdmittedMaterialManifestSourceKeys(ctx context.Context, clusterID string) ([]string, error) {
	var keys []string
	err := s.db.WithContext(ctx).Model(&MaterialManifestRecord{}).
		Joins("JOIN cluster_admissions ON cluster_admissions.key_fingerprint = material_manifest_records.source_key AND cluster_admissions.revoked_at IS NULL").
		Where("material_manifest_records.cluster_id = ?", clusterID).
		Order("material_manifest_records.source_member_id").
		Pluck("material_manifest_records.source_key", &keys).Error
	return keys, err
}

// MaterialManifestBySource returns the pointer published by one member.
// A missing row is gorm.ErrRecordNotFound.
func (s *Store) MaterialManifestBySource(ctx context.Context, sourceMemberID int64) (MaterialManifestRecord, error) {
	var row MaterialManifestRecord
	err := s.db.WithContext(ctx).Where("source_member_id = ?", sourceMemberID).Take(&row).Error
	return row, err
}
