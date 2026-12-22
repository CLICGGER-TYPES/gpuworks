package benchexec

import (
	"encoding/json"
	"math"
	"slices"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	benchmeta "gpuworks.ai/gpuworks/pkg/bench"
	"gpuworks.ai/gpuworks/pkg/bench/dataset"
	"gpuworks.ai/gpuworks/pkg/bench/search"
)

// CheckLoad checks the search document of a new run (checkSearch) and then its
// advanced load settings: warmup, the request timeout, and open-loop arrivals,
// which only the parameter-scan mode drives and whose settings a closed-loop
// run does not take.
// The adaptive modes bisect on concurrency, which an arrival rate replaces.
func CheckLoad(mode string, raw json.RawMessage, dc dataset.Config) error {
	doc, err := checkSearch(mode, raw, dc)
	if err != nil {
		return err
	}
	outOfRange := func(field string, min, max float64) error {
		return invalid(productError(messages.ErrorBenchmarkLoadValueInvalid, field+" is out of range", map[string]any{"field": field, "min": min, "max": max}))
	}
	if doc.WarmupRequests < 0 || doc.WarmupRequests > benchmeta.MaxWarmupRequests {
		return outOfRange("warmup_requests", 0, benchmeta.MaxWarmupRequests)
	}
	if doc.RequestTimeoutSeconds != 0 && (doc.RequestTimeoutSeconds < benchmeta.MinRequestTimeoutSeconds || doc.RequestTimeoutSeconds > benchmeta.MaxRequestTimeoutSeconds) {
		return outOfRange("request_timeout_s", benchmeta.MinRequestTimeoutSeconds, benchmeta.MaxRequestTimeoutSeconds)
	}
	if doc.MinSessionCompletion > 0 && mode != "" && mode != string(search.Grid) && mode != string(search.SLA) {
		return InvalidParameter("search.min_session_completion", "session completion constraints require parameter-scan or SLA mode")
	}
	if doc.MinSessionCompletion < 0 || doc.MinSessionCompletion > 1 || math.IsNaN(doc.MinSessionCompletion) {
		return outOfRange("min_session_completion", 0, 1)
	}
	if doc.OpenLoop() && mode != "" && mode != string(search.Grid) {
		return invalid(productError(messages.ErrorBenchmarkOpenLoopMode, "arrival-rate load is only available in the parameter-scan mode", map[string]any{"mode": mode}))
	}
	// A field the document's load model never reads would be a plan the run
	// does not follow: a closed-loop point ends after its request count, not
	// after point_duration_s (GWKS-929).
	if fields := doc.InapplicableFields(); len(fields) > 0 {
		return invalid(productError(messages.ErrorBenchmarkLoadFieldNotApplicable, fields[0]+" applies only to arrival-rate load; points at a concurrency end after their request count",
			map[string]any{"field": fields[0], "load_model": string(doc.LoadModel())}))
	}
	if len(doc.RequestRates) > benchmeta.MaxRequestRates {
		return outOfRange("request_rates", 1, benchmeta.MaxRequestRates)
	}
	for _, rate := range doc.RequestRates {
		if !(rate > 0) || rate > benchmeta.MaxRequestRate || math.IsInf(rate, 0) {
			return outOfRange("request_rates", 0, benchmeta.MaxRequestRate)
		}
	}
	if doc.Burstiness < 0 || doc.Burstiness > benchmeta.MaxBurstiness {
		return outOfRange("burstiness", 0, benchmeta.MaxBurstiness)
	}
	if doc.PointDurationSeconds != 0 && (doc.PointDurationSeconds < benchmeta.MinPointDurationSeconds || doc.PointDurationSeconds > benchmeta.MaxPointDurationSeconds) {
		return outOfRange("point_duration_s", benchmeta.MinPointDurationSeconds, benchmeta.MaxPointDurationSeconds)
	}
	if doc.MaxInFlight < 0 || doc.MaxInFlight > benchmeta.MaxInFlight {
		return outOfRange("max_in_flight", 0, benchmeta.MaxInFlight)
	}
	return nil
}

// CheckLoadSupport checks that the load-origin agent can execute the run and
// answers the warnings the run records. caps answers the capabilities a node's
// agent advertises; nil checks nothing.
// An older agent ignores the search fields it does not know. Without
// CapBenchArrival it would run an open-loop grid closed loop, and without
// CapBenchInteractivity it would search past an interactivity floor it never
// checks; both are refused. Without CapBenchWarmup it only skips warmup, which
// costs the first point its cold start, and without CapBenchRequestTimeout it
// bounds each request by its fixed five minutes; both are admitted with a run
// warning. The server supports all of them.
func CheckLoadSupport(caps func(nodeUUID string) []string, origin string, raw json.RawMessage) (warnings []string, err error) {
	if origin == "" || origin == "server" || caps == nil {
		return nil, nil
	}
	advertised := caps(origin)
	doc, _ := search.ParseDocument(raw)
	if doc.MinSessionCompletion > 0 && !slices.Contains(advertised, proto.CapBenchEvidence) {
		return nil, invalid(productError(messages.ErrorBenchmarkAgentEvidenceUnsupported, "the load-origin agent cannot enforce the session completion constraint; upgrade it first", map[string]any{"node": origin}))
	}
	if doc.OpenLoop() && !slices.Contains(advertised, proto.CapBenchArrival) {
		return nil, invalid(productError(messages.ErrorBenchmarkAgentArrivalUnsupported, "the load-origin agent predates arrival-rate load; upgrade it first", map[string]any{"node": origin}))
	}
	if doc.MinInteractivity > 0 && !slices.Contains(advertised, proto.CapBenchInteractivity) {
		return nil, invalid(productError(messages.ErrorBenchmarkAgentInteractivityUnsupported, "the load-origin agent predates the interactivity constraint; upgrade it first", map[string]any{"node": origin}))
	}
	if doc.WarmupRequests > 0 && !slices.Contains(advertised, proto.CapBenchWarmup) {
		warnings = append(warnings, proto.BenchmarkWarningWarmupUnsupported)
	}
	if doc.RequestTimeout() != legacyAgentRequestTimeout && !slices.Contains(advertised, proto.CapBenchRequestTimeout) {
		warnings = append(warnings, proto.BenchmarkWarningRequestTimeoutUnsupported)
	}
	return warnings, nil
}

// legacyAgentRequestTimeout is the fixed per-request bound of an agent
// without CapBenchRequestTimeout. It goes together with the request-timeout
// warning in CheckLoadSupport that compares with it.
//
// compat: until v26.11 agents without CapBenchRequestTimeout
const legacyAgentRequestTimeout = 5 * time.Minute
