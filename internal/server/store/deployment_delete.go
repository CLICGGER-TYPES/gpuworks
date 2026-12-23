package store

import (
	"time"

	"gorm.io/gorm"
)

// deleteDeploymentsTx removes the deployments ids and the rows that hang off
// them in tx, one statement per table however many deployments there are
// (docs/dev/batch-operations.md, Scale), and returns what each leaves to
// announce. Their instances go through deleteInstancesTx once for the whole
// set; the instances' events stay, as history that only retention removes.
// The deployments' names stay behind in DeletedDeployment for the usage and
// statistics they leave. It fails with ErrNotFound when any of them is not there; the
// caller's transaction then rolls back whatever was written.
func deleteDeploymentsTx(tx *gorm.DB, ids []uint) (map[uint]deletedDeployment, error) {
	ids = sortedUnique(ids)
	out := make(map[uint]deletedDeployment, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	var deps []Deployment
	if err := acrossTenants(tx).db.Select("ID", "TenantID", "Name", "ServedName").Where("id IN ?", ids).Order("id").Find(&deps).Error; err != nil {
		return nil, err
	}
	if len(deps) != len(ids) {
		return nil, ErrNotFound
	}
	// A deployment's names stay behind in its tenant (ADR 0099 decision 1),
	// written through that tenant's handle. An older row under the same id
	// (one a restored snapshot let the sequence give out again) is replaced.
	if err := acrossTenants(tx).db.Where("id IN ?", ids).Delete(&DeletedDeployment{}).Error; err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	names := map[TenantID][]DeletedDeployment{}
	for _, dep := range deps {
		names[dep.TenantID] = append(names[dep.TenantID], DeletedDeployment{ID: dep.ID, TenantID: dep.TenantID, Name: dep.Name, ServedName: dep.ServedName, DeletedAt: now})
		out[dep.ID] = deletedDeployment{tenant: dep.TenantID}
	}
	for tenant, rows := range names {
		if err := markTenant(tx, tenant).Create(&rows).Error; err != nil {
			return nil, err
		}
	}
	var instIDs []uint
	if err := acrossTenants(tx).db.Model(&Instance{}).Where("deployment_id IN ?", ids).Order("id").Pluck("id", &instIDs).Error; err != nil {
		return nil, err
	}
	insts, removed, err := deleteInstancesTx(tx, instIDs)
	if err != nil {
		return nil, err
	}
	for _, inst := range insts {
		gone := out[inst.DeploymentID]
		gone.instances = append(gone.instances, inst.UUID)
		out[inst.DeploymentID] = gone
	}
	for _, ev := range removed {
		gone := out[ev.DeploymentID]
		gone.removals = append(gone.removals, ev)
		out[ev.DeploymentID] = gone
	}
	if err := acrossTenants(tx).db.Where("deployment_id IN ?", ids).Delete(&DeploymentNodeRequirement{}).Error; err != nil {
		return nil, err
	}
	if err := acrossTenants(tx).db.Where("deployment_id IN ?", ids).Delete(&LifecycleSchedule{}).Error; err != nil {
		return nil, err
	}
	keys, err := dropDeploymentGrants(tx, ids)
	if err != nil {
		return nil, err
	}
	for id, prefixes := range keys {
		gone := out[id]
		gone.scopedKeys = prefixes
		out[id] = gone
	}
	result := acrossTenants(tx).db.Where("id IN ?", ids).Delete(&Deployment{})
	if result.Error != nil {
		return nil, result.Error
	}
	if result.RowsAffected != int64(len(ids)) {
		return nil, ErrNotFound
	}
	return out, nil
}
