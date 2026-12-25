package deployment

import (
	"fmt"
	"reflect"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/nodelabel"
	"gpuworks.ai/gpuworks/internal/server/store"
)

var _ NodeReplicasStore = (*store.Store)(nil)

// listedNodeFake is an occupiedNodeFake whose replicas are listed: it also
// knows what each deployment requires, its newest schedule entry and its
// failed replacement, and whether the node's agent is connected.
type listedNodeFake struct {
	*occupiedNodeFake
	reqs     map[uint]nodelabel.Requirements
	entries  map[uint]store.InstanceEvent
	failed   map[uint]store.Instance
	offline  bool
	rendered []*store.Deployment // what each rendered failure looked up
}

func newListedNodeFake(scheduling store.NodeScheduling) *listedNodeFake {
	return &listedNodeFake{occupiedNodeFake: newOccupiedNodeFake(scheduling), reqs: map[uint]nodelabel.Requirements{},
		entries: map[uint]store.InstanceEvent{}, failed: map[uint]store.Instance{}}
}

func (f *listedNodeFake) DeploymentRequirements(id uint) (nodelabel.Requirements, error) {
	if err := f.step(fmt.Sprintf("requirements %d", id)); err != nil {
		return nil, err
	}
	return f.reqs[id], nil
}

func (f *listedNodeFake) LatestScheduleEvent(deploymentID uint) (store.InstanceEvent, bool, error) {
	if err := f.step(fmt.Sprintf("schedule %d", deploymentID)); err != nil {
		return store.InstanceEvent{}, false, err
	}
	entry, ok := f.entries[deploymentID]
	return entry, ok, nil
}

func (f *listedNodeFake) LatestDrainFailure(deploymentID, sourceNodeID, sourceInstanceID uint) (*store.Instance, error) {
	if err := f.step(fmt.Sprintf("failure %d off %d since %d", deploymentID, sourceNodeID, sourceInstanceID)); err != nil {
		return nil, err
	}
	failed, ok := f.failed[deploymentID]
	if !ok {
		return nil, nil
	}
	return &failed, nil
}

func (f *listedNodeFake) online(uuid string) bool {
	_ = f.step("online " + uuid)
	return !f.offline
}

// render reads the failed instance's deployment, as an engine that refused
// its arguments makes the API do.
func (f *listedNodeFake) render(failed *store.Instance, dep func() *store.Deployment) *dto.ProductMessage {
	_ = f.step("render " + failed.UUID)
	f.rendered = append(f.rendered, dep())
	return &dto.ProductMessage{Code: "ACME_FAILED", Message: failed.Message}
}

func (f *listedNodeFake) list() *NodeReplicas { return NewNodeReplicas(f, f.online, f.render) }

func (f *listedNodeFake) want(t *testing.T, want NodeOccupancy) {
	t.Helper()
	got, err := f.list().Of("node-4")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(*got, want) {
		t.Fatalf("listed %+v\nwant %+v", *got, want)
	}
}

// refusedAt is a schedule entry of a deployment no node had room for.
func refusedAt(at time.Time) store.InstanceEvent {
	return store.InstanceEvent{CreatedAt: at, Data: `{"scheduler":{"code":"no_free_gpu"}}`}
}

func replicaOf(uuid string, deploymentID uint, state, kind string) dto.NodeReplica {
	return dto.NodeReplica{Instance: uuid, DeploymentID: deploymentID, Deployment: fmt.Sprintf("d%d", deploymentID), State: state, Kind: kind}
}

// What has stopped or failed is not listed, and each deployment is read once
// however many instances it has there. Outside a drain neither the agent's
// connection nor the feedback is asked for.
func TestNodeReplicasOutsideADrain(t *testing.T) {
	for _, scheduling := range []store.NodeScheduling{store.NodeSchedulable, store.NodeCordoned} {
		f := newListedNodeFake(scheduling)
		f.offline = true
		stopped, failed, leaving := onNode("stopped", 9, 4), onNode("failed", 9, 4), onNode("two", 7, 4)
		stopped.State, failed.State, leaving.State = proto.InstStopped, proto.InstFailed, proto.InstRemoving
		f.insts = append(f.insts, stopped, failed, leaving, onNode("elsewhere", 7, 5))
		f.want(t, NodeOccupancy{Scheduling: scheduling, Replicas: []dto.NodeReplica{
			replicaOf("one", 7, proto.InstRunning, "pool"), replicaOf("two", 7, proto.InstRemoving, "pool"),
		}})
		f.wantCalls(t, "node node-4", "instances on 4", "deployment 7", "requirements 7")
	}
}

func TestNodeReplicasOfAnEmptyNode(t *testing.T) {
	f := newListedNodeFake(store.NodeCordoned)
	f.insts = nil
	f.want(t, NodeOccupancy{Scheduling: store.NodeCordoned, Replicas: []dto.NodeReplica{}})
}

// A rank names its node before any requirement is read; a deployment is
// pinned only when the node is the one it requires.
func TestNodeReplicasKind(t *testing.T) {
	const pdPlacement = `{"pd":{"mode":"vllm-nixl","roles":{"prefill":{"units":[{"node_uuid":"node-4"}]},"decode":{"units":[{"node_uuid":"node-5"}]}}}}`
	for _, tc := range []struct {
		name  string
		dep   func(*store.Deployment)
		nodes []string
		kind  string
		asks  bool
	}{
		{"no requirement", nil, nil, "pool", true},
		{"only this node", nil, []string{"node-4"}, "pinned", true},
		{"only another node", nil, []string{"node-5"}, "pool", true},
		{"this node or another", nil, []string{"node-4", "node-5"}, "pool", true},
		{"several nodes", func(d *store.Deployment) { d.NNodes = 2 }, []string{"node-4"}, "named", false},
		{"PD roles", func(d *store.Deployment) { d.Placement = pdPlacement }, []string{"node-4"}, "named", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newListedNodeFake(store.NodeCordoned)
			if tc.dep != nil {
				dep := f.deps[7]
				tc.dep(&dep)
				f.deps[7] = dep
			}
			if tc.nodes != nil {
				f.reqs[7] = nodelabel.Requirements{nodelabel.KeyNode: tc.nodes}
			}
			f.want(t, NodeOccupancy{Scheduling: store.NodeCordoned, Replicas: []dto.NodeReplica{replicaOf("one", 7, proto.InstRunning, tc.kind)}})
			calls := []string{"node node-4", "instances on 4", "deployment 7"}
			if tc.asks {
				calls = append(calls, "requirements 7")
			}
			f.wantCalls(t, calls...)
		})
	}
}

// During a drain the first instance of a deployment that moves asks how its
// replacement goes; those already leaving do not show the answer.
func TestNodeReplicasOfADrain(t *testing.T) {
	f := newListedNodeFake(store.NodeDraining)
	f.offline = true
	f.deps[8] = activeDeployment(8, 2)
	f.reqs[8] = nodelabel.Requirements{nodelabel.KeyNode: {"node-4"}}
	at := time.Date(2026, 5, 1, 8, 0, 0, 0, time.UTC)
	first, draining, removing := onNode("one", 7, 4), onNode("two", 7, 4), onNode("three", 7, 4)
	first.ID, first.CreatedAt = 21, at
	draining.State, removing.State = proto.InstDraining, proto.InstRemoving
	f.insts = []store.Instance{first, draining, removing, onNode("fixed", 8, 4), onNode("four", 7, 4)}
	f.entries[7], f.entries[8] = refusedAt(at), refusedAt(at)
	f.failed[7] = store.Instance{UUID: "replacement", Message: "image pull was denied"}

	waiting := func(uuid string) dto.NodeReplica {
		item := replicaOf(uuid, 7, proto.InstRunning, "pool")
		item.DrainReason, item.DrainReasonAt, item.DrainMessage = &dto.ScheduleReason{Code: "no_free_gpu"}, &at, "image pull was denied"
		return item
	}
	f.want(t, NodeOccupancy{Scheduling: store.NodeDraining, DrainOffline: true, Replicas: []dto.NodeReplica{
		waiting("one"), replicaOf("two", 7, proto.InstDraining, "pool"), replicaOf("three", 7, proto.InstRemoving, "pool"),
		replicaOf("fixed", 8, proto.InstRunning, "pinned"), waiting("four"),
	}})
	f.wantCalls(t, "node node-4", "instances on 4", "online node-4",
		"deployment 7", "requirements 7", "schedule 7", "failure 7 off 4 since 21", "render replacement", "deployment 7",
		"deployment 8", "requirements 8")
}

// A node whose agent is connected, or whose connection nobody can tell, is
// not offline.
func TestNodeReplicasDrainOffline(t *testing.T) {
	f := newListedNodeFake(store.NodeDraining)
	f.insts = nil
	f.want(t, NodeOccupancy{Scheduling: store.NodeDraining, Replicas: []dto.NodeReplica{}})
	got, err := NewNodeReplicas(f, nil, f.render).Of("node-4")
	if err != nil || got.DrainOffline {
		t.Fatalf("listed %+v, %v", got, err)
	}
}

// The feedback on a drain: a schedule entry counts from the time the
// instance was created, and only one that says why; a failure is told by its
// message and its rendered reason, which may look its deployment up.
func TestNodeDrainFeedback(t *testing.T) {
	at := time.Date(2026, 5, 1, 8, 0, 0, 0, time.UTC)
	source := store.Instance{ID: 21, CreatedAt: at}
	later := at.Add(time.Minute)
	older, newer := refusedAt(at.Add(-time.Nanosecond)), refusedAt(later)
	for name, tc := range map[string]struct {
		entry *store.InstanceEvent
		want  dto.NodeReplica
	}{
		"nothing recorded":      {},
		"older than the source": {entry: &older},
		"newer":                 {entry: &newer, want: dto.NodeReplica{DrainReason: &dto.ScheduleReason{Code: "no_free_gpu"}, DrainReasonAt: &later}},
		"without a reason":      {entry: &store.InstanceEvent{CreatedAt: later, Data: `{"instances":2}`}},
		"free text":             {entry: &store.InstanceEvent{CreatedAt: later, Data: `no room`}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newListedNodeFake(store.NodeDraining)
			if tc.entry != nil {
				f.entries[7] = *tc.entry
			}
			got, err := f.list().DrainFeedback(7, 4, source)
			if err != nil || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("feedback = %+v, %v, want %+v", got, err, tc.want)
			}
			f.wantCalls(t, "schedule 7", "failure 7 off 4 since 21")
		})
	}
	for _, gone := range []bool{false, true} {
		f := newListedNodeFake(store.NodeDraining)
		f.failed[7] = store.Instance{UUID: "replacement", Message: "exited"}
		if gone {
			delete(f.deps, 7)
		}
		got, err := f.list().DrainFeedback(7, 4, source)
		if want := (dto.NodeReplica{DrainMessage: "exited", DrainFailure: &dto.ProductMessage{Code: "ACME_FAILED", Message: "exited"}}); err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("feedback = %+v, %v, want %+v", got, err, want)
		}
		if len(f.rendered) != 1 || (f.rendered[0] == nil) != gone {
			t.Fatalf("deployment gone %v: the failure looked up %+v", gone, f.rendered)
		}
	}
}

// A deployment that cannot be read is left out with its instances, whatever
// kept it from being read; the others are listed.
func TestNodeReplicasLeaveOutAnUnreadableDeployment(t *testing.T) {
	for _, gone := range []bool{true, false} {
		f := newListedNodeFake(store.NodeDraining)
		f.deps[8] = activeDeployment(8, 2)
		f.insts = append(f.insts, onNode("two", 8, 4))
		if gone {
			delete(f.deps, 7)
		} else {
			f.errs["deployment 7"] = errLifecycleDisk
		}
		f.want(t, NodeOccupancy{Scheduling: store.NodeDraining, Replicas: []dto.NodeReplica{replicaOf("two", 8, proto.InstRunning, "pool")}})
	}
}

func TestNodeReplicasRefusals(t *testing.T) {
	upToFeedback := []string{"node node-4", "instances on 4", "online node-4", "deployment 7", "requirements 7"}
	for _, tc := range []struct {
		fail  string
		kind  Kind
		calls []string
	}{
		{"node node-4", KindNotFound, []string{"node node-4"}},
		{"instances on 4", KindInternal, []string{"node node-4", "instances on 4"}},
		{"requirements 7", KindInternal, upToFeedback},
		{"schedule 7", KindInternal, append(upToFeedback[:len(upToFeedback):len(upToFeedback)], "schedule 7")},
		{"failure 7 off 4 since 0", KindInternal, append(upToFeedback[:len(upToFeedback):len(upToFeedback)], "schedule 7", "failure 7 off 4 since 0")},
	} {
		t.Run(tc.fail, func(t *testing.T) {
			f := newListedNodeFake(store.NodeDraining)
			f.errs[tc.fail] = errLifecycleDisk
			got, err := f.list().Of("node-4")
			restartRefusal{kind: tc.kind, is: errLifecycleDisk}.check(t, err)
			if got != nil {
				t.Errorf("a refusal answered %+v", got)
			}
			f.wantCalls(t, tc.calls...)
		})
	}

	f := newListedNodeFake(store.NodeDraining)
	_, err := f.list().Of("node-5")
	restartRefusal{kind: KindNotFound, is: store.ErrNotFound}.check(t, err)

	dep := f.deps[7]
	dep.Placement = `{"pd":`
	f.deps[7] = dep
	if _, err := f.list().Of("node-4"); err == nil || KindOf(err) != KindInternal || err.Error() != "decode placement: unexpected end of JSON input" {
		t.Fatalf("a placement that cannot be read = %v (kind %d)", err, KindOf(err))
	}
}
