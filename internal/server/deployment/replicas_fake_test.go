package deployment

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/lifecycle"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/netplan"
	"gpuworks.ai/gpuworks/internal/server/nodelabel"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/scheduler"
	"gpuworks.ai/gpuworks/internal/server/store"
)

var (
	_ ReplicaReader  = (*store.TenantStore)(nil)
	_ ReplicaStore   = (*store.Store)(nil)
	_ ReplicaScaling = planning.Scaling{}
	_ ReplicaChecks  = (*Service)(nil)
	_ PlacementHints = (*lifecycle.Orders)(nil)
	_ PDReader       = (*store.TenantStore)(nil)
	_ ReplicaEvents  = (*store.Store)(nil)
	_ PDScaling      = planning.Scaling{}
)

// scalingLimit is a limit's refusal of the whole server.
var scalingLimit = messages.NewProductError("ACME_LIMIT", "the server takes no growth", map[string]any{"over": 2})

// replicaFake is a lifecycleFake that also takes a change of deployment 7's
// replicas: its nodes by UUID, its requirements and model, the scaling, the
// checks and the hints. As the store does, it writes a count only over the
// one it is told it replaces. beforeWrite runs as a write is about to be
// judged.
type replicaFake struct {
	*lifecycleFake
	named       map[string]store.Node
	reqs        nodelabel.Requirements
	rooms       map[string]*scheduler.Reason
	offline     string // the node whose agent is not connected
	beforeWrite func()

	drained  []string
	units    []planning.PDUnit // as written
	hinted   []string
	events   []restartEvent
	resolved []string

	reqsErr, nodeErr, modelErr, trialErr, matchErr error
	pinnedErr, countErr                            error
	autoErr, applyErr                              error
}

func newReplicaFake() *replicaFake {
	f := &replicaFake{lifecycleFake: newLifecycleFake(store.DeployActive), rooms: map[string]*scheduler.Reason{}}
	f.dep.Replicas, f.dep.ModelID, f.dep.NNodes = 3, 11, 1
	f.insts = []store.Instance{{UUID: "one"}, {UUID: "two"}, {UUID: "three"}}
	node := func(id uint, uuid string) store.Node {
		return store.Node{ID: id, UUID: uuid, Name: "gpu-" + uuid, State: store.NodeStateOnline, Scheduling: store.NodeSchedulable, Labels: `{"zone":"a"}`}
	}
	f.named = map[string]store.Node{"a": node(1, "a"), "b": node(2, "b")}
	return f
}

func (f *replicaFake) wrote() bool { return f.drained != nil || f.units != nil }

func (f *replicaFake) DeploymentRequirements(id uint) (nodelabel.Requirements, error) {
	f.step(fmt.Sprintf("requirements %d", id))
	return f.reqs, f.reqsErr
}

// NodeWithGPUs answers a failed read with a node beside the error, as the
// store does when only the node's credential could not be read.
func (f *replicaFake) NodeWithGPUs(uuid string) (*store.Node, error) {
	f.step("node " + uuid)
	node, ok := f.named[uuid]
	if f.nodeErr != nil {
		return &node, f.nodeErr
	}
	if !ok {
		return nil, store.ErrNotFound
	}
	return &node, nil
}

func (f *replicaFake) GetModel(id uint) (*store.Model, error) {
	f.step(fmt.Sprintf("model %d", id))
	if f.modelErr != nil {
		return nil, f.modelErr
	}
	return &store.Model{ID: id}, nil
}

func (f *replicaFake) NodeProviders([]uint) (map[uint]store.NodeProvider, error) {
	return nil, errLifecycleDisk
}

func (f *replicaFake) KubeClusterRefs([]uint) (map[uint]store.KubeCluster, error) {
	return nil, errLifecycleDisk
}

func (f *replicaFake) SlurmClusterRefs([]uint) (map[uint]store.SlurmCluster, error) {
	return nil, errLifecycleDisk
}

func (f *replicaFake) StorageScopes([]*store.Node) (map[uint][]store.Storage, error) {
	f.step("storages")
	return nil, errLifecycleDisk
}

func (f *replicaFake) resolve(nodes []store.Node) (netplan.Resolution, error) {
	f.step("networks")
	for _, node := range nodes {
		f.resolved = append(f.resolved, node.UUID)
	}
	return nil, errLifecycleDisk
}

func (f *replicaFake) online(uuid string) bool {
	f.step("online " + uuid)
	return uuid != f.offline
}

// match fills one replica with each instance; "two" has a follower.
func (f *replicaFake) match(_ *store.Deployment, insts []store.Instance) (planning.UnitMatch, error) {
	f.step("match")
	if f.matchErr != nil {
		return planning.UnitMatch{}, f.matchErr
	}
	var out planning.UnitMatch
	for i := range insts {
		slot := planning.UnitSlot{Inst: &insts[i]}
		if insts[i].UUID == "two" {
			slot.Followers = []*store.Instance{{UUID: "two-follower", State: proto.InstRunning}}
		}
		out.Slots = append(out.Slots, slot)
	}
	return out, nil
}

func (f *replicaFake) TrialReplica(ctx context.Context, dep *store.Deployment, reqs nodelabel.Requirements, node *store.Node, model *store.Model) (*scheduler.Reason, error) {
	f.stepIn(ctx, "trial "+node.UUID)
	if dep.ID != 7 || model.ID != 11 || !reflect.DeepEqual(reqs, f.reqs) {
		return nil, fmt.Errorf("tried deployment %d with model %d under %v", dep.ID, model.ID, reqs)
	}
	return f.rooms[node.UUID], f.trialErr
}

func (f *replicaFake) CheckPinnedReplicaGrowth(_ *store.Deployment, from, to int) error {
	f.step(fmt.Sprintf("pinned %d to %d", from, to))
	return f.pinnedErr
}

func (f *replicaFake) CheckReplicaCounts(_ *store.Deployment, from, to int) error {
	f.step(fmt.Sprintf("counts %d to %d", from, to))
	return f.countErr
}

func (f *replicaFake) ScaleDeploymentReplicas(id uint, from, replicas int, drain []string) error {
	f.step(fmt.Sprintf("scale %d to %d", from, replicas))
	if f.beforeWrite != nil {
		f.beforeWrite()
	}
	switch {
	case f.writeErr != nil:
		return f.writeErr
	case f.gone || id != f.dep.ID:
		return store.ErrNotFound
	case from != f.dep.Replicas:
		return store.ErrStateChanged
	}
	f.dep.Replicas, f.drained = replicas, append([]string{}, drain...)
	return nil
}

func (f *replicaFake) AutoReplicaUnits(_ *store.Deployment, replicas int, placeOn, remove []string) ([]planning.PDUnit, error) {
	f.step(fmt.Sprintf("pick %d on %v without %v", replicas, placeOn, remove))
	if f.autoErr != nil {
		return nil, f.autoErr
	}
	return make([]planning.PDUnit, replicas), nil
}

func (f *replicaFake) ApplyReplicaUnits(_ *store.Deployment, units []planning.PDUnit) error {
	f.step(fmt.Sprintf("list %d", len(units)))
	if f.applyErr != nil {
		return f.applyErr
	}
	f.dep.Replicas, f.units = len(units), units
	if f.beforeWrite != nil {
		f.beforeWrite()
	}
	return nil
}

func (f *replicaFake) HintPlacement(deploymentID uint, nodes []string) {
	f.step(fmt.Sprintf("hint %d", deploymentID))
	f.hinted = nodes
}

func (f *replicaFake) AddDeploymentEventCode(tenant store.TenantID, deploymentID uint, kind, code string, params map[string]any) {
	f.step("event")
	f.events = append(f.events, restartEvent{tenant, deploymentID, kind, code, params})
}

func (f *replicaFake) changes() *ReplicaChanges {
	return NewReplicaChanges(ReplicaDeps{Read: f, Store: f, Scaling: f, Checks: f, Hints: f, Match: f.match, Online: f.online, Resolve: f.resolve})
}

func (f *replicaFake) apply(t *testing.T, want ReplicasWanted, limit *messages.ProductError, actor string) (*store.Deployment, error) {
	t.Helper()
	change, err := f.changes().Of(7)
	if err != nil {
		t.Fatal(err)
	}
	return change.Apply(lifecycleRequest(t), want, limit, actor)
}

func (f *replicaFake) wantNothingWritten(t *testing.T) {
	t.Helper()
	if f.wrote() || f.hinted != nil || len(f.events) != 0 {
		t.Fatalf("a refused change wrote: drained %v, units %v, hinted %v, events %+v", f.drained, f.units, f.hinted, f.events)
	}
}

func wantReplicaEvents(t *testing.T, got []restartEvent, params ...map[string]any) {
	t.Helper()
	if len(got) != len(params) {
		t.Fatalf("events = %+v, want %v", got, params)
	}
	for i, event := range got {
		if event.tenant != 3 || event.deployment != 7 || event.kind != store.EventKindLifecycle || event.code != store.EventReplicasChanged || !maps.Equal(event.params, params[i]) {
			t.Fatalf("event = %+v, want %v", event, params[i])
		}
	}
}

func count(n int) *int { return &n }

func unitsOf(n int) []planning.PDUnit {
	units := make([]planning.PDUnit, n)
	for i := range units {
		units[i].NodeUUID = fmt.Sprintf("n%d", i)
	}
	return units
}

// invalidReplicas is the refusal of a wrong request.
func invalidReplicas(code, text string, params map[string]any) restartRefusal {
	return restartRefusal{kind: KindInvalid, code: code, text: text, params: params}
}

func shapeRefusal(text, want string) restartRefusal {
	return invalidReplicas(messages.ErrorReplicasBodyShape, text, map[string]any{"want": want})
}

// wantPlaceOnRefusal checks the refusal of a named node; params are compared
// deeply, since those of a node without room hold a map.
func wantPlaceOnRefusal(t *testing.T, err error, node, reason string, more map[string]any) {
	t.Helper()
	params := map[string]any{"node": node, "reason": reason}
	maps.Copy(params, more)
	var product *messages.ProductError
	if KindOf(err) != KindConflict || !errors.As(err, &product) || product.Code() != messages.ErrorReplicasPlaceOnRefused ||
		err.Error() != "node "+node+" cannot take a new replica: "+reason || !reflect.DeepEqual(product.Params(), params) {
		t.Fatalf("err = %#v (kind %d), want %s refused as %s %v", err, KindOf(err), node, reason, params)
	}
}
