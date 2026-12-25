package store

import (
	"context"
	"errors"
	"slices"

	"gorm.io/gorm"
)

// ManagedDeploymentsAcrossTenants is which of the deployments run a
// marketplace release: those of a market copy, and those of a private
// derivative of one, by their own tenants' records. It costs one query
// however many deployments there are, none when no user template is among them.
func (s *Store) ManagedDeploymentsAcrossTenants(deps []*Deployment) (map[uint]bool, error) {
	managed := make(map[uint]bool)
	var templates []uint
	for _, dep := range deps {
		switch {
		case dep.TemplateID == 0:
		case dep.TemplateSpecSource == CommunitySpecSource:
			managed[dep.ID] = true
		case dep.TemplateSpecSource == "user" && !slices.Contains(templates, dep.TemplateID):
			templates = append(templates, dep.TemplateID)
		}
	}
	if len(templates) == 0 {
		return managed, nil
	}
	type derivative struct {
		TenantID TenantID
		ModelID  uint
		Name     string
	}
	var origins []derivative
	if err := acrossTenants(s.reader()).db.Model(&PrivateOrigin{}).
		Select("private_origins.tenant_id, inference_specs.model_id, inference_specs.name").
		Joins("JOIN inference_specs ON inference_specs.id = private_origins.private_id").
		Where("inference_specs.model_id IN ? AND inference_specs.source = ?", templates, "user").
		Scan(&origins).Error; err != nil {
		return nil, err
	}
	derived := make(map[derivative]bool, len(origins))
	for _, origin := range origins {
		derived[origin] = true
	}
	for _, dep := range deps {
		if dep.TemplateSpecSource == "user" && derived[derivative{dep.TenantID, dep.TemplateID, dep.TemplateSpecName}] {
			managed[dep.ID] = true
		}
	}
	return managed, nil
}

// PinnedDeploymentTemplate is the template a managed deployment was launched
// from, at the release it was launched on: an upgrade or the removal of the
// copy does not move it, and neither does who asks, since the deployment is
// the tenant's to edit. It is nil for a deployment of anything else, and it
// authorizes no new launch (DeploymentTemplate does).
func (t *TenantStore) PinnedDeploymentTemplate(ctx context.Context, dep *Deployment) (*DeploymentTemplate, error) {
	managed, err := t.s.ManagedDeploymentsAcrossTenants([]*Deployment{dep})
	if err != nil || !managed[dep.ID] {
		return nil, err
	}
	db := t.s.db.WithContext(ctx)
	var target DeploymentTemplate
	if err := db.Preload("Specs").Where("id = ?", dep.TemplateID).Take(&target.Model).Error; err != nil {
		return nil, pinnedTemplateError(err)
	}
	spec, err := uniqueDeploymentSpec(target.Model.Specs, dep.TemplateSpecSource, dep.TemplateSpecName)
	if err != nil {
		return nil, err
	}
	target.Model.Specs = []InferenceSpecRow{spec}
	release := db.Where("template_id = ? AND local_spec_name = ?", dep.TemplateID, dep.TemplateSpecName)
	if dep.TemplateSpecSource != CommunitySpecSource {
		var origin PrivateOrigin
		if err := t.mark(db).Where("tenant_id = ?", t.id).Where("private_id = ?", spec.ID).Take(&origin).Error; err != nil {
			return nil, pinnedTemplateError(err)
		}
		target.PrivateID = origin.PrivateID
		release = db.Where("id = ?", origin.LocalReleaseID)
	}
	if err := release.Take(&target.Release).Error; err != nil {
		return nil, pinnedTemplateError(err)
	}
	err = db.Where("copy_id = ?", target.Release.CopyID).Take(&target.Copy).Error
	return &target, pinnedTemplateError(err)
}

func pinnedTemplateError(err error) error {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return ErrNotFound
	}
	return err
}
