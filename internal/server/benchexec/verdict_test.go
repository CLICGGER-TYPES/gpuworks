package benchexec

import (
	"encoding/json"
	"fmt"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

func TestBenchmarkVerdictAllTerminalBranches(t *testing.T) {
	tests := []struct {
		name        string
		run         store.BenchmarkRun
		points      []store.BenchmarkPoint
		status      proto.BenchmarkStatus
		kind        string
		bestSeq     int
		concurrency int
		violated    string
	}{
		{name: "grid done", run: store.BenchmarkRun{Mode: "grid", Search: `{"concurrency":[1,2]}`}, points: []store.BenchmarkPoint{{Seq: 1, Concurrency: 1, OutputTput: 10}, {Seq: 2, Concurrency: 2, OutputTput: 18}}, status: proto.BenchmarkStatus{State: "done", StopReason: proto.BenchmarkStopGridExhausted}, kind: "grid_done", bestSeq: 2},
		{name: "saturation truncated", run: store.BenchmarkRun{Mode: "saturation", Search: `{"concurrency":1,"max_concurrency":2,"min_throughput_gain":0.05}`}, points: []store.BenchmarkPoint{{Seq: 1, Concurrency: 1, TargetISL: 8, TargetOSL: 4, Success: 10, OutputTput: 100}, {Seq: 2, Concurrency: 2, TargetISL: 8, TargetOSL: 4, Success: 20, OutputTput: 122}}, status: proto.BenchmarkStatus{State: "done", StopReason: proto.BenchmarkStopHitMaxConcurrency}, kind: "truncated", bestSeq: 2, concurrency: 2},
		{name: "saturation found", run: store.BenchmarkRun{Mode: "saturation", Search: `{"concurrency":1,"max_concurrency":2,"min_throughput_gain":0.05}`}, points: []store.BenchmarkPoint{{Seq: 1, Concurrency: 1, TargetISL: 8, TargetOSL: 4, Success: 10, OutputTput: 100}, {Seq: 2, Concurrency: 2, TargetISL: 8, TargetOSL: 4, Success: 20, OutputTput: 103}}, status: proto.BenchmarkStatus{State: "done", StopReason: proto.BenchmarkStopGainBelowThreshold}, kind: "saturated", bestSeq: 1, concurrency: 1},
		{name: "sla met", run: store.BenchmarkRun{Mode: "sla", Search: `{"concurrency":1,"max_concurrency":2,"max_p99_ttft":100,"objective":"rps"}`}, points: []store.BenchmarkPoint{{Seq: 1, Concurrency: 1, TargetISL: 8, TargetOSL: 4, Success: 10, RequestTput: 5, P99TTFT: 80}, {Seq: 2, Concurrency: 2, TargetISL: 8, TargetOSL: 4, Success: 10, RequestTput: 8, P99TTFT: 120}}, status: proto.BenchmarkStatus{State: "done", StopReason: proto.BenchmarkStopSLAViolated}, kind: "sla_met", bestSeq: 1, concurrency: 1},
		{name: "sla none", run: store.BenchmarkRun{Mode: "sla", Search: `{"concurrency":1,"max_p99_ttft":100}`}, points: []store.BenchmarkPoint{{Seq: 1, Concurrency: 1, TargetISL: 8, TargetOSL: 4, Success: 10, P99TTFT: 134}}, status: proto.BenchmarkStatus{State: "done", StopReason: proto.BenchmarkStopSLAViolated}, kind: "sla_none", bestSeq: 1, violated: "p99_ttft"},
		// 1000 / 25 ms = 40 tok/s/user misses a 45 floor even though
		// throughput ÷ concurrency (60) would have passed the old definition.
		{name: "sla interactivity", run: store.BenchmarkRun{Mode: "sla", Search: `{"concurrency":1,"min_interactivity":45}`}, points: []store.BenchmarkPoint{{Seq: 1, Concurrency: 1, TargetISL: 8, TargetOSL: 4, Success: 10, OutputTput: 60, P50TPOT: 25}}, status: proto.BenchmarkStatus{State: "done", StopReason: proto.BenchmarkStopSLAViolated}, kind: "sla_none", bestSeq: 1, violated: "interactivity"},
		// A run stored with the retired key keeps its original judgement.
		{name: "sla legacy per-user", run: store.BenchmarkRun{Mode: "sla", Search: `{"concurrency":2,"min_per_user_output_tps":40}`}, points: []store.BenchmarkPoint{{Seq: 1, Concurrency: 2, TargetISL: 8, TargetOSL: 4, Success: 10, OutputTput: 60, P50TPOT: 5}}, status: proto.BenchmarkStatus{State: "done", StopReason: proto.BenchmarkStopSLAViolated}, kind: "sla_none", bestSeq: 1, violated: "per_user_output_tps"},
		{name: "grid open loop", run: store.BenchmarkRun{Mode: "grid", Search: `{"request_rates":[1,2]}`}, points: []store.BenchmarkPoint{{Seq: 1, RequestRate: 1, OutputTput: 10}, {Seq: 2, RequestRate: 2, OutputTput: 19}}, status: proto.BenchmarkStatus{State: "done", StopReason: proto.BenchmarkStopGridExhausted}, kind: "grid_done", bestSeq: 2},
		{name: "failed", run: store.BenchmarkRun{Mode: "grid"}, points: []store.BenchmarkPoint{{Seq: 1, OutputTput: 12}}, status: proto.BenchmarkStatus{State: "failed", StopReason: proto.BenchmarkStopFatal}, kind: "failed", bestSeq: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := ComputeVerdict(&tt.run, tt.points, tt.status)
			if !ok || got.Kind != tt.kind || got.BestPointSeq != tt.bestSeq {
				t.Fatalf("verdict=%+v ok=%v", got, ok)
			}
			if tt.concurrency != 0 {
				actual := got.SaturationConcurrency
				if tt.kind == "sla_met" {
					actual = got.SLAMaxConcurrency
				}
				if actual != tt.concurrency {
					t.Fatalf("concurrency=%d want=%d", actual, tt.concurrency)
				}
			}
			if tt.violated != "" && (len(got.Violated) != 1 || got.Violated[0].Metric != tt.violated) {
				t.Fatalf("violations=%+v", got.Violated)
			}
		})
	}
}

func TestFailedBenchmarkVerdictKeepsOnlyUsableCompletedPoints(t *testing.T) {
	for _, state := range []string{"failed", "canceled", "running"} {
		t.Run(state, func(t *testing.T) {
			points := []store.BenchmarkPoint{{Seq: 2, State: state, Success: 3, OutputTput: 100}}
			status := proto.BenchmarkStatus{State: "failed", StopReason: proto.BenchmarkStopFatal}
			for _, completedState := range []string{"none", "", "done"} {
				usable := append([]store.BenchmarkPoint(nil), points...)
				want := 0
				if completedState != "none" {
					usable = append(usable, store.BenchmarkPoint{Seq: 1, State: completedState, Success: 1, OutputTput: 5})
					want = 1
				}
				verdict, ok := ComputeVerdict(&store.BenchmarkRun{Mode: "grid"}, usable, status)
				if !ok || verdict.Kind != "failed" || verdict.BestPointSeq != want {
					t.Fatalf("invalid point became the best measured point: %+v, want best=%d", verdict, want)
				}
			}
		})
	}
}

func TestApplyBenchmarkStatusPersistsVerdictOnlyWithExplicitStopReason(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, "benchmark_verdict_persistence"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	st.SetBenchmarkVerdictFunc(ComputeVerdict)
	run, err := st.InTenant(store.DefaultTenantID).CreateBenchmarkRun(&store.BenchmarkRun{LoadOrigin: "server", Mode: "grid", Search: `{"concurrency":1}`}, store.BenchmarkConflictStart)
	if err != nil {
		t.Fatal(err)
	}
	point, _ := json.Marshal(store.BenchmarkPoint{Seq: 1, Concurrency: 1, Success: 1, OutputTput: 10})
	if err := st.ApplyBenchmarkStatus(0, proto.BenchmarkStatus{ID: run.ID, State: "running", Point: point}); err != nil {
		t.Fatal(err)
	}
	if err := st.ApplyBenchmarkStatus(0, proto.BenchmarkStatus{ID: run.ID, State: "done", StopReason: proto.BenchmarkStopGridExhausted}); err != nil {
		t.Fatal(err)
	}
	got, _ := st.GetBenchmarkRun(run.ID)
	var verdict store.BenchmarkVerdict
	if err := json.Unmarshal([]byte(got.Verdict), &verdict); err != nil || verdict.Kind != "grid_done" {
		t.Fatalf("verdict=%q parsed=%+v err=%v", got.Verdict, verdict, err)
	}

	legacy, _ := st.InTenant(store.DefaultTenantID).CreateBenchmarkRun(&store.BenchmarkRun{LoadOrigin: "server", Mode: "grid"}, store.BenchmarkConflictStart)
	if err := st.ApplyBenchmarkStatus(0, proto.BenchmarkStatus{ID: legacy.ID, State: "done"}); err != nil {
		t.Fatal(err)
	}
	legacy, _ = st.GetBenchmarkRun(legacy.ID)
	if legacy.Verdict != "" {
		t.Fatalf("legacy status must not be guessed: %s", legacy.Verdict)
	}
}

func TestBenchmarkEvidenceGridVerdictPersistsSharedEligibility(t *testing.T) {
	// Literal stored JSON checks the real long_tail reader, rather than letting
	// a producer and consumer share a misspelled JSON field in test fixtures.
	const complete = `{"Evidence":{"version":1,"plan":{"planned_sessions":4,"planned_requests":52},"outcomes":{"completed_sessions":4},"all":{"attempted":52,"success":52,"ttft":{"count":52},"last_output_latency":{"count":52}}}}`
	const incomplete = `{"Evidence":{"version":1,"plan":{"planned_sessions":4,"planned_requests":52},"outcomes":{"completed_sessions":3,"failed_sessions":1,"skipped":12},"all":{"attempted":40,"success":39,"failed":1,"ttft":{"count":39},"last_output_latency":{"count":39}}}}`
	const noTTFT = `{"Evidence":{"version":1,"plan":{"planned_sessions":1,"planned_requests":1},"outcomes":{"completed_sessions":1},"all":{"attempted":1,"success":1,"ttft":{"count":0},"last_output_latency":{"count":1}}}}`
	tests := []struct {
		name   string
		search string
		points []store.BenchmarkPoint
		best   int
	}{
		{
			name: "session completion floor excludes faster incomplete point", search: `{"concurrency":[2,4],"min_session_completion":0.95}`,
			points: []store.BenchmarkPoint{
				{Seq: 1, Concurrency: 2, State: "done", Success: 52, OutputTput: 18, LongTail: complete},
				{Seq: 2, Concurrency: 4, State: "done", Success: 39, Errors: 1, OutputTput: 30, LongTail: incomplete},
			}, best: 1,
		},
		{
			name: "repeated coordinates retain selected measurement identity", search: `{"concurrency":[1,1],"min_session_completion":0.95}`,
			points: []store.BenchmarkPoint{
				{Seq: 1, Concurrency: 1, State: "done", Success: 39, Errors: 1, OutputTput: 10, LongTail: incomplete},
				{Seq: 2, Concurrency: 1, State: "done", Success: 52, OutputTput: 20, LongTail: complete},
			}, best: 2,
		},
		{
			name: "no recommendation if all completion evidence fails or is unknown", search: `{"concurrency":[2,4],"min_session_completion":0.95}`,
			points: []store.BenchmarkPoint{
				{Seq: 1, Concurrency: 2, State: "done", Success: 39, Errors: 1, OutputTput: 18, LongTail: incomplete},
				{Seq: 2, Concurrency: 4, State: "done", Success: 52, OutputTput: 30},
			}, best: 0,
		},
		{
			name: "explicit no samples cannot satisfy TTFT by zero", search: `{"concurrency":[1],"max_p99_ttft":100}`,
			points: []store.BenchmarkPoint{{Seq: 1, Concurrency: 1, State: "done", Success: 1, OutputTput: 30, LongTail: noTTFT}}, best: 0,
		},
		{
			name: "explicit no samples override nonzero stale timing", search: `{"concurrency":[1],"max_p99_ttft":100}`,
			points: []store.BenchmarkPoint{{Seq: 1, Concurrency: 1, State: "done", Success: 1, OutputTput: 30, P99TTFT: 80, LongTail: noTTFT}}, best: 0,
		},
		{
			name: "old nonzero timing remains usable but old zero is unknown", search: `{"concurrency":[1,2],"max_p99_ttft":100}`,
			points: []store.BenchmarkPoint{
				{Seq: 1, Concurrency: 1, State: "done", Success: 1, OutputTput: 10, P99TTFT: 80},
				{Seq: 2, Concurrency: 2, State: "done", Success: 1, OutputTput: 30},
			}, best: 1,
		},
		{
			name: "failed and canceled points are not recommendations", search: `{"concurrency":[1,2,4],"min_session_completion":0.95}`,
			points: []store.BenchmarkPoint{
				{Seq: 1, Concurrency: 1, State: "done", Success: 52, OutputTput: 10, LongTail: complete},
				{Seq: 2, Concurrency: 2, State: "failed", Success: 52, OutputTput: 20, LongTail: complete},
				{Seq: 3, Concurrency: 4, State: "canceled", Success: 52, OutputTput: 30, LongTail: complete},
			}, best: 1,
		},
	}
	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			st, err := store.Open(memdb.DSN(t, fmt.Sprintf("benchmark_evidence_verdict_%d", i)), bus.New())
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			st.SetBenchmarkVerdictFunc(ComputeVerdict)
			run, err := st.InTenant(store.DefaultTenantID).CreateBenchmarkRun(&store.BenchmarkRun{LoadOrigin: "server", Mode: "grid", Search: tc.search}, store.BenchmarkConflictStart)
			if err != nil {
				t.Fatal(err)
			}
			for _, point := range tc.points {
				wire, err := json.Marshal(proto.BenchmarkPointResult{
					Seq: point.Seq, Concurrency: point.Concurrency, State: point.State,
					Success: point.Success, Errors: point.Errors, OutputTput: point.OutputTput,
					P99TTFT: point.P99TTFT, LongTail: json.RawMessage(point.LongTail),
				})
				if err != nil {
					t.Fatal(err)
				}
				if err := st.ApplyBenchmarkStatus(0, proto.BenchmarkStatus{ID: run.ID, State: "running", Point: wire}); err != nil {
					t.Fatal(err)
				}
			}
			if err := st.ApplyBenchmarkStatus(0, proto.BenchmarkStatus{ID: run.ID, State: "done", StopReason: proto.BenchmarkStopGridExhausted}); err != nil {
				t.Fatal(err)
			}
			got, err := st.GetBenchmarkRun(run.ID)
			if err != nil {
				t.Fatal(err)
			}
			var verdict store.BenchmarkVerdict
			if err := json.Unmarshal([]byte(got.Verdict), &verdict); err != nil {
				t.Fatalf("invalid stored verdict %q: %v", got.Verdict, err)
			}
			if verdict.Kind != "grid_done" || verdict.BestPointSeq != tc.best {
				t.Fatalf("persisted verdict=%s; want best_point_seq=%d", got.Verdict, tc.best)
			}
			if tc.best == 0 {
				var wire map[string]json.RawMessage
				if err := json.Unmarshal([]byte(got.Verdict), &wire); err != nil {
					t.Fatal(err)
				}
				if _, present := wire["best_point_seq"]; present {
					t.Fatalf("no eligible point must omit a recommendation: %s", got.Verdict)
				}
			}
		})
	}
}
