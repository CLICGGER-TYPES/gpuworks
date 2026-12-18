package store

import (
	"encoding/json"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

func TestCancelBenchmarkRunClosesProgressSnapshot(t *testing.T) {
	for _, initial := range []string{"queued", "pending", "running"} {
		t.Run(initial, func(t *testing.T) {
			st, err := Open(memdb.DSN(t, "cancel_progress_"+initial), bus.New())
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			run, err := st.InTenant(DefaultTenantID).CreateBenchmarkRun(&BenchmarkRun{LoadOrigin: "server", State: initial}, BenchmarkConflictStart)
			if err != nil {
				t.Fatal(err)
			}
			if initial == "running" {
				err = st.ApplyBenchmarkStatus(0, proto.BenchmarkStatus{ID: run.ID, State: initial, PointIndex: 2, Completed: 3,
					Warmup: json.RawMessage(`[{"error":"warmup evidence"}]`),
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			if err := st.InTenant(DefaultTenantID).CancelBenchmarkRun(run.ID, "operator canceled"); err != nil {
				t.Fatal(err)
			}
			got, err := st.GetBenchmarkRun(run.ID)
			if err != nil {
				t.Fatal(err)
			}
			var progress proto.BenchmarkStatus
			if err := json.Unmarshal([]byte(got.Progress), &progress); err != nil {
				t.Fatalf("cancellation progress = %q: %v", got.Progress, err)
			}
			if got.State != "canceled" || progress.State != "canceled" || progress.ID != run.ID || progress.StopReason != proto.BenchmarkStopCanceled || progress.Message != got.Error || got.EndedAt == nil {
				t.Fatalf("inconsistent cancellation: run=%+v progress=%+v", got, progress)
			}
			if initial == "running" && (progress.PointIndex != 2 || progress.Completed != 3 || string(progress.Warmup) != `[{"error":"warmup evidence"}]`) {
				t.Fatalf("cancellation lost evidence: %+v", progress)
			}
			if err := st.InTenant(DefaultTenantID).CancelBenchmarkRun(run.ID, "repeated cancel"); err != nil {
				t.Fatal(err)
			}
			repeated, _ := st.GetBenchmarkRun(run.ID)
			if repeated.Progress != got.Progress || !repeated.EndedAt.Equal(*got.EndedAt) {
				t.Fatal("repeated cancellation changed terminal evidence")
			}
		})
	}
}

func TestCancelBenchmarkRunRetainsLatestConcurrentProgress(t *testing.T) {
	st, err := Open(memdb.DSN(t, "cancel_latest_progress"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	run, err := st.InTenant(DefaultTenantID).CreateBenchmarkRun(&BenchmarkRun{LoadOrigin: "server", State: "running"}, BenchmarkConflictStart)
	if err != nil {
		t.Fatal(err)
	}
	read, release := pauseBenchmarkRunRead(t, st)
	done := make(chan error, 1)
	go func() { done <- st.InTenant(DefaultTenantID).CancelBenchmarkRun(run.ID, "operator canceled") }()
	waitBenchmarkRunRead(t, read)
	if err := st.ApplyBenchmarkStatus(0, proto.BenchmarkStatus{ID: run.ID, State: "running", PointIndex: 2, Completed: 9}); err != nil {
		release()
		t.Fatal(err)
	}
	release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	got, err := st.GetBenchmarkRun(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	var progress proto.BenchmarkStatus
	if err := json.Unmarshal([]byte(got.Progress), &progress); err != nil {
		t.Fatal(err)
	}
	if progress.State != "canceled" || progress.StopReason != proto.BenchmarkStopCanceled || progress.Completed != 9 || progress.PointIndex != 2 {
		t.Fatalf("cancellation lost concurrent progress: %+v", progress)
	}
}

func TestQueuedFailureWinsStaleCancellation(t *testing.T) {
	st, err := Open(memdb.DSN(t, "queued_failure_cancel"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	run, err := st.InTenant(DefaultTenantID).CreateBenchmarkRun(&BenchmarkRun{LoadOrigin: "server", State: "queued"}, BenchmarkConflictStart)
	if err != nil {
		t.Fatal(err)
	}
	read, release := pauseBenchmarkRunRead(t, st)
	done := make(chan error, 1)
	go func() { done <- st.InTenant(DefaultTenantID).CancelBenchmarkRun(run.ID, "late user cancel") }()
	waitBenchmarkRunRead(t, read)
	_, err = st.AdmitBenchmarkRuns(BenchmarkAdmissionRound{
		Now: time.Now().UTC(), MaxWait: time.Hour,
		Gone: []BenchmarkTargetGone{{RunID: run.ID, What: "deployment", ID: "7"}},
	})
	if err != nil {
		release()
		t.Fatal(err)
	}
	before, err := st.GetBenchmarkRun(run.ID)
	if err != nil {
		release()
		t.Fatal(err)
	}
	release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	after, err := st.GetBenchmarkRun(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	var progress proto.BenchmarkStatus
	if err := json.Unmarshal([]byte(after.Progress), &progress); err != nil {
		t.Fatal(err)
	}
	if progress.StopReason != proto.BenchmarkStopFatal || after.State != "failed" || progress.Code != BenchmarkErrorTargetGone || progress.Params["id"] != "7" ||
		after.Progress != before.Progress || after.Error != before.Error || after.Verdict != before.Verdict ||
		after.EndedAt == nil || !after.EndedAt.Equal(*before.EndedAt) {
		t.Fatalf("late cancellation replaced queued failure: before=%+v after=%+v", before, after)
	}
}
