package network

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/netplan"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// The scopes of a test request: every node the network resolved to, the named
// ones, or those carrying a label.
const (
	TestScopeAll   = "all"
	TestScopeNodes = "nodes"
	TestScopeLabel = "label"
)

// A test covers at least two nodes. The maximum bounds one mesh run: N nodes
// probe N*(N-1) ordered pairs in N-1 rounds, so a larger fleet is tested as a
// ring, by label or by explicit nodes. A ring is N pairs in one round.
const (
	minTestNodes     = 2
	maxMeshTestNodes = 128
	maxRingTestNodes = 1024
)

// The seconds a TCP or RDMA test measures one pair's bandwidth for.
const (
	minTestSeconds     = 1
	maxTestSeconds     = 10
	defaultTestSeconds = 3
)

// TestNetworks reads the networks a test is judged against; *Service is one.
type TestNetworks interface {
	State() (State, error)
	Endpoints(networkID uint, nodes []store.Node) (netplan.Resolution, error)
}

// TestRuns records a test for the controller to run; *store.Store is one.
type TestRuns interface {
	StartNetworkTestRun(run *store.NetworkTestRun) (*store.NetworkTestRun, error)
}

// Tests is the use case of testing a network between its nodes: judging a
// request, sizing it and recording it. The controller runs what is recorded.
type Tests struct {
	networks TestNetworks
	runs     TestRuns
}

// NewTests is the test use case over the networks and the stored runs.
func NewTests(networks TestNetworks, runs TestRuns) *Tests {
	return &Tests{networks: networks, runs: runs}
}

// TestRequest asks for one test of a network.
type TestRequest struct {
	// NetworkID is a declared network. Management asks for the management
	// network instead, which has no row and whose ID is 0.
	NetworkID  uint
	Management bool

	Kind    string // TestTCP when empty
	Pattern string // TestPatternMesh when empty

	Scope      string // TestScopeAll, TestScopeNodes or TestScopeLabel
	NodeUUIDs  []string
	LabelKey   string
	LabelValue string

	// Bandwidth and Seconds are about TCP and RDMA tests; a card test measures
	// no bandwidth and ignores both. An RDMA test always measures it.
	Bandwidth *bool // true when nil
	Seconds   int   // defaultTestSeconds when 0
}

// TestPlan is a request that may start: what would be recorded, and how large
// the test is.
type TestPlan struct {
	State      State // what the request was judged against
	NetworkID  uint
	Kind       string
	Pattern    string
	Scope      string
	LabelKey   string
	LabelValue string
	NodeUUIDs  []string // sorted, each once
	Bandwidth  bool
	Seconds    int
	PairCount  int
	Card       *CardTestPlan // nil unless Kind is a card test
}

// StartedTest is a recorded run and the state its request was judged against.
type StartedTest struct {
	Run   *store.NetworkTestRun
	State State
}

// Plan judges a request without starting it. Start goes through it too, so a
// request that has a plan is one that starts, unless a test of the network is
// running.
//
// It is KindNotFound for a network that does not exist, KindInvalid for a
// request the network cannot be tested with, and KindInternal when the
// networks cannot be read.
func (t *Tests) Plan(req TestRequest) (TestPlan, error) {
	st, err := t.networks.State()
	if err != nil {
		return TestPlan{}, internal(err)
	}
	tested, ok := testedNetwork(st, req)
	if !ok {
		return TestPlan{}, networkNotFound()
	}
	if !tested.Testable() {
		return TestPlan{}, invalidTest(messages.ErrorNetworkTestUnsupported, "only storage-sync and compute networks can be tested", nil)
	}
	kind, err := testKind(req.Kind, tested.Type)
	if err != nil {
		return TestPlan{}, err
	}
	pattern := strings.TrimSpace(req.Pattern)
	if pattern == "" {
		pattern = TestPatternMesh
	}
	if pattern != TestPatternMesh && pattern != TestPatternRing {
		return TestPlan{}, invalidTest(messages.ErrorNetworkTestPatternInvalid, "test pattern must be mesh or ring", map[string]any{"pattern": pattern})
	}
	plan := TestPlan{State: st, NetworkID: tested.ID, Kind: kind, Pattern: pattern, Scope: req.Scope}
	if err := t.selectNodes(&plan, req); err != nil {
		return TestPlan{}, err
	}
	count, maximum := len(plan.NodeUUIDs), maxMeshTestNodes
	if pattern == TestPatternRing {
		maximum = maxRingTestNodes
	}
	if count < minTestNodes || count > maximum {
		return TestPlan{}, invalidTest(messages.ErrorNetworkTestNodeCount, fmt.Sprintf("a %s network test needs %d to %d nodes on the network", pattern, minTestNodes, maximum),
			map[string]any{"count": count, "minimum": minTestNodes, "maximum": maximum})
	}
	if CardTest(kind) {
		card, err := PlanCardTest(kind, pattern, netplan.CardProtocol(tested.Type), st.rails(tested, pattern, plan.NodeUUIDs))
		var tooLong *CardTestTooLongError
		if errors.As(err, &tooLong) {
			return TestPlan{}, invalidTest(messages.ErrorNetworkTestTooLong, err.Error(),
				map[string]any{"rounds": card.Rounds, "seconds": card.Seconds, "maximum": card.MaxSeconds})
		}
		if card.Probes == 0 {
			return TestPlan{}, invalidTest(messages.ErrorNetworkTestNoProbes, "no card pairs can be probed between the selected nodes", nil)
		}
		plan.Card, plan.PairCount = &card, card.Pairs
		return plan, nil
	}
	plan.PairCount = TestPairCount(kind, pattern, count)
	plan.Bandwidth = req.Bandwidth == nil || *req.Bandwidth || kind == TestRDMATool
	plan.Seconds = req.Seconds
	if plan.Seconds == 0 {
		plan.Seconds = defaultTestSeconds
	}
	if plan.Seconds < minTestSeconds || plan.Seconds > maxTestSeconds {
		return TestPlan{}, invalidTest(messages.ErrorPreflightDurationInvalid, fmt.Sprintf("bandwidth duration must be between %d and %d seconds", minTestSeconds, maxTestSeconds),
			map[string]any{"minimum": minTestSeconds, "maximum": maxTestSeconds})
	}
	return plan, nil
}

// Start records a test for the controller to run. Beside Plan's refusals it is
// KindConflict while another test of the network runs, KindNotFound when the
// network was deleted meanwhile, and KindInternal when the run cannot be
// stored. A refused request records nothing.
func (t *Tests) Start(req TestRequest) (StartedTest, error) {
	plan, err := t.Plan(req)
	if err != nil {
		return StartedTest{}, err
	}
	nodes, _ := json.Marshal(plan.NodeUUIDs)
	run, err := t.runs.StartNetworkTestRun(&store.NetworkTestRun{
		NetworkID: plan.NetworkID, Kind: plan.Kind, Pattern: plan.Pattern,
		Scope: plan.Scope, LabelKey: plan.LabelKey, LabelValue: plan.LabelValue,
		Bandwidth: plan.Bandwidth, Seconds: plan.Seconds,
		Nodes: string(nodes), NodeCount: len(plan.NodeUUIDs),
	})
	switch {
	case errors.Is(err, store.ErrNetworkTestRunning):
		return StartedTest{}, withKind(KindConflict, messages.NewProductError(messages.ErrorNetworkTestRunning, "a test of this network is already running", nil))
	case errors.Is(err, store.ErrNotFound):
		return StartedTest{}, networkNotFound()
	case err != nil:
		return StartedTest{}, internal(err)
	}
	return StartedTest{Run: run, State: plan.State}, nil
}

// testedNetwork is the network a request names, false when there is none.
func testedNetwork(st State, req TestRequest) (netplan.Network, bool) {
	if req.Management {
		return netplan.Management(), true
	}
	for _, n := range st.Networks {
		if n.ID == req.NetworkID {
			return Network(n), true
		}
	}
	return netplan.Network{}, false
}

// testKind is the kind a request asks for, refused when it does not exist or
// a network of this type cannot run it.
func testKind(requested, networkType string) (string, error) {
	kind := strings.TrimSpace(requested)
	if kind == "" {
		kind = TestTCP
	}
	refusal := ""
	switch {
	case kind != TestTCP && kind != TestRDMATool && !CardTest(kind):
		refusal = "test kind must be tcp, rdma_tool, card_ping or card_matrix"
	case kind == TestRDMATool && networkType != netplan.TypeHostRDMA:
		refusal = "rdma_tool tests need an RDMA network"
	case CardTest(kind) && !netplan.IsAccelerator(networkType):
		refusal = "card tests need an accelerator network"
	}
	if refusal != "" {
		return "", invalidTest(messages.ErrorNetworkTestKindInvalid, refusal, map[string]any{"kind": kind})
	}
	return kind, nil
}

// selectNodes fills in the nodes a request covers among those the network
// resolved to for a tested role, and the label a label-scoped request selects
// them by.
func (t *Tests) selectNodes(plan *TestPlan, req TestRequest) error {
	endpoints, err := t.networks.Endpoints(plan.NetworkID, plan.State.Nodes)
	if err != nil {
		return internal(err)
	}
	nodes := make(map[uint]store.Node, len(plan.State.Nodes))
	for _, node := range plan.State.Nodes {
		nodes[node.ID] = node
	}
	onNetwork := map[string]store.Node{}
	for _, r := range endpoints {
		if netplan.TestedRole(r.Role) {
			node := nodes[r.NodeID]
			onNetwork[node.UUID] = node
		}
	}
	var uuids []string
	switch req.Scope {
	case TestScopeAll:
		for uuid := range onNetwork {
			uuids = append(uuids, uuid)
		}
	case TestScopeNodes:
		seen := map[string]bool{}
		for _, uuid := range req.NodeUUIDs {
			uuid = strings.TrimSpace(uuid)
			if seen[uuid] {
				continue
			}
			seen[uuid] = true
			if _, ok := onNetwork[uuid]; !ok {
				return invalidTest(messages.ErrorNetworkTestNodeInvalid, "node is not on this network", map[string]any{"node": uuid})
			}
			uuids = append(uuids, uuid)
		}
	case TestScopeLabel:
		key, value := strings.TrimSpace(req.LabelKey), strings.TrimSpace(req.LabelValue)
		if key == "" {
			return invalidTest(messages.ErrorNetworkTestScopeInvalid, "label scope needs a label key", nil)
		}
		for uuid, node := range onNetwork {
			labels, _ := store.NodeLabels(node.Labels)
			if v, ok := labels[key]; ok && v == value {
				uuids = append(uuids, uuid)
			}
		}
		plan.LabelKey, plan.LabelValue = key, value
	default:
		return invalidTest(messages.ErrorNetworkTestScopeInvalid, "scope must be all, nodes or label", nil)
	}
	sort.Strings(uuids)
	plan.NodeUUIDs = uuids
	return nil
}

// rails lists rails in execution order without changing the UUID order
// stored for the selected scope.
func (st State) rails(on netplan.Network, pattern string, uuids []string) [][]netplan.Rail {
	byUUID := map[string]store.Node{}
	for _, node := range st.Nodes {
		byUUID[node.UUID] = node
	}
	if pattern == TestPatternRing {
		uuids = slices.Clone(uuids)
		OrderRing(uuids, byUUID)
	}
	hcas := map[uint][]string{}
	for _, r := range st.Resolved {
		if r.Network.ID == on.ID {
			hcas[r.NodeID] = r.HCAs
		}
	}
	out := make([][]netplan.Rail, len(uuids))
	for i, uuid := range uuids {
		node := byUUID[uuid]
		out[i] = netplan.Rails(Inventory(node), on.Type, hcas[node.ID])
	}
	return out
}
