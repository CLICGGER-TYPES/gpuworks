package deployment

import (
	"fmt"
	"slices"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// The kind a changed count is recorded with is the scheduling history's.
func TestReplicasChangedEventKind(t *testing.T) {
	if kind, ok := store.SchedulingEventKind(store.EventReplicasChanged); !ok || kind != store.EventKindLifecycle {
		t.Fatalf("a changed count is a %q entry (%v), want %q", kind, ok, store.EventKindLifecycle)
	}
}

// A single-node count is judged, written over the count read first, hinted,
// recorded and read again, in that order. The numbers recorded are the count
// it ran, at least one, and the one written.
func TestApplyReplicaCount(t *testing.T) {
	for _, tc := range []struct {
		name  string
		edit  func(*replicaFake)
		want  ReplicasWanted
		actor string
		steps []string
		event map[string]any
	}{
		{"grow", nil, ReplicasWanted{Replicas: count(5)}, "carol",
			[]string{"read", "pinned 3 to 5", "counts 3 to 5", "scale 3 to 5", "event", "read"}, map[string]any{"from": 3, "to": 5, "actor": "carol"}},
		{"shrink, by nobody named", nil, ReplicasWanted{Replicas: count(1)}, "",
			[]string{"read", "pinned 3 to 1", "counts 3 to 1", "scale 3 to 1", "event", "read"}, map[string]any{"from": 3, "to": 1}},
		{"the same count", nil, ReplicasWanted{Replicas: count(3)}, "carol",
			[]string{"read", "pinned 3 to 3", "counts 3 to 3", "scale 3 to 3", "read"}, nil},
		{"an unset count is one, written over what is stored", func(f *replicaFake) { f.dep.Replicas = 0 }, ReplicasWanted{Replicas: count(2)}, "carol",
			[]string{"read", "pinned 1 to 2", "counts 1 to 2", "scale 0 to 2", "event", "read"}, map[string]any{"from": 1, "to": 2, "actor": "carol"}},
		{"an unset count to one", func(f *replicaFake) { f.dep.Replicas = 0 }, ReplicasWanted{Replicas: count(1)}, "carol",
			[]string{"read", "pinned 1 to 1", "counts 1 to 1", "scale 0 to 1", "read"}, nil},
		{"a stopped deployment", func(f *replicaFake) { f.dep.State = store.DeployStopped }, ReplicasWanted{Replicas: count(planning.MaxReplicas)}, "",
			[]string{"read", "pinned 3 to 1024", "counts 3 to 1024", "scale 3 to 1024", "event", "read"}, map[string]any{"from": 3, "to": 1024}},
		{"naming what goes", nil, ReplicasWanted{Replicas: count(1), Remove: []string{"three", "two"}}, "",
			[]string{"read", "instances", "match", "pinned 3 to 1", "counts 3 to 1", "scale 3 to 1", "event", "read"}, map[string]any{"from": 3, "to": 1}},
		{"naming where new ones start", nil, ReplicasWanted{Replicas: count(6), PlaceOn: []string{"b", "a", "b"}}, "",
			[]string{"read", "requirements 7", "node b", "online b", "model 11", "trial b", "node a", "online a", "trial a", "node b", "online b",
				"pinned 3 to 6", "counts 3 to 6", "scale 3 to 6", "hint 7", "event", "read"}, map[string]any{"from": 3, "to": 6}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReplicaFake()
			if tc.edit != nil {
				tc.edit(f)
			}
			scaled, err := f.apply(t, tc.want, nil, tc.actor)
			if err != nil {
				t.Fatal(err)
			}
			f.wantCalls(t, tc.steps...)
			if scaled.ID != 7 || scaled.Replicas != *tc.want.Replicas {
				t.Fatalf("answered %+v", scaled)
			}
			if !slices.Equal(f.drained, tc.want.Remove) || !slices.Equal(f.hinted, tc.want.PlaceOn) {
				t.Fatalf("drained %v hinted %v", f.drained, f.hinted)
			}
			if tc.event == nil {
				wantReplicaEvents(t, f.events)
				return
			}
			wantReplicaEvents(t, f.events, tc.event)
		})
	}
}

func TestReplicaChangeOfAMissingDeployment(t *testing.T) {
	for _, tc := range []struct {
		name string
		id   uint
		edit func(*replicaFake)
		is   error
	}{
		{"missing", 99, func(*replicaFake) {}, store.ErrNotFound},
		{"another tenant's", 7, func(f *replicaFake) { f.foreign = true }, store.ErrNotFound},
		{"unreadable", 7, func(f *replicaFake) { f.readErr = errLifecycleDisk }, errLifecycleDisk},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReplicaFake()
			tc.edit(f)
			change, err := f.changes().Of(tc.id)
			if change != nil {
				t.Fatalf("found %+v", change)
			}
			restartRefusal{kind: KindNotFound, is: tc.is}.check(t, err)
			f.wantCalls(t, "read")
		})
	}
}

// What the request alone is refused for, each asked with what every later
// check would refuse too, and before anything more is read.
func TestReplicaChangeIsRefusedBeforeAnyRead(t *testing.T) {
	limited := restartRefusal{kind: KindForbidden, code: "ACME_LIMIT", text: "the server takes no growth", params: map[string]any{"over": 2}}
	deleting := restartRefusal{kind: KindConflict, code: messages.ErrorDeploymentDeleting, text: "the deployment is being deleted"}
	tooFew := invalidReplicas(messages.ErrorReplicasTooFew, "replicas must be at least 1; stop the deployment to run none", map[string]any{"minimum": 1})
	listed := shapeRefusal("a multi-node deployment's replicas are listed as units", "units")
	pd := func(f *replicaFake) { f.dep.Placement = `{"pd":{"mode":"vllm-nixl","roles":{}}}` }
	multi := func(f *replicaFake) { f.dep.NNodes = 2 }
	auto := func(f *replicaFake) { f.dep.NNodes, f.dep.UnitsAuto = 2, true }
	for _, tc := range []struct {
		name  string
		edit  func(*replicaFake)
		want  ReplicasWanted
		limit *messages.ProductError
		is    restartRefusal
	}{
		{"PD before the state", func(f *replicaFake) { pd(f); f.dep.State = store.DeployDeleting }, ReplicasWanted{}, scalingLimit,
			shapeRefusal("a PD deployment scales its roles with PUT /deployments/{id}/pd", "pd")},
		{"the state before the limit", func(f *replicaFake) { f.dep.State = store.DeployDeleting }, ReplicasWanted{}, scalingLimit, deleting},
		{"the limit before the count", nil, ReplicasWanted{}, scalingLimit, limited},
		{"the limit before a multi-node shape", multi, ReplicasWanted{Replicas: count(1)}, scalingLimit, limited},
		{"the limit on listed units", multi, ReplicasWanted{Units: unitsOf(1)}, scalingLimit, limited},
		{"the limit on a picked shrink", auto, ReplicasWanted{Replicas: count(1)}, scalingLimit, limited},
		{"a count for listed units", multi, ReplicasWanted{Replicas: count(2)}, nil, listed},
		{"a count beside listed units", auto, ReplicasWanted{Replicas: count(2), Units: unitsOf(2)}, nil, listed},
		{"removals beside listed units", multi, ReplicasWanted{Remove: []string{"one"}, Units: unitsOf(2)}, nil, listed},
		{"no units", multi, ReplicasWanted{}, nil, listed},
		{"no count to pick", auto, ReplicasWanted{PlaceOn: []string{"a"}}, nil, listed},
		{"units before the count", nil, ReplicasWanted{Replicas: count(0), Units: unitsOf(1)}, nil, shapeRefusal("a single-node deployment's replicas are a count", "replicas")},
		{"no count", nil, ReplicasWanted{Remove: []string{"x"}}, nil, tooFew},
		{"none", nil, ReplicasWanted{Replicas: count(0), Remove: []string{"x"}}, nil, tooFew},
		{"too many", nil, ReplicasWanted{Replicas: count(planning.MaxReplicas + 1), Remove: []string{"x"}}, nil,
			invalidReplicas(messages.ErrorReplicasTooMany, "replicas must be at most 1024", map[string]any{"maximum": 1024})},
		{"removals past the shrink", nil, ReplicasWanted{Replicas: count(2), Remove: []string{"x", "y"}, PlaceOn: []string{"a"}}, nil,
			invalidReplicas(messages.ErrorReplicasRemoveTooMany, "more instances named than replicas removed", map[string]any{"count": 2, "maximum": 1})},
		{"removals while growing", nil, ReplicasWanted{Replicas: count(4), Remove: []string{"one"}, PlaceOn: []string{"a", "b"}}, nil,
			invalidReplicas(messages.ErrorReplicasRemoveTooMany, "more instances named than replicas removed", map[string]any{"count": 1, "maximum": 0})},
		{"nodes past the growth", nil, ReplicasWanted{Replicas: count(4), PlaceOn: []string{"nope", "b"}}, nil,
			invalidReplicas(messages.ErrorReplicasPlaceOnTooMany, "more nodes named than replicas added", map[string]any{"count": 2, "maximum": 1})},
		{"nodes while shrinking", nil, ReplicasWanted{Replicas: count(1), PlaceOn: []string{"a"}}, nil,
			invalidReplicas(messages.ErrorReplicasPlaceOnTooMany, "more nodes named than replicas added", map[string]any{"count": 1, "maximum": 0})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReplicaFake()
			if tc.edit != nil {
				tc.edit(f)
			}
			scaled, err := f.apply(t, tc.want, tc.limit, "carol")
			if scaled != nil {
				t.Fatalf("a refused change answered %+v", scaled)
			}
			tc.is.check(t, err)
			f.wantCalls(t, "read")
			f.wantNothingWritten(t)
		})
	}
	t.Run("an unreadable placement", func(t *testing.T) {
		f := newReplicaFake()
		f.dep.Placement, f.dep.State = `{"pd":7}`, store.DeployDeleting
		if _, err := f.apply(t, ReplicasWanted{}, scalingLimit, ""); err == nil || KindOf(err) != KindInternal {
			t.Fatalf("err = %v (kind %d)", err, KindOf(err))
		}
		f.wantNothingWritten(t)
	})
}

// Under a limit a shrink goes the way it goes without one.
func TestReplicaShrinkUnderALimit(t *testing.T) {
	f := newReplicaFake()
	if _, err := f.apply(t, ReplicasWanted{Replicas: count(2), Remove: []string{"one"}}, scalingLimit, ""); err != nil {
		t.Fatal(err)
	}
	if f.dep.Replicas != 2 || !slices.Equal(f.drained, []string{"one"}) {
		t.Fatalf("replicas %d drained %v", f.dep.Replicas, f.drained)
	}
}

// A single-node deployment shrinks only to a count below the one it wants
// now and at least one; a multi-node deployment's scaling is never counted
// as a shrink.
func TestReplicasShrink(t *testing.T) {
	single := &store.Deployment{Replicas: 3, NNodes: 1}
	for _, tc := range []struct {
		dep    *store.Deployment
		want   ReplicasWanted
		shrink bool
	}{
		{single, ReplicasWanted{Replicas: count(2)}, true},
		{single, ReplicasWanted{Replicas: count(1), Remove: []string{"a", "b"}}, true},
		{single, ReplicasWanted{Replicas: count(3)}, false},
		{single, ReplicasWanted{Replicas: count(4)}, false},
		{single, ReplicasWanted{Replicas: count(0)}, false},
		{single, ReplicasWanted{}, false},
		{single, ReplicasWanted{Replicas: count(2), PlaceOn: []string{"n1"}}, false},
		{single, ReplicasWanted{Replicas: count(2), Units: unitsOf(1)}, false},
		{&store.Deployment{Replicas: 0, NNodes: 1}, ReplicasWanted{Replicas: count(1)}, false},
		{&store.Deployment{Replicas: 3, NNodes: 2}, ReplicasWanted{Replicas: count(1)}, false},
	} {
		if got := tc.want.shrinks(tc.dep); got != tc.shrink {
			t.Errorf("%+v to %+v: shrink %t, want %t", *tc.dep, tc.want, got, tc.shrink)
		}
	}
}

// The instances named for the replicas that go each lead another replica.
func TestReplicaRemovalRefusals(t *testing.T) {
	invalidInstance := func(uuid string) restartRefusal {
		return invalidReplicas(messages.ErrorReplicasRemoveInvalid, "a named instance does not fill a replica of this deployment", map[string]any{"instance": uuid})
	}
	failed := restartRefusal{kind: KindInternal, is: errLifecycleDisk}
	for _, tc := range []struct {
		name   string
		edit   func(*replicaFake)
		remove []string
		want   restartRefusal
		steps  []string
	}{
		{"unknown", nil, []string{"one", "nope"}, invalidInstance("nope"), []string{"read", "instances", "match"}},
		{"a follower", nil, []string{"two-follower"}, invalidInstance("two-follower"), []string{"read", "instances", "match"}},
		{"named twice", nil, []string{"one", "one"}, invalidInstance("one"), []string{"read", "instances", "match"}},
		{"unreadable instances", func(f *replicaFake) { f.instancesErr = errLifecycleDisk }, []string{"one"}, failed, []string{"read", "instances"}},
		{"unmatched instances", func(f *replicaFake) { f.matchErr = errLifecycleDisk }, []string{"one"}, failed, []string{"read", "instances", "match"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReplicaFake()
			if tc.edit != nil {
				tc.edit(f)
			}
			_, err := f.apply(t, ReplicasWanted{Replicas: count(1), Remove: tc.remove}, nil, "carol")
			tc.want.check(t, err)
			f.wantCalls(t, tc.steps...)
			f.wantNothingWritten(t)
		})
	}
}

// The checks' refusals keep their own Kind, and what the store refuses or
// fails is told apart: a disabled tenant, a count changed or a deployment
// deleted since it was read, a failed write.
func TestReplicaCountNotWritten(t *testing.T) {
	refused := messages.NewProductError("ACME_REFUSED", "refused", nil)
	want := ReplicasWanted{Replicas: count(4), PlaceOn: []string{"a"}}
	judged := []string{"read", "requirements 7", "node a", "online a", "model 11", "trial a", "pinned 3 to 4"}
	counted := append(slices.Clone(judged), "counts 3 to 4")
	asked := append(slices.Clone(counted), "scale 3 to 4")
	for _, tc := range []struct {
		name  string
		edit  func(*replicaFake)
		is    restartRefusal
		steps []string
	}{
		{"pinned cards", func(f *replicaFake) { f.pinnedErr, f.countErr = invalid(refused), errLifecycleDisk }, restartRefusal{kind: KindInvalid, code: "ACME_REFUSED", text: "refused"}, judged},
		{"pinned cards unread", func(f *replicaFake) { f.pinnedErr = internal(errLifecycleDisk) }, restartRefusal{kind: KindInternal, is: errLifecycleDisk}, judged},
		{"count limits", func(f *replicaFake) { f.countErr = conflict(refused) }, restartRefusal{kind: KindConflict, code: "ACME_REFUSED", text: "refused"}, counted},
		{"disabled tenant", func(f *replicaFake) { f.writeErr = fmt.Errorf("scale: %w", store.ErrTenantDisabled) },
			restartRefusal{kind: KindConflict, code: messages.ErrorTenantDisabled, text: messages.TenantDisabled().Error()}, asked},
		{"changed meanwhile", func(f *replicaFake) { f.beforeWrite = func() { f.dep.Replicas = 9 } },
			restartRefusal{kind: KindConflict, code: messages.ErrorReplicasChanged, text: "the replicas changed since the request was read; read them again"}, asked},
		{"deleted meanwhile", func(f *replicaFake) { f.beforeWrite = func() { f.gone = true } }, restartRefusal{kind: KindNotFound, is: store.ErrNotFound}, asked},
		{"failed write", func(f *replicaFake) { f.writeErr = errLifecycleDisk }, restartRefusal{kind: KindInternal, is: errLifecycleDisk}, asked},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReplicaFake()
			tc.edit(f)
			scaled, err := f.apply(t, want, nil, "carol")
			if scaled != nil {
				t.Fatalf("a refused change answered %+v", scaled)
			}
			tc.is.check(t, err)
			f.wantCalls(t, tc.steps...)
			f.wantNothingWritten(t)
		})
	}
}

// A count that was written stays hinted and recorded when the deployment
// cannot be read again.
func TestReplicaCountUnreadableAfterTheWrite(t *testing.T) {
	for _, reread := range []error{errLifecycleDisk, store.ErrNotFound} {
		f := newReplicaFake()
		f.rereadErr = reread
		_, err := f.apply(t, ReplicasWanted{Replicas: count(4), PlaceOn: []string{"a"}}, nil, "")
		restartRefusal{kind: KindInternal, is: reread}.check(t, err)
		if !slices.Equal(f.hinted, []string{"a"}) {
			t.Fatalf("hinted %v", f.hinted)
		}
		wantReplicaEvents(t, f.events, map[string]any{"from": 3, "to": 4})
	}
}
