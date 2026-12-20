package store

import (
	"context"
	"errors"

	"gorm.io/gorm"
)

// CommunityArtifact returns the first accepted packaging of this exact
// release. A later offline repack must not change the export or runtime assets.
func (s *Store) CommunityArtifact(ctx context.Context, hub, plan, release string) (*CommunityRelease, error) {
	var row CommunityRelease
	err := s.db.WithContext(ctx).Table("community_releases AS r").Select("r.*").
		Joins("JOIN community_copies AS c ON c.copy_id = r.copy_id").
		Where("c.hub_id = ? AND c.plan_id = ? AND r.release_id = ?", hub, plan, release).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	return &row, err
}

func (s *Store) CommunityReceivedDigests() ([]string, error) {
	var refs []string
	err := s.db.Model(&CommunityRelease{}).Distinct("received_file_sha").Pluck("received_file_sha", &refs).Error
	return refs, err
}

func (s *Store) CommunityFileReferenced(sha string) (bool, error) {
	var n int64
	err := s.db.Model(&CommunityRelease{}).Where("received_file_sha = ?", sha).Count(&n).Error
	return n != 0, err
}
