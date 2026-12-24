package store

import (
	"context"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/store/marketstate"
)

func (s *Store) communityPointers(ctx context.Context) *gorm.DB {
	return s.reader().WithContext(ctx).Table("community_copies AS c").
		Joins("JOIN community_releases AS r ON r.copy_id = c.copy_id AND r.id = c.current_local_release_id").
		Joins("JOIN inference_models AS m ON m.id = c.template_id")
}

const communityPointerFields = `c.copy_id, c.hub_id, c.plan_id, c.publisher_id, c.publisher_kind, c.revision, r.template_id, r.local_spec_name,
 r.release_id, r.version, m.model_id AS model_key, r.original_spec_name, r.manifest_sha, r.received_file_sha`

func (s *Store) CommunityCopies(ctx context.Context) ([]marketstate.CommunityCurrent, error) {
	var rows []marketstate.CommunityCurrent
	err := s.communityPointers(ctx).Select(communityPointerFields).Order("c.hub_id, c.plan_id").Scan(&rows).Error
	return rows, err
}

func (s *Store) CommunityComparison(ctx context.Context, hub, plan, release, manifest string) (*marketstate.CommunityComparison, error) {
	var conflict int64
	if err := s.reader().WithContext(ctx).Model(&CommunityReleaseDigest{}).
		Where("hub_id = ? AND release_id = ? AND manifest_sha <> ?", hub, release, manifest).Count(&conflict).Error; err != nil {
		return nil, err
	}
	if conflict != 0 {
		return nil, ErrCommunityConflict
	}
	var out marketstate.CommunityComparison
	result := s.communityPointers(ctx).Where("c.hub_id = ? AND c.plan_id = ?", hub, plan).
		Joins("LEFT JOIN inference_specs AS s ON s.model_id = r.template_id AND s.name = r.local_spec_name AND s.source = r.spec_source").
		Select(communityPointerFields + `, s.image, s.image_sources, s.engine, s.quantization, s.weight_sources, s.gpus, s.placement, s.assets,
			s.args, s.env, s.entrypoint, s.pre_start_argv, s.pre_start_script, s.docker_args, s.manual_command`).Scan(&out)
	if result.Error != nil || result.RowsAffected == 0 {
		return nil, result.Error
	}
	if out.Image == "" {
		return nil, ErrCommunityConflict
	}
	return &out, nil
}
