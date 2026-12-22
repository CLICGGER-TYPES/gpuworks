// Package storeplane supplies the inference gateway from this process's own
// store and event bus: the same reads and writes, at the same moments, the
// gateway made when it held the store itself.
package storeplane

import (
	"errors"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/inferenceapi"
	"gpuworks.ai/gpuworks/internal/server/priority"
	"gpuworks.ai/gpuworks/internal/server/proxy/plane"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Source reads and writes the store for the gateway.
type Source struct {
	*store.Store
}

// New returns the gateway's source over st, and no source for no store: the
// gateway then serves nothing and reads nothing.
func New(st *store.Store) plane.Source {
	if st == nil {
		return nil
	}
	return &Source{Store: st}
}

func mapNotFound(err error) error {
	if errors.Is(err, store.ErrNotFound) {
		return plane.ErrNotFound
	}
	return err
}

func toPlaneDeployment(d store.Deployment) plane.Deployment {
	return plane.Deployment{
		ID:                       d.ID,
		TenantID:                 plane.TenantID(d.TenantID),
		ModelID:                  d.ModelID,
		ServedName:               d.ServedName,
		Engine:                   d.Engine,
		NNodes:                   d.NNodes,
		RoutingPolicy:            d.RoutingPolicy,
		Placement:                d.Placement,
		ExtraArgs:                d.ExtraArgs,
		QuickParams:              d.QuickParams,
		CatalogSelectionSnapshot: d.CatalogSelectionSnapshot,
		TemplateID:               d.TemplateID,
		TemplateSpecSource:       d.TemplateSpecSource,
		TemplateSpecName:         d.TemplateSpecName,
		Sleepable:                d.Sleepable,
		YieldPolicy:              d.YieldPolicy,
		IdleSec:                  d.IdleSec,
		SleepLevelPref:           d.SleepLevelPref,
		MaxServeSec:              d.MaxServeSec,
		Unfinished:               d.Unfinished,
		UnfinishedWaitSec:        d.UnfinishedWaitSec,
		HoldMaxSec:               d.HoldMaxSec,
		PriorityScheduling:       d.PriorityScheduling,
		TokenizeDisabled:         d.TokenizeDisabled,
	}
}

func toPlaneDeployments(rows []store.Deployment) []plane.Deployment {
	if rows == nil {
		return nil
	}
	out := make([]plane.Deployment, len(rows))
	for i, d := range rows {
		out[i] = toPlaneDeployment(d)
	}
	return out
}

func toPlaneInstance(in store.Instance) plane.Instance {
	return plane.Instance{
		ID:               in.ID,
		TenantID:         plane.TenantID(in.TenantID),
		UUID:             in.UUID,
		DeploymentID:     in.DeploymentID,
		NodeID:           in.NodeID,
		State:            in.State,
		APIPort:          in.APIPort,
		Headless:         in.Headless,
		Role:             in.Role,
		NNodes:           in.NNodes,
		NodeRank:         in.NodeRank,
		DistGroup:        in.DistGroup,
		DistAttempt:      in.DistAttempt,
		GPUIndexes:       in.GPUIndexes,
		ScheduleExpl:     in.ScheduleExpl,
		DesiredStateJSON: in.DesiredStateJSON,
		SleepLevel:       in.SleepLevel,
		SleepHeld:        in.SleepHeld,
		Message:          in.Message,
		RuntimeFailure:   in.RuntimeFailure,
		FailedAt:         in.FailedAt,
		CreatedAt:        in.CreatedAt,
		UpdatedAt:        in.UpdatedAt,
	}
}

func toPlaneInstances(rows []store.Instance) []plane.Instance {
	if rows == nil {
		return nil
	}
	out := make([]plane.Instance, len(rows))
	for i, in := range rows {
		out[i] = toPlaneInstance(in)
	}
	return out
}

// PlaygroundFilter adapts a per-request gateway plane filter factory to the
// store rows that deployment.PlaygroundRollouts inspects.
func PlaygroundFilter(newFilter func() func(depID uint, nnodes int, instances []plane.Instance) []plane.Instance) func() func(*store.Deployment, []store.Instance) []store.Instance {
	if newFilter == nil {
		return nil
	}
	return func() func(*store.Deployment, []store.Instance) []store.Instance {
		filter := newFilter()
		if filter == nil {
			return nil
		}
		return func(dep *store.Deployment, instances []store.Instance) []store.Instance {
			kept := filter(dep.ID, dep.NNodes, toPlaneInstances(instances))
			if len(kept) == 0 {
				return nil
			}
			allowed := make(map[string]struct{}, len(kept))
			for _, in := range kept {
				allowed[in.UUID] = struct{}{}
			}
			out := make([]store.Instance, 0, len(kept))
			for _, in := range instances {
				if _, ok := allowed[in.UUID]; ok {
					out = append(out, in)
				}
			}
			return out
		}
	}
}

func toPlaneAPIKeyIdentity(id store.APIKeyIdentity) plane.APIKeyIdentity {
	return plane.APIKeyIdentity{
		KeyID:       id.KeyID,
		UserID:      id.UserID,
		Role:        id.Role,
		TenantID:    id.TenantID,
		Restricted:  id.Restricted,
		Deployments: id.Deployments,
		Priority:    id.Priority,
	}
}

// Snapshot reads the routing rows. The generation is read before the rows: a
// change committed while they are read moves it on, and the rows then read as
// possibly stale.
func (s *Source) Snapshot() (*plane.Snapshot, error) {
	snap := &plane.Snapshot{Generation: s.Generation(plane.TopicInstance) + s.Generation(plane.TopicDeployment) + 1}
	deps, err := s.RoutingDeployments()
	if err != nil {
		return nil, err
	}
	snap.Deployments = toPlaneDeployments(deps)
	insts, err := s.RoutingInstances()
	if err != nil {
		return nil, err
	}
	snap.Instances = toPlaneInstances(insts)
	if snap.NodeUUID, snap.NodeDriver, err = s.RoutingNodes(); err != nil {
		return nil, err
	}
	return snap, nil
}

// Changes forwards the bus's events of the given topics. Without a bus there
// are none, and the channel stays empty.
func (s *Source) Changes(buffer int, topics ...string) (<-chan plane.Change, func()) {
	out := make(chan plane.Change, buffer)
	if s.Bus == nil {
		return out, func() {}
	}
	sub := s.Bus.Subscribe(buffer, topics...)
	done := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		for {
			select {
			case e := <-sub.C():
				select {
				case out <- plane.Change{Topic: e.Topic, Key: e.Key, Reason: e.Reason}:
				case <-done:
					return
				}
			case <-done:
				return
			}
		}
	}()
	return out, func() {
		close(done)
		<-finished
		sub.Close()
	}
}

// Generation counts the changes the bus announced on a topic.
func (s *Source) Generation(topic string) uint64 {
	if s.Bus == nil {
		return 0
	}
	return s.Bus.Generation(topic)
}

// Announces reports whether the store has a bus.
func (s *Source) Announces() bool { return s.Bus != nil }

func (s *Source) ResolveAPIKey(presented string) (plane.APIKeyIdentity, error) {
	id, err := s.Store.ResolveAPIKey(presented)
	if err != nil {
		return plane.APIKeyIdentity{}, err
	}
	return toPlaneAPIKeyIdentity(id), nil
}

func (s *Source) APIKeyScopeByID(id uint) (plane.APIKeyIdentity, error) {
	scope, err := s.Store.APIKeyScopeByID(id)
	if err != nil {
		return plane.APIKeyIdentity{}, mapNotFound(err)
	}
	return toPlaneAPIKeyIdentity(scope), nil
}

func (s *Source) PriorityClassTable() (priority.Table, error) {
	return s.Store.PriorityClassTable()
}

func (s *Source) DeploymentsByServedName(tenant plane.TenantID, name string) ([]plane.Deployment, error) {
	rows, err := s.Store.DeploymentsByServedName(store.TenantID(tenant), name)
	if err != nil {
		return nil, err
	}
	return toPlaneDeployments(rows), nil
}

func (s *Source) GetDeployment(id uint) (*plane.Deployment, error) {
	dep, err := s.Store.GetDeployment(id)
	if err != nil {
		return nil, mapNotFound(err)
	}
	out := toPlaneDeployment(*dep)
	return &out, nil
}

func (s *Source) InstancesForDeployment(deploymentID uint) ([]plane.Instance, error) {
	rows, err := s.Store.InstancesForDeployment(deploymentID)
	if err != nil {
		return nil, err
	}
	return toPlaneInstances(rows), nil
}

func (s *Source) InstanceByUUID(uuid string) (*plane.Instance, error) {
	in, err := s.Store.InstanceByUUID(uuid)
	if err != nil {
		return nil, mapNotFound(err)
	}
	out := toPlaneInstance(*in)
	return &out, nil
}

func (s *Source) NodeByID(id uint) (*plane.Node, error) {
	n, err := s.Store.NodeByID(id)
	if err != nil {
		return nil, mapNotFound(err)
	}
	return &plane.Node{ID: n.ID, UUID: n.UUID, RuntimeDriver: n.RuntimeDriver}, nil
}

func (s *Source) GetModel(id uint) (*plane.Model, error) {
	m, err := s.Store.GetModel(id)
	if err != nil {
		return nil, mapNotFound(err)
	}
	return &plane.Model{ID: m.ID, InputModalities: m.InputModalities}, nil
}

func (s *Source) TemplateSpecAPIContracts(keys []plane.TemplateSpecKey) (map[plane.TemplateSpecKey]string, error) {
	if len(keys) == 0 {
		return map[plane.TemplateSpecKey]string{}, nil
	}
	storeKeys := make([]store.TemplateSpecKey, len(keys))
	for i, k := range keys {
		storeKeys[i] = store.TemplateSpecKey{TemplateID: k.TemplateID, Source: k.Source, Name: k.Name}
	}
	raw, err := s.Store.TemplateSpecAPIContracts(storeKeys)
	if err != nil {
		return nil, err
	}
	out := make(map[plane.TemplateSpecKey]string, len(raw))
	for k, v := range raw {
		out[plane.TemplateSpecKey{TemplateID: k.TemplateID, Source: k.Source, Name: k.Name}] = v
	}
	return out, nil
}

func (s *Source) SetNodeServingForward(nodeUUID string, status plane.ServingForwardStatus) error {
	return s.Store.SetNodeServingForward(nodeUUID, store.ServingForwardStatus{
		Mode:   status.Mode,
		Reason: status.Reason,
		At:     status.At,
	})
}

// DeploymentContract resolves the contract of a deployment's model.
func (s *Source) DeploymentContract(deployment *plane.Deployment) inferenceapi.Contract {
	if deployment == nil {
		return inferenceapi.EmptyContract()
	}
	return inferenceapi.ResolveModelContract(s.Store, deployment.ModelID)
}

func (s *Source) ListAIConfigs() ([]plane.AIConfig, error) {
	rows, err := s.Store.ListAIConfigs()
	if err != nil {
		return nil, err
	}
	out := make([]plane.AIConfig, len(rows))
	for i, c := range rows {
		out[i] = plane.AIConfig{ID: c.ID, BaseURL: c.BaseURL, APIKey: c.APIKey, Model: c.Model}
	}
	return out, nil
}

// DecryptAIKey opens an external model configuration's stored key.
func (s *Source) DecryptAIKey(box *auth.Secretbox, sealed string) (string, error) {
	return store.DecryptAIKey(box, sealed)
}
