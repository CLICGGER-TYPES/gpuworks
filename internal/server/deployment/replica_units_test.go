package deployment

import (
	"fmt"
	"reflect"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// A multi-node deployment's replicas are listed, or picked for a deployment
// the platform places, then counted, written, read again and recorded with
// the count of that read.
func TestApplyReplicaUnits(t *testing.T) {
	for _, tc := range []struct {
		name      string
		auto      bool
		meanwhile func(*replicaFake) // runs at the write
		want      ReplicasWanted
		steps     []string
		event     map[string]any
	}{
		{"listed", false, nil, ReplicasWanted{Units: unitsOf(5)}, []string{"read", "counts 3 to 5", "list 5", "read", "event"}, map[string]any{"from": 3, "to": 5, "actor": "carol"}},
		{"listed, place_on ignored", false, nil, ReplicasWanted{Units: unitsOf(2), PlaceOn: []string{"a"}}, []string{"read", "counts 3 to 2", "list 2", "read", "event"}, map[string]any{"from": 3, "to": 2, "actor": "carol"}},
		{"listed for the platform", true, nil, ReplicasWanted{Units: unitsOf(2)}, []string{"read", "counts 3 to 2", "list 2", "read", "event"}, map[string]any{"from": 3, "to": 2, "actor": "carol"}},
		{"as many", false, nil, ReplicasWanted{Units: unitsOf(3)}, []string{"read", "counts 3 to 3", "list 3", "read"}, nil},
		{"picked", true, nil, ReplicasWanted{Replicas: count(4), PlaceOn: []string{"a"}, Remove: []string{"x"}}, []string{"read", "pick 4 on [a] without [x]", "counts 3 to 4", "list 4", "read", "event"}, map[string]any{"from": 3, "to": 4, "actor": "carol"}},
		{"changed again before it is read", false, func(f *replicaFake) { f.dep.Replicas = 8 }, ReplicasWanted{Units: unitsOf(4)}, []string{"read", "counts 3 to 4", "list 4", "read", "event"}, map[string]any{"from": 3, "to": 8, "actor": "carol"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReplicaFake()
			f.dep.NNodes, f.dep.UnitsAuto = 2, tc.auto
			if tc.meanwhile != nil {
				f.beforeWrite = func() { tc.meanwhile(f) }
			}
			scaled, err := f.apply(t, tc.want, nil, "carol")
			if err != nil {
				t.Fatal(err)
			}
			f.wantCalls(t, tc.steps...)
			if scaled.Replicas != f.dep.Replicas || f.hinted != nil {
				t.Fatalf("answered %d replicas, hinted %v", scaled.Replicas, f.hinted)
			}
			if tc.want.Units != nil && !reflect.DeepEqual(f.units, tc.want.Units) {
				t.Fatalf("wrote %+v, want %+v", f.units, tc.want.Units)
			}
			if tc.event == nil {
				wantReplicaEvents(t, f.events)
				return
			}
			wantReplicaEvents(t, f.events, tc.event)
		})
	}
}

// scalingFailures are the failures of planning.Scaling and what each is to a
// use case's caller: the error the scaling carries, not its wrapping.
var scalingFailures = func() []struct {
	name string
	err  error
	is   restartRefusal
} {
	carried := messages.NewProductError("ACME_SCALING", "not like this", map[string]any{"n": 1})
	as := func(kind Kind) restartRefusal {
		return restartRefusal{kind: kind, code: "ACME_SCALING", text: "not like this", params: map[string]any{"n": 1}}
	}
	wrap := func(kind planning.ScaleErrorKind) error {
		return fmt.Errorf("scaling: %w", &planning.ScaleError{Kind: kind, Err: carried})
	}
	return []struct {
		name string
		err  error
		is   restartRefusal
	}{
		{"invalid", wrap(planning.ScaleInvalid), as(KindInvalid)},
		{"conflict", wrap(planning.ScaleConflict), as(KindConflict)},
		{"gone", &planning.ScaleError{Kind: planning.ScaleGone, Err: store.ErrNotFound}, restartRefusal{kind: KindNotFound, is: store.ErrNotFound}},
		{"the server's own", errLifecycleDisk, restartRefusal{kind: KindInternal, is: errLifecycleDisk}},
	}
}()

func TestReplicaUnitsNotWritten(t *testing.T) {
	picked := ReplicasWanted{Replicas: count(4)}
	try := func(t *testing.T, edit func(*replicaFake), is restartRefusal, steps ...string) {
		t.Helper()
		f := newReplicaFake()
		f.dep.NNodes, f.dep.UnitsAuto = 2, true
		edit(f)
		_, err := f.apply(t, picked, nil, "carol")
		is.check(t, err)
		f.wantCalls(t, steps...)
		f.wantNothingWritten(t)
	}
	const pick = "pick 4 on [] without []"
	for _, tc := range scalingFailures {
		t.Run("pick "+tc.name, func(t *testing.T) {
			try(t, func(f *replicaFake) { f.autoErr = tc.err }, tc.is, "read", pick)
		})
		t.Run("write "+tc.name, func(t *testing.T) {
			try(t, func(f *replicaFake) { f.applyErr = tc.err }, tc.is, "read", pick, "counts 3 to 4", "list 4")
		})
	}
	t.Run("changed meanwhile", func(t *testing.T) {
		try(t, func(f *replicaFake) { f.applyErr = fmt.Errorf("write units: %w", store.ErrStateChanged) }, restartRefusal{kind: KindConflict, code: messages.ErrorReplicasChanged, text: "the replicas changed since the request was read; read them again"}, "read", pick, "counts 3 to 4", "list 4")
	})
	// Outside a kind of its own a missing row is the server's failure.
	t.Run("a missing node", func(t *testing.T) {
		try(t, func(f *replicaFake) { f.autoErr = store.ErrNotFound }, restartRefusal{kind: KindInternal, is: store.ErrNotFound}, "read", pick)
	})
	t.Run("count limits", func(t *testing.T) {
		refused := messages.NewProductError("ACME_REFUSED", "refused", nil)
		try(t, func(f *replicaFake) { f.countErr = conflict(refused) }, restartRefusal{kind: KindConflict, code: "ACME_REFUSED", text: "refused"}, "read", pick, "counts 3 to 4")
	})
}

// Units that were written are not recorded when the deployment cannot be
// read again: the entry takes its count from that read.
func TestReplicaUnitsUnreadableAfterTheWrite(t *testing.T) {
	f := newReplicaFake()
	f.dep.NNodes, f.rereadErr = 2, errLifecycleDisk
	_, err := f.apply(t, ReplicasWanted{Units: unitsOf(4)}, nil, "carol")
	restartRefusal{kind: KindInternal, is: errLifecycleDisk}.check(t, err)
	f.wantCalls(t, "read", "counts 3 to 4", "list 4", "read")
	if len(f.units) != 4 || len(f.events) != 0 {
		t.Fatalf("units %v events %+v", f.units, f.events)
	}
}
