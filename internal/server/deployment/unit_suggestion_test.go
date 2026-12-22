package deployment

import (
	"fmt"
	"reflect"
	"slices"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/netplan"
	"gpuworks.ai/gpuworks/internal/server/nodelabel"
	"gpuworks.ai/gpuworks/internal/server/parallelism"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/scheduler"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// suggestionReads are the reads of a suggestion before its first trial.
var suggestionReads = []string{"read", "requirements", "nodes", "awake", "sharing", "files 11", "resolve", "image example/vllm:test", "instances", "model 11"}

// newSuggestionFake is a cluster of n nodes for a deployment whose replicas
// span two, with one card on each.
func newSuggestionFake(n int) *clusterFake {
	f := newClusterFake(n)
	f.dep.NNodes, f.dep.Placement = 2, `{"tp":2}`
	return f
}

func (f *clusterFake) suggestions() *UnitSuggestions {
	return NewUnitSuggestions(UnitSuggestionDeps{Read: f, Store: f, Networks: f, Trials: f, Online: f.online})
}

func (f *clusterFake) propose(t *testing.T, listed ...dto.UnitInput) (*UnitProposal, error) {
	t.Helper()
	suggestion, err := f.suggestions().Of(7)
	if err != nil {
		t.Fatal(err)
	}
	return suggestion.Propose(lifecycleRequest(t), listed)
}

func listedUnit(leader string, followers ...string) dto.UnitInput {
	unit := dto.UnitInput{NodeUUID: leader}
	for _, follower := range followers {
		unit.Followers = append(unit.Followers, dto.UnitRankInput{NodeUUID: follower})
	}
	return unit
}

func (p *UnitProposal) wantRanks(t *testing.T, want ...string) {
	t.Helper()
	got := make([]string, len(p.Ranks))
	for i, rank := range p.Ranks {
		got[i] = rank.Node.UUID
	}
	if p.Reason != nil || !slices.Equal(got, want) {
		t.Fatalf("proposed %v (reason %+v), want %v", got, p.Reason, want)
	}
}

func (p *UnitProposal) wantReason(t *testing.T, code string, params map[string]any) {
	t.Helper()
	if want := (&dto.ScheduleReason{Code: code, Params: params}); len(p.Ranks) != 0 || !reflect.DeepEqual(p.Reason, want) {
		t.Fatalf("proposed %d ranks, reason %+v, want %+v", len(p.Ranks), p.Reason, want)
	}
}

// The first group whose every rank fits is proposed, tried with the
// deployment's own node requirements.
func TestProposeUnit(t *testing.T) {
	f := newSuggestionFake(3)
	f.reqs = nodelabel.Requirements{nodelabel.KeyVendor: {"nvidia"}}
	proposal, err := f.propose(t)
	if err != nil {
		t.Fatal(err)
	}
	proposal.wantRanks(t, "n-1", "n-2")
	if proposal.Network.ID != 1 || proposal.Network.Name != "net-1" || proposal.Arch != "nvidia/ampere" || proposal.Ranks[0].FreeGPUs != 1 {
		t.Fatalf("proposal = %+v", proposal)
	}
	f.wantCalls(t, append(slices.Clone(suggestionReads), "trial n-1 n-2")...)
}

// A refused node is left out of the next trial, the others stay.
func TestProposeUnitWithoutARefusedNode(t *testing.T) {
	f := newSuggestionFake(3)
	f.refusals["n-2"] = &scheduler.Reason{Code: "no_fit"}
	proposal, err := f.propose(t)
	if err != nil {
		t.Fatal(err)
	}
	proposal.wantRanks(t, "n-1", "n-3")
}

// The cards of a listed rank are claimed unless an instance holds them
// already, and a listed leader leads no other replica.
func TestProposeUnitBesideTheListedOnes(t *testing.T) {
	f := newSuggestionFake(4)
	proposal, err := f.propose(t, listedUnit("n-1", "n-2"))
	if err != nil {
		t.Fatal(err)
	}
	proposal.wantRanks(t, "n-3", "n-4")

	f = newSuggestionFake(2)
	for i := range f.nodes {
		second := f.nodes[i].GPUs[0]
		second.Index = 1
		f.nodes[i].GPUs = append(f.nodes[i].GPUs, second)
	}
	proposal, err = f.propose(t, listedUnit("n-1", "n-2"))
	if err != nil {
		t.Fatal(err)
	}
	proposal.wantRanks(t, "n-2", "n-1")

	// The listed replica runs: its cards are held, and not claimed again.
	f.awake = map[uint]map[int]bool{1: {0: true}, 2: {0: true}}
	f.insts = []store.Instance{{UUID: "a", DeploymentID: 7, NodeID: 1, State: "running"}, {UUID: "b", DeploymentID: 7, NodeID: 2, State: "running"}}
	proposal, err = f.propose(t, listedUnit("n-1", "n-2"))
	if err != nil {
		t.Fatal(err)
	}
	proposal.wantRanks(t, "n-2", "n-1")
}

// When no trial fits, the first refusal is the one reported: its code and
// params only.
func TestProposeUnitReportsTheFirstRefusal(t *testing.T) {
	f := newSuggestionFake(3)
	f.refusals["n-1"] = &scheduler.Reason{Code: "no_fit", Params: map[string]any{"need": 2}, Message: "legacy", Score: 4}
	f.refusals["n-2"] = &scheduler.Reason{Code: "no_free_gpu"}
	proposal, err := f.propose(t)
	if err != nil {
		t.Fatal(err)
	}
	proposal.wantReason(t, "unit_no_fit", map[string]any{"node": "name-1", "first_reason": &dto.ScheduleReason{Code: "no_fit", Params: map[string]any{"need": 2}}})
}

// A suggestion tries three groups at most, and three trials per rank in
// each, however many nodes there are.
func TestProposeUnitTriesAFew(t *testing.T) {
	refuseAll := func(f *clusterFake) {
		for _, node := range f.nodes {
			f.refusals[node.UUID] = &scheduler.Reason{Code: "no_fit"}
		}
	}
	trial := func(leader int) string { return fmt.Sprintf("trial n-%d n-%d", leader, leader+1) }

	f := newSuggestionFake(10)
	refuseAll(f)
	proposal, err := f.propose(t)
	if err != nil {
		t.Fatal(err)
	}
	want := slices.Clone(suggestionReads)
	for leader := 1; leader <= 6; leader++ {
		want = append(want, trial(leader))
	}
	f.wantCalls(t, want...)
	proposal.wantReason(t, "unit_no_fit", map[string]any{"node": "name-1", "first_reason": &dto.ScheduleReason{Code: "no_fit"}})

	f = newSuggestionFake(8)
	refuseAll(f)
	for i := range f.nodes {
		f.networkOf[f.nodes[i].ID] = uint(i/2 + 1)
	}
	proposal, err = f.propose(t)
	if err != nil {
		t.Fatal(err)
	}
	want = slices.Clone(suggestionReads)
	// Equally good groups are tried in the order the nodes are read.
	for leader := 7; leader >= 3; leader -= 2 {
		want = append(want, trial(leader))
	}
	f.wantCalls(t, want...)
	proposal.wantReason(t, "unit_no_fit", map[string]any{"node": "name-7", "first_reason": &dto.ScheduleReason{Code: "no_fit"}})
}

// With no group large enough, the reason counts the nodes each check left
// out, and nothing is tried.
func TestProposeUnitCountsWhatIsLeftOut(t *testing.T) {
	f := newSuggestionFake(6)
	f.reqs = nodelabel.Requirements{nodelabel.KeyVendor: {"nvidia"}}
	f.nodes[0].Scheduling = store.NodeCordoned
	f.offline["n-2"] = true
	f.awake = map[uint]map[int]bool{3: {0: true}}
	delete(f.networkOf, 4)
	f.nodes[4].GPUVendor, f.nodes[4].GPUs[0].Vendor = "ascend", "ascend"
	want := map[string]any{"ranks": 2, "per_rank": 1, "nodes": 6, "unmet": 1, "cordoned": 1, "offline": 1, "busy": 1, "no_network": 1, "largest": 1}
	proposal, err := f.propose(t)
	if err != nil {
		t.Fatal(err)
	}
	proposal.wantReason(t, "unit_none", want)
	f.wantCalls(t, suggestionReads...)

	// Without a hub the stored state says who is offline.
	f.nodes[1].State = store.NodeStateOffline
	suggestion, err := NewUnitSuggestions(UnitSuggestionDeps{Read: f, Store: f, Networks: f, Trials: f}).Of(7)
	if err != nil {
		t.Fatal(err)
	}
	if proposal, err = suggestion.Propose(lifecycleRequest(t), nil); err != nil {
		t.Fatal(err)
	}
	proposal.wantReason(t, "unit_none", want)
}

// Any failure to read the deployment is a missing one.
func TestUnitSuggestionOfAnUnreadDeployment(t *testing.T) {
	for id, failure := range map[uint]error{99: store.ErrNotFound, 7: errLifecycleDisk} {
		f := newSuggestionFake(2)
		f.errs["read"] = failure
		suggestion, err := f.suggestions().Of(id)
		if suggestion != nil {
			t.Fatalf("found %+v", suggestion)
		}
		restartRefusal{kind: KindNotFound, is: failure}.check(t, err)
		f.wantCalls(t, "read")
	}
}

// The deployment's shape is judged before anything else is read.
func TestProposeUnitShape(t *testing.T) {
	notListed := restartRefusal{kind: KindInvalid, code: messages.ErrorReplicasBodyShape,
		text: "only a multi-node deployment's replicas are listed as units", params: map[string]any{"want": "replicas"}}
	for _, tc := range []struct {
		name, placement string
		nodes           int
		want            restartRefusal
	}{
		{"single-node", `{"tp":2}`, 1, notListed},
		{"node count unset", `{"tp":2}`, 0, notListed},
		{"PD", `{"pd":{"mode":"any"}}`, 2, notListed},
		{"no tensor parallel degree", `{}`, 2, restartRefusal{kind: KindInternal, is: parallelism.ErrTPRequired}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSuggestionFake(2)
			f.dep.NNodes, f.dep.Placement = tc.nodes, tc.placement
			proposal, err := f.propose(t)
			if proposal != nil {
				t.Fatalf("proposed %+v", proposal)
			}
			tc.want.check(t, err)
			f.wantCalls(t, "read")
		})
	}
	// A placement that cannot be read is the server's failure, whatever the
	// node count.
	for _, placement := range []string{`{"tp":`, `{"pd":`} {
		f := newSuggestionFake(2)
		f.dep.Placement = placement
		_, err := f.propose(t)
		if KindOf(err) != KindInternal || err.Error() != "decode placement: unexpected end of JSON input" {
			t.Fatalf("placement %s: err = %v (kind %d)", placement, err, KindOf(err))
		}
		f.wantCalls(t, "read")
	}
}

// Each read that fails, and a trial that cannot be planned, is the server's
// failure and ends the suggestion there.
func TestProposeUnitUnreadable(t *testing.T) {
	steps := append(slices.Clone(suggestionReads), "trial n-1 n-2")
	for failing, count := range map[string]int{"requirements": 2, "nodes": 3, "awake": 4, "files": 6, "resolve": 7, "image": 8, "instances": 9, "model": 10, "trial": 11} {
		t.Run(failing, func(t *testing.T) {
			f := newSuggestionFake(2)
			f.errs[failing] = errLifecycleDisk
			proposal, err := f.propose(t)
			if proposal != nil {
				t.Fatalf("proposed %+v", proposal)
			}
			restartRefusal{kind: KindInternal, is: errLifecycleDisk}.check(t, err)
			f.wantCalls(t, steps[:count]...)
		})
	}
}

// sharedNetwork answers whether nodes share a network, and nothing else.
type sharedNetwork struct {
	planning.GroupNetworks
	err error
}

func (n sharedNetwork) ComputeGroup([]store.Node) (netplan.Group, error) {
	return netplan.Group{}, n.err
}

// Nodes that share no network refuse as a group, in the leader's name; a
// stored configuration that cannot be launched is an error of the trial, not
// a refusal of a node.
func TestLaunchTrialsOfAUnit(t *testing.T) {
	f := newSuggestionFake(2)
	nodes := []*store.Node{&f.nodes[1], &f.nodes[0]}
	refused, reason, err := LaunchTrials{Networks: sharedNetwork{err: errLifecycleDisk}}.TrialUnit(t.Context(), &f.dep, nil, &store.Model{ID: 11}, nodes)
	want := &scheduler.Reason{Code: "placement_rejected", Params: map[string]any{"detail": errLifecycleDisk.Error()}}
	if err != nil || refused != nodes[0] || !reflect.DeepEqual(reason, want) {
		t.Fatalf("refused = %+v, reason = %+v, err = %v, want %+v of the leader", refused, reason, err, want)
	}

	f.dep.Placement = `{"tp":`
	refused, reason, err = LaunchTrials{Networks: sharedNetwork{}}.TrialUnit(t.Context(), &f.dep, nil, &store.Model{ID: 11}, nodes)
	if refused != nil || reason != nil || err == nil {
		t.Fatalf("refused = %+v, reason = %+v, err = %v, want an error", refused, reason, err)
	}
}
