package store

import (
	"errors"
	"fmt"

	"gorm.io/gorm"
)

// A platform copy is shared. Count references across tenants, but never
// expose another tenant's deployment names or identifiers in the response.
type CommunityInUse struct{ Deployments []DeploymentReference }

func (*CommunityInUse) Error() string { return "market copy is still in use" }

func communityPins(tx *gorm.DB, rel CommunityRelease) (bool, []DeploymentReference, error) {
	db := acrossTenants(tx).db
	origins := db.Model(&DeploymentOrigin{}).Where("local_release_id = ?", rel.ID)
	var leases int64
	if err := db.Model(&CommunityOperation{}).Where("operation = ? AND object_id = ?", stageOperation, fmt.Sprint(rel.ID)).Count(&leases).Error; err != nil {
		return false, nil, err
	}
	var frozen int64
	if err := origins.Count(&frozen).Error; err != nil {
		return false, nil, err
	}
	var private int64
	if err := db.Model(&PrivateOrigin{}).Where("local_release_id = ?", rel.ID).Count(&private).Error; err != nil {
		return false, nil, err
	}
	// Check legacy direct pins as well as the frozen deployment origin. A
	// deployment of a derived user spec also keeps the original alive.
	derived := db.Model(&PrivateOrigin{}).Select("private_id").Where("local_release_id = ?", rel.ID)
	specs := db.Model(&InferenceSpecRow{}).Select("model_id,name").Where("id IN (?) AND source = ?", derived, "user")
	refs, err := deploymentReferences(tx, func(q *gorm.DB) *gorm.DB {
		return q.Where("id IN (?) OR (template_id = ? AND template_spec_source = ? AND template_spec_name = ?) OR (template_spec_source = ? AND (template_id,template_spec_name) IN (?))",
			origins.Select("deployment_id"), rel.TemplateID, CommunitySpecSource, rel.LocalSpecName, "user", specs)
	}, nil)
	if err != nil {
		return false, nil, err
	}
	var live []DeploymentReference
	for _, ref := range refs {
		if !ref.Idle() {
			live = append(live, ref)
		}
	}
	return leases > 0 || private > 0 || frozen > 0 || len(refs) > 0, live, nil
}

func retireCommunityCopy(tx *gorm.DB, current CommunityRelease) error {
	var versions []CommunityRelease
	if err := tx.Where("copy_id = ?", current.CopyID).Find(&versions).Error; err != nil {
		return err
	}
	var remove []CommunityRelease
	var busy CommunityInUse
	for _, rel := range versions {
		keep, live, err := communityPins(tx, rel)
		if err != nil {
			return err
		}
		busy.Deployments = append(busy.Deployments, live...)
		if !keep {
			remove = append(remove, rel)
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
	for _, rel := range remove {
		if err := deleteCommunityRelease(tx, rel); err != nil {
			return err
		}
	}
	if len(remove) != len(versions) {
		return nil
	}
	return deleteEmptyCommunityCopy(tx, current)
}

func deleteCommunityRelease(tx *gorm.DB, rel CommunityRelease) error {
	if err := tx.Delete(&rel).Error; err != nil {
		return err
	}
	result := tx.Where("model_id = ? AND source = ? AND name = ?", rel.TemplateID, CommunitySpecSource, rel.LocalSpecName).Delete(&InferenceSpecRow{})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return ErrCommunityConflict
	}
	return nil
}

func deleteEmptyCommunityCopy(tx *gorm.DB, current CommunityRelease) error {
	if err := tx.Where("copy_id = ?", current.CopyID).Delete(&CommunityCopy{}).Error; err != nil {
		return err
	}
	var model InferenceModel
	if err := tx.First(&model, current.TemplateID).Error; err != nil {
		return err
	}
	if model.Source != CommunitySpecSource {
		return nil
	}
	var remaining int64
	if err := tx.Model(&InferenceSpecRow{}).Where("model_id = ?", model.ID).Count(&remaining).Error; err != nil || remaining != 0 {
		return err
	}
	if err := refuseDanglingComponentReference(tx, model.ID, model.ModelID); err != nil {
		if errors.Is(err, ErrInferenceModelReferenced) {
			return nil
		}
		return err
	}
	if err := refusePinnedInferenceTemplate(tx, model.ID, ""); err != nil {
		if errors.Is(err, ErrInferenceSpecInUse) {
			return nil
		}
		return err
	}
	return tx.Delete(&model).Error
}
