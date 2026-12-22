package deployment

import (
	"fmt"
	"reflect"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// pdRolesFake is a lifecycleFake whose deployment 7 is PD, with two prefill
// units and one decode unit, and the scaling and the timeline of its roles.
type pdRolesFake struct {
	*lifecycleFake
	applied  []planning.PDUpdate
	events   []restartEvent
	applyErr error
}

func newPDRolesFake() *pdRolesFake {
	f := &pdRolesFake{lifecycleFake: newLifecycleFake(store.DeployActive)}
	f.dep.Placement = `{"pd":{"mode":"vllm-nixl-ucx","roles":{"prefill":{"tp":1,"units":[{"node_uuid":"a"},{"node_uuid":"b"}]},"decode":{"tp":1,"units":[{"node_uuid":"c"}]}}}}`
	return f
}

// ApplyPDUpdate answers the current roles with the asked ones in their place.
func (f *pdRolesFake) ApplyPDUpdate(dep *store.Deployment, current *planning.PDPlacement, update planning.PDUpdate) (*planning.PDPlacement, error) {
	f.step(fmt.Sprintf("apply to %d", dep.ID))
	if f.applyErr != nil {
		return nil, f.applyErr
	}
	f.applied = append(f.applied, update)
	next := &planning.PDPlacement{Mode: current.Mode, Roles: map[string]planning.PDRole{}}
	for role, shape := range current.Roles {
		next.Roles[role] = shape
	}
	for role, shape := range update.Roles {
		next.Roles[role] = shape
	}
	f.dep.Replicas = 9
	return next, nil
}

func (f *pdRolesFake) AddDeploymentEventCode(tenant store.TenantID, deploymentID uint, kind, code string, params map[string]any) {
	f.step("event")
	f.events = append(f.events, restartEvent{tenant, deploymentID, kind, code, params})
}

func (f *pdRolesFake) apply(t *testing.T, update planning.PDUpdate, limit *messages.ProductError, actor string) (*store.Deployment, error) {
	t.Helper()
	change, err := NewPDChanges(f, f, f).Of(7)
	if err != nil {
		t.Fatal(err)
	}
	return change.Apply(update, limit, actor)
}

func rolesOf(units map[string]int) planning.PDUpdate {
	update := planning.PDUpdate{Roles: map[string]planning.PDRole{}}
	for role, n := range units {
		update.Roles[role] = planning.PDRole{Units: unitsOf(n)}
	}
	return update
}

// An update is written, each role whose count changed is recorded in the
// order of the role names, and the deployment is read again.
func TestApplyPDRoles(t *testing.T) {
	fallback := "decode"
	for _, tc := range []struct {
		name   string
		update planning.PDUpdate
		actor  string
		steps  []string
		events []map[string]any
	}{
		{"both roles", rolesOf(map[string]int{"prefill": 0, "decode": 3}), "carol", []string{"read", "apply to 7", "event", "event", "read"},
			[]map[string]any{{"role": "decode", "from": 1, "to": 3, "actor": "carol"}, {"role": "prefill", "from": 2, "to": 0, "actor": "carol"}}},
		{"one role, by nobody named", rolesOf(map[string]int{"prefill": 1, "decode": 1}), "", []string{"read", "apply to 7", "event", "read"},
			[]map[string]any{{"role": "prefill", "from": 2, "to": 1}}},
		{"the same counts", rolesOf(map[string]int{"prefill": 2}), "carol", []string{"read", "apply to 7", "read"}, nil},
		{"the fallback alone", planning.PDUpdate{Mode: "m", KVLoadFailure: "k", Fallback: &fallback}, "carol", []string{"read", "apply to 7", "read"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPDRolesFake()
			updated, err := f.apply(t, tc.update, nil, tc.actor)
			if err != nil {
				t.Fatal(err)
			}
			f.wantCalls(t, tc.steps...)
			if updated.Replicas != 9 || len(f.applied) != 1 || !reflect.DeepEqual(f.applied[0], tc.update) {
				t.Fatalf("answered %+v after %+v", updated, f.applied)
			}
			wantReplicaEvents(t, f.events, tc.events...)
		})
	}
}

// What is refused before the update is read.
func TestPDChangeOfAnotherDeployment(t *testing.T) {
	notPD := restartRefusal{kind: KindInvalid, code: messages.ErrorPDNotPD, text: "deployment is not PD disaggregated"}
	for _, tc := range []struct {
		name string
		id   uint
		edit func(*pdRolesFake)
		want restartRefusal
	}{
		{"missing", 99, func(*pdRolesFake) {}, restartRefusal{kind: KindNotFound, is: store.ErrNotFound}},
		{"another tenant's", 7, func(f *pdRolesFake) { f.foreign = true }, restartRefusal{kind: KindNotFound, is: store.ErrNotFound}},
		{"unreadable", 7, func(f *pdRolesFake) { f.readErr = errLifecycleDisk }, restartRefusal{kind: KindNotFound, is: errLifecycleDisk}},
		{"not PD", 7, func(f *pdRolesFake) { f.dep.Placement = `{"tp":2}` }, notPD},
		{"not placed", 7, func(f *pdRolesFake) { f.dep.Placement = "" }, notPD},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPDRolesFake()
			tc.edit(f)
			change, err := NewPDChanges(f, f, f).Of(tc.id)
			if change != nil {
				t.Fatalf("found %+v", change)
			}
			tc.want.check(t, err)
			f.wantCalls(t, "read")
		})
	}
	t.Run("an unreadable placement", func(t *testing.T) {
		f := newPDRolesFake()
		f.dep.Placement = `{"pd":7}`
		if change, err := NewPDChanges(f, f, f).Of(7); change != nil || err == nil || KindOf(err) != KindInternal {
			t.Fatalf("found %+v, err = %v (kind %d)", change, err, KindOf(err))
		}
	})
}

// A server that refuses growth refuses more units before the scaling judges
// them, and serves fewer and the fallback.
func TestPDRolesUnderALimit(t *testing.T) {
	f := newPDRolesFake()
	f.applyErr = errLifecycleDisk
	_, err := f.apply(t, rolesOf(map[string]int{"prefill": 1, "decode": 2}), scalingLimit, "carol")
	restartRefusal{kind: KindForbidden, code: "ACME_LIMIT", text: "the server takes no growth", params: map[string]any{"over": 2}}.check(t, err)
	f.wantCalls(t, "read")

	for name, update := range map[string]planning.PDUpdate{"fewer": rolesOf(map[string]int{"prefill": 1, "decode": 1}), "no roles": {}} {
		f := newPDRolesFake()
		if _, err := f.apply(t, update, scalingLimit, "carol"); err != nil || len(f.applied) != 1 {
			t.Fatalf("%s: err = %v, applied %+v", name, err, f.applied)
		}
	}
}

// An update that was not written records nothing: a placement changed since
// it was read is to be read again, a missing row is the deployment gone, and
// a refusal of the scaling keeps its kind.
func TestPDRolesNotWritten(t *testing.T) {
	type failure = struct {
		name string
		err  error
		is   restartRefusal
	}
	failures := []failure{
		{"changed meanwhile", fmt.Errorf("set placement: %w", store.ErrStateChanged), restartRefusal{kind: KindConflict, code: messages.ErrorReplicasChanged, text: "the replicas changed since the request was read; read them again"}},
		{"deleted meanwhile", store.ErrNotFound, restartRefusal{kind: KindNotFound, is: store.ErrNotFound}},
	}
	for _, tc := range append(failures, scalingFailures...) {
		t.Run(tc.name, func(t *testing.T) {
			f := newPDRolesFake()
			f.applyErr = tc.err
			updated, err := f.apply(t, rolesOf(map[string]int{"prefill": 1}), nil, "carol")
			if updated != nil {
				t.Fatalf("a refused update answered %+v", updated)
			}
			tc.is.check(t, err)
			f.wantCalls(t, "read", "apply to 7")
			wantReplicaEvents(t, f.events)
		})
	}
}

// A written update stays recorded when the deployment cannot be read again.
func TestPDRolesUnreadableAfterTheWrite(t *testing.T) {
	for _, reread := range []error{errLifecycleDisk, store.ErrNotFound} {
		f := newPDRolesFake()
		f.rereadErr = reread
		_, err := f.apply(t, rolesOf(map[string]int{"prefill": 1}), nil, "")
		restartRefusal{kind: KindInternal, is: reread}.check(t, err)
		wantReplicaEvents(t, f.events, map[string]any{"role": "prefill", "from": 2, "to": 1})
	}
}
