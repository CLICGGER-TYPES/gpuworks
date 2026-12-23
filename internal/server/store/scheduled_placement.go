package store

import (
	"context"
	"errors"
	"fmt"

	"gorm.io/gorm"
)

// ErrPlacementOutcomeUnknown is the error of a placement whose writes all
// went through but whose commit then failed in a way that says nothing about
// whether the leader took it (the connection or the leader went away, or the
// deadline ran out while the answer was awaited): it may have committed, or
// may still. A caller must not undo what the placement stands for (release
// the cards it reserved) on it. It is joined with the database's own error.
var ErrPlacementOutcomeUnknown = errors.New("placement outcome unknown: its commit lost the connection or the database leader and may still commit")

// commitPlacement is the scheduling transaction of a placement
// (commitSchedulingDecision), bounded like WithSchedulingTx, that tells a
// failure before the commit (nothing written) from one of the commit itself
// whose outcome is unknown (placementCommitError).
func (s *Store) commitPlacement(ctx context.Context, fn func(tx *gorm.DB) error) error {
	ctx, cancel := context.WithTimeout(ctx, schedulingTransactionTimeout)
	defer cancel()
	written := false
	err := s.commitSchedulingDecision(ctx, func(tx *gorm.DB) error {
		if err := fn(tx); err != nil {
			return err
		}
		written = true
		return nil
	})
	return placementCommitError(err, written)
}

// placementCommitError is a placement transaction's error as its caller
// should see it. written says every write of the placement went through: a
// failure after that is the generation check after the writes (the term's
// refusal, which rolls back) or the commit, and a commit failure that says
// nothing about the leader's answer is ErrPlacementOutcomeUnknown. A failure
// before (a refusal, a write the database turned down, a context that ended)
// wrote nothing.
func placementCommitError(err error, written bool) error {
	if err == nil || !written || errors.Is(err, ErrStaleSchedulingGeneration) || errors.Is(err, ErrPlacementOutcomeUnknown) {
		return err
	}
	if errors.Is(err, ErrStopWriteOutcomeUnknown) || lostOnTheWay(err) {
		return fmt.Errorf("%w: %w", ErrPlacementOutcomeUnknown, err)
	}
	return err
}

// ScheduleDeploymentReplicaUnits is SetDeploymentReplicaUnits for the
// scheduling controller: moving a multi-node deployment's replicas onto other
// nodes (node failover, its undoing, drain moves, an automatic re-pick) is a
// placement, so it commits only while this process's scheduling generation is
// current (commitSchedulingDecision, ADR 0109 decision 2). A term another
// member's term has superseded gets ErrStaleSchedulingGeneration and writes
// nothing; the member that leads now decides where the replicas go
// (commitPlacement). Optional events (such as NODE_REPLACED or
// NODE_REPLACE_REVERTED) are written in the same fenced transaction.
func (s *Store) ScheduleDeploymentReplicaUnits(ctx context.Context, id uint, patch ReplicaUnitsPatch, events ...EventRecord) error {
	prepared := s.prepareDeploymentEvents(events)
	var tenant TenantID
	err := s.commitPlacement(ctx, func(tx *gorm.DB) error {
		var err error
		if tenant, err = setDeploymentReplicaUnits(tx, id, patch); err != nil {
			return err
		}
		return writePreparedEvents(tx, tenant, id, prepared)
	})
	if err == nil {
		s.publishDeployment(tenant, id, "replicas")
		s.observePreparedEvents(prepared)
	}
	return err
}

// ScheduleDeploymentPlacement is SetDeploymentPlacement for the scheduling
// controller (a PD deployment's units moved to other nodes), fenced as
// ScheduleDeploymentReplicaUnits is, writing any optional events in the same
// fenced transaction.
func (s *Store) ScheduleDeploymentPlacement(ctx context.Context, id uint, placement, nodeIDs string, nodeID uint, events ...EventRecord) error {
	prepared := s.prepareDeploymentEvents(events)
	var tenant TenantID
	err := s.commitPlacement(ctx, func(tx *gorm.DB) error {
		var err error
		if tenant, err = setDeploymentPlacement(tx, id, placement, nodeIDs, nodeID); err != nil {
			return err
		}
		return writePreparedEvents(tx, tenant, id, prepared)
	})
	if err == nil {
		s.publishDeployment(tenant, id, "placement")
		s.observePreparedEvents(prepared)
	}
	return err
}

// setDeploymentPlacement writes the placement in tx and answers the
// deployment's tenant.
func setDeploymentPlacement(tx *gorm.DB, id uint, placement, nodeIDs string, nodeID uint) (TenantID, error) {
	tenant, result := updateReturningTenant[Deployment](acrossTenants(tx).db.Model(&Deployment{}).Where("id = ?", id),
		map[string]any{"placement": placement, "node_ids": nodeIDs, "node_id": nodeID})
	return tenant, result.Error
}
