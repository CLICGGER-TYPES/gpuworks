package store

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"gorm.io/gorm"
)

// DeploymentTemplate is a request-local catalog snapshot. A managed target
// has exactly one spec. Never infer its identity from display names or bytes.
type DeploymentTemplate struct {
	Model     InferenceModel
	Copy      CommunityCopy
	Release   CommunityRelease
	PrivateID uint
	StageID   string
}

func (d *DeploymentTemplate) Managed() bool { return d != nil && d.Release.ID != 0 }

// ErrTemplateSelectionUnavailable distinguishes an invalid managed selection
// on a visible template. Missing and private-to-someone-else IDs both keep
// returning ErrNotFound, without a second, unscoped catalog read.
var ErrTemplateSelectionUnavailable = fmt.Errorf("template selection: %w", ErrNotFound)

// DeploymentTemplate resolves private ownership before returning any launch
// values. A shared parent may also have ordinary upstream and user specs.
func (t *TenantStore) DeploymentTemplate(ctx context.Context, account, id uint, source, name, stageID string) (*DeploymentTemplate, error) {
	return t.deploymentTemplate(t.s.db.WithContext(ctx), account, id, source, name, &stageID)
}

// A nil stageID is reserved for read-only weight discovery. Every evaluation
// and launch passes the exact request value, including an omitted (empty) ID.
func (t *TenantStore) deploymentTemplate(db *gorm.DB, account, id uint, source, name string, stageID *string) (*DeploymentTemplate, error) {
	source, name = strings.ToLower(strings.TrimSpace(source)), strings.TrimSpace(name)
	if stageID != nil && *stageID != "" && (id == 0 || source != CommunitySpecSource) {
		return nil, ErrNotFound
	}
	if id == 0 {
		if source != "" || name != "" {
			return nil, ErrNotFound
		}
		return nil, nil
	}
	owner := t.CatalogOwner(account)
	var target DeploymentTemplate
	err := owner.visibleModels(db).Preload("Specs").Where("id = ?", id).Take(&target.Model).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}

	selected, err := t.selectDeploymentTemplate(db, owner, &target, source, name, stageID)
	if stageID != nil && errors.Is(err, ErrNotFound) {
		return nil, ErrTemplateSelectionUnavailable
	}
	return selected, err
}

func (t *TenantStore) selectDeploymentTemplate(db *gorm.DB, owner CatalogOwner, target *DeploymentTemplate, source, name string, stageID *string) (*DeploymentTemplate, error) {
	id, account := target.Model.ID, owner.Account
	// A private parent is dedicated to one derivative. Even a request that
	// leaves out both selectors must not fall through to automatic selection.
	var origins []PrivateOrigin
	if err := owner.modelOrigins(db, id).Limit(2).Find(&origins).Error; err != nil {
		return nil, err
	}
	if len(origins) == 0 && source != CommunitySpecSource {
		for _, spec := range target.Model.Specs {
			if name != "" && spec.Name == name && spec.Source == CommunitySpecSource {
				return nil, ErrNotFound
			}
		}
		if name != "" {
			var n int64
			if err := db.Model(&CommunityRelease{}).Where("template_id = ? AND local_spec_name = ?", id, name).Count(&n).Error; err != nil {
				return nil, err
			}
			if n != 0 {
				return nil, ErrNotFound
			}
		}
		return target, nil
	}
	if account == 0 || t.id == 0 || name == "" || source == "" {
		return nil, ErrNotFound
	}
	selected, err := uniqueDeploymentSpec(target.Model.Specs, source, name)
	if err != nil {
		return nil, err
	}
	target.Model.Specs = []InferenceSpecRow{selected}
	var releases []CommunityRelease
	query := db.Model(&CommunityRelease{})
	if len(origins) > 0 {
		sha, err := privateConfigSHA(selected)
		if err != nil || len(origins) != 1 || origins[0].PrivateID != selected.ID || origins[0].ConfigSHA != sha {
			return nil, ErrNotFound
		}
		target.PrivateID = origins[0].PrivateID
		query = query.Where("id = ?", origins[0].LocalReleaseID)
	} else {
		query = query.Where("template_id = ? AND local_spec_name = ?", id, name)
	}
	if err = query.Limit(2).Find(&releases).Error; err != nil {
		return nil, err
	}
	if len(releases) != 1 || releases[0].ID == 0 {
		return nil, ErrNotFound
	}
	target.Release = releases[0]
	err = db.Where("copy_id = ? AND template_id = ?", target.Release.CopyID, target.Release.TemplateID).Take(&target.Copy).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if target.PrivateID == 0 && (target.Copy.CurrentLocalReleaseID == nil || *target.Copy.CurrentLocalReleaseID != target.Release.ID) {
		if err := t.checkCommunityStage(db, account, target.Release.ID, stageID); err != nil {
			return nil, err
		}
		if stageID != nil {
			target.StageID = *stageID
		}
	} else if stageID != nil && *stageID != "" {
		return nil, ErrNotFound
	}
	return target, nil
}

func uniqueDeploymentSpec(specs []InferenceSpecRow, source, name string) (InferenceSpecRow, error) {
	var found InferenceSpecRow
	for _, spec := range specs {
		if spec.Name != name || spec.Source != source {
			continue
		}
		if found.ID != 0 || spec.ID == 0 {
			return InferenceSpecRow{}, ErrNotFound
		}
		found = spec
	}
	if found.ID == 0 {
		return found, ErrNotFound
	}
	return found, nil
}

// MatchesCommunitySpec compares the executable row with the native spec
// reconstructed from the authenticated original, allowing only local IDs.
func (d *DeploymentTemplate) MatchesCommunitySpec(spec InferenceSpecRow) bool {
	normalizeInferenceSpec(&spec)
	spec.Source, spec.Name = CommunitySpecSource, d.Release.LocalSpecName
	spec.CatalogChannel, spec.CatalogVersion, spec.PackageDigest = "", "", d.Release.PackageDigest
	expected, err := privateConfigSHA(spec)
	actual, readErr := privateConfigSHA(d.Model.Specs[0])
	return err == nil && readErr == nil && expected == actual
}
