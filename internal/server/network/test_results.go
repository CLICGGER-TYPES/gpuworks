package network

import (
	"gpuworks.ai/gpuworks/internal/server/nettest"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// slowTestShare is what part of the fastest pair's rate a passed pair must
// reach not to count as slow.
const slowTestShare = 10

// TestResults is what a stored run says: its outcome pair by pair, and the
// counts over all of them.
type TestResults struct {
	Kind    string // TestTCP for a run stored without one
	Pattern string // TestPatternMesh for a run stored without one
	// PairCount is the pairs a running run will probe, else those it probed.
	PairCount    int
	PartialCount int
	FailedCount  int
	// RailCount and RailPassedCount count the rails of an RDMA run, and of a
	// card run the card pairs that were pinged and that answered.
	RailCount       int
	RailPassedCount int
	CardShape       string // of a card run that ended
	Pairs           []TestPairResult
}

// TestPairResult is one pair of a run and how it is read.
type TestPairResult struct {
	nettest.Pair
	Outcome         string // TestPassed, TestPartial or TestFailed
	RailCount       int
	RailPassedCount int
	// AvgRailGbps is the mean of an RDMA pair's rails that moved data, 0
	// without any.
	AvgRailGbps float64
	// Slow marks a passed pair below a tenth of the fastest in the run.
	Slow      bool
	CardShape string // of a card run
}

// RailPassed reports whether a rail of a run of the given kind worked; in a
// card run a card without a namesake was never pinged and did not.
func RailPassed(kind string, rail nettest.RailResult) bool {
	return railProbed(kind, rail) && rail.OK()
}

func railProbed(kind string, rail nettest.RailResult) bool {
	return !CardTest(kind) || rail.CardProbed()
}

// ReadTestRun reads a stored run. Results that do not decode are none.
func ReadTestRun(run *store.NetworkTestRun) TestResults {
	out := TestResults{Kind: run.Kind, Pattern: run.Pattern, PairCount: run.PairCount}
	if out.Kind == "" {
		out.Kind = TestTCP
	}
	if out.Pattern == "" {
		out.Pattern = TestPatternMesh
	}
	running := run.Status == store.NetworkTestRunning
	if running {
		out.PairCount = TestPairCount(out.Kind, out.Pattern, run.NodeCount)
	}
	pairs := DecodeTestPairs(run.Pairs)
	card := CardTest(out.Kind)
	for _, p := range pairs {
		pair := readTestPair(out.Kind, p, run.Bandwidth)
		switch pair.Outcome {
		case TestPartial:
			out.PartialCount++
		case TestFailed:
			out.FailedCount++
		}
		out.RailCount += pair.RailCount
		out.RailPassedCount += pair.RailPassedCount
		out.Pairs = append(out.Pairs, pair)
	}
	if !card && run.Bandwidth {
		markSlowPairs(out.Kind, out.Pairs)
	}
	if card && !running {
		summary := SummarizeCardTest(pairs)
		out.CardShape, out.RailCount, out.RailPassedCount = summary.Shape, summary.Probed, summary.Reachable
	}
	return out
}

func readTestPair(kind string, p nettest.Pair, bandwidth bool) TestPairResult {
	pair := TestPairResult{Pair: p, Outcome: TestPairStatus(kind, p, bandwidth)}
	measured, sum := 0, 0.0
	for _, r := range p.Rails {
		if railProbed(kind, r) {
			pair.RailCount++
		}
		if !RailPassed(kind, r) {
			continue
		}
		pair.RailPassedCount++
		if kind == TestRDMATool && r.Gbps > 0 {
			measured++
			sum += r.Gbps
		}
	}
	if measured > 0 {
		pair.AvgRailGbps = sum / float64(measured)
	}
	if CardTest(kind) {
		pair.CardShape = CardPairShape(p)
	}
	return pair
}

// markSlowPairs compares the rates the matrix displays. A historical RDMA
// aggregate without rail readings has no comparable mean.
func markSlowPairs(kind string, pairs []TestPairResult) {
	rate := func(p *TestPairResult) float64 {
		if kind == TestRDMATool {
			return p.AvgRailGbps
		}
		return p.Gbps
	}
	var fastest float64
	for i := range pairs {
		if p := &pairs[i]; p.Outcome != TestFailed {
			fastest = max(fastest, rate(p))
		}
	}
	for i := range pairs {
		p := &pairs[i]
		gbps := rate(p)
		p.Slow = p.Outcome == TestPassed && gbps > 0 && gbps < fastest/slowTestShare
	}
}
