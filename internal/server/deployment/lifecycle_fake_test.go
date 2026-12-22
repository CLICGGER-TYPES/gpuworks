package deployment

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/store"
)

var (
	_ StartStopReader = (*store.TenantStore)(nil)
	_ StopWriter      = (*store.Store)(nil)
	_ StartWriter     = (*store.Store)(nil)
	_ StartChecks     = (*Service)(nil)
	_ DeleteReader    = (*store.TenantStore)(nil)
	_ DeleteStore     = (*store.Store)(nil)
)

// lifecycleRequestKey marks the context of the request under test.
type lifecycleRequestKey struct{}

func lifecycleRequest(t *testing.T) context.Context {
	return context.WithValue(t.Context(), lifecycleRequestKey{}, true)
}

// lifecycleFake is deployment 7 with its instances and the nodes they run
// on. It is what the use cases of starting, stopping and deleting read,
// write, ask and sync through, and answers what it does not hold as the
// store does, with store.ErrNotFound. calls is every step in order; one that
// takes a context and was handed another than the request's says so.
type lifecycleFake struct {
	dep     store.Deployment
	gone    bool // the record was deleted
	foreign bool // the deployment is another tenant's: only the reads by tenant miss it
	insts   []store.Instance
	nodes   map[uint]store.Node
	calls   []string

	readErr, rereadErr, instancesErr error // rereadErr: every read after the first
	nodeErrs                         map[uint]error
	writeErr                         error
	backingErr, countsErr            error
	judged                           []store.DeploymentState
	syncErrs                         map[string]error
	reads                            int
}

func newLifecycleFake(state store.DeploymentState) *lifecycleFake {
	return &lifecycleFake{
		dep:   store.Deployment{ID: 7, TenantID: 3, Name: "chat", Replicas: 1, State: state},
		insts: []store.Instance{{UUID: "one", DeploymentID: 7, NodeID: 1}},
		nodes: map[uint]store.Node{1: {ID: 1, UUID: "node-1"}, 2: {ID: 2, UUID: "node-2"}, 3: {ID: 3}},
	}
}

func (f *lifecycleFake) step(name string) { f.calls = append(f.calls, name) }

func (f *lifecycleFake) stepIn(ctx context.Context, name string) {
	if ctx.Value(lifecycleRequestKey{}) == nil {
		name += " outside the request"
	}
	f.step(name)
}

func (f *lifecycleFake) wantCalls(t *testing.T, want ...string) {
	t.Helper()
	if !slices.Equal(f.calls, want) {
		t.Fatalf("steps = %q, want %q", f.calls, want)
	}
}

func (f *lifecycleFake) Deployment(id uint) (*store.Deployment, error) {
	f.step("read")
	f.reads++
	switch {
	case f.readErr != nil:
		return nil, f.readErr
	case f.rereadErr != nil && f.reads > 1:
		return nil, f.rereadErr
	case f.foreign || f.gone || id != f.dep.ID:
		return nil, store.ErrNotFound
	}
	dep := f.dep
	return &dep, nil
}

func (f *lifecycleFake) InstancesForDeployment(depID uint) ([]store.Instance, error) {
	f.step("instances")
	if f.instancesErr != nil {
		return nil, f.instancesErr
	}
	if f.gone || depID != f.dep.ID {
		return nil, nil
	}
	return slices.Clone(f.insts), nil
}

// NodeByID answers a failed read with a node beside the error, as the store
// does when only the node's credential could not be read.
func (f *lifecycleFake) NodeByID(id uint) (*store.Node, error) {
	f.step(fmt.Sprintf("node %d", id))
	node, ok := f.nodes[id]
	if err := f.nodeErrs[id]; err != nil {
		return &node, err
	}
	if !ok {
		return nil, store.ErrNotFound
	}
	return &node, nil
}

func (f *lifecycleFake) setState(id uint, state store.DeploymentState) error {
	switch {
	case f.writeErr != nil:
		return f.writeErr
	case f.gone || id != f.dep.ID:
		return store.ErrNotFound
	case f.dep.State == store.DeployDeleting && state != store.DeployDeleting:
		return store.ErrStateChanged
	}
	f.dep.State = state
	return nil
}

func (f *lifecycleFake) SetDeploymentState(id uint, state store.DeploymentState) error {
	f.step("state " + string(state))
	return f.setState(id, state)
}

func (f *lifecycleFake) SetDeploymentStateContext(ctx context.Context, id uint, state store.DeploymentState) error {
	f.stepIn(ctx, "state "+string(state))
	return f.setState(id, state)
}

func (f *lifecycleFake) StartDeployment(id uint) (store.DeploymentState, error) {
	f.step("start")
	if f.writeErr != nil {
		return "", f.writeErr
	}
	if f.gone || id != f.dep.ID {
		return "", store.ErrNotFound
	}
	if f.dep.State == store.DeployStopped {
		f.dep.State = store.DeployActive
	}
	return f.dep.State, nil
}

func (f *lifecycleFake) DeleteDeploymentContext(ctx context.Context, id uint) error {
	f.stepIn(ctx, "delete")
	if f.writeErr != nil {
		return f.writeErr
	}
	if f.gone || id != f.dep.ID {
		return store.ErrNotFound
	}
	f.gone, f.insts = true, nil
	return nil
}

func (f *lifecycleFake) CheckStartSleepHostBacking(dep *store.Deployment) error {
	f.step("host memory")
	f.judged = append(f.judged, dep.State)
	return f.backingErr
}

func (f *lifecycleFake) CheckStartCounts(dep *store.Deployment) error {
	f.step("counts")
	f.judged = append(f.judged, dep.State)
	return f.countsErr
}

func (f *lifecycleFake) SyncNodeContext(ctx context.Context, uuid string) error {
	f.stepIn(ctx, "sync "+uuid)
	return f.syncErrs[uuid]
}

// lifecycleReleaser is a lifecycleFake whose sync also releases managed
// directories, as the hub's does.
type lifecycleReleaser struct{ *lifecycleFake }

func (r lifecycleReleaser) ReleaseDeploymentDirsContext(ctx context.Context, deploymentID uint) int {
	r.stepIn(ctx, fmt.Sprintf("release %d", deploymentID))
	return 1
}
