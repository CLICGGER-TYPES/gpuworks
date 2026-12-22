package deployment

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

var (
	_ RestartReader = (*store.TenantStore)(nil)
	_ RestartStore  = (*store.Store)(nil)
)

// restartEvent is a timeline entry as it was handed to the store.
type restartEvent struct {
	tenant     store.TenantID
	deployment uint
	kind, code string
	params     map[string]any
}

// restartFake is a lifecycleFake that also says where the deployment's model
// is read from and takes its restart. Its instance is on node 1 and reads
// model 11 there unless sources says otherwise. As the store does, it writes
// the restart of an active deployment only.
type restartFake struct {
	*lifecycleFake
	sources   map[uint]store.ModelSource
	beforeAsk func() // runs as the restart is about to be written
	requested *time.Time
	restarted bool
	events    []restartEvent

	rulesErr, sourceErr, matchErr error
}

var restartRules = store.SourceRules{Pinned: []uint{5}, SaveTo: 5, Deployment: 7}

func newRestartFake() *restartFake {
	f := &restartFake{lifecycleFake: newLifecycleFake(store.DeployActive), sources: map[uint]store.ModelSource{}}
	f.dep.ModelID = 11
	f.nodes[1] = store.Node{ID: 1, UUID: "node-1", Name: "gpu-one"}
	return f
}

func (f *restartFake) SourceRulesFor(dep *store.Deployment) (store.SourceRules, error) {
	f.step(fmt.Sprintf("rules %d", dep.ID))
	if f.rulesErr != nil {
		return store.SourceRules{}, f.rulesErr
	}
	return restartRules, nil
}

func (f *restartFake) ModelSourceOn(modelID uint, node *store.Node, rules store.SourceRules) (store.ModelSource, error) {
	f.step(fmt.Sprintf("source of %d on %d", modelID, node.ID))
	if f.sourceErr != nil {
		return store.ModelSource{}, f.sourceErr
	}
	if rules.SaveTo != restartRules.SaveTo || rules.Deployment != restartRules.Deployment || !slices.Equal(rules.Pinned, restartRules.Pinned) {
		return store.ModelSource{}, fmt.Errorf("asked with rules %+v, want %+v", rules, restartRules)
	}
	if src, ok := f.sources[node.ID]; ok {
		return src, nil
	}
	return store.ModelSource{Action: store.SourceReady}, nil
}

// match fills one replica more than there are instances, so the replicas
// counted are told from the instances.
func (f *restartFake) match(_ *store.Deployment, insts []store.Instance) (planning.UnitMatch, error) {
	f.step("match")
	if f.matchErr != nil {
		return planning.UnitMatch{}, f.matchErr
	}
	return planning.UnitMatch{Slots: make([]planning.UnitSlot, len(insts)+1)}, nil
}

func (f *restartFake) ask(id uint) error {
	if f.beforeAsk != nil {
		f.beforeAsk()
	}
	switch {
	case f.writeErr != nil:
		return f.writeErr
	case f.gone || id != f.dep.ID || f.dep.State != store.DeployActive:
		return store.ErrStateChanged
	}
	return nil
}

func (f *restartFake) RequestRollingRestart(id uint, at time.Time) error {
	f.step("rolling")
	if err := f.ask(id); err != nil {
		return err
	}
	f.requested, f.dep.RestartRequestedAt = &at, &at
	return nil
}

func (f *restartFake) RestartDeploymentNow(id uint) (int, error) {
	f.step("all")
	if err := f.ask(id); err != nil {
		return 0, err
	}
	f.restarted = true
	return len(f.insts) + 3, nil // failed attempts count too
}

func (f *restartFake) AddDeploymentEventCode(tenant store.TenantID, deploymentID uint, kind, code string, params map[string]any) {
	f.step("event")
	f.events = append(f.events, restartEvent{tenant, deploymentID, kind, code, params})
}

func (f *restartFake) run(t *testing.T, strategy, actor string) (*store.Deployment, error) {
	t.Helper()
	restart, err := NewRestarts(f, f, f.match).Of(7)
	if err != nil {
		t.Fatal(err)
	}
	return restart.Run(strategy, actor)
}

func (f *restartFake) wantNothingWritten(t *testing.T) {
	t.Helper()
	if f.requested != nil || f.restarted || len(f.events) != 0 {
		t.Fatalf("a refused restart wrote: requested %v, restarted %v, events %+v", f.requested, f.restarted, f.events)
	}
}

// restartRefusal is what a refused restart says: its Kind and either the
// product error it is, text and params included, or the error it stands for.
type restartRefusal struct {
	kind       Kind
	code, text string
	params     map[string]any
	is         error
}

func (want restartRefusal) check(t *testing.T, err error) {
	t.Helper()
	if err == nil || KindOf(err) != want.kind {
		t.Fatalf("err = %v (kind %d), want kind %d", err, KindOf(err), want.kind)
	}
	var product *messages.ProductError
	if want.code == "" {
		if errors.As(err, &product) || !errors.Is(err, want.is) || err.Error() != want.is.Error() {
			t.Fatalf("err = %v, want %v as it is", err, want.is)
		}
		return
	}
	if !errors.As(err, &product) || product.Code() != want.code || err.Error() != want.text || !maps.Equal(product.Params(), want.params) {
		t.Fatalf("err = %#v, want %s %q %v", err, want.code, want.text, want.params)
	}
}

func notActiveRefusal(state store.DeploymentState) restartRefusal {
	return restartRefusal{kind: KindConflict, code: messages.ErrorDeploymentNotActive, text: "only an active deployment can be restarted", params: map[string]any{"state": string(state)}}
}

var (
	// restartJudged are the steps of a restart up to its write, by strategy.
	restartJudged = map[string][]string{
		RestartRolling: {"read", "instances", "rules 7", "node 1", "source of 11 on 1", "instances", "match"},
		RestartAll:     {"read", "instances", "rules 7", "node 1", "source of 11 on 1"},
	}
	restartStrategies = []string{RestartRolling, RestartAll}
)

func restartSteps(strategy string, more ...string) []string {
	return append(slices.Clone(restartJudged[strategy]), more...)
}

// A restart is judged, counted, written, recorded and read again, in that
// order. The event is in the deployment's tenant and names who asked.
func TestRestartByEachStrategy(t *testing.T) {
	for _, tc := range []struct {
		name, strategy, actor string
		steps                 []string
		code                  string
		params                map[string]any
	}{
		{"default", "", "carol", restartSteps(RestartRolling, "rolling", "event", "read"), store.EventDeploymentRollingRestarted, map[string]any{"replicas": 2, "actor": "carol"}},
		{"rolling", RestartRolling, "carol", restartSteps(RestartRolling, "rolling", "event", "read"), store.EventDeploymentRollingRestarted, map[string]any{"replicas": 2, "actor": "carol"}},
		{"rolling, by nobody named", RestartRolling, "", restartSteps(RestartRolling, "rolling", "event", "read"), store.EventDeploymentRollingRestarted, map[string]any{"replicas": 2}},
		{"all", RestartAll, "carol", restartSteps(RestartAll, "all", "event", "read"), store.EventDeploymentRestarted, map[string]any{"instances": 4, "actor": "carol"}},
		{"all, by nobody named", RestartAll, "", restartSteps(RestartAll, "all", "event", "read"), store.EventDeploymentRestarted, map[string]any{"instances": 4}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRestartFake()
			before := time.Now().UTC()
			restarted, err := f.run(t, tc.strategy, tc.actor)
			if err != nil {
				t.Fatal(err)
			}
			f.wantCalls(t, tc.steps...)
			rolling := tc.strategy != RestartAll
			if f.restarted == rolling || (f.requested != nil) != rolling {
				t.Fatalf("requested %v, restarted %v", f.requested, f.restarted)
			}
			if rolling && (f.requested.Location() != time.UTC || f.requested.Before(before) || f.requested.After(time.Now())) {
				t.Fatalf("requested at %v, want now in UTC", f.requested)
			}
			// The answer is the deployment read after the write.
			if restarted.ID != 7 || (restarted.RestartRequestedAt != nil) != rolling {
				t.Fatalf("restarted = %+v", restarted)
			}
			if len(f.events) != 1 {
				t.Fatalf("events = %+v, want one", f.events)
			}
			event := f.events[0]
			if event.tenant != 3 || event.deployment != 7 || event.kind != store.EventKindSchedule || event.code != tc.code || !maps.Equal(event.params, tc.params) {
				t.Fatalf("event = %+v, want %s %v", event, tc.code, tc.params)
			}
		})
	}
}

// The kind a restart is recorded with is the scheduling history's.
func TestRestartEventKind(t *testing.T) {
	for _, code := range []string{store.EventDeploymentRestarted, store.EventDeploymentRollingRestarted} {
		if kind, ok := store.SchedulingEventKind(code); !ok || kind != store.EventKindSchedule {
			t.Fatalf("%s is a %q entry (%v), want %q", code, kind, ok, store.EventKindSchedule)
		}
	}
}

func TestRestartOfAMissingDeployment(t *testing.T) {
	for _, tc := range []struct {
		name string
		id   uint
		edit func(*restartFake)
		is   error
	}{
		{"missing", 99, func(*restartFake) {}, store.ErrNotFound},
		{"another tenant's", 7, func(f *restartFake) { f.foreign = true }, store.ErrNotFound},
		{"unreadable", 7, func(f *restartFake) { f.readErr = errLifecycleDisk }, errLifecycleDisk},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRestartFake()
			tc.edit(f)
			restart, err := NewRestarts(f, f, f.match).Of(tc.id)
			if restart != nil {
				t.Fatalf("found %+v", restart)
			}
			restartRefusal{kind: KindNotFound, is: tc.is}.check(t, err)
			f.wantCalls(t, "read")
		})
	}
}

// The strategy is judged before the state, and the state before anything is
// read.
func TestRestartIsRefusedBeforeAnyRead(t *testing.T) {
	f := newRestartFake()
	f.dep.State = store.DeployStopped
	_, err := f.run(t, "canary", "carol")
	restartRefusal{kind: KindInvalid, code: messages.ErrorRestartStrategyInvalid, text: "strategy must be rolling or all", params: map[string]any{"strategy": "canary"}}.check(t, err)
	f.wantCalls(t, "read")
	f.wantNothingWritten(t)
	for _, state := range []store.DeploymentState{store.DeployStopped, store.DeployDeleting} {
		for _, strategy := range []string{"", RestartRolling, RestartAll} {
			f := newRestartFake()
			f.dep.State = state
			_, err := f.run(t, strategy, "carol")
			notActiveRefusal(state).check(t, err)
			f.wantCalls(t, "read")
			f.wantNothingWritten(t)
		}
	}
}

// What the store refuses or fails, for both strategies alike.
func TestRestartNotWritten(t *testing.T) {
	disabled := messages.TenantDisabled()
	stop := func(f *restartFake) { f.beforeAsk = func() { f.dep.State = store.DeployStopped } }
	for _, tc := range []struct {
		name string
		edit func(*restartFake)
		want restartRefusal
		read bool // the state is read again
	}{
		{"disabled tenant", func(f *restartFake) { f.writeErr = fmt.Errorf("restart: %w", store.ErrTenantDisabled) },
			restartRefusal{kind: KindConflict, code: messages.ErrorTenantDisabled, text: disabled.Error()}, false},
		{"stopped meanwhile", stop, notActiveRefusal(store.DeployStopped), true},
		{"stopped meanwhile, then unreadable", func(f *restartFake) {
			stop(f)
			f.rereadErr = errLifecycleDisk
		}, notActiveRefusal(store.DeployActive), true},
		{"deleted meanwhile", func(f *restartFake) { f.beforeAsk = func() { f.gone = true } }, notActiveRefusal(store.DeployActive), true},
		{"failed write", func(f *restartFake) { f.writeErr = errLifecycleDisk }, restartRefusal{kind: KindInternal, is: errLifecycleDisk}, false},
		{"write of a missing row", func(f *restartFake) { f.writeErr = store.ErrNotFound }, restartRefusal{kind: KindInternal, is: store.ErrNotFound}, false},
	} {
		for _, strategy := range restartStrategies {
			t.Run(tc.name+", "+strategy, func(t *testing.T) {
				f := newRestartFake()
				tc.edit(f)
				restarted, err := f.run(t, strategy, "carol")
				if restarted != nil {
					t.Fatalf("a refused restart answered %+v", restarted)
				}
				tc.want.check(t, err)
				steps := restartSteps(strategy, strategy) // the write is named by its strategy
				if tc.read {
					steps = append(steps, "read")
				}
				f.wantCalls(t, steps...)
				f.wantNothingWritten(t)
			})
		}
	}
}

// A restart that was written stays recorded when the deployment cannot be
// read again.
func TestRestartUnreadableAfterTheWrite(t *testing.T) {
	for _, strategy := range restartStrategies {
		for _, reread := range []error{errLifecycleDisk, store.ErrNotFound} {
			f := newRestartFake()
			f.rereadErr = reread
			_, err := f.run(t, strategy, "carol")
			restartRefusal{kind: KindInternal, is: reread}.check(t, err)
			f.wantCalls(t, restartSteps(strategy, strategy, "event", "read")...)
			if len(f.events) != 1 {
				t.Fatalf("events = %+v, want one", f.events)
			}
		}
	}
}

// A rolling restart whose replicas cannot be counted is not asked for.
func TestRollingRestartUncounted(t *testing.T) {
	for _, tc := range []struct {
		name  string
		edit  func(*restartFake)
		calls []string
	}{
		{"unreadable instances", func(f *restartFake) { f.instancesErr = errLifecycleDisk }, []string{"read", "instances"}},
		{"unmatched instances", func(f *restartFake) { f.matchErr = errLifecycleDisk }, []string{"read", "instances", "match"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRestartFake()
			f.dep.ModelID = 0 // the storage check reads nothing
			tc.edit(f)
			_, err := f.run(t, RestartRolling, "carol")
			restartRefusal{kind: KindInternal, is: errLifecycleDisk}.check(t, err)
			f.wantCalls(t, tc.calls...)
			f.wantNothingWritten(t)
		})
	}
}

// The storage check: which nodes it judges, and every refusal of it, a
// failed read included, as a conflict. A refused one stops a restart by
// either strategy before it writes.
func TestCheckRestartStorage(t *testing.T) {
	refused := func(state *store.StorageNodeState) store.ModelSource {
		return store.ModelSource{Action: store.SourceRefused, Reason: store.LocationModelMissingInStore,
			Location: store.ModelLocation{Storage: store.Storage{ID: 5, Name: "team-nfs"}, NodeState: state}}
	}
	refusal := func(node, why string) *restartRefusal {
		return &restartRefusal{kind: KindConflict, code: messages.ErrorStorageUnavailableOnNode,
			text:   "the storage team-nfs is not ready on " + node + " (" + why + "); a restarted instance could not load the model",
			params: map[string]any{"storage": "team-nfs", "node": node, "state": why}}
	}
	failed := &restartRefusal{kind: KindConflict, is: errLifecycleDisk}
	twoNodes := func(f *restartFake) {
		f.insts = []store.Instance{{UUID: "one", NodeID: 1}, {UUID: "two", NodeID: 1}, {UUID: "three", NodeID: 2}}
	}
	for _, tc := range []struct {
		name  string
		edit  func(*restartFake)
		want  *restartRefusal
		calls []string
	}{
		{"no model", func(f *restartFake) { f.dep.ModelID = 0 }, nil, nil},
		{"no instances", func(f *restartFake) { f.insts = nil }, nil, []string{"instances", "rules 7"}},
		{"a node with two instances is judged once", twoNodes, nil,
			[]string{"instances", "rules 7", "node 1", "source of 11 on 1", "node 2", "source of 11 on 2"}},
		{"a model still to be acquired", func(f *restartFake) { f.sources[1] = store.ModelSource{Action: store.SourceAcquire} }, nil,
			[]string{"instances", "rules 7", "node 1", "source of 11 on 1"}},
		{"an unreadable node is skipped", func(f *restartFake) {
			twoNodes(f)
			f.nodeErrs = map[uint]error{1: errLifecycleDisk}
			f.sources[1] = refused(nil)
		}, nil, []string{"instances", "rules 7", "node 1", "node 2", "source of 11 on 2"}},
		{"a node after an unreadable one is refused", func(f *restartFake) {
			twoNodes(f)
			f.nodeErrs = map[uint]error{1: errLifecycleDisk}
			f.sources[2] = refused(nil)
		}, refusal("node-2", store.LocationModelMissingInStore), []string{"instances", "rules 7", "node 1", "node 2", "source of 11 on 2"}},
		{"refused, the node reported no state", func(f *restartFake) { f.sources[1] = refused(nil) },
			refusal("gpu-one", store.LocationModelMissingInStore), []string{"instances", "rules 7", "node 1", "source of 11 on 1"}},
		{"refused, with the state the node reported", func(f *restartFake) {
			twoNodes(f)
			f.sources[1] = refused(&store.StorageNodeState{State: "unresponsive"})
		}, refusal("gpu-one", "unresponsive"), []string{"instances", "rules 7", "node 1", "source of 11 on 1"}},
		{"unreadable instances", func(f *restartFake) { f.instancesErr = errLifecycleDisk }, failed, []string{"instances"}},
		{"unreadable rules", func(f *restartFake) { f.rulesErr = errLifecycleDisk }, failed, []string{"instances", "rules 7"}},
		{"unreadable source", func(f *restartFake) { f.sourceErr = errLifecycleDisk }, failed, []string{"instances", "rules 7", "node 1", "source of 11 on 1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRestartFake()
			tc.edit(f)
			err := CheckRestartStorage(f, f, &f.dep)
			f.wantCalls(t, tc.calls...)
			if tc.want == nil {
				if err != nil {
					t.Fatalf("refused: %v", err)
				}
				return
			}
			tc.want.check(t, err)
			for _, strategy := range restartStrategies {
				f := newRestartFake()
				tc.edit(f)
				_, err := f.run(t, strategy, "carol")
				tc.want.check(t, err)
				f.wantCalls(t, append([]string{"read"}, tc.calls...)...)
				f.wantNothingWritten(t)
			}
		})
	}
}
