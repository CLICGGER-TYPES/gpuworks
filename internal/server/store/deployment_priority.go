package store

import "gorm.io/gorm"

// DeploymentChangePriorityScheduling is the change reason published when the
// stored priority scheduling switch of a deployment is turned off.
const DeploymentChangePriorityScheduling = "priority_scheduling"

// EventDeploymentPrioritySchedulingOff: the server stored the deployment's
// priority scheduling switch off because its launch never ran with it.
// Params: reason (the messages.ErrorPriorityScheduling* code the launch is
// refused with) and, when that refusal has any, reason_params.
const EventDeploymentPrioritySchedulingOff = "DEPLOYMENT_PRIORITY_SCHEDULING_OFF"

// DeploymentsWithPrioritySchedulingOn are the deployments stored with the
// priority scheduling switch on, in id order.
func (s *Store) DeploymentsWithPrioritySchedulingOn() ([]Deployment, error) {
	var out []Deployment
	err := acrossTenants(s.reader()).db.Where("priority_scheduling = ?", true).Order("id").Find(&out).Error
	return out, err
}

// PriorityOffReason is why a deployment's launch leaves priority scheduling
// out: the refusal's code and its params, which the timeline event carries.
type PriorityOffReason struct {
	Code   string
	Params map[string]any
}

// CompletePrioritySchedulingStep stores the priority scheduling switch off on
// the deployments reasons names, each with a lifecycle event on its
// timeline saying why (its reason), and records DataStepPriorityScheduling
// done, in one transaction (runDataStep). A deployment already off or gone
// is left as it is and gets no event; the result is how many rows changed.
// It is the one write of the step: a completion after the step is recorded
// is a no-op that changes nothing.
func (s *Store) CompletePrioritySchedulingStep(reasons map[uint]PriorityOffReason) (int64, error) {
	var changed []uint
	var tenants map[uint]TenantID
	ran, err := s.runDataStep(DataStepPriorityScheduling, func(tx *gorm.DB) error {
		var err error
		changed, tenants, err = turnOffPriorityScheduling(tx, reasons)
		return err
	})
	if err != nil || !ran {
		return 0, err
	}
	for _, id := range changed {
		s.publishDeployment(tenants[id], id, DeploymentChangePriorityScheduling)
	}
	return int64(len(changed)), nil
}

// turnOffPriorityScheduling is CompletePrioritySchedulingStep's write in tx:
// the deployments it changed, and each one's tenant.
func turnOffPriorityScheduling(tx *gorm.DB, reasons map[uint]PriorityOffReason) ([]uint, map[uint]TenantID, error) {
	if len(reasons) == 0 {
		return nil, nil, nil
	}
	ids := make([]uint, 0, len(reasons))
	for id := range reasons {
		ids = append(ids, id)
	}
	var rows []struct {
		ID       uint
		TenantID TenantID
	}
	if err := acrossTenants(tx).db.Model(&Deployment{}).Select("id", "tenant_id").Where("id IN ? AND priority_scheduling = ?", ids, true).
		Order("id").Scan(&rows).Error; err != nil {
		return nil, nil, err
	}
	if len(rows) == 0 {
		return nil, nil, nil
	}
	changed := make([]uint, len(rows))
	tenants := make(map[uint]TenantID, len(rows))
	for i, row := range rows {
		changed[i], tenants[row.ID] = row.ID, row.TenantID
	}
	if err := acrossTenants(tx).db.Model(&Deployment{}).Where("id IN ?", changed).Update("priority_scheduling", false).Error; err != nil {
		return nil, nil, err
	}
	for _, id := range changed {
		params := map[string]any{"reason": reasons[id].Code}
		if len(reasons[id].Params) > 0 {
			params["reason_params"] = reasons[id].Params
		}
		if err := addEventTo(tx, tenants[id], &InstanceEvent{DeploymentID: id}, EventKindLifecycle, EventDeploymentPrioritySchedulingOff, params); err != nil {
			return nil, nil, err
		}
	}
	return changed, tenants, nil
}
