package store

import "gorm.io/gorm"

// A platform copy is shared. Count references across tenants, but never
// expose another tenant's deployment names or identifiers in the response.
type CommunityInUse struct{ Deployments []DeploymentReference }

func (*CommunityInUse) Error() string { return "market copy is still in use" }

func retireCommunityCopy(tx *gorm.DB, current CommunityRelease) error {
	// The decision spans every version, including private derivatives and
	// deployments created before deployment_origins existed.
	db := acrossTenants(tx).db
	versions := db.Model(&CommunityRelease{}).Where("copy_id = ?", current.CopyID).Session(&gorm.Session{})
	origins := db.Model(&DeploymentOrigin{}).Select("deployment_id").Where("copy_id = ?", current.CopyID)
	derived := db.Model(&PrivateOrigin{}).Select("private_id").Where("local_release_id IN (?)", versions.Select("id"))
	specs := db.Model(&InferenceSpecRow{}).Select("model_id,name").Where("id IN (?) AND source = ?", derived, "user")
	refs, err := deploymentReferences(tx, func(q *gorm.DB) *gorm.DB {
		return q.Where("id IN (?) OR (template_id = ? AND template_spec_source = ? AND template_spec_name IN (?)) OR (template_spec_source = ? AND (template_id,template_spec_name) IN (?))",
			origins, current.TemplateID, CommunitySpecSource, versions.Select("local_spec_name"), "user", specs)
	}, nil)
	if err != nil {
		return err
	}
	var busy CommunityInUse
	for _, ref := range refs {
		if !ref.Idle() {
			busy.Deployments = append(busy.Deployments, ref)
		}
	}
	if len(busy.Deployments) > 0 {
		return &busy
	}
	// A nil pointer retires visibility without breaking frozen foreign keys.
	if err := tx.Model(&CommunityCopy{}).Where("copy_id = ?", current.CopyID).
		Updates(map[string]any{"current_local_release_id": nil, "revision": gorm.Expr("revision + 1")}).Error; err != nil {
		return err
	}
	_, err = deleteCommunityReleasesTx(tx, func(q *gorm.DB) *gorm.DB {
		return q.Where("copy_id = ?", current.CopyID)
	})
	return err
}

// deleteCommunityReleasesTx reclaims only unreferenced versions. Both retiring
// a copy and giving up a deployment lease come here, in the same transaction
// that removed the pointer or lease. Keep every tenant's pins, even on an
// idle or deleted deployment.
func deleteCommunityReleasesTx(tx *gorm.DB, scope func(*gorm.DB) *gorm.DB) ([]uint, error) {
	versions := scope(acrossTenants(tx).db.Model(&CommunityRelease{}))
	var remove []CommunityRelease
	err := versions.Select("id, copy_id, template_id, local_spec_name").
		Where("NOT EXISTS (SELECT 1 FROM community_copies WHERE copy_id = community_releases.copy_id AND current_local_release_id = community_releases.id)").
		Where("NOT EXISTS (SELECT 1 FROM community_operations WHERE operation = ? AND object_id = CAST(community_releases.id AS TEXT))", stageOperation).
		Where("NOT EXISTS (SELECT 1 FROM deployment_origins WHERE local_release_id = community_releases.id)").
		Where("NOT EXISTS (SELECT 1 FROM private_origins WHERE local_release_id = community_releases.id)").
		Where("NOT EXISTS (SELECT 1 FROM deployments WHERE template_id = community_releases.template_id AND template_spec_source = ? AND template_spec_name = community_releases.local_spec_name)", CommunitySpecSource).
		Find(&remove).Error
	if err != nil || len(remove) == 0 {
		return nil, err
	}
	var copyIDs []string
	var specs [][]any
	changed := make(map[uint]bool)
	var models []uint
	for _, rel := range remove {
		copyIDs = append(copyIDs, rel.CopyID)
		specs = append(specs, []any{rel.TemplateID, CommunitySpecSource, rel.LocalSpecName})
		if !changed[rel.TemplateID] {
			models = append(models, rel.TemplateID)
			changed[rel.TemplateID] = true
		}
	}
	if err := tx.Delete(&remove).Error; err != nil {
		return nil, err
	}
	result := tx.Where("(model_id, source, name) IN ?", specs).Delete(&InferenceSpecRow{})
	if result.Error != nil {
		return nil, result.Error
	}
	if result.RowsAffected != int64(len(remove)) {
		return nil, ErrCommunityConflict
	}
	if err := tx.Where("copy_id IN ? AND current_local_release_id IS NULL", copyIDs).
		Where("NOT EXISTS (SELECT 1 FROM community_releases WHERE copy_id = community_copies.copy_id)").
		Delete(&CommunityCopy{}).Error; err != nil {
		return nil, err
	}
	return models, deleteEmptyCommunityModels(tx, models)
}

func deleteEmptyCommunityModels(tx *gorm.DB, ids []uint) error {
	// Shared built-in and user models are never owned by the marketplace.
	var empty []InferenceModel
	db := acrossTenants(tx).db
	err := db.Select("id, model_id").Where("id IN ? AND source = ?", ids, CommunitySpecSource).
		Where("NOT EXISTS (SELECT 1 FROM inference_specs WHERE model_id = inference_models.id)").
		Where("NOT EXISTS (SELECT 1 FROM deployments WHERE template_id = inference_models.id AND desired_state <> ?)", DeployDeleting).
		Find(&empty).Error
	if err != nil || len(empty) == 0 {
		return err
	}
	refs, err := catalogComponentReferences(tx, 0)
	if err != nil {
		return err
	}
	var remove []uint
	for _, model := range empty {
		if _, used := refs[model.ModelID]; !used {
			remove = append(remove, model.ID)
		}
	}
	if len(remove) == 0 {
		return nil
	}
	return tx.Delete(&InferenceModel{}, remove).Error
}
