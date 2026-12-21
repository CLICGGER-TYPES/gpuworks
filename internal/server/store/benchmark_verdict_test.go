package store

import (
	"encoding/json"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

func TestApplyBenchmarkStatusPersistsVerdictFromRegisteredFunc(t *testing.T) {
	st, err := Open(memdb.DSN(t, "benchmark_verdict_hook"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	st.SetBenchmarkVerdictFunc(func(run *BenchmarkRun, points []BenchmarkPoint, st proto.BenchmarkStatus) (BenchmarkVerdict, bool) {
		if st.StopReason == "" {
			return BenchmarkVerdict{}, false
		}
		return BenchmarkVerdict{Kind: "grid_done", BestPointSeq: len(points)}, true
	})

	run, err := st.InTenant(DefaultTenantID).CreateBenchmarkRun(&BenchmarkRun{LoadOrigin: "server", Mode: "grid", Search: `{"concurrency":1}`}, BenchmarkConflictStart)
	if err != nil {
		t.Fatal(err)
	}
	point, _ := json.Marshal(BenchmarkPoint{Seq: 1, Concurrency: 1, Success: 1, OutputTput: 10})
	if err := st.ApplyBenchmarkStatus(0, proto.BenchmarkStatus{ID: run.ID, State: "running", Point: point}); err != nil {
		t.Fatal(err)
	}
	if err := st.ApplyBenchmarkStatus(0, proto.BenchmarkStatus{ID: run.ID, State: "done", StopReason: proto.BenchmarkStopGridExhausted}); err != nil {
		t.Fatal(err)
	}
	got, _ := st.GetBenchmarkRun(run.ID)
	var verdict BenchmarkVerdict
	if err := json.Unmarshal([]byte(got.Verdict), &verdict); err != nil || verdict.Kind != "grid_done" || verdict.BestPointSeq != 1 {
		t.Fatalf("verdict=%q parsed=%+v err=%v", got.Verdict, verdict, err)
	}

	legacy, _ := st.InTenant(DefaultTenantID).CreateBenchmarkRun(&BenchmarkRun{LoadOrigin: "server", Mode: "grid"}, BenchmarkConflictStart)
	if err := st.ApplyBenchmarkStatus(0, proto.BenchmarkStatus{ID: legacy.ID, State: "done"}); err != nil {
		t.Fatal(err)
	}
	legacy, _ = st.GetBenchmarkRun(legacy.ID)
	if legacy.Verdict != "" {
		t.Fatalf("legacy status must not persist verdict when func returns false: %s", legacy.Verdict)
	}
}
