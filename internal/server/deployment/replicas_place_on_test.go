package deployment

import (
	"slices"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/nodelabel"
	"gpuworks.ai/gpuworks/internal/server/scheduler"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Every reason a named node is refused for, in the order they are judged.
func TestPlaceOnRefusals(t *testing.T) {
	judged := []string{"read", "requirements 7", "node a", "online a"}
	tried := append(slices.Clone(judged), "model 11", "trial a")
	edited := func(edit func(*store.Node)) func(*replicaFake) {
		return func(f *replicaFake) {
			node := f.named["a"]
			edit(&node)
			f.named["a"] = node
		}
	}
	needs := func(key, value string) func(*replicaFake) {
		return func(f *replicaFake) { f.reqs = nodelabel.Requirements{key: {value}} }
	}
	full := &scheduler.Reason{Code: "gpu_busy", Params: map[string]any{"free": 0}}
	for _, tc := range []struct {
		name         string
		edit         func(*replicaFake)
		nodes        []string
		node, reason string
		more         map[string]any
		steps        []string
	}{
		{"unknown", nil, []string{"nope", "a"}, "nope", "unknown", nil, []string{"read", "requirements 7", "node nope"}},
		{"offline before cordoned", func(f *replicaFake) {
			edited(func(n *store.Node) { n.Scheduling = store.NodeCordoned })(f)
			f.offline = "a"
		}, []string{"a"}, "gpu-a", "offline", nil, judged},
		{"cordoned before the requirements", func(f *replicaFake) {
			edited(func(n *store.Node) { n.Scheduling = store.NodeCordoned })(f)
			needs("zone", "b")(f)
		}, []string{"a"}, "gpu-a", "cordoned", nil, judged},
		{"draining", edited(func(n *store.Node) { n.Scheduling = store.NodeDraining }), []string{"a"}, "gpu-a", "cordoned", nil, judged},
		{"requirements before the room", func(f *replicaFake) {
			needs("zone", "b")(f)
			f.rooms["a"] = full
		}, []string{"a"}, "gpu-a", "requirements", map[string]any{"detail": "node gpu-a does not satisfy zone ∈ {b}"}, judged},
		{"a network that cannot be resolved", needs(nodelabel.KeyComputeNetwork, "3"), []string{"a"}, "gpu-a", "requirements",
			map[string]any{"detail": "node gpu-a does not satisfy " + nodelabel.KeyComputeNetwork + " ∈ {3}"}, append(slices.Clone(judged), "networks")},
		{"storages that cannot be read", needs(nodelabel.KeyStorage, "3"), []string{"a"}, "gpu-a", "requirements",
			map[string]any{"detail": "node gpu-a does not satisfy " + nodelabel.KeyStorage + " ∈ {3}"}, append(slices.Clone(judged), "storages")},
		{"no room", func(f *replicaFake) { f.rooms["a"] = full }, []string{"a"}, "gpu-a", "no_room",
			map[string]any{"code": "gpu_busy", "params": map[string]any{"free": 0}}, tried},
		{"no room on the second", func(f *replicaFake) { f.rooms["b"] = full }, []string{"a", "b"}, "gpu-b", "no_room",
			map[string]any{"code": "gpu_busy", "params": map[string]any{"free": 0}}, append(slices.Clone(tried), "node b", "online b", "trial b")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReplicaFake()
			if tc.edit != nil {
				tc.edit(f)
			}
			_, err := f.apply(t, ReplicasWanted{Replicas: count(5), PlaceOn: tc.nodes}, nil, "carol")
			wantPlaceOnRefusal(t, err, tc.node, tc.reason, tc.more)
			f.wantCalls(t, tc.steps...)
			f.wantNothingWritten(t)
		})
	}
}

// Without a live check a node is online when its stored state says so.
func TestPlaceOnReadsTheStoredState(t *testing.T) {
	f := newReplicaFake()
	node := f.named["b"]
	node.State = store.NodeStateOffline
	f.named["b"] = node
	d := ReplicaDeps{Read: f, Store: f, Scaling: f, Checks: f, Hints: f, Match: f.match}
	change, err := NewReplicaChanges(d).Of(7)
	if err != nil {
		t.Fatal(err)
	}
	_, err = change.Apply(lifecycleRequest(t), ReplicasWanted{Replicas: count(5), PlaceOn: []string{"a", "b"}}, nil, "")
	wantPlaceOnRefusal(t, err, "gpu-b", "offline", nil)
	f.wantNothingWritten(t)
}

// What cannot be read about a named node is the server's failure.
func TestPlaceOnUnreadable(t *testing.T) {
	for _, tc := range []struct {
		name  string
		edit  func(*replicaFake)
		steps []string
	}{
		{"requirements", func(f *replicaFake) { f.reqsErr = errLifecycleDisk }, []string{"read", "requirements 7"}},
		{"node", func(f *replicaFake) { f.nodeErr = errLifecycleDisk }, []string{"read", "requirements 7", "node a"}},
		{"model", func(f *replicaFake) { f.modelErr = errLifecycleDisk }, []string{"read", "requirements 7", "node a", "online a", "model 11"}},
		{"trial", func(f *replicaFake) { f.trialErr = errLifecycleDisk }, []string{"read", "requirements 7", "node a", "online a", "model 11", "trial a"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReplicaFake()
			tc.edit(f)
			_, err := f.apply(t, ReplicasWanted{Replicas: count(4), PlaceOn: []string{"a"}}, nil, "carol")
			restartRefusal{kind: KindInternal, is: errLifecycleDisk}.check(t, err)
			f.wantCalls(t, tc.steps...)
			f.wantNothingWritten(t)
		})
	}
}
