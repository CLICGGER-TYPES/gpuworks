package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/benchqueue"
	"gpuworks.ai/gpuworks/internal/server/bus"
)

func createRun(t *testing.T, s *Store, run BenchmarkRun, policy BenchmarkConflictPolicy) *BenchmarkRun {
	t.Helper()
	created, err := s.InTenant(DefaultTenantID).CreateBenchmarkRun(&run, policy)
	if err != nil {
		t.Fatal(err)
	}
	return created
}

func runWarnings(t *testing.T, s *Store, id uint) []string {
	t.Helper()
	run, err := s.GetBenchmarkRun(id)
	if err != nil {
		t.Fatal(err)
	}
	var warnings []string
	if run.Warnings != "" {
		if err := json.Unmarshal([]byte(run.Warnings), &warnings); err != nil {
			t.Fatal(err)
		}
	}
	return warnings
}

func TestCreateBenchmarkRunAdmitsQueuesOrRefuses(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	first := createRun(t, s, BenchmarkRun{Name: "first", LoadOrigin: "server"}, BenchmarkConflictRefuse)
	if first.State != "pending" || first.AdmittedAt == nil || !first.AdmittedAt.Equal(first.CreatedAt) {
		t.Fatalf("free run: state %q admitted %v created %v, want pending admitted at creation", first.State, first.AdmittedAt, first.CreatedAt)
	}

	_, err := s.InTenant(DefaultTenantID).CreateBenchmarkRun(&BenchmarkRun{Name: "refused", LoadOrigin: "server"}, BenchmarkConflictRefuse)
	var conflict *BenchmarkConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("refuse: err %v, want a conflict", err)
	}
	want := benchqueue.Standing{Position: 1, Blockers: []benchqueue.Blocker{{RunID: first.ID, RunName: "first", Kind: benchqueue.KindLoadOrigin}}}
	if !reflect.DeepEqual(conflict.Standing, want) {
		t.Fatalf("refusal %+v, want %+v", conflict.Standing, want)
	}
	if runs, _, _ := s.InTenant(DefaultTenantID).BenchmarkRunPage(BenchmarkRunFilter{}, 0, 200); len(runs) != 1 {
		t.Fatalf("a refused create stored a run: %d runs", len(runs))
	}

	queued := createRun(t, s, BenchmarkRun{Name: "queued", LoadOrigin: "server"}, BenchmarkConflictQueue)
	if queued.State != "queued" || queued.AdmittedAt != nil {
		t.Fatalf("queue: state %q admitted %v", queued.State, queued.AdmittedAt)
	}
	// A refusal behind a queued run reports the place it would take.
	_, err = s.InTenant(DefaultTenantID).CreateBenchmarkRun(&BenchmarkRun{Name: "third", LoadOrigin: "server"}, BenchmarkConflictRefuse)
	if !errors.As(err, &conflict) || conflict.Standing.Position != 2 {
		t.Fatalf("refusal behind a queued run: %v", err)
	}

	started := createRun(t, s, BenchmarkRun{Name: "started", LoadOrigin: "server"}, BenchmarkConflictStart)
	if started.State != "pending" || started.AdmittedAt == nil {
		t.Fatalf("start: state %q admitted %v", started.State, started.AdmittedAt)
	}
	if got := runWarnings(t, s, started.ID); !reflect.DeepEqual(got, []string{proto.BenchmarkWarningConflictOverridden}) {
		t.Fatalf("start warnings %v", got)
	}
	// Start without a conflict is a plain admission: nothing overridden.
	free := createRun(t, s, BenchmarkRun{Name: "free", LoadOrigin: "node-b"}, BenchmarkConflictStart)
	if got := runWarnings(t, s, free.ID); free.State != "pending" || len(got) != 0 {
		t.Fatalf("free start: state %q warnings %v", free.State, got)
	}

	if _, err := s.InTenant(DefaultTenantID).CreateBenchmarkRun(&BenchmarkRun{Name: "bad", LoadOrigin: "node-c"}, "later"); err == nil {
		t.Fatal("an unknown policy was accepted")
	}
}

// Two creates arriving together cannot both find the origin free: the read
// and the insert share one write transaction.
func TestConcurrentCreatesAdmitOneRunPerOrigin(t *testing.T) {
	s, err := Open(t.TempDir()+"/gpuworks.db", bus.New())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	checkConcurrentCreatesAdmitOne(t, s)
}

func checkConcurrentCreatesAdmitOne(t *testing.T, s *Store) {
	t.Helper()
	const n = 12
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := s.InTenant(DefaultTenantID).CreateBenchmarkRun(&BenchmarkRun{Name: fmt.Sprintf("race-%d", i), LoadOrigin: "server"}, BenchmarkConflictQueue)
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	runs, _, err := s.InTenant(DefaultTenantID).BenchmarkRunPage(BenchmarkRunFilter{}, 0, 200)
	if err != nil {
		t.Fatal(err)
	}
	states := map[string]int{}
	for _, run := range runs {
		states[run.State]++
	}
	if states["pending"] != 1 || states["queued"] != n-1 {
		t.Fatalf("states %v, want one pending and the rest queued", states)
	}
}

func TestQueuedRunsCancelAndStayUndeletable(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	createRun(t, s, BenchmarkRun{Name: "holder", LoadOrigin: "server"}, BenchmarkConflictQueue)
	queued := createRun(t, s, BenchmarkRun{Name: "queued", LoadOrigin: "server"}, BenchmarkConflictQueue)
	if err := s.InTenant(DefaultTenantID).DeleteBenchmarkRun(queued.ID); !errors.Is(err, ErrBenchmarkActive) {
		t.Fatalf("delete queued: %v, want ErrBenchmarkActive", err)
	}
	// A status naming a queued run is stale: no executor has seen it.
	if err := s.ApplyBenchmarkStatus(0, proto.BenchmarkStatus{ID: queued.ID, State: "running"}); err != nil {
		t.Fatal(err)
	}
	if run, _ := s.GetBenchmarkRun(queued.ID); run.State != "queued" || run.StartedAt != nil {
		t.Fatalf("a report moved the queued run: %q", run.State)
	}
	if n, err := s.CountQueuedBenchmarkRuns(); err != nil || n != 1 {
		t.Fatalf("queued count %d err %v", n, err)
	}
	if n, err := s.InTenant(DefaultTenantID).CountActiveBenchmarkRuns(); err != nil || n != 1 {
		t.Fatalf("active count %d err %v, want only the pending run", n, err)
	}
	if err := s.InTenant(DefaultTenantID).CancelBenchmarkRun(queued.ID, "canceled by user"); err != nil {
		t.Fatal(err)
	}
	if run, _ := s.GetBenchmarkRun(queued.ID); run.State != "canceled" || run.EndedAt == nil {
		t.Fatalf("cancel queued: %q", run.State)
	}
	if err := s.InTenant(DefaultTenantID).DeleteBenchmarkRun(queued.ID); err != nil {
		t.Fatalf("delete canceled: %v", err)
	}
}

func TestBenchmarkTransitionsFromQueued(t *testing.T) {
	for to, want := range map[string]bool{"pending": true, "failed": true, "canceled": true, "running": false, "done": false, "queued": false, "": false} {
		if got := validBenchmarkTransition("queued", to); got != want {
			t.Errorf("queued -> %q = %v, want %v", to, got, want)
		}
	}
	for _, from := range []string{"pending", "running", "done"} {
		if validBenchmarkTransition(from, "queued") {
			t.Errorf("%s -> queued allowed", from)
		}
	}
}

func TestAdmissionRoundExpiresFailsAndAdmits(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	holder := createRun(t, s, BenchmarkRun{Name: "holder", LoadOrigin: "node-a"}, BenchmarkConflictQueue)
	old := createRun(t, s, BenchmarkRun{Name: "old", LoadOrigin: "node-a"}, BenchmarkConflictQueue)
	behind := createRun(t, s, BenchmarkRun{Name: "behind", LoadOrigin: "node-a"}, BenchmarkConflictQueue)
	gone := createRun(t, s, BenchmarkRun{Name: "gone", LoadOrigin: "node-b"}, BenchmarkConflictQueue)
	free := createRun(t, s, BenchmarkRun{Name: "free", LoadOrigin: "node-c", TargetSnapshot: `{"at":"create"}`}, BenchmarkConflictQueue)
	if free.State != "pending" || gone.State != "pending" {
		t.Fatalf("free runs were admitted at create: %q %q", free.State, gone.State)
	}
	// Put gone and free back in the queue, as if their origins had been busy.
	if err := s.db.Model(&BenchmarkRun{}).Where("id IN ?", []uint{gone.ID, free.ID}).Updates(map[string]any{"state": "queued", "admitted_at": nil}).Error; err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Add(time.Hour)
	if err := s.db.Model(&BenchmarkRun{}).Where("id = ?", old.ID).Update("created_at", now.Add(-2*time.Hour)).Error; err != nil {
		t.Fatal(err)
	}

	out, err := s.AdmitBenchmarkRuns(BenchmarkAdmissionRound{
		Now: now, MaxWait: 90 * time.Minute,
		Gone: []BenchmarkTargetGone{{RunID: gone.ID, What: "deployment", ID: "7"}},
		// behind is offered although holder still runs: the rule, re-applied
		// in the transaction, keeps it queued.
		Admit: []BenchmarkAdmission{
			{RunID: free.ID, TargetSnapshot: `{"at":"admission"}`, Warnings: []string{proto.BenchmarkWarningTargetChangedWhileQueued}},
			{RunID: behind.ID, TargetSnapshot: `{"never":"written"}`},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Admitted) != 1 || out.Admitted[0].ID != free.ID || out.Admitted[0].LoadOrigin != "node-c" ||
		!reflect.DeepEqual(out.Expired, []uint{old.ID}) || !reflect.DeepEqual(out.Failed, []uint{gone.ID}) {
		t.Fatalf("outcome %+v", out)
	}

	expired, _ := s.GetBenchmarkRun(old.ID)
	var progress proto.BenchmarkStatus
	_ = json.Unmarshal([]byte(expired.Progress), &progress)
	if expired.State != "canceled" || progress.StopReason != proto.BenchmarkStopCanceled || progress.Code != BenchmarkErrorQueueExpired || progress.Params["waited_s"] != float64(7200) || expired.AdmittedAt != nil {
		t.Fatalf("expired: %q %+v admitted %v", expired.State, progress, expired.AdmittedAt)
	}
	failed, _ := s.GetBenchmarkRun(gone.ID)
	progress = proto.BenchmarkStatus{}
	_ = json.Unmarshal([]byte(failed.Progress), &progress)
	if failed.State != "failed" || progress.StopReason != proto.BenchmarkStopFatal || progress.Code != BenchmarkErrorTargetGone || progress.Params["what"] != "deployment" || progress.Params["id"] != "7" {
		t.Fatalf("gone: %q %+v", failed.State, progress)
	}
	admitted, _ := s.GetBenchmarkRun(free.ID)
	if admitted.State != "pending" || admitted.AdmittedAt == nil || !admitted.AdmittedAt.Equal(now) || admitted.TargetSnapshot != `{"at":"admission"}` {
		t.Fatalf("admitted: %q at %v snapshot %s", admitted.State, admitted.AdmittedAt, admitted.TargetSnapshot)
	}
	if got := runWarnings(t, s, free.ID); !reflect.DeepEqual(got, []string{proto.BenchmarkWarningTargetChangedWhileQueued}) {
		t.Fatalf("admitted warnings %v", got)
	}
	kept, _ := s.GetBenchmarkRun(behind.ID)
	if kept.State != "queued" || kept.TargetSnapshot != "" {
		t.Fatalf("held back: %q snapshot %q", kept.State, kept.TargetSnapshot)
	}
	if h, _ := s.GetBenchmarkRun(holder.ID); h.State != "pending" {
		t.Fatalf("holder moved: %q", h.State)
	}
}

// Two loops writing one database, as in an overlap between leader terms,
// admit a run once: the second finds it no longer queued.
func TestTwoAdmissionRoundsAdmitARunOnce(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	run := createRun(t, s, BenchmarkRun{Name: "q", LoadOrigin: "node-a"}, BenchmarkConflictQueue)
	if err := s.db.Model(&BenchmarkRun{}).Where("id = ?", run.ID).Updates(map[string]any{"state": "queued", "admitted_at": nil}).Error; err != nil {
		t.Fatal(err)
	}
	round := BenchmarkAdmissionRound{Now: time.Now().UTC(), MaxWait: time.Hour, Admit: []BenchmarkAdmission{{RunID: run.ID, TargetSnapshot: "{}"}}}
	first, err := s.AdmitBenchmarkRuns(round)
	if err != nil || len(first.Admitted) != 1 {
		t.Fatalf("first round %+v err %v", first, err)
	}
	second, err := s.AdmitBenchmarkRuns(round)
	if err != nil || len(second.Admitted) != 0 {
		t.Fatalf("second round %+v err %v", second, err)
	}
}

func TestBenchmarkQueuePolicySetting(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	if got := s.BenchmarkQueuePolicy(); got.MaxWait() != 24*time.Hour {
		t.Fatalf("default %+v", got)
	}
	for _, refused := range []int64{59, 7*24*3600 + 1} {
		if err := s.SetBenchmarkQueuePolicy(BenchmarkQueuePolicy{MaxWaitSeconds: refused}); !IsInvalidSetting(err) {
			t.Fatalf("%d accepted: %v", refused, err)
		}
	}
	if err := s.SetBenchmarkQueuePolicy(BenchmarkQueuePolicy{MaxWaitSeconds: 600}); err != nil {
		t.Fatal(err)
	}
	if got := s.BenchmarkQueuePolicy(); got.MaxWait() != 10*time.Minute {
		t.Fatalf("stored %+v", got)
	}
	if raw := s.GetSetting(SettingBenchmarkQueue); raw != `{"max_wait_s":600}` {
		t.Fatalf("raw %s", raw)
	}
}
