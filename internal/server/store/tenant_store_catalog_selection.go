package store

// SetDeploymentCatalogSelection replaces the catalog selection snapshot of
// the tenant's deployment id with to, only while it is still from and the
// deployment is not being deleted: a snapshot an edit or another refresh
// rewrote meanwhile, or a deployment whose deletion began after the caller
// read it, is not written (ErrStateChanged; reading it again tells which).
// The snapshot is the only column it writes; ErrNotFound when the deployment
// is gone or another tenant's.
func (t *TenantStore) SetDeploymentCatalogSelection(id uint, from, to string) error {
	result := t.deployments(t.db()).Where("id = ? AND template_snapshot = ? AND desired_state <> ?", id, from, DeployDeleting).Update("template_snapshot", to)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		if _, err := t.Deployment(id); err != nil {
			return err
		}
		return ErrStateChanged
	}
	t.s.publishOwned(t.id, "deployment", uintKey(id), "catalog_selection")
	return nil
}
