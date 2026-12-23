package deployment

import (
	"maps"
	"slices"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

var _ NodeEvictStore = (*store.Store)(nil)

func (f *evictedNodeFake) wantEvicted(t *testing.T, want ...string) {
	t.Helper()
	evicted, err := f.evict("carol")
	if err != nil {
		t.Fatal(err)
	}
	if evicted == nil || !slices.Equal(evicted, want) {
		t.Fatalf("evicted %#v, want %q", evicted, want)
	}
	if got := f.drained(); !slices.Equal(slices.Sorted(slices.Values(got)), want) {
		t.Fatalf("draining %q, want %q", got, want)
	}
}

// The event kind Evict writes is the one the scheduling history lists its
// code under.
func TestNodeEvictionIsAScheduleEntry(t *testing.T) {
	if kind, ok := store.SchedulingEventKind(store.EventReplicaRestarted); !ok || kind != store.EventKindSchedule {
		t.Fatalf("%s is listed as %q (%v)", store.EventReplicaRestarted, kind, ok)
	}
}

// A replica is matched, drained and then recorded, in its deployment's
// tenant, with who asked when somebody is named.
func TestNodeEvictOneReplica(t *testing.T) {
	for _, actor := range []string{"carol", ""} {
		f := newEvictedNodeFake()
		evicted, err := f.evict(actor)
		if err != nil || !slices.Equal(evicted, []string{"one"}) {
			t.Fatalf("evicted %q, %v", evicted, err)
		}
		f.wantCalls(t, "node node-4", "instances on 4", "deployment 7", "instances of 7", "match 7", "drain [one] of 7", "event of 7")
		want := map[string]any{"instance": "one", "drain": true, "evicted_from": "node-4"}
		if actor != "" {
			want["actor"] = actor
		}
		if len(f.events) != 1 {
			t.Fatalf("events = %+v", f.events)
		}
		if got := f.events[0]; got.tenant != 3 || got.deployment != 7 || got.kind != store.EventKindSchedule || got.code != store.EventReplicaRestarted || !maps.Equal(got.params, want) {
			t.Fatalf("event = %+v, want %v", got, want)
		}
	}
}

// A draining node is evicted as a cordoned one is.
func TestNodeEvictADrainingNode(t *testing.T) {
	f := newEvictedNodeFake()
	f.node.Scheduling = store.NodeDraining
	f.wantEvicted(t, "one")
}

func TestNodeEvictRefusals(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*evictedNodeFake)
		want  restartRefusal
		calls []string
	}{
		{"no such node", func(f *evictedNodeFake) { f.node.UUID = "node-5" },
			restartRefusal{kind: KindNotFound, is: store.ErrNotFound}, []string{"node node-4"}},
		{"the node is unreadable", func(f *evictedNodeFake) { f.errs["node node-4"] = errLifecycleDisk },
			restartRefusal{kind: KindNotFound, is: errLifecycleDisk}, []string{"node node-4"}},
		{"the node takes replicas", func(f *evictedNodeFake) { f.node.Scheduling = store.NodeSchedulable },
			restartRefusal{kind: KindConflict, code: messages.ErrorNodeSchedulable, text: "cordon or drain the node before evicting its replicas"}, []string{"node node-4"}},
		{"its instances are unreadable", func(f *evictedNodeFake) { f.errs["instances on 4"] = errLifecycleDisk },
			restartRefusal{kind: KindInternal, is: errLifecycleDisk}, []string{"node node-4", "instances on 4"}},
		{"a deployment's instances are unreadable", func(f *evictedNodeFake) { f.errs["instances of 7"] = errLifecycleDisk },
			restartRefusal{kind: KindInternal, is: errLifecycleDisk}, []string{"node node-4", "instances on 4", "deployment 7", "instances of 7"}},
		{"a deployment cannot be matched", func(f *evictedNodeFake) { f.errs["match 7"] = errLifecycleDisk },
			restartRefusal{kind: KindInternal, is: errLifecycleDisk}, []string{"node node-4", "instances on 4", "deployment 7", "instances of 7", "match 7"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newEvictedNodeFake()
			tc.setup(f)
			evicted, err := f.evict("carol")
			tc.want.check(t, err)
			if evicted != nil {
				t.Errorf("a refusal answered %q", evicted)
			}
			f.wantCalls(t, tc.calls...)
			f.wantNothingWritten(t)
		})
	}
}

// A follower on the node takes its leader down wherever that runs, once
// however many of the generation are on the node; replicas elsewhere stay.
func TestNodeEvictDrainsTheLeader(t *testing.T) {
	f := newEvictedNodeFake()
	leader, first, second := onNode("leader", 7, 5), onNode("follower-1", 7, 4), onNode("follower-2", 7, 4)
	leader.DistGroup, first.DistGroup, second.DistGroup = "g", "g", "g"
	first.Headless, second.Headless = true, true
	f.insts = []store.Instance{leader, first, second, onNode("elsewhere", 7, 5)}
	f.wantEvicted(t, "leader")
	f.wantCalls(t, "node node-4", "instances on 4", "deployment 7", "instances of 7", "match 7", "drain [leader] of 7", "event of 7")
	if f.events[0].params["instance"] != "leader" {
		t.Fatalf("event = %+v", f.events[0])
	}
}

// Every tenant's deployments are evicted, each recorded in its own tenant.
func TestNodeEvictAcrossTenants(t *testing.T) {
	f := newEvictedNodeFake()
	f.deps[8] = activeDeployment(8, 2)
	f.insts = []store.Instance{onNode("two", 8, 4), onNode("one", 7, 4), onNode("another", 7, 4)}
	f.wantEvicted(t, "another", "one", "two")
	tenants := map[any]store.TenantID{}
	for _, event := range f.events {
		tenants[event.params["instance"]] = event.tenant
	}
	if want := (map[any]store.TenantID{"another": 3, "one": 3, "two": 2}); len(f.events) != 3 || !maps.Equal(tenants, want) {
		t.Fatalf("recorded in %v, want %v", tenants, want)
	}
}

// What fills no replica of an active deployment is passed over, and nothing
// is written for it.
func TestNodeEvictPassesOver(t *testing.T) {
	inState := func(state store.DeploymentState) func(*evictedNodeFake) {
		return func(f *evictedNodeFake) {
			dep := f.deps[7]
			dep.State = state
			f.deps[7] = dep
		}
	}
	for name, setup := range map[string]func(*evictedNodeFake){
		"an empty node":            func(f *evictedNodeFake) { f.insts = nil },
		"a deployment gone":        func(f *evictedNodeFake) { delete(f.deps, 7) },
		"an unreadable deployment": func(f *evictedNodeFake) { f.errs["deployment 7"] = errLifecycleDisk },
		"a stopped deployment":     inState(store.DeployStopped),
		"a deployment leaving":     inState(store.DeployDeleting),
		"a stopped instance":       func(f *evictedNodeFake) { f.insts[0].State = proto.InstStopped },
	} {
		t.Run(name, func(t *testing.T) {
			f := newEvictedNodeFake()
			setup(f)
			f.wantEvicted(t)
			f.wantNothingWritten(t)
		})
	}
}

// An instance that moved on since it was read is neither answered nor
// recorded, and the others are still evicted.
func TestNodeEvictLostRace(t *testing.T) {
	f := newEvictedNodeFake()
	f.insts = append(f.insts, onNode("two", 7, 4))
	f.errs["drain [one] of 7"] = store.ErrStateChanged
	f.wantEvicted(t, "two")
	if len(f.events) != 1 || f.events[0].params["instance"] != "two" {
		t.Fatalf("events = %+v", f.events)
	}
}

// A write that fails ends the eviction; the replica evicted before it stays
// evicted and recorded.
func TestNodeEvictStopsAtAFailedWrite(t *testing.T) {
	f := newEvictedNodeFake()
	f.insts = append(f.insts, onNode("two", 7, 4), onNode("three", 7, 4))
	f.failDrain = 2
	evicted, err := f.evict("carol")
	restartRefusal{kind: KindInternal, is: errLifecycleDisk}.check(t, err)
	drained := f.drained()
	if evicted != nil || f.drains != 2 || len(drained) != 1 || len(f.events) != 1 || f.events[0].params["instance"] != drained[0] {
		t.Fatalf("answered %q after %d writes, draining %q, events %+v", evicted, f.drains, drained, f.events)
	}
}
