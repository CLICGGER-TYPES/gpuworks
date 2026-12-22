package api

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/network"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// networkTests is the use case of testing a network (network.Tests).
func (a *apiHandlers) networkTests() *network.Tests {
	return network.NewTests(a.networks(), a.d.Store)
}

// decodeNetworkTest reads a test request, writing the error response itself
// when it returns false. The use case judges the fields.
func decodeNetworkTest(w http.ResponseWriter, r *http.Request) (network.TestRequest, bool) {
	id := chi.URLParam(r, "id")
	var req dto.NetworkTestRequest
	if !decodeJSONBody(w, r, &req) {
		return network.TestRequest{}, false
	}
	return network.TestRequest{
		NetworkID: parseUint(id), Management: isManagementNetworkID(id),
		Kind: req.Kind, Pattern: req.Pattern,
		Scope: req.Scope, NodeUUIDs: req.NodeUUIDs, LabelKey: req.LabelKey, LabelValue: req.LabelValue,
		Bandwidth: req.Bandwidth, Seconds: req.Seconds,
	}, true
}

// writeNetworkTestErr answers a refused test with the status its Kind maps to.
func writeNetworkTestErr(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	switch network.KindOf(err) {
	case network.KindInvalid:
		status = http.StatusBadRequest
	case network.KindConflict:
		status = http.StatusConflict
	case network.KindNotFound:
		status = http.StatusNotFound
	}
	writeErr(w, status, err)
}

// estimateNetworkTest says how large a test request is without starting it:
// the nodes it resolves to, and for a card test its rounds and the longest it
// can take. A request that could not start is refused the same way.
func (a *apiHandlers) estimateNetworkTest(w http.ResponseWriter, r *http.Request) {
	req, ok := decodeNetworkTest(w, r)
	if !ok {
		return
	}
	plan, err := a.networkTests().Plan(req)
	if err != nil {
		writeNetworkTestErr(w, err)
		return
	}
	out := dto.NetworkTestEstimate{Kind: plan.Kind, Pattern: plan.Pattern, NodeCount: len(plan.NodeUUIDs), PairCount: plan.PairCount}
	if plan.Card != nil {
		out.Card = &dto.NetworkCardTestEstimate{Rounds: plan.Card.Rounds, Probes: plan.Card.Probes, Seconds: plan.Card.Seconds, MaxSeconds: plan.Card.MaxSeconds}
	}
	writeJSON(w, http.StatusOK, out)
}

// startNetworkTest records a test request; the controller runs it.
func (a *apiHandlers) startNetworkTest(w http.ResponseWriter, r *http.Request) {
	req, ok := decodeNetworkTest(w, r)
	if !ok {
		return
	}
	started, err := a.networkTests().Start(req)
	if err != nil {
		writeNetworkTestErr(w, err)
		return
	}
	st := networkState{State: started.State}
	writeJSON(w, http.StatusAccepted, networkTestDTO(started.Run, st.nodeByID()))
}

// networkTestDTO is a stored run as network.ReadTestRun reads it, with the
// names of its nodes; nil for none.
func networkTestDTO(run *store.NetworkTestRun, nodes map[uint]store.Node) *dto.NetworkTestRun {
	if run == nil {
		return nil
	}
	names := map[string]string{}
	for _, n := range nodes {
		node := n
		names[n.UUID] = nodeDisplayName(&node)
	}
	read := network.ReadTestRun(run)
	out := &dto.NetworkTestRun{
		ID: run.ID, Status: run.Status, Kind: read.Kind, Pattern: read.Pattern, Scope: run.Scope, LabelKey: run.LabelKey, LabelValue: run.LabelValue, Bandwidth: run.Bandwidth,
		NodeCount: run.NodeCount, NodeUUIDs: append([]string{}, store.DecodeStringList(run.Nodes)...), PairCount: read.PairCount, PassedCount: run.PassedCount,
		PartialCount: read.PartialCount, FailedCount: read.FailedCount, RailCount: read.RailCount, RailPassedCount: read.RailPassedCount, CardShape: read.CardShape,
		Pairs: make([]dto.NetworkTestPair, 0, len(read.Pairs)), StartedAt: run.StartedAt, FinishedAt: run.FinishedAt,
	}
	for _, p := range read.Pairs {
		var rails []dto.NetworkTestRail
		for _, r := range p.Rails {
			rails = append(rails, dto.NetworkTestRail{Passed: network.RailPassed(read.Kind, r), Rail: r.Rail, SourceIP: r.SourceIP, TargetRail: r.TargetRail, TargetIP: r.TargetIP, Gbps: r.Gbps, Reachable: r.Reachable, RTTMS: r.RTTMS, Code: r.Code, Side: r.Side, Error: r.Error})
		}
		out.Pairs = append(out.Pairs, dto.NetworkTestPair{
			SourceUUID: p.SourceUUID, SourceName: firstNonEmpty(names[p.SourceUUID], p.SourceUUID),
			TargetUUID: p.TargetUUID, TargetName: firstNonEmpty(names[p.TargetUUID], p.TargetUUID),
			Target: p.Target, Status: p.Outcome, Passed: p.Outcome == network.TestPassed, Reachable: p.Reachable,
			RTTP50MS: p.RTTP50MS, RTTP99MS: p.RTTP99MS, Gbps: p.Gbps, Code: p.Code, Side: p.Side, Error: p.Error,
			AvgRailGbps: p.AvgRailGbps, RailCount: p.RailCount, RailPassedCount: p.RailPassedCount, Slow: p.Slow, Rails: rails, CardShape: p.CardShape,
		})
	}
	return out
}
