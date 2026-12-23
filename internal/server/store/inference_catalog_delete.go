package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

var ErrInferenceTemplateMixedSources = errors.New("template contains non-user specs")

// DeleteUserInferenceSpec retires one user-authored spec. Imports are additive
// (specs absent from an import are preserved), so an explicit delete is the
// only way to remove a user spec. Deleting the last remaining spec of a user
// model drops the model row; upstream rows always keep their canonical specs
// and never reach that branch. Deletion refuses while a deployment outside
// "deleting" still pins the spec, or while another model mounts a
// to-be-dropped model as a component.
func (s *Store) DeleteUserInferenceSpec(modelID, specName string) (modelDeleted bool, err error) {
	return s.deleteUserSpec(modelID, specName, CatalogOwner{}, false)
}

func (s *Store) deleteUserSpec(modelID, specName string, owner CatalogOwner, keepTemplate bool) (modelDeleted bool, err error) {
	modelID = strings.ToLower(strings.TrimSpace(modelID))
	specName = strings.TrimSpace(specName)
	if modelID == "" || specName == "" {
		return false, errors.New("model_id and spec are required")
	}
	err = s.db.Transaction(func(tx *gorm.DB) error {
		var model InferenceModel
		if err := tx.Preload("Specs").Where("model_id = ?", modelID).First(&model).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}
		if err := owner.check(tx, model.ID); err != nil {
			return err
		}
		target := -1
		for i := range model.Specs {
			if model.Specs[i].Source == CommunitySpecSource && model.Specs[i].Name == specName {
				return ErrCommunityReadOnly
			}
			if model.Specs[i].Source == "user" && model.Specs[i].Name == specName {
				target = i
				break
			}
		}
		if target < 0 {
			return ErrInferenceSpecNotFound
		}
		// Another editor may have removed the other plans since the user
		// confirmed a plan-only deletion. Never widen that confirmation.
		retired, err := retiredCommunitySpecs(tx, model.ID)
		if err != nil {
			return err
		}
		left := len(model.Specs) - 1 - int(retired)
		if keepTemplate && left == 0 {
			return ErrStateChanged
		}
		if err := refusePinnedInferenceTemplate(tx, model.ID, specName); err != nil {
			return err
		}
		if err := tx.Delete(&InferenceSpecRow{}, model.Specs[target].ID).Error; err != nil {
			return err
		}
		if err := owner.releaseOrigins(tx, model.ID, model.Specs[target].ID); err != nil {
			return err
		}
		if left > 0 || retired > 0 && model.Source != "user" {
			return nil
		}
		if model.Source != "user" {
			return fmt.Errorf("model %s would be left without specs", model.ModelID)
		}
		// Older deployment snapshots may pin only the parent template. A
		// conflict here rolls back deletion of its final spec.
		if err := refusePinnedInferenceTemplate(tx, model.ID, ""); err != nil {
			return err
		}
		if err := refuseDanglingComponentReference(tx, model.ID, model.ModelID); err != nil {
			return err
		}
		modelDeleted = true
		return dropUserModel(tx, model.ID)
	})
	return modelDeleted, err
}

// DeleteUserInferenceTemplate removes a custom model and its specs atomically.
func (s *Store) DeleteUserInferenceTemplate(modelID string) error {
	return s.deleteUserTemplate(modelID, CatalogOwner{})
}

func (s *Store) deleteUserTemplate(modelID string, owner CatalogOwner) error {
	var model InferenceModel
	var tenant TenantID
	err := s.db.Transaction(func(tx *gorm.DB) error {
		err := tx.Where("model_id = ? AND source = ?", strings.ToLower(strings.TrimSpace(modelID)), "user").First(&model).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if err := owner.check(tx, model.ID); err != nil {
			return err
		}
		if tenant, err = owner.templateTenant(tx, model.ID); err != nil {
			return err
		}
		if err := refusePinnedInferenceTemplate(tx, model.ID, ""); err != nil {
			return err
		}
		if err := refuseDanglingComponentReference(tx, model.ID, model.ModelID); err != nil {
			return err
		}
		if err := owner.releaseOrigins(tx, model.ID, 0); err != nil {
			return err
		}
		if err := tx.Where("model_id = ? AND source = ?", model.ID, "user").Delete(&InferenceSpecRow{}).Error; err != nil {
			return err
		}
		var remaining int64
		if err := tx.Model(&InferenceSpecRow{}).Where("model_id = ?", model.ID).Count(&remaining).Error; err != nil {
			return err
		}
		retired, err := retiredCommunitySpecs(tx, model.ID)
		if err != nil {
			return err
		}
		if remaining != retired {
			return messages.WrapProductError(messages.ErrorInferenceTemplateMixedSources,
				fmt.Sprintf("template %s contains non-user specs and cannot be deleted as a whole", model.ModelID),
				map[string]any{"model": model.ModelID}, ErrInferenceTemplateMixedSources)
		}
		return dropUserModel(tx, model.ID)
	})
	if err == nil {
		s.publishTemplate(tenant, model.ID)
	}
	return err
}

// retiredCommunitySpecs counts the market specs on a model row that no
// catalog reader sees: past releases that a deployment's history, a private
// copy or a pending launch still pins (deleteCommunityReleasesTx).
func retiredCommunitySpecs(tx *gorm.DB, modelID uint) (int64, error) {
	current := tx.Model(&CommunityCopy{}).Select("current_local_release_id").Where("current_local_release_id IS NOT NULL")
	visible := tx.Model(&CommunityRelease{}).Select("local_spec_name").Where("template_id = ? AND id IN (?)", modelID, current)
	var count int64
	err := tx.Model(&InferenceSpecRow{}).Where("model_id = ? AND source = ? AND name NOT IN (?)", modelID, CommunitySpecSource, visible).Count(&count).Error
	return count, err
}

// dropUserModel removes a user's template once its own specs are gone. A row
// that retired market specs still need stays for them as the market's: it
// leaves the catalog with the user's template, and goes when the last of
// those releases does (deleteEmptyCommunityModels).
func dropUserModel(tx *gorm.DB, modelID uint) error {
	retired, err := retiredCommunitySpecs(tx, modelID)
	if err != nil {
		return err
	}
	if retired > 0 {
		return tx.Model(&InferenceModel{}).Where("id = ?", modelID).Update("source", CommunitySpecSource).Error
	}
	return tx.Delete(&InferenceModel{}, modelID).Error
}

// An empty specName checks every deployment that pins the template.
func refusePinnedInferenceTemplate(tx *gorm.DB, modelID uint, specName string) error {
	// The references of a platform catalog row are every tenant's (ADR
	// 0099 decision 7).
	query := acrossTenants(tx).db
	if specName != "" {
		query = query.Where("template_spec_source = ? AND template_spec_name = ?", "user", specName)
	}
	var deps []Deployment
	if err := query.Model(&Deployment{}).Select("ID", "Name", "TenantID").Where("template_id = ? AND desired_state <> ?", modelID, string(DeployDeleting)).
		Order("name").Find(&deps).Error; err != nil {
		return err
	}
	if len(deps) == 0 {
		return nil
	}
	group := ReferrerGroup{Kind: "deployment", Count: len(deps), Listed: true}
	names := make([]string, len(deps))
	for i, dep := range deps {
		group.Items = append(group.Items, Referrer{ID: dep.ID, Name: dep.Name, Tenant: dep.TenantID})
		names[i] = dep.Name
	}
	refused := &InUseError{Code: messages.ErrorInferenceTemplateDeploymentReference, Referrers: []ReferrerGroup{group},
		Fallback: fmt.Sprintf("deployments %s still use this template", strings.Join(names, ", ")), Err: ErrInferenceSpecInUse}
	if specName != "" {
		refused.Code, refused.Spec = messages.ErrorInferenceSpecDeploymentReference, specName
		refused.Fallback = fmt.Sprintf("deployments %s still use spec %s", strings.Join(names, ", "), specName)
	}
	return refused
}

// refuseDanglingComponentReference mirrors
// inferencecatalog.validateComponentReferences for the delete path: a model
// row may not be dropped while any other spec still mounts it as a component.
func refuseDanglingComponentReference(tx *gorm.DB, modelRowID uint, modelID string) error {
	refs, err := catalogComponentReferences(tx, modelRowID)
	if err != nil {
		return err
	}
	ref, ok := refs[modelID]
	if !ok {
		return nil
	}
	var owner InferenceModel
	if err := tx.Select("model_id").First(&owner, ref.ModelID).Error; err != nil {
		return err
	}
	return messages.WrapProductError(messages.ErrorInferenceTemplateComponentReference,
		fmt.Sprintf("%s: %s spec %s mounts %s", ErrInferenceModelReferenced, owner.ModelID, ref.Name, modelID),
		map[string]any{"owner": owner.ModelID, "spec": ref.Name}, ErrInferenceModelReferenced)
}

// Index surviving component mounts once, both for explicit deletion and
// official catalog replacement. Only the first referring spec is needed.
func catalogComponentReferences(tx *gorm.DB, excludeOwner uint) (map[string]InferenceSpecRow, error) {
	var rows []InferenceSpecRow
	if err := tx.Select("model_id", "name", "components").Where("components <> '' AND components <> '[]' AND components <> 'null'").Order("id").Find(&rows).Error; err != nil {
		return nil, err
	}
	refs := make(map[string]InferenceSpecRow)
	for _, row := range rows {
		if row.ModelID == excludeOwner {
			continue
		}
		var components []struct {
			ModelID string `json:"model_id"`
		}
		if err := json.Unmarshal([]byte(row.Components), &components); err != nil {
			return nil, fmt.Errorf("decode components for model %d spec %s: %w", row.ModelID, row.Name, err)
		}
		for _, component := range components {
			id := strings.ToLower(strings.TrimSpace(component.ModelID))
			if _, known := refs[id]; id != "" && !known {
				refs[id] = row
			}
		}
	}
	return refs, nil
}
