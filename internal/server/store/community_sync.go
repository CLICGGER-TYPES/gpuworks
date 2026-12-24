package store

import (
	"context"
	"slices"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"gpuworks.ai/gpuworks/internal/server/store/marketstate"
)

// CommunityReleaseDigest binds a release even after it leaves the index.
// Ownership: platform.
type CommunityReleaseDigest struct {
	HubID       string `gorm:"primaryKey"`
	ReleaseID   string `gorm:"primaryKey"`
	ManifestSHA string
}

const communityBindingsSchema = `CREATE TABLE IF NOT EXISTS community_release_digests (
		hub_id TEXT NOT NULL, release_id TEXT NOT NULL, manifest_sha TEXT NOT NULL,
		PRIMARY KEY(hub_id, release_id))`

func addCommunityReleaseDigests(tx *gorm.DB) error {
	if err := tx.Exec(communityBindingsSchema).Error; err != nil {
		return err
	}
	// Reject ambiguous identities during upgrades instead of picking a winner.
	return tx.Exec(`INSERT INTO community_release_digests(hub_id,release_id,manifest_sha)
		SELECT DISTINCT c.hub_id,r.release_id,r.manifest_sha FROM community_releases r
		JOIN community_copies c ON c.copy_id=r.copy_id
		EXCEPT SELECT hub_id,release_id,manifest_sha FROM community_release_digests`).Error
}

// All three heads come from one snapshot. SignedBytes is the unmodified
// envelope, independent of any local views built from the payload.
func (s *Store) CommunityStreams(ctx context.Context, hub string) ([]marketstate.Stream, error) {
	var rows []marketstate.Stream
	err := s.reader().WithContext(ctx).Model(&CommunitySync{}).Where("hub_id = ?", hub).Order("stream").Find(&rows).Error
	return rows, err
}

// CommunityReleaseBinding looks up the durable digest, including releases
// that have left the current catalog. An installed version also pins its plan.
func (s *Store) CommunityReleaseBinding(ctx context.Context, hub, plan, release string) (string, error) {
	return communityReleaseBinding(s.reader().WithContext(ctx), hub, plan, release)
}

func communityReleaseBinding(tx *gorm.DB, hub, plan, release string) (string, error) {
	var row struct {
		ManifestSHA string
		WrongPlan   bool
	}
	result := tx.Raw(`SELECT d.manifest_sha, EXISTS (
		SELECT 1 FROM community_copies c JOIN community_releases r ON r.copy_id = c.copy_id
		WHERE c.hub_id = d.hub_id AND r.release_id = d.release_id AND c.plan_id <> ?
	) AS wrong_plan FROM community_release_digests d WHERE d.hub_id = ? AND d.release_id = ?`, plan, hub, release).Scan(&row)
	if result.Error != nil {
		return "", result.Error
	}
	if row.WrongPlan || result.RowsAffected != 0 && row.ManifestSHA == "" {
		return "", ErrCommunityConflict
	}
	return row.ManifestSHA, nil
}

// compareCommunityHeads avoids reading the signed documents a second time.
func compareCommunityHeads(tx *gorm.DB, hub string, seen []marketstate.Stream) ([]marketstate.Stream, error) {
	var current []marketstate.Stream
	if err := tx.Model(&CommunitySync{}).Select("hub_id,stream,revision,digest,verified_at,expires_at").
		Where("hub_id = ?", hub).Order("stream").Find(&current).Error; err != nil {
		return nil, err
	}
	if !slices.EqualFunc(current, seen, func(a, b marketstate.Stream) bool {
		return a.HubID == b.HubID && a.Stream == b.Stream && a.Revision == b.Revision && a.Digest == b.Digest && a.ExpiresAt.Equal(b.ExpiresAt)
	}) {
		return nil, ErrCommunityConflict
	}
	return current, nil
}

// RecheckCommunityStreams records a successful revalidation of a full catalog.
// Most rounds use only the reader. Checkpoint the verification time together
// for unchanged streams at most once every five minutes, never the envelopes.
func (s *Store) RecheckCommunityStreams(ctx context.Context, hub string, seen []marketstate.Stream, at time.Time) error {
	if len(seen) != 3 || at.IsZero() {
		return ErrCommunityConflict
	}
	due := func(tx *gorm.DB) ([]string, error) {
		current, err := compareCommunityHeads(tx, hub, seen)
		if err != nil {
			return nil, err
		}
		var streams []string
		for _, row := range current {
			if !at.Before(row.ExpiresAt) {
				return nil, ErrCommunityConflict
			}
			if at.Sub(row.VerifiedAt) >= 5*time.Minute {
				streams = append(streams, row.Stream)
			}
		}
		return streams, nil
	}
	if streams, err := due(s.reader().WithContext(ctx)); err != nil || len(streams) == 0 {
		return err
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		streams, err := due(tx)
		if err != nil || len(streams) == 0 {
			return err
		}
		return tx.Model(&CommunitySync{}).Where("hub_id = ? AND stream IN ?", hub, streams).
			UpdateColumn("verified_at", at).Error
	})
}

// AcceptCommunityMaterial compares every head used for verification. A
// concurrent key rotation or revocation invalidates the whole calculation.
// No cryptography, archive parsing or network operations run under the lock.
func (s *Store) AcceptCommunityMaterial(ctx context.Context, hub string, seen []marketstate.Stream, next *marketstate.Stream, pins []marketstate.Binding) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		current, err := compareCommunityHeads(tx, hub, seen)
		if err != nil {
			return err
		}
		return acceptMaterial(tx, hub, current, next, pins)
	})
}

func acceptMaterial(tx *gorm.DB, hub string, current []marketstate.Stream, next *marketstate.Stream, pins []marketstate.Binding) error {
	bindings := make([]CommunityReleaseDigest, len(pins))
	for i, p := range pins {
		bindings[i] = CommunityReleaseDigest(p)
	}
	if err := rememberDigests(tx, hub, bindings); err != nil {
		return err
	}
	if next == nil {
		return nil
	}
	if next.HubID != hub || next.Revision <= 0 || next.Digest == "" || len(next.SignedBytes) == 0 || !next.ExpiresAt.After(next.VerifiedAt) {
		return ErrCommunityConflict
	}
	for _, row := range current {
		if next.Stream != row.Stream {
			continue
		}
		if next.Revision < row.Revision || next.Revision == row.Revision && (next.Digest != row.Digest || !next.ExpiresAt.Equal(row.ExpiresAt)) {
			return ErrCommunityConflict
		}
		if next.Revision == row.Revision {
			if !next.VerifiedAt.After(row.VerifiedAt) {
				return nil
			}
			return tx.Model(&CommunitySync{}).Where("hub_id = ? AND stream = ?", hub, row.Stream).
				UpdateColumn("verified_at", next.VerifiedAt).Error
		}
	}
	record := CommunitySync(*next)
	return tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "hub_id"}, {Name: "stream"}}, DoUpdates: clause.AssignmentColumns([]string{"revision", "digest", "signed_bytes", "verified_at", "expires_at"})}).Create(&record).Error
}

func rememberDigests(tx *gorm.DB, hub string, pins []CommunityReleaseDigest) error {
	for batch := range slices.Chunk(pins, 200) {
		want := make(map[string]string, len(batch))
		ids := make([]string, 0, len(batch))
		for _, p := range batch {
			if p.HubID != hub || p.ReleaseID == "" || p.ManifestSHA == "" || want[p.ReleaseID] != "" {
				return ErrCommunityConflict
			}
			ids = append(ids, p.ReleaseID)
			want[p.ReleaseID] = p.ManifestSHA
		}
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&batch).Error; err != nil {
			return err
		}
		var saved []CommunityReleaseDigest
		if err := tx.Where("hub_id = ? AND release_id IN ?", hub, ids).Find(&saved).Error; err != nil {
			return err
		}
		if len(saved) != len(batch) {
			return ErrCommunityConflict
		}
		for _, p := range saved {
			if want[p.ReleaseID] != p.ManifestSHA {
				return ErrCommunityConflict
			}
		}
	}
	return nil
}

func (s *Store) CommunityInstalled(ctx context.Context, hub string) ([]marketstate.InstalledVersion, error) {
	var result []marketstate.InstalledVersion
	err := s.reader().WithContext(ctx).Raw(`SELECT r.id,c.copy_id,c.plan_id,r.release_id,
		c.current_local_release_id=r.id AS current
		FROM community_copies c JOIN community_releases r ON c.copy_id=r.copy_id
		WHERE c.hub_id=? ORDER BY r.id`, hub).Scan(&result).Error
	return result, err
}
