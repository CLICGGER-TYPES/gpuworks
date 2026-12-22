package store

import (
	"slices"
	"strings"

	"gorm.io/gorm"
)

// RelatedInferenceModels restricts both directions of discovery to the
// caller. A market plan may have no local installation, so an unknown key
// still makes a valid (possibly empty) lookup.
func (t *TenantStore) RelatedInferenceModels(account uint, requested string) (string, []InferenceModel, error) {
	db := t.s.db
	owner := t.CatalogOwner(account)
	key := strings.ToLower(strings.TrimSpace(requested))
	var current InferenceModel
	if err := owner.visibleModels(db).Select("id", "source", "clone_model_key").
		Where("model_id = ?", key).Limit(1).Find(&current).Error; err != nil {
		return "", nil, err
	}
	// The pinned release survives removal of the visible original. The
	// local name, publisher and title are never used as identity.
	if current.Source == "user" {
		if current.CloneModelKey != "" {
			key = current.CloneModelKey
		} else {
			var release uint
			if err := owner.modelOrigins(db, current.ID).Limit(1).Pluck("local_release_id", &release).Error; err != nil {
				return "", nil, err
			}
			parent := db.Model(&CommunityRelease{}).Select("template_id").Where("id = ?", release)
			var original string
			if err := owner.visibleModels(db).Where("id IN (?)", parent).Limit(1).Pluck("model_id", &original).Error; err != nil {
				return "", nil, err
			}
			if original != "" {
				key = original
			}
		}
	}
	// Load just the columns used by the index. In particular, related
	// plans need neither scripts nor environment variables.
	profiles := func(db *gorm.DB) *gorm.DB {
		return t.visibleSpecs(account, false)(db).Select("model_id", "source", "name", "display_name_zh_cn", "display_name_en",
			"scenario", "engine", "image", "quantization", "weight_bytes", "weight_sources", "gpus", "args")
	}
	// Resolve private IDs inside the tenant scope. A join on private_origins
	// would mix a tenant-owned table with the platform catalog.
	original := db.Model(&InferenceModel{}).Select("id").Where("model_id = ?", key)
	releases := db.Model(&CommunityRelease{}).Select("id").Where("template_id IN (?)", original)
	var ids []uint
	if err := owner.origins(db).Where("local_release_id IN (?)", releases).Pluck("private_id", &ids).Error; err != nil {
		return "", nil, err
	}
	derivatives := db.Model(&InferenceSpecRow{}).Select("model_id").Where("id IN ?", ids)
	var models []InferenceModel
	err := owner.visibleModels(db).Select("id", "model_id", "display_title", "source", "context_length", "unsupported").
		Where("model_id = ? OR (source = 'user' AND clone_model_key = ?) OR id IN (?)",
			key, key, derivatives).
		Preload("Specs", profiles).Order("model_id").Find(&models).Error
	return key, slices.DeleteFunc(models, func(m InferenceModel) bool { return len(m.Specs) == 0 }), err
}
