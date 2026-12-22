package benchexec

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/pkg/bench/dataset"
	"gpuworks.ai/gpuworks/pkg/bench/search"
)

// createRefusal is a refusal of a create as its caller reads it.
type createRefusal struct {
	code, text string
	params     map[string]any
}

func wrongParameter(field, text string) createRefusal {
	return createRefusal{messages.ErrorBenchmarkParameterInvalid, text, map[string]any{"field": field}}
}

func outside(field string, low, high float64) createRefusal {
	return createRefusal{messages.ErrorBenchmarkLoadValueInvalid, field + " is out of range", map[string]any{"field": field, "min": low, "max": high}}
}

// wantCreateRefusal checks that err refuses a wrong request with want.
func wantCreateRefusal(t *testing.T, err error, want createRefusal) {
	t.Helper()
	var product *messages.ProductError
	if !errors.As(err, &product) {
		t.Fatalf("err = %v, want the refusal %+v", err, want)
	}
	if got := (createRefusal{product.Code(), err.Error(), product.Params()}); KindOf(err) != KindInvalid || !reflect.DeepEqual(got, want) {
		t.Fatalf("refused with %+v (kind %d), want %+v (kind %d)", got, KindOf(err), want, KindInvalid)
	}
}

func TestInvalidParameterNamesItsField(t *testing.T) {
	wantCreateRefusal(t, InvalidParameter("seq", "point sequence must be a positive integer"), wrongParameter("seq", "point sequence must be a positive integer"))
}

// No policy refuses, as before the queue; allow_conflict alone starts, and
// beside a policy may only repeat it.
func TestConflictPolicy(t *testing.T) {
	ambiguous := func(policy string) *createRefusal {
		return &createRefusal{messages.ErrorBenchmarkConflictPolicyAmbiguous, "allow_conflict and conflict_policy ask for different things", map[string]any{"conflict_policy": policy}}
	}
	unknown := wrongParameter("conflict_policy", `unknown conflict_policy "later"`)
	for _, tc := range []struct {
		policy string
		allow  bool
		want   store.BenchmarkConflictPolicy
		refuse *createRefusal
	}{
		{"", false, store.BenchmarkConflictRefuse, nil},
		{"", true, store.BenchmarkConflictStart, nil},
		{"refuse", false, store.BenchmarkConflictRefuse, nil},
		{"queue", false, store.BenchmarkConflictQueue, nil},
		{"start", false, store.BenchmarkConflictStart, nil},
		{"start", true, store.BenchmarkConflictStart, nil},
		{"refuse", true, "", ambiguous("refuse")},
		{"queue", true, "", ambiguous("queue")},
		{"later", false, "", &unknown},
		{"later", true, "", &unknown},
	} {
		t.Run(fmt.Sprintf("%s allow=%t", tc.policy, tc.allow), func(t *testing.T) {
			got, err := ConflictPolicy(tc.policy, tc.allow)
			if tc.refuse != nil {
				wantCreateRefusal(t, err, *tc.refuse)
			} else if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("policy = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCheckDatasetRefusals(t *testing.T) {
	const message = `{"messages":[{"role":"user","content":"hi"}]`
	for _, tc := range []struct{ raw, detail string }{
		{``, "benchmark configuration must be an object"},
		{`null`, "benchmark configuration must be an object"},
		{` [1]`, "benchmark configuration must be an object"},
		{`{"kind":"random","size":8}`, `json: unknown field "size"`},
		{`{"kind":"other"}`, `unknown dataset kind "other"`},
		{`{"input_tokens":-1,"output_tokens":-1}`, "dataset.input_tokens cannot be negative"},
		{`{"output_tokens":-1}`, "dataset.output_tokens cannot be negative"},
		{`{"kind":"multiturn","turns":-1}`, "dataset.turns cannot be negative"},
		{`{"kind":"agentic","mean_input_tokens":-1}`, "dataset.mean_input_tokens cannot be negative"},
		{`{"kind":"agentic","preset":"other"}`, `unknown agentic preset "other"`},
		{`{"kind":"imported"}`, "imported dataset has no samples"},
		{`{"kind":"imported","samples":[{"messages":[]}]}`, "dataset.samples[0] has no messages"},
		{`{"kind":"imported","samples":[` + message + `},{"messages":[{"content":"hi"}]}]}`, "dataset.samples[1] message requires role and content"},
		{`{"kind":"imported","samples":[` + message + `,"follow_ups":[{"role":"user"}]}]}`, "dataset.samples[0] message requires role and content"},
		{`{"kind":"imported","samples":[` + message + `,"input_tokens":-1}]}`, "dataset.samples[0] lengths and wait_millis cannot be negative"},
		{`{"kind":"imported","samples":[` + message + `,"output_tokens":-1}]}`, "dataset.samples[0] lengths and wait_millis cannot be negative"},
		{`{"kind":"imported","samples":[` + message + `,"wait_millis":-1}]}`, "dataset.samples[0] lengths and wait_millis cannot be negative"},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			_, err := CheckDataset(json.RawMessage(tc.raw))
			wantCreateRefusal(t, err, createRefusal{messages.ErrorBenchmarkAgenticInvalid, "invalid benchmark dataset config", map[string]any{"detail": tc.detail}})
		})
	}
}

// What passes is the configuration as it was sent, an agentic one with its
// preset expanded. The retired kind passes too: its caller has a refusal of
// its own for it.
func TestCheckDatasetAnswersTheConfiguration(t *testing.T) {
	for _, kind := range []string{"", "random", "multiturn", "agenttrace"} {
		config, err := CheckDataset(json.RawMessage(fmt.Sprintf(`{"kind":%q,"input_tokens":8,"output_tokens":4}`, kind)))
		if err != nil || config.Kind != kind || config.InputTokens != 8 || config.OutputTokens != 4 {
			t.Fatalf("%q: %+v, %v", kind, config, err)
		}
	}
	config, err := CheckDataset(json.RawMessage(`{"kind":"imported","samples":[{"messages":[{"role":"user","content":"hi"}]}]}`))
	if err != nil || len(config.Samples) != 1 {
		t.Fatalf("imported: %+v, %v", config, err)
	}
	config, err = CheckDataset(json.RawMessage(`{"kind":"agentic"}`))
	if err != nil {
		t.Fatal(err)
	}
	want, err := dataset.ExpandAgenticConfig(dataset.Config{Kind: "agentic"})
	if err != nil || !reflect.DeepEqual(config, want) || config.Turns == 0 {
		t.Fatalf("agentic: %+v, want %+v (%v)", config, want, err)
	}
}

func TestCheckLoadRefusals(t *testing.T) {
	const (
		countRange = "generated request count exceeds the supported integer range"
		countSize  = "request count exceeds the supported allocation size"
		inputSize  = "input tokens exceed the supported allocation size"
		sessions   = "sessions_per_point requires positive concurrency keys and positive session counts"
		noObject   = "benchmark configuration must be an object"
		noneGiven  = "concurrency must be a positive integer or a non-empty list of positive integers"
		throughput = "minimum throughput cannot exceed maximum throughput"
	)
	tooMany := dataset.MaxAllocationBytes
	type refused struct {
		mode, raw string
		want      createRefusal
	}
	cases := []refused{
		{"grid", ``, wrongParameter("search", noObject)},
		{"grid", `null`, wrongParameter("search", noObject)},
		{"grid", `{"concurency":4}`, wrongParameter("search", `json: unknown field "concurency"`)},
		{"burst", `{"concurrency":0}`, wrongParameter("mode", `unknown benchmark mode "burst"`)},
		{"grid", `{"concurrency":0}`, wrongParameter("search.concurrency", noneGiven)},
		{"grid", `{"concurrency":-2}`, wrongParameter("search.concurrency", noneGiven)},
		{"grid", `{"concurrency":[]}`, wrongParameter("search.concurrency", noneGiven)},
		{"grid", `{"concurrency":[1,0]}`, wrongParameter("search.concurrency", "concurrency values must be positive")},
		{"grid", `{"fixed_concurrency":[-1],"isl":[-1]}`, wrongParameter("search.fixed_concurrency", "fixed_concurrency values must be positive")},
		{"grid", `{"isl":[-1],"osl":[0]}`, wrongParameter("search.isl", "isl values must be positive")},
		{"grid", `{"osl":[0]}`, wrongParameter("search.osl", "osl values must be positive")},
		{"grid", `{"max_concurrency":-1}`, wrongParameter("search.max_concurrency", "max_concurrency cannot be negative")},
		{"sla", `{"concurrency":4,"max_concurrency":2}`, wrongParameter("search.max_concurrency", "starting concurrency cannot exceed max_concurrency")},
		{"sla", `{"min_rps":2,"max_rps":1}`, wrongParameter("search", throughput)},
		{"sla", `{"min_tps":2,"max_tps":1}`, wrongParameter("search", throughput)},
		{"grid", `{"sessions_per_point":{"x":2}}`, wrongParameter("search.sessions_per_point", sessions)},
		{"grid", `{"sessions_per_point":{"01":2}}`, wrongParameter("search.sessions_per_point", sessions)},
		{"grid", `{"sessions_per_point":{"0":2}}`, wrongParameter("search.sessions_per_point", sessions)},
		{"grid", `{"sessions_per_point":{"1":0}}`, wrongParameter("search.sessions_per_point", sessions)},
		{"sla", `{"objective":"fast"}`, wrongParameter("search.objective", `unknown benchmark objective "fast"`)},

		// The first input length bounds every point; the others only what a
		// grid or fixed points visit.
		{"sla", fmt.Sprintf(`{"isl":[%d]}`, tooMany), wrongParameter("search.isl", inputSize)},
		{"grid", fmt.Sprintf(`{"isl":[8,%d]}`, tooMany), wrongParameter("search.isl", inputSize)},
		{"sla", fmt.Sprintf(`{"isl":[8,%d],"fixed_concurrency":[1]}`, tooMany), wrongParameter("search.isl", inputSize)},
		{"grid", fmt.Sprintf(`{"warmup_requests":%d}`, tooMany), wrongParameter("search.warmup_requests", countSize)},
		{"grid", `{"requests_per_point_multiplier":1e308}`, wrongParameter("search.requests_per_point_multiplier", countRange)},
		{"sla", `{"max_concurrency":2,"requests_per_point_multiplier":1e308,"sessions_per_point":{"2":1}}`, wrongParameter("search.requests_per_point_multiplier", countRange)},
		{"sla", fmt.Sprintf(`{"max_concurrency":2,"sessions_per_point":{"2":%d}}`, tooMany), wrongParameter("search.sessions_per_point", countSize)},
		{"sla", `{"fixed_concurrency":[1,2],"requests_per_point_multiplier":1e308,"sessions_per_point":{"1":1}}`, wrongParameter("search.requests_per_point_multiplier", countRange)},
		{"grid", `{"request_rates":[1,1e300]}`, wrongParameter("search.request_rates", countRange)},

		{"grid", `{"warmup_requests":-1}`, outside("warmup_requests", 0, 1000)},
		{"grid", `{"warmup_requests":1001,"request_timeout_s":9}`, outside("warmup_requests", 0, 1000)},
		{"grid", `{"request_timeout_s":9}`, outside("request_timeout_s", 10, 7200)},
		{"grid", `{"request_timeout_s":7201}`, outside("request_timeout_s", 10, 7200)},
		{"saturation", `{"min_session_completion":2}`, wrongParameter("search.min_session_completion", "session completion constraints require parameter-scan or SLA mode")},
		{"sla", `{"min_session_completion":1.01}`, outside("min_session_completion", 0, 1)},
		{"saturation", `{"min_session_completion":-0.1}`, outside("min_session_completion", 0, 1)},
		{"sla", `{"request_rates":[1]}`, createRefusal{messages.ErrorBenchmarkOpenLoopMode, "arrival-rate load is only available in the parameter-scan mode", map[string]any{"mode": "sla"}}},
		{"grid", `{"request_rates":[` + strings.Repeat("1,", 32) + `1]}`, outside("request_rates", 1, 32)},
		{"grid", `{"request_rates":[1,0]}`, outside("request_rates", 0, 10000)},
		{"grid", `{"request_rates":[10001]}`, outside("request_rates", 0, 10000)},
		{"grid", `{"request_rates":[1],"burstiness":-1}`, outside("burstiness", 0, 100)},
		{"grid", `{"request_rates":[1],"burstiness":101}`, outside("burstiness", 0, 100)},
		{"grid", `{"request_rates":[1],"point_duration_s":4}`, outside("point_duration_s", 5, 3600)},
		{"grid", `{"request_rates":[1],"point_duration_s":3601}`, outside("point_duration_s", 5, 3600)},
		{"grid", `{"request_rates":[1],"max_in_flight":-1}`, outside("max_in_flight", 0, 100000)},
		{"grid", `{"request_rates":[1],"max_in_flight":100001}`, outside("max_in_flight", 0, 100000)},
	}
	for _, field := range []string{
		"min_throughput_gain", "requests_per_point_multiplier", "max_avg_ttft", "max_p99_ttft", "max_avg_tpot", "max_p99_tpot",
		"max_avg_latency", "max_p99_latency", "max_rps", "max_tps", "min_rps", "min_tps", "min_interactivity",
		"max_per_user_total_tps", "min_per_user_total_tps", "max_per_user_output_tps", "min_per_user_output_tps",
	} {
		cases = append(cases, refused{"sla", fmt.Sprintf(`{%q:-1}`, field), wrongParameter("search."+field, field+" cannot be negative")})
	}
	for _, field := range []string{"burstiness", "max_in_flight", "point_duration_s"} {
		cases = append(cases, refused{"grid", fmt.Sprintf(`{"concurrency":1,%q:8}`, field), createRefusal{
			messages.ErrorBenchmarkLoadFieldNotApplicable, field + " applies only to arrival-rate load; points at a concurrency end after their request count",
			map[string]any{"field": field, "load_model": string(search.LoadClosedLoop)},
		}})
	}
	for _, tc := range cases {
		t.Run(tc.mode+" "+tc.raw, func(t *testing.T) {
			wantCreateRefusal(t, CheckLoad(tc.mode, json.RawMessage(tc.raw), dataset.Config{Kind: "random", InputTokens: 8, OutputTokens: 4}), tc.want)
		})
	}
	// The dataset's length counts where the document names none.
	wantCreateRefusal(t, CheckLoad("grid", json.RawMessage(`{}`), dataset.Config{InputTokens: int(tooMany)}), wrongParameter("search.isl", inputSize))
}

func TestCheckLoadAccepts(t *testing.T) {
	agentic, err := dataset.ExpandAgenticConfig(dataset.Config{Kind: "agentic"})
	if err != nil {
		t.Fatal(err)
	}
	random := dataset.Config{Kind: "random", InputTokens: 8, OutputTokens: 4}
	for _, tc := range []struct {
		mode, raw string
		config    dataset.Config
	}{
		{"", `{}`, random},
		{"grid", `{}`, agentic},
		{"grid", `{"concurrency":[4,2],"max_concurrency":1}`, random}, // a grid has no maximum
		{"grid", `{"request_rates":[0.5,10000],"burstiness":100,"point_duration_s":5,"max_in_flight":100000}`, random},
		{"", `{"request_rates":[1],"min_session_completion":1}`, random},
		{"saturation", `{"concurrency":1,"max_concurrency":32,"warmup_requests":1000,"request_timeout_s":10}`, random},
		{"sla", `{"max_concurrency":2,"requests_per_point_multiplier":1e308,"sessions_per_point":{"1":2,"2":3}}`, random},
		{"sla", fmt.Sprintf(`{"isl":[8,%d],"request_timeout_s":7200}`, dataset.MaxAllocationBytes), random},
	} {
		if err := CheckLoad(tc.mode, json.RawMessage(tc.raw), tc.config); err != nil {
			t.Errorf("%q %s: %v", tc.mode, tc.raw, err)
		}
	}
}

func TestSearchWithLengths(t *testing.T) {
	random := dataset.Config{Kind: "random", InputTokens: 8, OutputTokens: 4}
	for _, tc := range []struct {
		raw    string
		config dataset.Config
		want   string
	}{
		{`{ "osl":[2], "isl":[16] }`, random, `{ "osl":[2], "isl":[16] }`},
		{`{"warmup_requests":0,"concurrency":[2]}`, random, `{"concurrency":[2],"isl":[8],"osl":[4],"warmup_requests":0}`},
		{`{"isl":[16]}`, random, `{"isl":[16],"osl":[4]}`},
		{`{"osl":[2]}`, random, `{"isl":[8],"osl":[2]}`},
		{`{ "concurrency":1 }`, dataset.Config{Kind: "random"}, `{ "concurrency":1 }`},
		{`{ "concurrency":1 }`, dataset.Config{Kind: "agentic", InputTokens: 8, OutputTokens: 4}, `{ "concurrency":1 }`},
		{`"text"`, random, `"text"`},
	} {
		if got := SearchWithLengths(json.RawMessage(tc.raw), tc.config); string(got) != tc.want {
			t.Errorf("%s with %+v = %s, want %s", tc.raw, tc.config, got, tc.want)
		}
	}
}

// The first thing the load's node cannot honor refuses the run; what it would
// only leave out becomes a warning.
func TestCheckLoadSupport(t *testing.T) {
	const everything = `{"request_rates":[1],"min_session_completion":0.9,"min_interactivity":20,"warmup_requests":1}`
	refusal := func(code, text string) *createRefusal {
		return &createRefusal{code, text, map[string]any{"node": "node-1"}}
	}
	for _, tc := range []struct {
		name, raw string
		caps      []string
		refuse    *createRefusal
		warnings  []string
	}{
		{"no session evidence", everything, nil,
			refusal(messages.ErrorBenchmarkAgentEvidenceUnsupported, "the load-origin agent cannot enforce the session completion constraint; upgrade it first"), nil},
		{"no arrival rates", everything, []string{proto.CapBenchEvidence},
			refusal(messages.ErrorBenchmarkAgentArrivalUnsupported, "the load-origin agent predates arrival-rate load; upgrade it first"), nil},
		{"no interactivity floor", everything, []string{proto.CapBenchEvidence, proto.CapBenchArrival},
			refusal(messages.ErrorBenchmarkAgentInteractivityUnsupported, "the load-origin agent predates the interactivity constraint; upgrade it first"), nil},
		{"no warmup or timeout", everything, []string{proto.CapBenchEvidence, proto.CapBenchArrival, proto.CapBenchInteractivity},
			nil, []string{proto.BenchmarkWarningWarmupUnsupported, proto.BenchmarkWarningRequestTimeoutUnsupported}},
		{"everything", everything, []string{proto.CapBenchEvidence, proto.CapBenchArrival, proto.CapBenchInteractivity, proto.CapBenchWarmup, proto.CapBenchRequestTimeout}, nil, nil},
		{"the timeout an older agent has", `{"request_timeout_s":300}`, nil, nil, nil},
		{"another timeout", `{"request_timeout_s":301}`, nil, nil, []string{proto.BenchmarkWarningRequestTimeoutUnsupported}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var asked []string
			warnings, err := CheckLoadSupport(func(node string) []string {
				asked = append(asked, node)
				return tc.caps
			}, "node-1", json.RawMessage(tc.raw))
			if tc.refuse != nil {
				wantCreateRefusal(t, err, *tc.refuse)
			} else if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(warnings, tc.warnings) || !slices.Equal(asked, []string{"node-1"}) {
				t.Fatalf("warnings %q after asking %q, want %q after node-1", warnings, asked, tc.warnings)
			}
		})
	}
	// The server supports everything, and nobody is asked about it.
	unasked := func(node string) []string {
		t.Errorf("asked for the capabilities of %q", node)
		return nil
	}
	for _, origin := range []string{"", "server"} {
		if warnings, err := CheckLoadSupport(unasked, origin, json.RawMessage(everything)); err != nil || warnings != nil {
			t.Fatalf("origin %q: %q, %v", origin, warnings, err)
		}
	}
	if warnings, err := CheckLoadSupport(nil, "node-1", json.RawMessage(everything)); err != nil || warnings != nil {
		t.Fatalf("without capabilities: %q, %v", warnings, err)
	}
}
