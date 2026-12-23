package store

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"gorm.io/gorm"
)

// CatalogOwner is the authenticated scope of private derivatives. Ordinary
// catalog rows without a PrivateOrigin remain platform data.
type CatalogOwner struct {
	Tenant  TenantID
	Account uint
}

func (t *TenantStore) CatalogOwner(account uint) CatalogOwner {
	return CatalogOwner{Tenant: t.id, Account: account}
}

// Private copies use a dedicated parent. Only the caller's own derivatives
// and ordinary platform rows can pass through this projection.
func (o CatalogOwner) visibleModels(tx *gorm.DB) *gorm.DB {
	db := acrossTenants(tx).db
	hidden := db.Model(&PrivateOrigin{}).Select("private_id").Where("tenant_id <> ? OR owner_account_id <> ?", o.Tenant, o.Account)
	ids := db.Model(&InferenceSpecRow{}).Select("model_id").Where("id IN (?)", hidden)
	return db.Model(&InferenceModel{}).Where("id NOT IN (?)", ids)
}

func (o CatalogOwner) check(tx *gorm.DB, model uint) error {
	var n int64
	if err := o.visibleModels(tx).Where("id = ?", model).Count(&n).Error; err != nil {
		return err
	}
	if n != 1 {
		return ErrNotFound
	}
	return nil
}

// Only current pointers belong in catalog listings. A deployment dialog
// may resolve its own temporary spec by model key, never another owner's.
func (t *TenantStore) visibleSpecs(account uint, includeStage bool) func(*gorm.DB) *gorm.DB {
	return func(db *gorm.DB) *gorm.DB {
		current := t.s.db.Model(&CommunityCopy{}).Select("current_local_release_id").Where("current_local_release_id IS NOT NULL")
		visible := t.s.db.Model(&CommunityRelease{}).Select("template_id,local_spec_name").Where("id IN (?)", current)
		if includeStage && account != 0 {
			var leased []string
			if err := t.stages(t.s.db, account).Where("expires_at > ?", time.Now().UTC()).Pluck("object_id", &leased).Error; err != nil {
				_ = db.AddError(err)
				return db
			}
			if len(leased) > 0 {
				visible = visible.Or("id IN ?", leased)
			}
		}
		return db.Where("(source <> ? OR (model_id,name) IN (?))", CommunitySpecSource, visible)
	}
}

func (t *TenantStore) VisibleInferenceModels(account uint) ([]InferenceModel, error) {
	var models []InferenceModel
	err := t.CatalogOwner(account).visibleModels(t.s.db).Preload("Specs", t.visibleSpecs(account, false)).Order("model_id").Find(&models).Error
	return slices.DeleteFunc(models, func(m InferenceModel) bool { return m.Source == CommunitySpecSource && len(m.Specs) == 0 }), err
}

func (t *TenantStore) VisibleInferenceModel(account uint, key string) (*InferenceModel, error) {
	var row InferenceModel
	err := t.CatalogOwner(account).visibleModels(t.s.db).Preload("Specs", t.visibleSpecs(account, true)).Where("model_id = ?", strings.ToLower(strings.TrimSpace(key))).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) || err == nil && row.Source == CommunitySpecSource && len(row.Specs) == 0 {
		return nil, ErrNotFound
	}
	return &row, err
}

// Components are shared by all readers of the referencing template.
// Private derivatives must never be embedded in another owner's export.
func (s *Store) ComponentInferenceModel(key string) (*InferenceModel, error) {
	row, err := s.InferenceModelByModelID(key)
	if err != nil {
		return nil, err
	}
	if err = (CatalogOwner{}).check(s.db, row.ID); err != nil {
		return nil, err
	}
	return row, nil
}

// ImportTemplateCopy copies within the shared catalog. A private template is
// not in it, and only its owner's TenantStore.ImportUserCopy keeps its origin.
func (s *Store) ImportTemplateCopy(_ context.Context, source InferenceModel, models []InferenceModel) error {
	if err := (CatalogOwner{}).check(s.db, source.ID); err != nil {
		return err
	}
	return s.ImportUserInferenceCatalog(models, false)
}

// InferenceModelIDTaken counts private templates too: model IDs are unique
// across every owner, so a copy must not be named after one it cannot see.
func (s *Store) InferenceModelIDTaken(modelID string) (bool, error) {
	_, err := s.InferenceModelByModelID(modelID)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

// VisibleWeightSources keeps the chooser and the provider probe scoped to
// the same current, unambiguous spec a deployment may request.
func (t *TenantStore) VisibleWeightSources(ctx context.Context, account, template uint, source, name string) (string, error) {
	target, err := t.deploymentTemplate(t.s.db.WithContext(ctx), account, template, source, name, nil)
	if err != nil {
		return "", err
	}
	if target == nil {
		return "", ErrNotFound
	}
	spec, err := uniqueDeploymentSpec(target.Model.Specs, source, name)
	if err != nil {
		return "", err
	}
	return spec.WeightSources, nil
}

func (t *TenantStore) CanReadCatalogPackage(account uint, digest string) error {
	db := t.s.db
	var ids []uint
	if err := db.Model(&InferenceSpecRow{}).Distinct("model_id").Where("package_digest = ?", digest).Pluck("model_id", &ids).Error; err != nil {
		return err
	}
	for _, id := range ids {
		if err := t.CatalogOwner(account).check(db, id); err != nil {
			return err
		}
	}
	return nil
}

// The parent and its only spec are created together with a server-resolved
// origin. Never accept a source ID or a provenance assertion from YAML.
func (t *TenantStore) insertDerived(tx *gorm.DB, owner uint, model InferenceModel, origin PrivateOrigin) (CopyResult, error) {
	var result CopyResult
	if t.id == 0 || owner == 0 || origin.LocalReleaseID == 0 || len(model.Specs) != 1 {
		return result, ErrCommunityConflict
	}
	normalizeInferenceModel(&model)
	var n int64
	if err := tx.Model(&InferenceModel{}).Where("model_id = ?", model.ModelID).Count(&n).Error; err != nil {
		return result, err
	}
	if n != 0 {
		return result, ErrInferenceCatalogConflict
	}
	model.Source = "user"
	model.CloneModelKey = ""
	spec := model.Specs[0]
	spec.Source, spec.CatalogChannel, spec.CatalogVersion = "user", "", ""
	model.Specs = []InferenceSpecRow{spec}
	models := []InferenceModel{model}
	if err := reconcileInferenceCatalog(tx, models, false, nil); err != nil {
		return result, err
	}
	id := models[0].ID
	var saved InferenceSpecRow
	if err := tx.Where("model_id = ? AND source = ?", id, "user").Take(&saved).Error; err != nil {
		return result, err
	}
	origin.TenantID, origin.OwnerAccountID, origin.PrivateID = t.id, owner, saved.ID
	digest, err := privateConfigSHA(saved)
	if err != nil {
		return result, err
	}
	origin.ConfigSHA = digest
	if err = t.mark(tx).Create(&origin).Error; err != nil {
		return result, err
	}
	return CopyResult{TemplateID: id, SpecName: saved.Name}, nil
}

func privateConfigSHA(spec InferenceSpecRow) (string, error) {
	spec.ID, spec.ModelID = 0, 0
	spec.CreatedAt, spec.UpdatedAt = time.Time{}, time.Time{}
	raw, err := json.Marshal(spec)
	return fmt.Sprintf("sha256:%x", sha256.Sum256(raw)), err
}

// DeploymentSaveKey detects a changed launch or a changed provenance
// between a successful deployment export and its private catalog insert.
func DeploymentSaveKey(dep *Deployment, origin *DeploymentOrigin) string {
	raw, _ := json.Marshal(struct {
		Deployment *Deployment
		Origin     *DeploymentOrigin
	}{dep, origin})
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}

type PrivateParent struct {
	PrivateID, DeploymentID uint
	SaveKey                 string
}

// A second save links to the immediate private parent and to the original
// immutable release. Name or digest coincidence never establishes ancestry.
func (t *TenantStore) DerivePrivate(ctx context.Context, owner uint, model InferenceModel, parent PrivateParent) (CopyResult, error) {
	parentID, deploymentID := parent.PrivateID, parent.DeploymentID
	var result CopyResult
	err := t.s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var origin PrivateOrigin
		switch {
		case parentID != 0 && deploymentID == 0:
			var parent PrivateOrigin
			if err := t.mark(tx).Where("tenant_id = ?", t.id).Where("owner_account_id = ? AND private_id = ?", owner, parentID).Take(&parent).Error; err != nil {
				return err
			}
			origin.LocalReleaseID, origin.ParentID = parent.LocalReleaseID, &parentID
		case deploymentID != 0 && parentID == 0:
			pinned, err := t.deploymentProvenance(tx, owner, deploymentID)
			if err != nil {
				return err
			}
			if pinned == nil {
				return ErrNotFound
			}
			var dep Deployment
			if err = t.deployments(t.mark(tx)).Where("id = ?", deploymentID).First(&dep).Error; err != nil {
				return err
			}
			if dep.State != DeployActive || parent.SaveKey != DeploymentSaveKey(&dep, pinned) {
				return ErrCommunityConflict
			}
			origin.LocalReleaseID, origin.ParentID = pinned.LocalReleaseID, pinned.PrivateID
		default:
			return ErrNotFound
		}
		var err error
		result, err = t.insertDerived(tx, owner, model, origin)
		return err
	})
	if errors.Is(err, gorm.ErrRecordNotFound) {
		err = ErrNotFound
	}
	if err == nil {
		t.s.Bus.PublishChange(InferenceTemplateTopic, fmt.Sprint(result.TemplateID), "")
	}
	return result, err
}

// A frozen deployment is authoritative even after a copy upgrade. A directly
// pinned user clone also has an origin before deployment snapshots are added.
func (t *TenantStore) deploymentProvenance(tx *gorm.DB, owner, id uint) (*DeploymentOrigin, error) {
	var dep Deployment
	if err := t.deployments(t.mark(tx)).Where("id = ?", id).Take(&dep).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	var pin DeploymentOrigin
	err := t.mark(tx).Where("tenant_id = ?", t.id).Where("deployment_id = ?", id).Take(&pin).Error
	if err == nil {
		if pin.OwnerAccountID != owner {
			return nil, ErrNotFound
		}
		return &pin, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	if dep.TemplateSpecSource == CommunitySpecSource {
		return nil, ErrCommunityConflict
	}
	if dep.TemplateID == 0 {
		return nil, nil
	}
	if err = t.CatalogOwner(owner).check(tx, dep.TemplateID); err != nil {
		return nil, err
	}
	var parent PrivateOrigin
	ids := tx.Model(&InferenceSpecRow{}).Select("id").Where("model_id = ? AND source = ?", dep.TemplateID, "user")
	err = t.mark(tx).Where("tenant_id = ?", t.id).Where("owner_account_id = ? AND private_id IN (?)", owner, ids).Take(&parent).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if dep.TemplateSpecSource != "user" || strings.TrimSpace(dep.TemplateSpecName) == "" {
		return nil, ErrCommunityConflict
	}
	var spec InferenceSpecRow
	if err = tx.Where("id = ? AND name = ?", parent.PrivateID, dep.TemplateSpecName).Take(&spec).Error; err != nil {
		return nil, ErrCommunityConflict
	}
	return &DeploymentOrigin{LocalReleaseID: parent.LocalReleaseID, PrivateID: &parent.PrivateID}, nil
}

func (t *TenantStore) DeploymentProvenance(owner, id uint) (*DeploymentOrigin, error) {
	return t.deploymentProvenance(t.s.db, owner, id)
}
