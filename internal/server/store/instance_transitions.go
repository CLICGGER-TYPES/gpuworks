package store

import (
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// ErrStateChanged reports a conditional write that found its rows no longer
// in the state the caller read them in: another writer (the controller, a
// concurrent request) got there first, and nothing was written.
//
// It is the product code STATE_CHANGED wherever it reaches a client.
var ErrStateChanged error = messages.NewProductError(messages.ErrorStateChanged, "state changed since it was read", nil)

// ReplicaFillingStates are the instance states that fill a replica
// (proto.InstanceFillsReplica), for conditional writes.
func ReplicaFillingStates() []string {
	var out []string
	for _, state := range proto.InstanceStates() {
		if proto.InstanceFillsReplica(state) {
			out = append(out, state)
		}
	}
	return out
}

// transitionInstances moves the named instances of a deployment from one of
// the from states to to, inside tx, all or none: when any of them is in
// another state it writes nothing and returns ErrStateChanged. It returns the
// rows as they were before the write.
func transitionInstances(tx *gorm.DB, depID uint, uuids []string, from []string, to, message string) ([]Instance, error) {
	if len(uuids) == 0 {
		return nil, nil
	}
	var rows []Instance
	if err := acrossTenants(tx).db.Where("deployment_id = ? AND uuid IN ? AND state IN ?", depID, uuids, from).Find(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) != len(uuids) {
		return nil, ErrStateChanged
	}
	result := acrossTenants(tx).db.Model(&Instance{}).Where("deployment_id = ? AND uuid IN ? AND state IN ?", depID, uuids, from).
		Updates(map[string]any{"state": to, "message": message, "runtime_failure": ""})
	if result.Error != nil {
		return nil, result.Error
	}
	if int(result.RowsAffected) != len(uuids) {
		return nil, ErrStateChanged
	}
	return rows, nil
}

// announceTransition records and publishes a committed transition.
func (s *Store) announceTransition(rows []Instance, to, message string) {
	if len(rows) > 0 {
		s.Bus.Advance("instance") // announced after the event rows; see Bus.Advance
	}
	for i := range rows {
		s.AddInstanceEventCode(&rows[i], "state", instanceEventStateChanged, map[string]any{"state": to, "detail": message})
		s.publishOwned(rows[i].TenantID, "instance", rows[i].UUID, to)
	}
}

// TransitionInstances moves the named instances of a deployment from one of
// the from states to to, all or none (ErrStateChanged when any has moved on),
// and records the change on each instance's timeline.
func (s *Store) TransitionInstances(depID uint, uuids []string, from []string, to, message string) error {
	var rows []Instance
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var err error
		rows, err = transitionInstances(tx, depID, uuids, from, to, message)
		return err
	})
	if err != nil {
		return err
	}
	s.announceTransition(rows, to, message)
	return nil
}

// RestartReplica is an operator's restart of one replica: TransitionInstances
// of its instances to to (draining or removing). The controller then starts
// its replacement, which a disabled tenant could not place, so the restart
// would only take a running replica away: a disabled tenant's is refused with
// ErrTenantDisabled and writes nothing (ADR 0100 decision 5).
func (s *Store) RestartReplica(depID uint, uuids []string, to string) error {
	return s.replaceReplica(depID, uuids, to, replicaRestartMessage)
}

// replicaRestartMessage is the message of a replica an operator restarted.
const replicaRestartMessage = "restart requested"

// RollReplica drains the replica a rolling restart replaces next. The roll
// read its tenant from the snapshot before; this write reads the tenant's
// row, so a disable committed in between (on any member) still keeps the
// replica running: ErrTenantDisabled, nothing written.
func (s *Store) RollReplica(depID uint, uuid string) error {
	return s.replaceReplica(depID, []string{uuid}, proto.InstDraining, RollingRestartMessage)
}

// RollingRestartMessage is the message of a replica a rolling restart drains.
const RollingRestartMessage = "rolling restart"

// replaceReplica moves uuids of a replica its controller will replace to to,
// unless the deployment's tenant is disabled (its replacement could not be
// placed).
func (s *Store) replaceReplica(depID uint, uuids []string, to, message string) error {
	var rows []Instance
	err := s.db.Transaction(func(tx *gorm.DB) error {
		if err := deploymentTenantRefusalTx(tx, depID); err != nil {
			return err
		}
		var err error
		rows, err = transitionInstances(tx, depID, uuids, ReplicaFillingStates(), to, message)
		return err
	})
	if err != nil {
		return err
	}
	s.announceTransition(rows, to, message)
	return nil
}

// StartDeployment makes a stopped deployment active again and returns the
// state it is in afterwards: active when it started or already ran, the
// unchanged state otherwise (deleting). The condition is part of the write,
// so a deletion that lands first is never undone. A deployment of a
// disabled tenant is not started (ErrTenantDisabled, ADR 0100 decision 5).
func (s *Store) StartDeployment(id uint) (DeploymentState, error) {
	var started int64
	var tenant TenantID
	err := s.db.Transaction(func(tx *gorm.DB) error {
		if err := deploymentTenantRefusalTx(tx, id); err != nil {
			return err
		}
		var result *gorm.DB
		tenant, result = updateReturningTenant[Deployment](acrossTenants(tx).db.Model(&Deployment{}).Where("id = ? AND desired_state = ?", id, string(DeployStopped)), map[string]any{"desired_state": string(DeployActive)})
		started = result.RowsAffected
		return result.Error
	})
	if err != nil {
		return "", err
	}
	if started > 0 {
		s.publishDeployment(tenant, id, "state:"+string(DeployActive))
		return DeployActive, nil
	}
	dep, err := s.GetDeployment(id)
	if err != nil {
		return "", err
	}
	return dep.State, nil
}

// deploymentRestartMessage is what an instance a deployment restart retires
// says.
const deploymentRestartMessage = "deployment restart"

// RestartDeploymentNow retires every instance of an active deployment that
// has not already stopped or begun leaving, failed attempts included (a
// restart is the operator trying again), and ends a rolling restart in
// progress, in one transaction. It returns how many instances it retired;
// ErrStateChanged when the deployment is no longer active.
func (s *Store) RestartDeploymentNow(id uint) (int, error) {
	var tenant TenantID
	var rows []Instance
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var err error
		tenant, rows, err = restartDeploymentNowTx(tx, id)
		return err
	})
	if err != nil {
		return 0, err
	}
	s.announceTransition(rows, proto.InstRemoving, deploymentRestartMessage)
	s.publishDeployment(tenant, id, "restart")
	return len(rows), nil
}

// restartDeploymentNowTx is RestartDeploymentNow inside tx, for the writes
// that restart a deployment as part of a larger change (an edit). It also
// answers the deployment's tenant.
func restartDeploymentNowTx(tx *gorm.DB, id uint) (TenantID, []Instance, error) {
	// A restart launches the replicas again: new work, which a disabled
	// tenant does not start (ADR 0100 decision 5). Its replacements would
	// wait, so the restart would only take its running replicas away.
	if err := deploymentTenantRefusalTx(tx, id); err != nil {
		return 0, nil, err
	}
	tenant, result := updateReturningTenant[Deployment](acrossTenants(tx).db.Model(&Deployment{}).Where("id = ? AND desired_state = ?", id, string(DeployActive)), map[string]any{"restart_requested_at": nil})
	if result.Error != nil {
		return 0, nil, result.Error
	}
	if result.RowsAffected == 0 {
		return 0, nil, ErrStateChanged
	}
	var uuids []string
	if err := acrossTenants(tx).db.Model(&Instance{}).Where("deployment_id = ? AND state NOT IN ?", id, []string{proto.InstStopped, proto.InstRemoving, proto.InstPendingRemoval}).Pluck("uuid", &uuids).Error; err != nil {
		return 0, nil, err
	}
	from := append(ReplicaFillingStates(), proto.InstFailed, proto.InstDraining)
	rows, err := transitionInstances(tx, id, uuids, from, proto.InstRemoving, deploymentRestartMessage)
	return tenant, rows, err
}

// RequestRollingRestart records a rolling restart of an active deployment
// asked for at at and retires the replicas' failed attempts in the same
// transaction, so every replica is replaced with its whole retry budget. A
// newer request replaces an older one: the replicas already replaced since
// the older one are replaced again. ErrStateChanged when the deployment is no
// longer active.
func (s *Store) RequestRollingRestart(id uint, at time.Time) error {
	var tenant TenantID
	var rows []Instance
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var err error
		tenant, rows, err = requestRollingRestartTx(tx, id, at)
		return err
	})
	if err != nil {
		return err
	}
	s.announceTransition(rows, proto.InstRemoving, deploymentRestartMessage)
	s.publishDeployment(tenant, id, "restart")
	return nil
}

// requestRollingRestartTx is RequestRollingRestart inside tx; it also answers
// the deployment's tenant.
func requestRollingRestartTx(tx *gorm.DB, id uint, at time.Time) (TenantID, []Instance, error) {
	if err := deploymentTenantRefusalTx(tx, id); err != nil {
		return 0, nil, err
	}
	tenant, result := updateReturningTenant[Deployment](acrossTenants(tx).db.Model(&Deployment{}).Where("id = ? AND desired_state = ?", id, string(DeployActive)), map[string]any{"restart_requested_at": at})
	if result.Error != nil {
		return 0, nil, result.Error
	}
	if result.RowsAffected == 0 {
		return 0, nil, ErrStateChanged
	}
	var failed []string
	if err := acrossTenants(tx).db.Model(&Instance{}).Where("deployment_id = ? AND state = ?", id, proto.InstFailed).Pluck("uuid", &failed).Error; err != nil {
		return 0, nil, err
	}
	rows, err := transitionInstances(tx, id, failed, []string{proto.InstFailed}, proto.InstRemoving, deploymentRestartMessage)
	return tenant, rows, err
}
