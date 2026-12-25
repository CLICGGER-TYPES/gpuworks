package deployment

import (
	"fmt"
	"slices"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// occupiedNodeFake is node 4 with instances on it and elsewhere, of the
// deployments it holds by id. It answers what it does not hold as the store
// does, with store.ErrNotFound. calls is every step in order; a step named in
// errs fails with it.
type occupiedNodeFake struct {
	node  store.Node
	insts []store.Instance
	deps  map[uint]store.Deployment
	errs  map[string]error
	calls []string
}

// newOccupiedNodeFake is node 4 with one replica, "one", of deployment 7.
func newOccupiedNodeFake(scheduling store.NodeScheduling) *occupiedNodeFake {
	return &occupiedNodeFake{
		node:  store.Node{ID: 4, UUID: "node-4", Name: "gpu-four", Scheduling: scheduling},
		insts: []store.Instance{onNode("one", 7, 4)},
		deps:  map[uint]store.Deployment{7: activeDeployment(7, 3)},
		errs:  map[string]error{},
	}
}

func activeDeployment(id uint, tenant store.TenantID) store.Deployment {
	return store.Deployment{ID: id, TenantID: tenant, Name: fmt.Sprintf("d%d", id), State: store.DeployActive}
}

// onNode is a running instance of a deployment on a node.
func onNode(uuid string, deploymentID, nodeID uint) store.Instance {
	return store.Instance{UUID: uuid, DeploymentID: deploymentID, NodeID: nodeID, State: proto.InstRunning}
}

func (f *occupiedNodeFake) step(name string) error {
	f.calls = append(f.calls, name)
	return f.errs[name]
}

func (f *occupiedNodeFake) wantCalls(t *testing.T, want ...string) {
	t.Helper()
	if !slices.Equal(f.calls, want) {
		t.Fatalf("steps = %q, want %q", f.calls, want)
	}
}

// NodeByUUID answers a failed read with a node beside the error, as the
// store does when only the node's credential could not be read.
func (f *occupiedNodeFake) NodeByUUID(uuid string) (*store.Node, error) {
	node := f.node
	if err := f.step("node " + uuid); err != nil {
		return &node, err
	}
	if uuid != f.node.UUID {
		return nil, store.ErrNotFound
	}
	return &node, nil
}

func (f *occupiedNodeFake) InstancesForNode(nodeID uint) ([]store.Instance, error) {
	if err := f.step(fmt.Sprintf("instances on %d", nodeID)); err != nil {
		return nil, err
	}
	return f.held(func(inst store.Instance) bool { return inst.NodeID == nodeID }), nil
}

func (f *occupiedNodeFake) held(keep func(store.Instance) bool) []store.Instance {
	var out []store.Instance
	for _, inst := range f.insts {
		if keep(inst) {
			out = append(out, inst)
		}
	}
	return out
}

func (f *occupiedNodeFake) GetDeployment(id uint) (*store.Deployment, error) {
	if err := f.step(fmt.Sprintf("deployment %d", id)); err != nil {
		return nil, err
	}
	dep, ok := f.deps[id]
	if !ok {
		return nil, store.ErrNotFound
	}
	return &dep, nil
}

// evictedNodeFake is an occupiedNodeFake that is evicted: it also matches
// instances to replicas, drains them and takes the events. As the store
// does, it drains an instance only from a state the caller named.
type evictedNodeFake struct {
	*occupiedNodeFake
	failDrain int // the drain that fails with errLifecycleDisk, counted from 1; 0 for none
	drains    int
	events    []restartEvent
}

func newEvictedNodeFake() *evictedNodeFake {
	return &evictedNodeFake{occupiedNodeFake: newOccupiedNodeFake(store.NodeCordoned)}
}

func (f *evictedNodeFake) InstancesForDeployment(depID uint) ([]store.Instance, error) {
	if err := f.step(fmt.Sprintf("instances of %d", depID)); err != nil {
		return nil, err
	}
	return f.held(func(inst store.Instance) bool { return inst.DeploymentID == depID }), nil
}

// match fills a replica with each leader that fills one, its followers those
// of its group, after a replica nothing fills yet.
func (f *evictedNodeFake) match(dep *store.Deployment, insts []store.Instance) (planning.UnitMatch, error) {
	if err := f.step(fmt.Sprintf("match %d", dep.ID)); err != nil {
		return planning.UnitMatch{}, err
	}
	out := planning.UnitMatch{Slots: []planning.UnitSlot{{}}}
	for i := range insts {
		if insts[i].Headless || !proto.InstanceFillsReplica(insts[i].State) {
			continue
		}
		slot := planning.UnitSlot{Inst: &insts[i]}
		for j := range insts {
			if insts[j].Headless && insts[j].DistGroup == insts[i].DistGroup {
				slot.Followers = append(slot.Followers, nil, &insts[j])
			}
		}
		out.Slots = append(out.Slots, slot)
	}
	return out, nil
}

func (f *evictedNodeFake) TransitionInstances(depID uint, uuids []string, from []string, to, message string) error {
	name := fmt.Sprintf("drain %v of %d", uuids, depID)
	if to != proto.InstDraining || message != "evicted from node gpu-four" || !slices.Equal(from, store.ReplicaFillingStates()) {
		name += fmt.Sprintf(" from %v to %s as %q", from, to, message)
	}
	if err := f.step(name); err != nil {
		return err
	}
	if f.drains++; f.drains == f.failDrain {
		return errLifecycleDisk
	}
	for _, uuid := range uuids {
		i := slices.IndexFunc(f.insts, func(inst store.Instance) bool { return inst.UUID == uuid && inst.DeploymentID == depID })
		if i < 0 || !slices.Contains(from, f.insts[i].State) {
			return store.ErrStateChanged
		}
		f.insts[i].State = to
	}
	return nil
}

func (f *evictedNodeFake) AddDeploymentEventCode(tenant store.TenantID, deploymentID uint, kind, code string, params map[string]any) {
	_ = f.step(fmt.Sprintf("event of %d", deploymentID))
	f.events = append(f.events, restartEvent{tenant, deploymentID, kind, code, params})
}

func (f *evictedNodeFake) evict(actor string) ([]string, error) {
	return NewNodeEvictor(f, f.match).Evict("node-4", actor)
}

// drained is the instances an eviction set draining.
func (f *evictedNodeFake) drained() []string {
	var out []string
	for _, inst := range f.insts {
		if inst.State == proto.InstDraining {
			out = append(out, inst.UUID)
		}
	}
	return out
}

func (f *evictedNodeFake) wantNothingWritten(t *testing.T) {
	t.Helper()
	if f.drains != 0 || len(f.events) != 0 {
		t.Fatalf("wrote %d drains and the events %+v", f.drains, f.events)
	}
}
