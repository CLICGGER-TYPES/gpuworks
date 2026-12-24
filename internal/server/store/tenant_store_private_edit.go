package store

import (
	"context"
	"errors"

	"gorm.io/gorm"
)

func (t *TenantStore) ImportUserCatalog(owner uint, models []InferenceModel, overwrite bool) error {
	return t.s.importUserInferenceCatalog(models, overwrite, "", "", t.CatalogOwner(owner))
}

// ImportUserCopy adds models[0], the owner's copy of source. The copy of a
// private derivative is a derivative of the same release, so its one spec
// cannot be copied together with others.
func (t *TenantStore) ImportUserCopy(ctx context.Context, owner uint, source InferenceModel, models []InferenceModel) error {
	var parent PrivateParent
	for _, spec := range source.Specs {
		if spec.Source != "user" {
			continue
		}
		origin, err := t.PrivateOrigin(owner, spec.ID)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if len(source.Specs) != 1 {
			return ErrCommunityReadOnly
		}
		parent.PrivateID = origin.PrivateID
	}
	if parent.PrivateID == 0 {
		return t.ImportUserCatalog(owner, models, false)
	}
	_, err := t.DerivePrivate(ctx, owner, models[0], parent)
	return err
}

func (t *TenantStore) DeleteUserSpec(owner uint, model, name string, keepTemplate bool) (bool, error) {
	return t.s.deleteUserSpec(model, name, t.CatalogOwner(owner), keepTemplate)
}

func (t *TenantStore) DeleteUserTemplate(owner uint, model string) error {
	return t.s.deleteUserTemplate(model, t.CatalogOwner(owner))
}

func (o CatalogOwner) origins(tx *gorm.DB) *gorm.DB {
	return markTenant(tx, o.Tenant).Model(&PrivateOrigin{}).Where("tenant_id = ?", o.Tenant).Where("owner_account_id = ?", o.Account)
}

func (o CatalogOwner) modelOrigins(tx *gorm.DB, id uint) *gorm.DB {
	specs := tx.Model(&InferenceSpecRow{}).Select("id").Where("model_id = ? AND source = ?", id, "user")
	return o.origins(tx).Where("private_id IN (?)", specs)
}

// templateTenant is the tenant of the template when it is one of the owner's
// private copies, else 0: a template of the shared catalog.
func (o CatalogOwner) templateTenant(tx *gorm.DB, id uint) (TenantID, error) {
	if o.Account == 0 {
		return 0, nil
	}
	var n int64
	if err := o.modelOrigins(tx, id).Count(&n).Error; err != nil || n == 0 {
		return 0, err
	}
	return o.Tenant, nil
}

// Never let a renamed or appended spec silently detach from the origin
// of a private derivative. Clone it explicitly to create a new identity.
func (o CatalogOwner) allowEdit(tx *gorm.DB, existing, incoming InferenceModel) error {
	if err := o.check(tx, existing.ID); err != nil {
		return err
	}
	if o.Account == 0 || len(incoming.Specs) == 0 {
		return nil
	}
	var origin PrivateOrigin
	err := o.modelOrigins(tx, existing.ID).Take(&origin).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, current := range existing.Specs {
		if current.ID == origin.PrivateID && len(incoming.Specs) == 1 && incoming.Specs[0].Name == current.Name {
			return nil
		}
	}
	return ErrCommunityReadOnly
}

func (o CatalogOwner) refreshOrigins(tx *gorm.DB, models []InferenceModel) error {
	if o.Account == 0 {
		return nil
	}
	for _, model := range models {
		var origin PrivateOrigin
		err := o.modelOrigins(tx, model.ID).Take(&origin).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		var spec InferenceSpecRow
		if err = tx.First(&spec, origin.PrivateID).Error; err != nil {
			return err
		}
		digest, err := privateConfigSHA(spec)
		if err != nil {
			return err
		}
		if origin.ConfigSHA != digest {
			if err = o.origins(tx).Where("private_id = ?", origin.PrivateID).Updates(map[string]any{"config_sha": digest, "remediation": nil}).Error; err != nil {
				return err
			}
		}
	}
	return nil
}

// A child or deployment still needs the lineage even if the user has
// removed its parent's editable row. Drop only unreferenced ancestors.
func (o CatalogOwner) releaseOrigins(tx *gorm.DB, model, id uint) error {
	if o.Account == 0 {
		return nil
	}
	var origin PrivateOrigin
	q := o.origins(tx).Where("private_id = ?", id)
	if id == 0 {
		q = o.modelOrigins(tx, model)
	}
	err := q.Take(&origin).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	for {
		var children, pins int64
		if err = o.origins(tx).Where("parent_id = ?", origin.PrivateID).Count(&children).Error; err != nil {
			return err
		}
		if err = markTenant(tx, o.Tenant).Model(&DeploymentOrigin{}).Where("tenant_id = ?", o.Tenant).Where("owner_account_id = ? AND private_id = ?", o.Account, origin.PrivateID).Count(&pins).Error; err != nil {
			return err
		}
		if children+pins != 0 {
			return nil
		}
		if err = o.origins(tx).Where("private_id = ?", origin.PrivateID).Delete(&PrivateOrigin{}).Error; err != nil {
			return err
		}
		if origin.ParentID == nil {
			break
		}
		var existing int64
		if err = tx.Model(&InferenceSpecRow{}).Where("id = ?", *origin.ParentID).Count(&existing).Error; err != nil || existing != 0 {
			return err
		}
		parent := *origin.ParentID
		origin = PrivateOrigin{}
		if err = o.origins(tx).Where("private_id = ?", parent).Take(&origin).Error; err != nil {
			return err
		}
	}
	var rel CommunityRelease
	if err = tx.First(&rel, origin.LocalReleaseID).Error; err != nil {
		return err
	}
	var copy CommunityCopy
	if err = tx.Where("copy_id = ?", rel.CopyID).Take(&copy).Error; err != nil {
		return err
	}
	if copy.CurrentLocalReleaseID != nil {
		return nil
	}
	// The copy is already out of the catalog. Reclaim only the versions
	// nothing pins; a deployment of another derivative keeps its own and is
	// no reason to refuse this one.
	_, err = deleteCommunityReleasesTx(tx, func(q *gorm.DB) *gorm.DB {
		return q.Where("copy_id = ?", rel.CopyID)
	})
	return err
}
