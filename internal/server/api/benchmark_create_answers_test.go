package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/pkg/bench/dataset"
)

// benchmarkCreateAnswers creates runs of an external endpoint whose load
// comes from "agent-1", which advertises caps. probes counts the calls of the
// endpoint probe.
type benchmarkCreateAnswers struct {
	*benchmarkAdmission
	caps   []string
	probes int
}

func newBenchmarkCreateAnswers(t *testing.T, name string) *benchmarkCreateAnswers {
	t.Helper()
	f := &benchmarkCreateAnswers{benchmarkAdmission: newBenchmarkAdmission(t, name), caps: currentBenchCaps}
	f.handlers.d.NodeCaps = func(uuid string) []string {
		if uuid != "agent-1" {
			t.Errorf("read the capabilities of %q", uuid)
		}
		return f.caps
	}
	f.handlers.d.CallNode = func(_ context.Context, uuid, method string, _ any) (json.RawMessage, error) {
		if uuid != "agent-1" || method != proto.RPCBenchProbe {
			t.Errorf("unexpected call of %s on %s", method, uuid)
			return nil, errors.New("unexpected call")
		}
		f.probes++
		return json.RawMessage(`{"data":[{"id":"m"}]}`), nil
	}
	return f
}

// runs is every run the server recorded, newest first.
func (f *benchmarkCreateAnswers) runs(t *testing.T) []store.BenchmarkRun {
	t.Helper()
	runs, _, err := f.store.InTenant(store.DefaultTenantID).BenchmarkRunPage(store.BenchmarkRunFilter{}, 0, 200)
	if err != nil {
		t.Fatal(err)
	}
	return runs
}

// wantUntouched checks that what was refused probed nothing and recorded no
// run.
func (f *benchmarkCreateAnswers) wantUntouched(t *testing.T) {
	t.Helper()
	if runs := f.runs(t); f.probes != 0 || len(runs) != 0 {
		t.Fatalf("refused requests probed the endpoint %d times and recorded %d runs", f.probes, len(runs))
	}
}

func parameterRefusal(field, text string) benchmarkRefusal {
	return benchmarkRefusal{Code: "BENCHMARK_PARAMETER_INVALID", Error: text, Params: map[string]any{"field": field}}
}

func rangeRefusal(field string, low, high float64) benchmarkRefusal {
	return benchmarkRefusal{Code: "BENCHMARK_LOAD_VALUE_INVALID", Error: field + " is out of range", Params: map[string]any{"field": field, "min": low, "max": high}}
}

// Every refusal of the search document, with its whole answer.
func TestCreateBenchmarkSearchRefusals(t *testing.T) {
	f := newBenchmarkCreateAnswers(t, "create_search_refusals")
	const (
		countRange = "generated request count exceeds the supported integer range"
		countSize  = "request count exceeds the supported allocation size"
		inputSize  = "input tokens exceed the supported allocation size"
	)
	tooMany := dataset.MaxAllocationBytes
	for _, tc := range []struct {
		mode, search string
		want         benchmarkRefusal
	}{
		{"grid", `null`, parameterRefusal("search", "benchmark configuration must be an object")},
		{"grid", `[1]`, parameterRefusal("search", "benchmark configuration must be an object")},
		{"grid", `{"concurency":4}`, parameterRefusal("search", `json: unknown field "concurency"`)},
		{"burst", `{"concurrency":1}`, parameterRefusal("mode", `unknown benchmark mode "burst"`)},
		{"grid", `{"concurrency":[]}`, parameterRefusal("search.concurrency", "concurrency must be a positive integer or a non-empty list of positive integers")},
		{"grid", `{"concurrency":[1,0]}`, parameterRefusal("search.concurrency", "concurrency values must be positive")},
		{"grid", `{"fixed_concurrency":[-1]}`, parameterRefusal("search.fixed_concurrency", "fixed_concurrency values must be positive")},
		{"grid", `{"isl":[-1]}`, parameterRefusal("search.isl", "isl values must be positive")},
		{"grid", `{"osl":[0]}`, parameterRefusal("search.osl", "osl values must be positive")},
		{"sla", `{"max_concurrency":-1}`, parameterRefusal("search.max_concurrency", "max_concurrency cannot be negative")},
		{"saturation", `{"concurrency":4,"max_concurrency":2}`, parameterRefusal("search.max_concurrency", "starting concurrency cannot exceed max_concurrency")},
		{"sla", `{"max_avg_ttft":-1}`, parameterRefusal("search.max_avg_ttft", "max_avg_ttft cannot be negative")},
		{"sla", `{"min_per_user_total_tps":-1}`, parameterRefusal("search.min_per_user_total_tps", "min_per_user_total_tps cannot be negative")},
		{"sla", `{"min_rps":2,"max_rps":1}`, parameterRefusal("search", "minimum throughput cannot exceed maximum throughput")},
		{"sla", `{"min_tps":2,"max_tps":1}`, parameterRefusal("search", "minimum throughput cannot exceed maximum throughput")},
		{"grid", `{"sessions_per_point":{"01":2}}`, parameterRefusal("search.sessions_per_point", "sessions_per_point requires positive concurrency keys and positive session counts")},
		{"sla", `{"objective":"fast"}`, parameterRefusal("search.objective", `unknown benchmark objective "fast"`)},
		{"grid", fmt.Sprintf(`{"isl":[%d]}`, tooMany), parameterRefusal("search.isl", inputSize)},
		{"grid", fmt.Sprintf(`{"isl":[8,%d]}`, tooMany), parameterRefusal("search.isl", inputSize)},
		{"grid", fmt.Sprintf(`{"warmup_requests":%d}`, tooMany), parameterRefusal("search.warmup_requests", countSize)},
		{"grid", `{"requests_per_point_multiplier":1e308}`, parameterRefusal("search.requests_per_point_multiplier", countRange)},
		{"grid", fmt.Sprintf(`{"concurrency":2,"sessions_per_point":{"2":%d}}`, tooMany), parameterRefusal("search.sessions_per_point", countSize)},
		{"grid", `{"request_rates":[1e300]}`, parameterRefusal("search.request_rates", countRange)},

		{"grid", `{"warmup_requests":1001}`, rangeRefusal("warmup_requests", 0, 1000)},
		{"grid", `{"request_timeout_s":9}`, rangeRefusal("request_timeout_s", 10, 7200)},
		{"saturation", `{"min_session_completion":0.5}`, parameterRefusal("search.min_session_completion", "session completion constraints require parameter-scan or SLA mode")},
		{"sla", `{"min_session_completion":1.01}`, rangeRefusal("min_session_completion", 0, 1)},
		{"sla", `{"request_rates":[1]}`, benchmarkRefusal{Code: "BENCHMARK_OPEN_LOOP_MODE", Error: "arrival-rate load is only available in the parameter-scan mode", Params: map[string]any{"mode": "sla"}}},
		{"grid", `{"max_in_flight":8,"point_duration_s":60}`, benchmarkRefusal{Code: "BENCHMARK_LOAD_FIELD_NOT_APPLICABLE", Error: "max_in_flight applies only to arrival-rate load; points at a concurrency end after their request count", Params: map[string]any{"field": "max_in_flight", "load_model": "closed_loop"}}},
		{"grid", `{"request_rates":[` + strings.Repeat("1,", 32) + `1]}`, rangeRefusal("request_rates", 1, 32)},
		{"grid", `{"request_rates":[0]}`, rangeRefusal("request_rates", 0, 10000)},
		{"grid", `{"request_rates":[1],"burstiness":101}`, rangeRefusal("burstiness", 0, 100)},
		{"grid", `{"request_rates":[1],"point_duration_s":4}`, rangeRefusal("point_duration_s", 5, 3600)},
		{"grid", `{"request_rates":[1],"max_in_flight":-1}`, rangeRefusal("max_in_flight", 0, 100000)},
	} {
		t.Run(tc.mode+" "+tc.search, func(t *testing.T) {
			wantBenchmarkRefusal(t, f.create(t, agentBenchmarkBody(tc.mode, tc.search)), http.StatusBadRequest, tc.want)
		})
	}
	f.wantUntouched(t)
}

// Every refusal of the dataset has one code and text; what is wrong with it
// is the detail.
func TestCreateBenchmarkDatasetRefusals(t *testing.T) {
	f := newBenchmarkCreateAnswers(t, "create_dataset_refusals")
	for _, tc := range []struct{ dataset, detail string }{
		{`null`, "benchmark configuration must be an object"},
		{`{"kind":"random","tokens":8}`, `json: unknown field "tokens"`},
		{`{"kind":"other"}`, `unknown dataset kind "other"`},
		{`{"kind":"random","input_tokens":-1}`, "dataset.input_tokens cannot be negative"},
		{`{"kind":"random","output_tokens":-1}`, "dataset.output_tokens cannot be negative"},
		{`{"kind":"multiturn","turns":-1}`, "dataset.turns cannot be negative"},
		{`{"kind":"agentic","mean_input_tokens":-1}`, "dataset.mean_input_tokens cannot be negative"},
		{`{"kind":"agentic","preset":"other"}`, `unknown agentic preset "other"`},
		{`{"kind":"agentic","turns":65}`, "agentic turns must be between 2 and 64"},
		{`{"kind":"imported"}`, "imported dataset has no samples"},
		{`{"kind":"imported","samples":[{"messages":[]}]}`, "dataset.samples[0] has no messages"},
		{`{"kind":"imported","samples":[{"messages":[{"role":"user","content":"hi"}]},{"messages":[{"content":"hi"}]}]}`, "dataset.samples[1] message requires role and content"},
		{`{"kind":"imported","samples":[{"messages":[{"role":"user","content":"hi"}],"follow_ups":[{"role":"user"}]}]}`, "dataset.samples[0] message requires role and content"},
		{`{"kind":"imported","samples":[{"messages":[{"role":"user","content":"hi"}],"wait_millis":-1}]}`, "dataset.samples[0] lengths and wait_millis cannot be negative"},
	} {
		t.Run(tc.dataset, func(t *testing.T) {
			body := `{"name":"load","base_url":"http://endpoint.test:8000","model":"m","load_origin":"agent-1","dataset":` + tc.dataset + `}`
			wantBenchmarkRefusal(t, f.create(t, body), http.StatusBadRequest, benchmarkRefusal{
				Code: "BENCHMARK_AGENTIC_CONFIG_INVALID", Error: "invalid benchmark dataset config", Params: map[string]any{"detail": tc.detail},
			})
		})
	}
	f.wantUntouched(t)
}

// A request with everything wrong is told of one thing at a time, in this
// order; none of it reaches the endpoint. What the load's node lacks is
// judged last, after the probe, and records nothing either.
func TestCreateBenchmarkRefusalOrder(t *testing.T) {
	f := newBenchmarkCreateAnswers(t, "create_refusal_order")
	f.caps = nil
	body := map[string]any{
		"name": "a\x01b", "conflict_policy": "later", "allow_conflict": true, "target_kind": "cluster", "num_gpus": -1,
		"dataset": map[string]any{"kind": "other"}, "detail_cap_mb": -1, "mode": "burst",
		"search": map[string]any{"concurrency": 0, "warmup_requests": 1001}, "model": " ", "load_origin": "agent-1",
	}
	create := func() (int, benchmarkRefusal) {
		t.Helper()
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rec := f.create(t, string(raw))
		return rec.Code, decodeBenchmarkRefusal(t, rec)
	}
	nodeParams := map[string]any{"node": "agent-1"}
	floors := map[string]any{"request_rates": []int{1}, "min_session_completion": 0.9, "min_interactivity": 20, "warmup_requests": 1}
	for _, step := range []struct {
		want benchmarkRefusal
		fix  func()
	}{
		{benchmarkRefusal{Code: "FIELD_INVALID"}, func() { body["name"] = "order" }},
		{parameterRefusal("conflict_policy", `unknown conflict_policy "later"`), func() { body["conflict_policy"] = "queue" }},
		{benchmarkRefusal{Code: "BENCHMARK_CONFLICT_POLICY_AMBIGUOUS", Error: "allow_conflict and conflict_policy ask for different things", Params: map[string]any{"conflict_policy": "queue"}}, func() { delete(body, "allow_conflict") }},
		{parameterRefusal("target_kind", `unknown benchmark target_kind "cluster"`), func() { body["target_kind"] = "external" }},
		{benchmarkRefusal{Code: "BENCHMARK_GPU_COUNT_NEGATIVE", Error: "num_gpus cannot be negative"}, func() { delete(body, "num_gpus") }},
		{benchmarkRefusal{Code: "BENCHMARK_AGENTIC_CONFIG_INVALID", Error: "invalid benchmark dataset config", Params: map[string]any{"detail": `unknown dataset kind "other"`}}, func() { body["dataset"] = map[string]any{"kind": "agenttrace"} }},
		{benchmarkRefusal{Code: "BENCHMARK_DATASET_RETIRED", Error: "ETO WebShop has been removed and cannot be used for new runs", Params: map[string]any{"kind": "agenttrace"}}, func() { delete(body, "dataset") }},
		{parameterRefusal("detail_cap_mb", "detail_cap_mb cannot be negative"), func() { body["detail_cap_mb"] = 51 }},
		{benchmarkRefusal{Code: "BENCHMARK_DETAIL_CAP_TOO_LARGE", Error: "detail_cap_mb cannot exceed 50", Params: map[string]any{"maximum": float64(50)}}, func() { delete(body, "detail_cap_mb") }},
		{parameterRefusal("mode", `unknown benchmark mode "burst"`), func() { delete(body, "mode") }},
		{parameterRefusal("search.concurrency", "concurrency must be a positive integer or a non-empty list of positive integers"), func() { body["search"] = map[string]any{"concurrency": 1, "warmup_requests": 1001} }},
		{rangeRefusal("warmup_requests", 0, 1000), func() { body["search"] = floors }},
		{parameterRefusal("model", "external target model required"), func() { body["model"] = "m" }},
		{benchmarkRefusal{Code: "BENCHMARK_EXTERNAL_URL_REQUIRED", Error: "external target url required"}, func() {
			f.wantUntouched(t)
			body["base_url"] = "http://endpoint.test:8000"
		}},
		{benchmarkRefusal{Code: "BENCHMARK_AGENT_EVIDENCE_UNSUPPORTED", Error: "the load-origin agent cannot enforce the session completion constraint; upgrade it first", Params: nodeParams}, func() { f.caps = append(f.caps, proto.CapBenchEvidence) }},
		{benchmarkRefusal{Code: "BENCHMARK_AGENT_ARRIVAL_UNSUPPORTED", Error: "the load-origin agent predates arrival-rate load; upgrade it first", Params: nodeParams}, func() { f.caps = append(f.caps, proto.CapBenchArrival) }},
		{benchmarkRefusal{Code: "BENCHMARK_AGENT_INTERACTIVITY_UNSUPPORTED", Error: "the load-origin agent predates the interactivity constraint; upgrade it first", Params: nodeParams}, func() { f.caps = append(f.caps, proto.CapBenchInteractivity) }},
	} {
		status, got := create()
		if step.want.Code == "FIELD_INVALID" { // its text is the field rule's own
			got.Error, got.Params = "", nil
		}
		if status != http.StatusBadRequest || fmt.Sprint(got) != fmt.Sprint(step.want) {
			t.Fatalf("answer = %d %+v, want 400 %+v", status, got, step.want)
		}
		step.fix()
	}
	if runs := f.runs(t); f.probes != 3 || len(runs) != 0 {
		t.Fatalf("refusals after the probe: %d probes and %d runs, want 3 and none", f.probes, len(runs))
	}
	if status, got := create(); status != http.StatusAccepted {
		t.Fatalf("answer = %d %+v, want 202", status, got)
	}
	runs := f.runs(t)
	if len(runs) != 1 {
		t.Fatalf("recorded %d runs, want 1", len(runs))
	}
	var warnings []string
	if err := json.Unmarshal([]byte(runs[0].Warnings), &warnings); err != nil {
		t.Fatal(err)
	}
	if want := []string{proto.BenchmarkWarningWarmupUnsupported, proto.BenchmarkWarningRequestTimeoutUnsupported}; !slices.Equal(warnings, want) {
		t.Fatalf("warnings = %q, want %q", warnings, want)
	}
}

// A search document that names its lengths is stored as it was sent; one
// that leaves some out gets the dataset's for those alone.
func TestCreateBenchmarkStoresTheSearchDocument(t *testing.T) {
	for i, tc := range []struct{ search, stored string }{
		{`{"osl":[4], "isl":[8,16],"concurrency":[2]}`, `{"osl":[4], "isl":[8,16],"concurrency":[2]}`},
		{`{"isl":[16],"warmup_requests":0,"concurrency":[2]}`, `{"concurrency":[2],"isl":[16],"osl":[4],"warmup_requests":0}`},
	} {
		f := newBenchmarkCreateAnswers(t, fmt.Sprintf("create_search_stored_%d", i))
		if rec := f.create(t, agentBenchmarkBody("grid", tc.search)); rec.Code != http.StatusAccepted {
			t.Fatalf("%s: %d %s", tc.search, rec.Code, rec.Body)
		}
		if runs := f.runs(t); len(runs) != 1 || runs[0].Search != tc.stored {
			t.Fatalf("%s: stored %+v, want one run searching %s", tc.search, runs, tc.stored)
		}
	}
}
