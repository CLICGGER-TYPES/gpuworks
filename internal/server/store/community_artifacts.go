package store

import (
	"context"
	"errors"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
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

// CatalogOriginalRows lists each distinct received file once, with one of the
// releases that name it, for the members of a cluster to hold.
func (s *Store) CatalogOriginalRows(ctx context.Context) ([]materialmodel.CatalogOriginalRow, error) {
	db := s.reader().WithContext(ctx)
	present, err := s.hasCommunityReleasesTable(ctx, db)
	if err != nil || !present {
		return nil, err
	}
	var rows []materialmodel.CatalogOriginalRow
	err = db.Raw("SELECT MIN(id) AS id, received_file_sha FROM community_releases GROUP BY received_file_sha").Scan(&rows).Error
	return rows, err
}

// hasCommunityReleasesTable reports whether community_releases exists. A
// pre-upgrade backup inspects a snapshot of the database taken before the
// upgrade creates it. A Store that has seen the table does not look again.
//
// compat: until v26.12 database snapshots taken before the template marketplace lack community_releases
func (s *Store) hasCommunityReleasesTable(ctx context.Context, db *gorm.DB) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if s.storeState != nil && s.storeState.hasCommunityReleases.Load() {
		return true, nil
	}
	var n int64
	if err := db.Raw("SELECT COUNT(*) FROM sqlite_schema WHERE type = 'table' AND name = ?", "community_releases").Scan(&n).Error; err != nil {
		return false, err
	}
	if n > 0 && s.storeState != nil {
		s.storeState.hasCommunityReleases.Store(true)
	}
	return n > 0, nil
}
