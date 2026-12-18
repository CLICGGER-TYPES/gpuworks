package benchrun

import (
	"context"
	"encoding/json"
	"testing"

	"gpuworks.ai/gpuworks/pkg/bench/dataset"
	"gpuworks.ai/gpuworks/pkg/bench/loadgen"
)

func TestDatasetLengthsDefaultSearchDimensions(t *testing.T) {
	for _, tc := range []struct {
		name, mode, search string
		input, output      int
	}{
		{"grid", "grid", `{"concurrency":1,"requests_per_point_multiplier":1}`, 8, 4},
		{"adaptive", "saturation", `{"concurrency":1,"max_concurrency":1,"requests_per_point_multiplier":1}`, 8, 4},
		{"open loop", "grid", `{"request_rates":[1000],"point_duration_s":0.001}`, 8, 4},
		{"explicit search", "grid", `{"concurrency":1,"isl":[16],"osl":[3],"requests_per_point_multiplier":1}`, 16, 3},
		{"partial search", "grid", `{"concurrency":1,"isl":[16],"requests_per_point_multiplier":1}`, 16, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			endpoint := &fakeEndpoint{}
			srv := endpoint.serve(t)
			rec := &recorder{}
			Execute(context.Background(), Run{TokenizerRef: testTokenizerRef(t),
				ID: 1, Model: "m", Mode: tc.mode, Client: loadgen.Client{BaseURL: srv.URL},
				Dataset: json.RawMessage(`{"kind":"random","input_tokens":8,"output_tokens":4,"seed":42}`),
				Search:  json.RawMessage(tc.search),
			}, rec.hooks())
			if rec.last().State != "done" {
				t.Fatalf("terminal = %+v", rec.last())
			}
			points := rec.points(t)
			if len(points) != 1 || points[0].TargetISL != tc.input || points[0].TargetOSL != tc.output {
				t.Fatalf("point count = %d; want one point with targets %d/%d", len(points), tc.input, tc.output)
			}
			for _, body := range endpoint.requests() {
				if body["max_tokens"] != float64(tc.output) {
					t.Fatalf("request max_tokens = %v, want %d", body["max_tokens"], tc.output)
				}
			}
		})
	}
}

func TestAgenticLengthsRemainWorkloadProperties(t *testing.T) {
	config, err := dataset.ExpandAgenticConfig(dataset.Config{Kind: "agentic", MeanInputTokens: 10000, Turns: 2, Seed: 42})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	endpoint := &fakeEndpoint{}
	srv := endpoint.serve(t)
	rec := &recorder{}
	Execute(context.Background(), Run{TokenizerRef: testTokenizerRef(t), ID: 1, Model: "m", Mode: "grid",
		Client: loadgen.Client{BaseURL: srv.URL}, Dataset: raw,
		Search: json.RawMessage(`{"concurrency":1,"isl":[8],"osl":[4],"requests_per_point_multiplier":1}`),
	}, rec.hooks())
	if rec.last().State != "done" {
		t.Fatalf("terminal = %+v", rec.last())
	}
	points := rec.points(t)
	if len(points) != 1 || points[0].TargetISL != config.MeanInputTokens || points[0].TargetOSL != config.OutputTokens {
		t.Fatalf("agentic targets differ from workload: point count=%d config=%+v", len(points), config)
	}
	for _, body := range endpoint.requests() {
		if body["max_tokens"] != float64(config.OutputTokens) {
			t.Fatalf("agentic output budget = %v, want %d", body["max_tokens"], config.OutputTokens)
		}
	}
}
