package network

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/netplan"
	"gpuworks.ai/gpuworks/internal/server/store"
)

var (
	_ TestNetworks = (*Service)(nil)
	_ TestRuns     = (*store.Store)(nil)
)

// The networks of a testsFake.
const (
	lanNetwork     = 1 // host Ethernet, storage sync
	servingNetwork = 2 // host Ethernet, serving only
	rdmaNetwork    = 3 // host RDMA, compute
	cardNetwork    = 4 // accelerator RDMA, compute
)

// testsFake is the networks and the stored runs, recording what it is asked
// in order. Every network resolves to endpoints; each call can fail.
type testsFake struct {
	state     State
	endpoints netplan.Resolution
	calls     []string
	recorded  *store.NetworkTestRun

	stateErr, endpointsErr, startErr error
}

func (f *testsFake) State() (State, error) {
	f.calls = append(f.calls, "state")
	if f.stateErr != nil {
		return State{}, f.stateErr
	}
	return f.state, nil
}

func (f *testsFake) Endpoints(networkID uint, nodes []store.Node) (netplan.Resolution, error) {
	f.calls = append(f.calls, fmt.Sprintf("endpoints of %d among %d", networkID, len(nodes)))
	if f.endpointsErr != nil {
		return nil, f.endpointsErr
	}
	return f.endpoints, nil
}

func (f *testsFake) StartNetworkTestRun(run *store.NetworkTestRun) (*store.NetworkTestRun, error) {
	f.calls = append(f.calls, "start")
	if f.startErr != nil {
		return nil, f.startErr
	}
	stored := *run
	stored.ID, stored.Status = 41, store.NetworkTestRunning
	f.recorded = &stored
	return &stored, nil
}

// newTestsFake has the four networks and count nodes that resolve to them for
// a tested role, named n0000 on, the first two in rack r1.
func newTestsFake(count int) *testsFake {
	f := &testsFake{state: State{Networks: []store.Network{
		{ID: lanNetwork, Name: "lan", Roles: `["storage_sync"]`, Type: netplan.TypeHostEthernet},
		{ID: servingNetwork, Name: "svc", Roles: `["serving"]`, Type: netplan.TypeHostEthernet},
		{ID: rdmaNetwork, Name: "ib", Roles: `["compute"]`, Type: netplan.TypeHostRDMA},
		{ID: cardNetwork, Name: "cards", Roles: `["compute"]`, Type: netplan.TypeAcceleratorRDMA},
	}}}
	for i := range count {
		id, rack := uint(i+1), "r2"
		if i < 2 {
			rack = "r1"
		}
		f.state.Nodes = append(f.state.Nodes, store.Node{ID: id, UUID: testNode(i), Labels: `{"rack":"` + rack + `"}`})
		// A node carries both tested roles once each, and counts once.
		f.endpoints = append(f.endpoints, netplan.Resolved{NodeID: id, Role: netplan.RoleCompute}, netplan.Resolved{NodeID: id, Role: netplan.RoleStorageSync})
	}
	// Reached for serving alone, so no test covers it.
	f.state.Nodes = append(f.state.Nodes, store.Node{ID: uint(count + 1), UUID: "serving", Labels: `{"rack":"r1"}`})
	f.endpoints = append(f.endpoints, netplan.Resolved{NodeID: uint(count + 1), Role: netplan.RoleServing})
	return f
}

func testNode(i int) string { return fmt.Sprintf("n%04d", i) }

// withCards gives every node cards on the card network, and one rail on the
// RDMA network that no card test may count.
func (f *testsFake) withCards(t *testing.T, cards int) *testsFake {
	t.Helper()
	for i := range f.state.Nodes {
		inventory, names := proto.NetInventory{}, []string{}
		for c := range cards {
			name := fmt.Sprintf("npu%d", c)
			names = append(names, name)
			inventory.AcceleratorPorts = append(inventory.AcceleratorPorts, proto.AcceleratorPort{
				Name: name, Index: c, IP: fmt.Sprintf("172.20.%d.%d", i, c+1), Netmask: "255.255.0.0", State: "UP", SpeedGbps: 200,
			})
		}
		encoded, err := json.Marshal(inventory)
		if err != nil {
			t.Fatal(err)
		}
		node := &f.state.Nodes[i]
		node.NetworkInventory = string(encoded)
		f.state.Resolved = append(f.state.Resolved,
			netplan.Resolved{NodeID: node.ID, Role: netplan.RoleCompute, Network: netplan.Network{ID: cardNetwork}, HCAs: names},
			netplan.Resolved{NodeID: node.ID, Role: netplan.RoleCompute, Network: netplan.Network{ID: rdmaNetwork}, HCAs: []string{"mlx5_0:1"}})
	}
	return f
}

func assertRefused(t *testing.T, err error, kind Kind, code, text string, params map[string]any) {
	t.Helper()
	var product *messages.ProductError
	if !errors.As(err, &product) {
		t.Fatalf("err = %v, want a product error %s", err, code)
	}
	if KindOf(err) != kind || product.Code() != code || err.Error() != text {
		t.Fatalf("refused with %d %s %q, want %d %s %q", KindOf(err), product.Code(), err, kind, code, text)
	}
	if got := product.Params(); len(got)+len(params) > 0 && !reflect.DeepEqual(got, params) {
		t.Fatalf("%s params = %v, want %v", code, got, params)
	}
}

// Every refusal of a request, by the plan and by the start alike: neither
// asks for more than it needed to refuse, and nothing is recorded.
func TestTestRequestRefusals(t *testing.T) {
	stateRead := []string{"state"}
	resolved := func(network uint) []string { return []string{"state", fmt.Sprintf("endpoints of %d among 4", network)} }
	for _, tc := range []struct {
		name   string
		req    TestRequest
		kind   Kind
		code   string
		text   string
		params map[string]any
		calls  []string
	}{
		{"no such network", TestRequest{NetworkID: 9, Kind: "iperf"}, KindNotFound,
			messages.ErrorNetworkNotFound, "network not found", nil, stateRead},
		{"network 0 is not the management network by itself", TestRequest{Scope: TestScopeAll}, KindNotFound,
			messages.ErrorNetworkNotFound, "network not found", nil, stateRead},
		{"a serving network", TestRequest{NetworkID: servingNetwork, Kind: "iperf"}, KindInvalid,
			messages.ErrorNetworkTestUnsupported, "only storage-sync and compute networks can be tested", nil, stateRead},
		{"an unknown kind", TestRequest{NetworkID: lanNetwork, Kind: " iperf ", Pattern: "star"}, KindInvalid,
			messages.ErrorNetworkTestKindInvalid, "test kind must be tcp, rdma_tool, card_ping or card_matrix", map[string]any{"kind": "iperf"}, stateRead},
		{"RDMA on Ethernet", TestRequest{NetworkID: lanNetwork, Kind: TestRDMATool, Pattern: "star"}, KindInvalid,
			messages.ErrorNetworkTestKindInvalid, "rdma_tool tests need an RDMA network", map[string]any{"kind": "rdma_tool"}, stateRead},
		{"RDMA on cards", TestRequest{NetworkID: cardNetwork, Kind: TestRDMATool}, KindInvalid,
			messages.ErrorNetworkTestKindInvalid, "rdma_tool tests need an RDMA network", map[string]any{"kind": "rdma_tool"}, stateRead},
		{"cards on host RDMA", TestRequest{NetworkID: rdmaNetwork, Kind: TestCardPing}, KindInvalid,
			messages.ErrorNetworkTestKindInvalid, "card tests need an accelerator network", map[string]any{"kind": "card_ping"}, stateRead},
		{"cards on the management network", TestRequest{Management: true, Kind: TestCardMatrix}, KindInvalid,
			messages.ErrorNetworkTestKindInvalid, "card tests need an accelerator network", map[string]any{"kind": "card_matrix"}, stateRead},
		{"an unknown pattern", TestRequest{NetworkID: lanNetwork, Pattern: " star ", Scope: "everything"}, KindInvalid,
			messages.ErrorNetworkTestPatternInvalid, "test pattern must be mesh or ring", map[string]any{"pattern": "star"}, stateRead},
		{"an unknown scope", TestRequest{NetworkID: lanNetwork, Scope: "everything", Seconds: 11}, KindInvalid,
			messages.ErrorNetworkTestScopeInvalid, "scope must be all, nodes or label", nil, resolved(lanNetwork)},
		{"a label without a key", TestRequest{NetworkID: lanNetwork, Scope: TestScopeLabel, LabelKey: " ", LabelValue: "r1"}, KindInvalid,
			messages.ErrorNetworkTestScopeInvalid, "label scope needs a label key", nil, resolved(lanNetwork)},
		{"a node on the network for serving alone", TestRequest{NetworkID: lanNetwork, Scope: TestScopeNodes, NodeUUIDs: []string{testNode(0), " serving ", "gone"}}, KindInvalid,
			messages.ErrorNetworkTestNodeInvalid, "node is not on this network", map[string]any{"node": "serving"}, resolved(lanNetwork)},
		{"one node", TestRequest{NetworkID: lanNetwork, Scope: TestScopeNodes, NodeUUIDs: []string{testNode(0), testNode(0)}, Seconds: 11}, KindInvalid,
			messages.ErrorNetworkTestNodeCount, "a mesh network test needs 2 to 128 nodes on the network", map[string]any{"count": 1, "minimum": 2, "maximum": 128}, resolved(lanNetwork)},
		{"a ring of no nodes", TestRequest{NetworkID: lanNetwork, Scope: TestScopeLabel, LabelKey: "rack", LabelValue: "r9", Pattern: TestPatternRing}, KindInvalid,
			messages.ErrorNetworkTestNodeCount, "a ring network test needs 2 to 1024 nodes on the network", map[string]any{"count": 0, "minimum": 2, "maximum": 1024}, resolved(lanNetwork)},
		{"too long", TestRequest{NetworkID: lanNetwork, Scope: TestScopeAll, Seconds: 11}, KindInvalid,
			messages.ErrorPreflightDurationInvalid, "bandwidth duration must be between 1 and 10 seconds", map[string]any{"minimum": 1, "maximum": 10}, resolved(lanNetwork)},
		{"a negative duration on the management network", TestRequest{Management: true, Scope: TestScopeAll, Seconds: -1}, KindInvalid,
			messages.ErrorPreflightDurationInvalid, "bandwidth duration must be between 1 and 10 seconds", map[string]any{"minimum": 1, "maximum": 10}, resolved(0)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for name, ask := range map[string]func(*Tests) error{
				"plan":  func(tests *Tests) error { _, err := tests.Plan(tc.req); return err },
				"start": func(tests *Tests) error { _, err := tests.Start(tc.req); return err },
			} {
				f := newTestsFake(3)
				assertRefused(t, ask(NewTests(f, f)), tc.kind, tc.code, tc.text, tc.params)
				if !slices.Equal(f.calls, tc.calls) || f.recorded != nil {
					t.Fatalf("%s asked %v and recorded %+v, want %v and nothing", name, f.calls, f.recorded, tc.calls)
				}
			}
		})
	}
}

// Whatever cannot be read or written is the server's failure with its own
// text; what the store refuses is a conflict, or a network that is gone.
func TestTestRequestFailures(t *testing.T) {
	broken := errors.New("disk I/O error")
	all := TestRequest{NetworkID: lanNetwork, Scope: TestScopeAll}
	const endpoints = "endpoints of 1 among 4"
	for _, tc := range []struct {
		name  string
		fail  func(*testsFake)
		req   TestRequest
		calls []string
	}{
		{"state", func(f *testsFake) { f.stateErr = broken }, TestRequest{NetworkID: 9}, []string{"state"}},
		{"endpoints", func(f *testsFake) { f.endpointsErr = broken }, TestRequest{NetworkID: lanNetwork, Scope: "everything"}, []string{"state", endpoints}},
		{"start", func(f *testsFake) { f.startErr = broken }, all, []string{"state", endpoints, "start"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTestsFake(3)
			tc.fail(f)
			_, err := NewTests(f, f).Start(tc.req)
			if KindOf(err) != KindInternal || !errors.Is(err, broken) || err.Error() != broken.Error() {
				t.Fatalf("err = %v (kind %d), want %v as an internal failure", err, KindOf(err), broken)
			}
			if !slices.Equal(f.calls, tc.calls) || f.recorded != nil {
				t.Fatalf("asked %v and recorded %+v, want %v and nothing", f.calls, f.recorded, tc.calls)
			}
		})
	}

	f := newTestsFake(3)
	f.startErr = fmt.Errorf("start: %w", store.ErrNetworkTestRunning)
	_, err := NewTests(f, f).Start(all)
	assertRefused(t, err, KindConflict, messages.ErrorNetworkTestRunning, "a test of this network is already running", nil)
	f.startErr = fmt.Errorf("start: %w", store.ErrNotFound)
	_, err = NewTests(f, f).Start(all)
	assertRefused(t, err, KindNotFound, messages.ErrorNetworkNotFound, "network not found", nil)
	if f.recorded != nil {
		t.Fatalf("a refused start recorded %+v", f.recorded)
	}
	if KindOf(broken) != KindInternal {
		t.Fatal("an error that names no kind is not internal")
	}
}

// What is recorded is the request as it was read: trimmed, each node once and
// sorted, with the defaults filled in.
func TestStartRecordsTheTest(t *testing.T) {
	no, yes := false, true
	for _, tc := range []struct {
		name  string
		req   TestRequest
		want  store.NetworkTestRun
		pairs int
	}{
		{"defaults", TestRequest{NetworkID: lanNetwork, Scope: TestScopeAll, LabelKey: "rack", LabelValue: "r1"},
			store.NetworkTestRun{NetworkID: lanNetwork, Kind: "tcp", Pattern: "mesh", Scope: "all", Bandwidth: true, Seconds: 3, Nodes: `["n0000","n0001","n0002"]`, NodeCount: 3}, 6},
		{"nodes", TestRequest{NetworkID: lanNetwork, Kind: " tcp ", Pattern: " ring ", Scope: TestScopeNodes, NodeUUIDs: []string{"n0002", " n0000 ", "n0002"}, Bandwidth: &no, Seconds: 10},
			store.NetworkTestRun{NetworkID: lanNetwork, Kind: "tcp", Pattern: "ring", Scope: "nodes", Seconds: 10, Nodes: `["n0000","n0002"]`, NodeCount: 2}, 2},
		{"label", TestRequest{NetworkID: rdmaNetwork, Scope: TestScopeLabel, LabelKey: " rack ", LabelValue: " r1 ", Seconds: 1},
			store.NetworkTestRun{NetworkID: rdmaNetwork, Kind: "tcp", Pattern: "mesh", Scope: "label", LabelKey: "rack", LabelValue: "r1", Bandwidth: true, Seconds: 1, Nodes: `["n0000","n0001"]`, NodeCount: 2}, 2},
		{"RDMA always measures bandwidth", TestRequest{NetworkID: rdmaNetwork, Kind: TestRDMATool, Scope: TestScopeAll, Bandwidth: &no},
			store.NetworkTestRun{NetworkID: rdmaNetwork, Kind: "rdma_tool", Pattern: "mesh", Scope: "all", Bandwidth: true, Seconds: 3, Nodes: `["n0000","n0001","n0002"]`, NodeCount: 3}, 6},
		{"the management network", TestRequest{Management: true, Scope: TestScopeAll},
			store.NetworkTestRun{Kind: "tcp", Pattern: "mesh", Scope: "all", Bandwidth: true, Seconds: 3, Nodes: `["n0000","n0001","n0002"]`, NodeCount: 3}, 6},
		{"cards have neither bandwidth nor duration", TestRequest{NetworkID: cardNetwork, Kind: TestCardPing, Scope: TestScopeAll, Bandwidth: &yes, Seconds: 11},
			store.NetworkTestRun{NetworkID: cardNetwork, Kind: "card_ping", Pattern: "mesh", Scope: "all", Nodes: `["n0000","n0001","n0002"]`, NodeCount: 3}, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTestsFake(3).withCards(t, 2)
			tests := NewTests(f, f)
			plan, err := tests.Plan(tc.req)
			if err != nil {
				t.Fatal(err)
			}
			if plan.PairCount != tc.pairs || (plan.Card != nil) != CardTest(tc.want.Kind) || f.recorded != nil {
				t.Fatalf("plan of %d pairs, card %+v, recorded %+v; want %d pairs and nothing recorded", plan.PairCount, plan.Card, f.recorded, tc.pairs)
			}
			f.calls = nil
			started, err := tests.Start(tc.req)
			if err != nil {
				t.Fatal(err)
			}
			want := tc.want
			want.ID, want.Status = 41, store.NetworkTestRunning
			if *started.Run != want {
				t.Fatalf("recorded %+v\nwant %+v", *started.Run, want)
			}
			if len(started.State.Nodes) != len(f.state.Nodes) {
				t.Fatalf("the started test names %d nodes, want the %d it was judged against", len(started.State.Nodes), len(f.state.Nodes))
			}
			if calls := []string{"state", fmt.Sprintf("endpoints of %d among 4", tc.want.NetworkID), "start"}; !slices.Equal(f.calls, calls) {
				t.Fatalf("asked %v, want %v", f.calls, calls)
			}
		})
	}
}

func TestPlanOrdersCardRingWithoutChangingStoredScope(t *testing.T) {
	f := newTestsFake(4).withCards(t, 1)
	for i, name := range []string{"a", "c", "b", "d"} {
		f.state.Nodes[i].Name = name
	}
	// Only nodes 0 and 2 have rails. They are neighbours by name, not UUID.
	f.state.Resolved = slices.DeleteFunc(f.state.Resolved, func(r netplan.Resolved) bool {
		return r.Network.ID == cardNetwork && (r.NodeID == 2 || r.NodeID == 4)
	})
	tests := NewTests(f, f)
	req := TestRequest{NetworkID: cardNetwork, Kind: TestCardMatrix, Pattern: TestPatternRing, Scope: TestScopeAll}
	plan, err := tests.Plan(req)
	if err != nil || plan.Card == nil || plan.Card.Probes != 1 {
		t.Fatalf("ring plan = %+v %v, want one probe", plan.Card, err)
	}
	if _, err := tests.Start(req); err != nil {
		t.Fatal(err)
	}
	if f.recorded == nil || f.recorded.Nodes != `["n0000","n0001","n0002","n0003"]` {
		t.Fatalf("want scope in UUID order, recorded %+v", f.recorded)
	}
}

func TestPlanBoundsTheNodes(t *testing.T) {
	for _, tc := range []struct {
		pattern string
		maximum int
	}{{TestPatternMesh, 128}, {TestPatternRing, 1024}} {
		req := TestRequest{NetworkID: lanNetwork, Pattern: tc.pattern, Scope: TestScopeAll}
		f := newTestsFake(tc.maximum)
		plan, err := NewTests(f, f).Plan(req)
		if err != nil || len(plan.NodeUUIDs) != tc.maximum || !slices.IsSorted(plan.NodeUUIDs) {
			t.Fatalf("a %s of %d nodes = %d nodes, %v", tc.pattern, tc.maximum, len(plan.NodeUUIDs), err)
		}
		f = newTestsFake(tc.maximum + 1)
		_, err = NewTests(f, f).Plan(req)
		assertRefused(t, err, KindInvalid, messages.ErrorNetworkTestNodeCount,
			fmt.Sprintf("a %s network test needs 2 to %d nodes on the network", tc.pattern, tc.maximum),
			map[string]any{"count": tc.maximum + 1, "minimum": 2, "maximum": tc.maximum})
	}
}

// A card test is sized by the rails its nodes use on the tested network, and
// refused by its rounds before anything is recorded.
func TestPlanSizesACardTest(t *testing.T) {
	f := newTestsFake(2).withCards(t, 2)
	plan, err := NewTests(f, f).Plan(TestRequest{NetworkID: cardNetwork, Kind: TestCardMatrix, Scope: TestScopeAll})
	if want := (CardTestPlan{Nodes: 2, Pairs: 1, Rounds: 2, Probes: 4, Seconds: 6, MaxSeconds: 600}); err != nil || plan.Card == nil || *plan.Card != want || plan.PairCount != 1 {
		t.Fatalf("plan = %+v %v, want the card test %+v", plan.Card, err, want)
	}
	f = newTestsFake(60).withCards(t, 8)
	_, err = NewTests(f, f).Start(TestRequest{NetworkID: cardNetwork, Kind: TestCardMatrix, Scope: TestScopeAll, Seconds: 11})
	assertRefused(t, err, KindInvalid, messages.ErrorNetworkTestTooLong, "this test takes 240 rounds, up to 720 seconds; the limit is 600 seconds",
		map[string]any{"rounds": 240, "seconds": 720, "maximum": 600})
	if f.recorded != nil {
		t.Fatalf("a test over the limit was recorded: %+v", f.recorded)
	}
}

// A test is sized for the protocol of the tested network: a direct UB link
// needs an endpoint at both ends, so cards the nodes no longer report leave no
// round to run, while a routed network keeps the rounds that report them.
func TestPlanSizesACardTestForItsProtocol(t *testing.T) {
	for networkType, rounds := range map[string]int{netplan.TypeAcceleratorRDMA: 2, netplan.TypeAcceleratorUB: 0} {
		f := newTestsFake(2).withCards(t, 2)
		for i := range f.state.Networks {
			if f.state.Networks[i].ID == cardNetwork {
				f.state.Networks[i].Type = networkType
			}
		}
		for i := range f.state.Nodes {
			f.state.Nodes[i].NetworkInventory = ""
		}
		// Rounds describe the schedule, not the number of usable targets.
		on := netplan.Network{ID: cardNetwork, Type: networkType}
		rails := f.state.rails(on, TestPatternMesh, []string{testNode(0), testNode(1)})
		card, err := PlanCardTest(TestCardMatrix, TestPatternMesh, netplan.CardProtocol(networkType), rails)
		if err != nil || card.Rounds != rounds || card.Probes != 0 {
			t.Fatalf("%s: size = %+v %v, want %d rounds and no probes", networkType, card, err, rounds)
		}
		tests := NewTests(f, f)
		req := TestRequest{NetworkID: cardNetwork, Kind: TestCardMatrix, Scope: TestScopeAll}
		_, planErr := tests.Plan(req)
		_, startErr := tests.Start(req)
		for _, refusal := range []error{planErr, startErr} {
			assertRefused(t, refusal, KindInvalid, messages.ErrorNetworkTestNoProbes, "no card pairs can be probed between the selected nodes", nil)
		}
		if f.recorded != nil {
			t.Fatalf("%s: empty plan recorded: %+v", networkType, f.recorded)
		}
	}
}
