package deployment

import (
	"errors"
	"time"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// The strategies of a restart. The default is rolling: replicas are replaced
// one at a time, each draining while its replacement starts. All stops every
// instance at once.
const (
	RestartRolling = "rolling"
	RestartAll     = "all"
)

// RestartInstances reads a deployment's instances in the caller's tenant;
// *store.TenantStore is one.
type RestartInstances interface {
	InstancesForDeployment(depID uint) ([]store.Instance, error)
}

// RestartReader reads a deployment and its instances in the caller's tenant;
// *store.TenantStore is one.
type RestartReader interface {
	RestartInstances
	Deployment(id uint) (*store.Deployment, error)
}

// RestartSources says where a deployment's replacement instances would read
// its model from; *store.Store is one.
type RestartSources interface {
	SourceRulesFor(dep *store.Deployment) (store.SourceRules, error)
	NodeByID(id uint) (*store.Node, error)
	ModelSourceOn(modelID uint, node *store.Node, rules store.SourceRules) (store.ModelSource, error)
}

// RestartStore judges the storage behind a restart, writes the restart and
// records it; *store.Store is one. It does not check the tenant: a
// deployment reaches it only after the RestartReader found it.
type RestartStore interface {
	RestartSources
	RequestRollingRestart(id uint, at time.Time) error
	RestartDeploymentNow(id uint) (int, error)
	AddDeploymentEventCode(tenant store.TenantID, deploymentID uint, kind, code string, params map[string]any)
}

// UnitMatcher is how a deployment's instances fill its replicas.
type UnitMatcher func(dep *store.Deployment, insts []store.Instance) (planning.UnitMatch, error)

// Restarts is the use case of restarting every replica of a deployment,
// whatever its shape (single-node replicas, multi-node replicas, PD roles),
// from the current network and image resolution. Every replica gets a fresh
// retry budget, so failed attempts are retired whatever the strategy.
type Restarts struct {
	read  RestartReader
	store RestartStore
	match UnitMatcher
}

// NewRestarts is the restart use case over a tenant's reads, the store's
// writes and the match of instances to replicas.
func NewRestarts(read RestartReader, st RestartStore, match UnitMatcher) *Restarts {
	return &Restarts{read: read, store: st, match: match}
}

// Restart is the restart of one deployment that was found.
type Restart struct {
	r   *Restarts
	dep *store.Deployment
}

// Of finds the deployment to restart, so a caller can answer that it does
// not exist before it reads how to restart it. Any failure to read it is
// KindNotFound.
func (r *Restarts) Of(deploymentID uint) (*Restart, error) {
	dep, err := r.read.Deployment(deploymentID)
	if err != nil {
		return nil, notFound(err)
	}
	return &Restart{r: r, dep: dep}, nil
}

// Run restarts the deployment by strategy (RestartRolling when empty),
// records it on the deployment's timeline as actor's order (nobody's when
// empty), and returns the deployment as it is afterwards.
//
// It is KindInvalid for a strategy that does not exist, and KindConflict
// when the deployment is not active, its tenant is disabled or
// CheckRestartStorage refuses. A refused restart writes and records nothing.
func (r *Restart) Run(strategy, actor string) (*store.Deployment, error) {
	if strategy == "" {
		strategy = RestartRolling
	}
	if strategy != RestartRolling && strategy != RestartAll {
		return nil, invalid(productError(messages.ErrorRestartStrategyInvalid, "strategy must be rolling or all", map[string]any{"strategy": strategy}))
	}
	if r.dep.State != store.DeployActive {
		return nil, notActive(r.dep.State)
	}
	if err := CheckRestartStorage(r.r.read, r.r.store, r.dep); err != nil {
		return nil, err
	}
	if strategy == RestartRolling {
		// Counted before the request, which retires the failed attempts.
		replicas, err := RollingRestartReplicas(r.r.read, r.r.match, r.dep)
		if err != nil {
			return nil, err
		}
		if err := r.r.store.RequestRollingRestart(r.dep.ID, time.Now().UTC()); err != nil {
			return nil, r.refused(err)
		}
		r.record(store.EventDeploymentRollingRestarted, "replicas", replicas, actor)
	} else {
		restarted, err := r.r.store.RestartDeploymentNow(r.dep.ID)
		if err != nil {
			return nil, r.refused(err)
		}
		r.record(store.EventDeploymentRestarted, "instances", restarted, actor)
	}
	updated, err := r.r.read.Deployment(r.dep.ID)
	if err != nil {
		return nil, internal(err)
	}
	return updated, nil
}

// refused is a restart the store did not write: the tenant is disabled, the
// deployment stopped being active since it was read, or the write failed.
func (r *Restart) refused(err error) error {
	switch {
	case errors.Is(err, store.ErrTenantDisabled):
		return conflict(messages.TenantDisabled())
	case errors.Is(err, store.ErrStateChanged):
		// The state that refused the write, not the one read before it.
		current := r.dep.State
		if fresh, readErr := r.r.read.Deployment(r.dep.ID); readErr == nil {
			current = fresh.State
		}
		return notActive(current)
	}
	return internal(err)
}

// record writes the restart on the deployment's timeline, in the
// deployment's tenant (ADR 0099 decision 2).
func (r *Restart) record(code, counted string, count int, actor string) {
	params := map[string]any{counted: count}
	if actor != "" {
		params["actor"] = actor
	}
	r.r.store.AddDeploymentEventCode(r.dep.TenantID, r.dep.ID, store.EventKindSchedule, code, params)
}

// notActive refuses the restart of a deployment in state.
func notActive(state store.DeploymentState) error {
	return conflict(productError(messages.ErrorDeploymentNotActive, "only an active deployment can be restarted", map[string]any{"state": string(state)}))
}

// CheckRestartStorage refuses a restart that would take a serving deployment
// down for good: an instance keeps serving while the storage it read from is
// unreachable (its weights are in GPU memory), but a replacement on that node
// could not load them, and a single-GPU restart removes the old instance
// before the new one starts. Whether a replacement could is the rule its
// launch follows (store.ModelSourceOn): refused there means refused here.
//
// Every restart asks it: of a deployment, of one replica, and an edit that
// replaces instances. All its errors are KindConflict, a failed read too: a
// restart that could not be judged is not made.
func CheckRestartStorage(read RestartInstances, sources RestartSources, dep *store.Deployment) error {
	if dep.ModelID == 0 {
		return nil
	}
	insts, err := read.InstancesForDeployment(dep.ID)
	if err != nil {
		return conflict(err)
	}
	rules, err := sources.SourceRulesFor(dep)
	if err != nil {
		return conflict(err)
	}
	checked := map[uint]bool{}
	for _, inst := range insts {
		if checked[inst.NodeID] {
			continue
		}
		checked[inst.NodeID] = true
		node, err := sources.NodeByID(inst.NodeID)
		if err != nil {
			continue
		}
		src, err := sources.ModelSourceOn(dep.ModelID, node, rules)
		if err != nil {
			return conflict(err)
		}
		if src.Action != store.SourceRefused {
			continue
		}
		storage, why := src.Location.Storage.Name, src.Reason
		if state := src.Location.NodeState; state != nil {
			why = state.State
		}
		name := nodeDisplayName(node)
		return conflict(productError(messages.ErrorStorageUnavailableOnNode,
			"the storage "+storage+" is not ready on "+name+" ("+why+"); a restarted instance could not load the model",
			map[string]any{"storage": storage, "node": name, "state": why}))
	}
	return nil
}

// RollingRestartReplicas is how many replicas a rolling restart of dep
// replaces one at a time, the count its event records; dep is a deployment
// of read's tenant. Its errors are KindInternal.
func RollingRestartReplicas(read RestartInstances, match UnitMatcher, dep *store.Deployment) (int, error) {
	insts, err := read.InstancesForDeployment(dep.ID)
	if err != nil {
		return 0, internal(err)
	}
	units, err := match(dep, insts)
	if err != nil {
		return 0, internal(err)
	}
	return len(units.Slots), nil
}
