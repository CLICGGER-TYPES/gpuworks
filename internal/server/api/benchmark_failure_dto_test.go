package api

import (
	"encoding/json"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
	"gpuworks.ai/gpuworks/pkg/bench/dataset"
)

// A failed run's code reaches the API as "failure": the code the last status
// report carried (persisted in Progress) or the server-restart code, and so
// does the code of a queued run the queue ended; an uncoded, unfinished or
// user-canceled run has none.
func TestBenchmarkDTOFailureWire(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, "benchmark_failure_dto"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	handlers := &apiHandlers{d: Deps{Store: st}}
	failed := proto.BenchmarkStatus{State: "failed", Message: "load the built-in multiturn dataset: EOF", Code: dataset.LoadErrorCode, Params: map[string]any{"dataset": "multiturn"}}
	progress, _ := json.Marshal(failed)
	uncoded, _ := json.Marshal(proto.BenchmarkStatus{State: "failed", Message: "all 3 warmup requests failed"})
	// What the queue writes when it ends a run it never admitted.
	expired, _ := json.Marshal(proto.BenchmarkStatus{State: "canceled", Code: store.BenchmarkErrorQueueExpired, Params: map[string]any{"waited_s": 86400}})
	gone, _ := json.Marshal(proto.BenchmarkStatus{State: "failed", Code: store.BenchmarkErrorTargetGone, Params: map[string]any{"what": "deployment", "id": "7"}})
	lapsed, _ := json.Marshal(proto.BenchmarkStatus{State: "failed", Code: store.BenchmarkErrorCredentialExpired, Params: map[string]any{"reason": "account_locked"}})
	// Through the store, as a server-origin run's terminal report lands.
	run, err := st.InTenant(store.DefaultTenantID).CreateBenchmarkRun(&store.BenchmarkRun{Name: "dataset failure", TargetKind: "external", LoadOrigin: "server", State: "running"}, store.BenchmarkConflictStart)
	if err != nil {
		t.Fatal(err)
	}
	reported := failed
	reported.ID = run.ID
	if err := st.ApplyBenchmarkStatus(0, reported); err != nil {
		t.Fatal(err)
	}
	persisted, err := st.GetBenchmarkRun(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	persistedDTO, err := handlers.benchmarkDTOContext(t.Context(), persisted, false, store.BenchmarkQueueView{})
	if err != nil {
		t.Fatal(err)
	}
	if got := persistedDTO.Failure; got == nil || got.Code != dataset.LoadErrorCode || got.Params["dataset"] != "multiturn" || got.Message != failed.Message {
		t.Fatalf("persisted failure = %+v", got)
	}
	for _, tc := range []struct {
		name string
		run  store.BenchmarkRun
		want string
	}{
		{"coded", store.BenchmarkRun{State: "failed", Progress: string(progress), Error: failed.Message},
			`{"code":"BENCHMARK_DATASET_LOAD_FAILED","params":{"dataset":"multiturn"},"message":"load the built-in multiturn dataset: EOF"}`},
		{"server restarted", store.BenchmarkRun{State: "failed", Error: store.BenchmarkErrorServerRestarted},
			`{"code":"BENCHMARK_SERVER_RESTARTED","message":"The server executing the evaluation stopped (a restart or a leader change); completed points were retained."}`},
		{"queue expired", store.BenchmarkRun{State: "canceled", Progress: string(expired), Error: store.BenchmarkErrorQueueExpired},
			`{"code":"BENCHMARK_QUEUE_EXPIRED","params":{"waited_s":86400},"message":"The evaluation waited 86400 s in the queue without being admitted, the longest a run may wait, and was canceled."}`},
		{"target gone", store.BenchmarkRun{State: "failed", Progress: string(gone), Error: store.BenchmarkErrorTargetGone},
			`{"code":"BENCHMARK_TARGET_GONE","params":{"id":"7","what":"deployment"},"message":"The evaluation's deployment 7 was deleted while the evaluation was queued."}`},
		{"credential expired", store.BenchmarkRun{State: "failed", Progress: string(lapsed), Error: store.BenchmarkErrorCredentialExpired},
			`{"code":"BENCHMARK_CREDENTIAL_EXPIRED","params":{"reason":"account_locked"},"message":"The account that created the evaluation was locked while it was queued. Ask an administrator to unlock it, then run it again."}`},
		// A user cancel leaves the last report in Progress; it is no ending code.
		{"canceled by user", store.BenchmarkRun{State: "canceled", Progress: string(progress), Error: "canceled by user"}, ``},
		{"uncoded", store.BenchmarkRun{State: "failed", Progress: string(uncoded), Error: "all 3 warmup requests failed"}, ``},
		{"done", store.BenchmarkRun{State: "done", Progress: string(progress)}, ``},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := tc.run
			dtoVal, err := handlers.benchmarkDTOContext(t.Context(), &run, false, store.BenchmarkQueueView{})
			if err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(dtoVal)
			if err != nil {
				t.Fatal(err)
			}
			var body map[string]json.RawMessage
			if err := json.Unmarshal(raw, &body); err != nil {
				t.Fatal(err)
			}
			if got := string(body["failure"]); got != tc.want {
				t.Fatalf("failure = %s\nwant %s", got, tc.want)
			}
		})
	}
}
