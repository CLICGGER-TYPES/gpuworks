package store

import (
	"time"
)

// Lifecycle events an operator's restart leaves on the deployment timeline.
const (
	// EventDeploymentRestarted: an operator restarted every instance of a
	// deployment, whatever its shape. Params: instances. Rows written before
	// restart covered every shape carry PD_GROUP_RESTARTED; the UI still
	// renders them.
	EventDeploymentRestarted = "DEPLOYMENT_RESTARTED"
	// EventDeploymentRollingRestarted: an operator asked for the deployment's
	// replicas to be replaced one at a time. Params: replicas.
	EventDeploymentRollingRestarted = "DEPLOYMENT_ROLLING_RESTARTED"
	// EventDeploymentRollingStalled: a rolling restart waits on a replica
	// that spent its retry budget; it resumes once that replica is retried.
	// Params: role, replica (1-based), attempts.
	EventDeploymentRollingStalled = "DEPLOYMENT_ROLLING_STALLED"
	// EventReplicaRestarted: an operator restarted one replica through one of
	// its instances. Params: instance (the replica's leader), drain.
	EventReplicaRestarted = "REPLICA_RESTARTED"
	// EventDeploymentEdited: an operator edited the deployment's
	// configuration. Params: fields (the changed request fields, comma
	// separated), count, apply (none, rolling or all).
	EventDeploymentEdited = "DEPLOYMENT_EDITED"
	// EventDeploymentImageSourcesRefreshed: an operator had the deployment
	// pull its image by its template spec's current image sources (ADR 0038,
	// 2026-12-09 amendment). Params: before and after, the sources each
	// time, comma separated, empty for none.
	EventDeploymentImageSourcesRefreshed = "DEPLOYMENT_IMAGE_SOURCES_REFRESHED"
	// EventDeploymentDriverBelowFloor: no node met the driver floor of the
	// user-registered CUDA image the deployment runs, so a replica was placed
	// on a node below it ({node}, driver {driver}, floor {minimum_driver},
	// {image}); it may fail to start (ADR 0019, 2026-12-02 amendment).
	EventDeploymentDriverBelowFloor = "DEPLOYMENT_DRIVER_BELOW_FLOOR"
)

// HasDeploymentEventSince reports whether the deployment's timeline carries
// an event with this code from since on.
func (s *Store) HasDeploymentEventSince(deploymentID uint, code string, since time.Time) (bool, error) {
	var count int64
	err := acrossTenants(s.reader()).db.Model(&InstanceEvent{}).Where("deployment_id = ? AND code = ? AND created_at >= ?", deploymentID, code, since).Count(&count).Error
	return count > 0, err
}

// InstancesWithEvent is which of the named instances carry an event with this
// code on their timeline, in one query.
func (s *Store) InstancesWithEvent(code string, uuids []string) (map[string]bool, error) {
	out := map[string]bool{}
	if len(uuids) == 0 {
		return out, nil
	}
	var found []string
	if err := acrossTenants(s.reader()).db.Model(&InstanceEvent{}).Where("code = ? AND instance_uuid IN ?", code, uuids).Distinct().Pluck("instance_uuid", &found).Error; err != nil {
		return nil, err
	}
	for _, uuid := range found {
		out[uuid] = true
	}
	return out, nil
}

// FinishRollingRestart clears the rolling restart asked for at at. A newer
// request made meanwhile is left in place.
func (s *Store) FinishRollingRestart(id uint, at time.Time) error {
	tenant, result := updateReturningTenant[Deployment](acrossTenants(s.db).db.Model(&Deployment{}).Where("id = ? AND restart_requested_at = ?", id, at), map[string]any{"restart_requested_at": nil})
	if result.Error == nil && result.RowsAffected > 0 {
		s.publishDeployment(tenant, id, "restart-done")
	}
	return result.Error
}
