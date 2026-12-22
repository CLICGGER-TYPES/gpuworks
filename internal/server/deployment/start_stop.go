package deployment

import (
	"errors"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// StartStopReader reads a deployment in the caller's tenant;
// *store.TenantStore is one.
type StartStopReader interface {
	Deployment(id uint) (*store.Deployment, error)
}

// StopWriter writes the state a deployment is asked to be in; *store.Store
// is one. It does not check the tenant: a deployment reaches it only after
// the StartStopReader found it.
type StopWriter interface {
	SetDeploymentState(id uint, state store.DeploymentState) error
}

// Stopper is the use case of stopping a deployment. It needs the store
// alone, so it is not part of Service, whose dependencies reach the agents.
type Stopper struct {
	read  StartStopReader
	write StopWriter
}

// NewStopper is the stop use case over a tenant's reads and the store's
// writes.
func NewStopper(read StartStopReader, write StopWriter) *Stopper {
	return &Stopper{read: read, write: write}
}

// Stop asks for a deployment to be stopped; the controller then removes its
// instances. Stopping a stopped one writes the same state again. It is
// KindNotFound when there is none with this id, or it is another tenant's,
// and KindConflict when it is being deleted.
func (s *Stopper) Stop(id uint) error {
	// The deployment is read in the caller's tenant first: the write below
	// goes by id across tenants, so another tenant's deployment answers as a
	// missing one does (ADR 0099 decision 6).
	if _, err := s.read.Deployment(id); err != nil {
		return missingOrInternal(err)
	}
	if err := s.write.SetDeploymentState(id, store.DeployStopped); err != nil {
		if errors.Is(err, store.ErrStateChanged) {
			return beingDeleted()
		}
		return missingOrInternal(err)
	}
	return nil
}

// StartWriter makes a stopped deployment active again and answers the state
// it is in afterwards; *store.Store is one. It does not check the tenant: a
// deployment reaches it only after the StartStopReader found it.
type StartWriter interface {
	StartDeployment(id uint) (store.DeploymentState, error)
}

// StartChecks are what a start is judged by before it is written, in the
// order they are asked: the host memory behind the deployment's sleep pool,
// then its tenant's count limits. Each refusal carries its own Kind;
// *Service is one.
type StartChecks interface {
	CheckStartSleepHostBacking(dep *store.Deployment) error
	CheckStartCounts(dep *store.Deployment) error
}

// Starter is the use case of starting a stopped deployment.
type Starter struct {
	read   StartStopReader
	write  StartWriter
	checks StartChecks
}

// NewStarter is the start use case over a tenant's reads, the store's writes
// and the checks a start must pass.
func NewStarter(read StartStopReader, write StartWriter, checks StartChecks) *Starter {
	return &Starter{read: read, write: write, checks: checks}
}

// Start brings a stopped deployment back and returns it as it is afterwards:
// the controller schedules its replicas again from the configuration it
// kept. Stopping removed every instance, failed attempts included, so each
// replica starts with its whole retry budget. Starting an active deployment
// changes nothing. A stopped sleepable deployment is judged for the host
// memory behind its sleep pool as a create is, and its replicas against the
// tenant's count limits (ADR 0102 decision 3.1).
//
// It is KindNotFound when there is none with this id, or it is another
// tenant's, and KindConflict when it is being deleted or its tenant is
// disabled.
func (s *Starter) Start(id uint) (*store.Deployment, error) {
	dep, err := s.read.Deployment(id)
	if err != nil {
		return nil, missingOrInternal(err)
	}
	if err := s.checks.CheckStartSleepHostBacking(dep); err != nil {
		return nil, err
	}
	if err := s.checks.CheckStartCounts(dep); err != nil {
		return nil, err
	}
	state, err := s.write.StartDeployment(id)
	if errors.Is(err, store.ErrTenantDisabled) {
		return nil, conflict(messages.TenantDisabled())
	}
	if err != nil {
		return nil, missingOrInternal(err)
	}
	if state == store.DeployDeleting {
		return nil, beingDeleted()
	}
	started, err := s.read.Deployment(id)
	if err != nil {
		return nil, internal(err)
	}
	return started, nil
}

// missingOrInternal is a failed read or write of a deployment: there is none
// with this id, or the store failed.
func missingOrInternal(err error) error {
	if errors.Is(err, store.ErrNotFound) {
		return notFound(err)
	}
	return internal(err)
}

// beingDeleted refuses a change of a deployment that is being deleted.
func beingDeleted() error {
	return conflict(productError(messages.ErrorDeploymentDeleting, "the deployment is being deleted", nil))
}
