package network

import (
	"testing"

	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestReadTestRunCounts(t *testing.T) {
	const cards = `[{"reachable":true,"rails":[{"rail":"npu0","target_rail":"npu0","reachable":true},{"rail":"npu1","code":"no_peer_rail"}]},` +
		`{"code":"offline"}]`
	for _, tc := range []struct {
		name string
		run  store.NetworkTestRun
		want TestResults // but its pairs
	}{
		{"stored without kind or pattern, running", store.NetworkTestRun{Status: store.NetworkTestRunning, NodeCount: 4, PairCount: 1},
			TestResults{Kind: TestTCP, Pattern: TestPatternMesh, PairCount: 12}},
		{"done", store.NetworkTestRun{Status: store.NetworkTestDone, Kind: TestTCP, Pattern: TestPatternRing, NodeCount: 4, PairCount: 3, Pairs: `[{"reachable":true},{"code":"offline"}]`},
			TestResults{Kind: TestTCP, Pattern: TestPatternRing, PairCount: 3, FailedCount: 1}},
		{"RDMA rails", store.NetworkTestRun{Status: store.NetworkTestDone, Kind: TestRDMATool, PairCount: 1, Bandwidth: true, Pairs: `[{"reachable":true,"rails":[{"gbps":90},{"code":"no_peer_rail"}]}]`},
			TestResults{Kind: TestRDMATool, Pattern: TestPatternMesh, PairCount: 1, PartialCount: 1, RailCount: 2, RailPassedCount: 1}},
		{"cards while running", store.NetworkTestRun{Status: store.NetworkTestRunning, Kind: TestCardPing, NodeCount: 4, Pairs: cards},
			TestResults{Kind: TestCardPing, Pattern: TestPatternMesh, PairCount: 6, FailedCount: 1, RailCount: 1, RailPassedCount: 1}},
		{"cards interrupted", store.NetworkTestRun{Status: store.NetworkTestInterrupted, Kind: TestCardPing, NodeCount: 4, PairCount: 2, Pairs: cards},
			TestResults{Kind: TestCardPing, Pattern: TestPatternMesh, PairCount: 2, FailedCount: 1, RailCount: 1, RailPassedCount: 1, CardShape: CardShapeFull}},
		{"unreadable results", store.NetworkTestRun{Status: store.NetworkTestDone, Kind: TestTCP, PairCount: 2, Pairs: `{broken`},
			TestResults{Kind: TestTCP, Pattern: TestPatternMesh, PairCount: 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := ReadTestRun(&tc.run)
			if got.Kind != tc.want.Kind || got.Pattern != tc.want.Pattern || got.PairCount != tc.want.PairCount ||
				got.PartialCount != tc.want.PartialCount || got.FailedCount != tc.want.FailedCount ||
				got.RailCount != tc.want.RailCount || got.RailPassedCount != tc.want.RailPassedCount || got.CardShape != tc.want.CardShape {
				t.Fatalf("results = %+v\nwant      %+v", got, tc.want)
			}
		})
	}
}

// A card without a namesake was never pinged, so it is no rail of the pair;
// an RDMA rail without a peer is one, and failed.
func TestReadTestRunPairs(t *testing.T) {
	card := ReadTestRun(&store.NetworkTestRun{Status: store.NetworkTestDone, Kind: TestCardPing,
		Pairs: `[{"reachable":true,"rails":[{"rail":"npu0","target_rail":"npu0","reachable":true},{"rail":"npu1","reachable":true}]}]`}).Pairs[0]
	if card.Outcome != TestPassed || card.RailCount != 1 || card.RailPassedCount != 1 || card.CardShape != CardShapeFull || card.AvgRailGbps != 0 {
		t.Fatalf("card pair = %+v", card)
	}
	if !RailPassed(TestCardPing, card.Rails[0]) || RailPassed(TestCardPing, card.Rails[1]) || !RailPassed(TestRDMATool, card.Rails[1]) {
		t.Fatalf("card rails = %+v", card.Rails)
	}
	rdma := ReadTestRun(&store.NetworkTestRun{Status: store.NetworkTestDone, Kind: TestRDMATool, Bandwidth: true,
		Pairs: `[{"reachable":true,"gbps":300,"rails":[{"gbps":100},{"gbps":200},{"gbps":5,"error":"tool failed"},{"code":"no_peer_rail"}]}]`}).Pairs[0]
	if rdma.Outcome != TestPartial || rdma.RailCount != 4 || rdma.RailPassedCount != 2 || rdma.AvgRailGbps != 150 || rdma.CardShape != "" {
		t.Fatalf("RDMA pair = %+v", rdma)
	}
}

func TestReadTestRunSlowPairs(t *testing.T) {
	for _, tc := range []struct {
		name, kind string
		bandwidth  bool
		pairs      string
		want       []bool
	}{
		{"a tenth is not slow, less is", TestTCP, true, `[{"reachable":true,"gbps":80},{"reachable":true,"gbps":8},{"reachable":true,"gbps":7}]`, []bool{false, false, true}},
		{"a failed pair sets no rate", TestTCP, true, `[{"reachable":true,"gbps":1000,"code":"bandwidth_failed"},{"reachable":true,"gbps":5}]`, []bool{false, false}},
		{"a partial pair sets one and is not slow", TestRDMATool, true, `[{"reachable":true,"rails":[{"gbps":200},{"code":"no_peer_rail"}]},{"reachable":true,"rails":[{"gbps":10}]},{"reachable":true,"rails":[{"gbps":1},{"code":"no_peer_rail"}]}]`, []bool{false, true, false}},
		{"an aggregate without rails has no mean", TestRDMATool, true, `[{"reachable":true,"gbps":800},{"reachable":true,"rails":[{"gbps":10}]}]`, []bool{false, false}},
		{"no bandwidth", TestTCP, false, `[{"reachable":true,"gbps":80},{"reachable":true,"gbps":1}]`, []bool{false, false}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := ReadTestRun(&store.NetworkTestRun{Status: store.NetworkTestDone, Kind: tc.kind, Bandwidth: tc.bandwidth, Pairs: tc.pairs}).Pairs
			if len(got) != len(tc.want) {
				t.Fatalf("%d pairs, want %d", len(got), len(tc.want))
			}
			for i, pair := range got {
				if pair.Slow != tc.want[i] {
					t.Fatalf("pair %d slow = %t, want %t", i, pair.Slow, tc.want[i])
				}
			}
		})
	}
}
