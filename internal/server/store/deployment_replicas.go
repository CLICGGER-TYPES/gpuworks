package store

import (
	"context"
	"errors"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/proto"
)

// replicaRemovedMessage is what an instance drained by a scale-down says.
const replicaRemovedMessage = "replica removed"

// ScaleDeploymentReplicas changes an ordinary deployment's replica count
// from the count the caller read to replicas and marks the instances the
// operator named as draining, in one transaction, so the controller never
// sees the new count with the named instances still filling it. Both parts
// are conditional: ErrStateChanged when the count or a named instance moved
// on since the caller read them (nothing is written). The events are
// published after the commit.
func (s *Store) ScaleDeploymentReplicas(id uint, from, replicas int, drain []string) error {
	var tenant TenantID
	var drained []Instance
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var err error
		tenant, drained, err = scaleDeploymentReplicas(tx, id, from, replicas, drain)
		return err
	})
	if err != nil {
		return err
	}
	s.announceTransition(drained, proto.InstDraining, replicaRemovedMessage)
	s.publishDeployment(tenant, id, "replicas")
	return nil
}

// ScheduleDeploymentReplicas is ScaleDeploymentReplicas for the scheduling
// automation's replica orders: the count is a scheduling decision of the
// leadership term, so it commits only while the term's scheduling generation
// is current (commitPlacement, ADR 0109 decision 2), like the nodes a
// multi-node deployment's order picks. A term another member's has
// superseded gets ErrStaleSchedulingGeneration and changes nothing.
func (s *Store) ScheduleDeploymentReplicas(ctx context.Context, id uint, from, replicas int) error {
	var tenant TenantID
	err := s.commitPlacement(ctx, func(tx *gorm.DB) error {
		var err error
		tenant, _, err = scaleDeploymentReplicas(tx, id, from, replicas, nil)
		return err
	})
	if err != nil {
		return err
	}
	s.publishDeployment(tenant, id, "replicas")
	return nil
}

// scaleDeploymentReplicas is ScaleDeploymentReplicas' write in tx; it answers
// the deployment's tenant and the drained instances.
func scaleDeploymentReplicas(tx *gorm.DB, id uint, from, replicas int, drain []string) (TenantID, []Instance, error) {
	// More replicas are new work, refused while the tenant is disabled
	// (ADR 0100 decision 5); fewer never are.
	if replicas > max(from, 1) {
		if err := deploymentTenantRefusalTx(tx, id); err != nil {
			return 0, nil, err
		}
	}
	tenant, result := updateReturningTenant[Deployment](acrossTenants(tx).db.Model(&Deployment{}).Where("id = ? AND replicas = ?", id, from), map[string]any{"replicas": replicas})
	if result.Error != nil {
		return 0, nil, result.Error
	}
	if result.RowsAffected == 0 {
		var count int64
		if err := acrossTenants(tx).db.Model(&Deployment{}).Where("id = ?", id).Count(&count).Error; err != nil {
			return 0, nil, err
		}
		if count == 0 {
			return 0, nil, ErrNotFound
		}
		return 0, nil, ErrStateChanged
	}
	drained, err := transitionInstances(tx, id, drain, ReplicaFillingStates(), proto.InstDraining, replicaRemovedMessage)
	return tenant, drained, err
}

// ReplicaUnitsPatch is what listing an ordinary multi-node deployment's
// replicas writes (planning.PlanReplicaUnits derives it from the list): the
// placement that lists them, the nodes they run on (the first replica's
// leader first), that leader, and the replica count.
//
// From is the stored placement the list was derived from: the patch is
// written only while it is still the stored one.
type ReplicaUnitsPatch struct {
	From      string
	Placement string
	NodeIDs   string
	NodeID    uint
	Replicas  int
}

// SetDeploymentReplicaUnits writes a multi-node deployment's listed replicas
// in one update. A stored master address belongs to the first replica's
// leader it was resolved for; when the list leads the first replica from
// another node it is cleared, so every replica rendezvous on its own leader.
// A replica left out of the list drains by the controller's hand. A placement
// another write changed since patch.From was read is ErrStateChanged and
// writes nothing.
func (s *Store) SetDeploymentReplicaUnits(id uint, patch ReplicaUnitsPatch) error {
	var tenant TenantID
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var err error
		tenant, err = setDeploymentReplicaUnits(tx, id, patch)
		return err
	})
	if err == nil {
		s.publishDeployment(tenant, id, "replicas")
	}
	return err
}

// setDeploymentReplicaUnits is SetDeploymentReplicaUnits' write in tx; it
// answers the deployment's tenant.
func setDeploymentReplicaUnits(tx *gorm.DB, id uint, patch ReplicaUnitsPatch) (TenantID, error) {
	var dep Deployment
	if err := acrossTenants(tx).db.Select("id", "tenant_id", "node_id", "replicas", "placement").First(&dep, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return 0, ErrNotFound
		}
		return 0, err
	}
	if dep.Placement != patch.From {
		return 0, ErrStateChanged
	}
	// More replicas, or a unit the list did not have (a moved one drains its
	// running replica, and the new one would wait), are new work, refused
	// while the tenant is disabled (ADR 0100 decision 5); fewer of the same
	// units never are.
	if patch.Replicas > max(dep.Replicas, 1) || unitsAdded(dep.Placement, patch.Placement) {
		if err := deploymentTenantRefusalTx(tx, id); err != nil {
			return 0, err
		}
	}
	updates := map[string]any{"placement": patch.Placement, "node_ids": patch.NodeIDs, "node_id": patch.NodeID, "replicas": patch.Replicas}
	if dep.NodeID != patch.NodeID {
		updates["master_addr"] = ""
	}
	return dep.TenantID, acrossTenants(tx).db.Model(&Deployment{}).Where("id = ?", id).Updates(updates).Error
}
