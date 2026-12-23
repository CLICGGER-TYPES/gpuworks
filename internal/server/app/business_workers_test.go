package app

import (
	"context"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/batch"
	"gpuworks.ai/gpuworks/internal/server/leaderterm"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestCatalogWorkerOnlyOnStandalone(t *testing.T) {
	a, _ := newTestApp(t, "gpuworks-test-password-2026")
	hasWorker := func() bool {
		t.Helper()
		plan, err := a.businessWorkerPlan()
		if err != nil {
			t.Fatal(err)
		}
		return slices.Contains(workerNames(plan.EveryMember()), "marketplace_catalog") ||
			slices.Contains(workerNames(plan.LeaderOnly()), "marketplace_catalog")
	}
	if !hasWorker() {
		t.Fatal("standalone controller cannot react to repository settings changes")
	}
	a.syncMarketplace = nil
	if hasWorker() {
		t.Fatal("registered worker without a repository")
	}
	a.syncMarketplace = func(ctx context.Context) { <-ctx.Done() }
	if !hasWorker() {
		t.Fatal("configured standalone server has no catalog worker")
	}
	original := a.ha
	defer func() { a.ha = original }()
	a.ha = &recordingRuntime{member: true}
	if hasWorker() {
		t.Fatal("a replicated member must not write local catalog state")
	}
}

func workerNames(ws []leaderterm.Worker) []string {
	out := make([]string, 0, len(ws))
	for _, w := range ws {
		out = append(out, w.Name)
	}
	return out
}

// The placement of every background loop of a standalone server (ADR 0109
// decision 2, the worker placement amendment). A loop whose action changes
// the replicated store or the world outside the server runs only on the
// leader; one that keeps this member's own data runs on every member.
func TestBusinessWorkerPlacements(t *testing.T) {
	a, _ := newTestApp(t, "gpuworks-test-password-2026")
	plan, err := a.businessWorkerPlan()
	if err != nil {
		t.Fatal(err)
	}
	leader := []string{"controller", "stale_nodes", "event_retention", "cluster_nodes", "server_dial_redial", "ssh_recovery",
		"pd_verifier", "automation", "database_steps", "health_checks", "card_health", "usage_report", "notices", "debug_session", "batches", "benchmarks", "cluster_admission_release", "usage_rollup", "metering", "usage_backfill",
		"extension_plugins", "extension_scheduling_holds"}
	every := []string{"node_queues", "tenant_states", "node_forgetting", "marketplace_catalog",
		"ops_statistics", "usage_flush", "self_logs", "obs_replication", "replicated_settings_follow", "extension_node_work", "count_limits"}
	if got := workerNames(plan.LeaderOnly()); !slices.Equal(got, leader) {
		t.Errorf("leader-only workers = %v\nwant %v", got, leader)
	}
	if got := workerNames(plan.EveryMember()); !slices.Equal(got, every) {
		t.Errorf("every-member workers = %v\nwant %v", got, every)
	}
	for _, w := range plan.EveryMember() {
		if strings.TrimSpace(w.Reason) == "" {
			t.Errorf("%s runs on every member without a reason", w.Name)
		}
	}
}

// startBusinessWorkers starts a loop only from the plan: its every-member
// workers, one leader term runner for the rest, and the three ingest loops
// that keep their own stop order. Any other go statement or tracked start
// in it is a loop without a placement.
func TestBusinessWorkersStartOnlyFromThePlan(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "business_workers.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var fn *ast.FuncDecl
	for _, d := range file.Decls {
		if f, ok := d.(*ast.FuncDecl); ok && f.Name.Name == "startBusinessWorkers" {
			fn = f
		}
	}
	if fn == nil {
		t.Fatal("startBusinessWorkers not found")
	}
	text := func(n ast.Node) string {
		var b strings.Builder
		if err := printer.Fprint(&b, fset, n); err != nil {
			t.Fatal(err)
		}
		return strings.Join(strings.Fields(b.String()), " ")
	}
	allowedStarts := map[string]bool{
		"w.bg.start(func() { worker.Run(ctx) })":               true,
		"w.bg.start(func() { a.runLeaderTerm(ctx, leaders) })": true,
	}
	ordered := []string{"a.obs.RunLogs(logsCtx)", "a.obs.RunMetrics(metricsCtx)", "a.proxyAcct.Run(acctCtx)"}
	var starts, goes []string
	ranged := false
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.RangeStmt:
			if text(n.X) == "plan.EveryMember()" {
				ranged = true
			}
		case *ast.GoStmt:
			goes = append(goes, text(n.Call))
		case *ast.CallExpr:
			if sel, ok := n.Fun.(*ast.SelectorExpr); ok && (sel.Sel.Name == "start" || sel.Sel.Name == "goBG") {
				starts = append(starts, text(n))
			}
			if id, ok := n.Fun.(*ast.Ident); ok && id.Name == "goBG" {
				starts = append(starts, text(n))
			}
		}
		return true
	})
	if !ranged {
		t.Error("startBusinessWorkers does not range over plan.EveryMember()")
	}
	for _, s := range starts {
		if !allowedStarts[s] {
			t.Errorf("startBusinessWorkers starts a loop outside the plan: %s; register it in businessWorkerPlan with a placement", s)
		}
	}
	if len(starts) != len(allowedStarts) {
		t.Errorf("tracked starts = %v", starts)
	}
	if len(goes) != len(ordered) {
		t.Errorf("go statements = %v; only the ingest loops with their own stop order may start themselves", goes)
	}
	for _, g := range goes {
		if !slices.ContainsFunc(ordered, func(call string) bool { return strings.Contains(g, call) }) {
			t.Errorf("startBusinessWorkers starts a loop outside the plan: go %s; register it in businessWorkerPlan with a placement", g)
		}
	}
}

// termWatch records which leader-only workers of an App are running, from
// its termTrace.
type termWatch struct {
	mu      sync.Mutex
	running map[string]bool
	started map[string]int
	changed chan struct{}
}

func watchTerms(a *App) *termWatch {
	w := &termWatch{running: map[string]bool{}, started: map[string]int{}, changed: make(chan struct{}, 1)}
	a.termTrace = func(name string, running bool) {
		w.mu.Lock()
		w.running[name] = running
		if running {
			w.started[name]++
		}
		w.mu.Unlock()
		select {
		case w.changed <- struct{}{}:
		default:
		}
	}
	return w
}

func (w *termWatch) snapshot() (running []string, started map[string]int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for name, on := range w.running {
		if on {
			running = append(running, name)
		}
	}
	slices.Sort(running)
	started = map[string]int{}
	for k, v := range w.started {
		started[k] = v
	}
	return running, started
}

// A follower's business generation does not execute the batches in
// progress. Their input files are on the disk of the member that accepted
// the upload; a follower that ran their executors could not read them and
// wrote the batches failed into the replicated store, in a steady state with
// no failure at all. Whether the batch service started at all is read from
// what its start does before Run serves (it removes a stale upload), so the
// test does not race an executor.
func TestAFollowerGenerationDoesNotExecuteRunningBatches(t *testing.T) {
	ha := &followerRuntime{recordingRuntime: &recordingRuntime{}, waited: make(chan struct{})}
	a := newMemberApp(t, ha)
	watch := watchTerms(a)
	now := time.Now().UTC()
	if err := a.store.InTenant(store.DefaultTenantID).CreateBatchFile(&store.BatchFile{ID: "file-elsewhere", UserID: 1, Purpose: store.BatchFilePurposeInput, Filename: "in.jsonl", Bytes: 10, Lines: 1, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := a.store.InTenant(store.DefaultTenantID).CreateBatch(&store.Batch{ID: "batch_running", UserID: 1, Endpoint: batch.EndpointChat, InputFileID: "file-elsewhere",
		CompletionWindow: "24h", Status: store.BatchInProgress, Total: 1, ExpiresAt: now.Add(24 * time.Hour), InProgressAt: &now}, nil); err != nil {
		t.Fatal(err)
	}
	files := filepath.Join(a.cfg.DataDir, "batch-files")
	stale := filepath.Join(files, "upload-stale")
	if err := os.MkdirAll(files, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stale, []byte("x"), 0o640); err != nil {
		t.Fatal(err)
	}
	old := now.Add(-48 * time.Hour)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}
	addr, cancel, done := runUntilBound(t, a)
	select {
	case <-ha.waited:
	case <-time.After(5 * time.Second):
		t.Fatal("the member runtime was not asked to run the leader's term")
	}
	// Serving begins once every worker of the generation has been started.
	if code, _ := getStatus(t, "http://"+addr+"/healthz"); code != http.StatusOK {
		t.Fatalf("healthz = %d", code)
	}
	if _, err := os.Stat(stale); err != nil {
		t.Fatalf("a follower started the batch service: its start removed a stale upload (%v)", err)
	}
	cancel()
	if err := waitRun(t, done); err != nil {
		t.Fatal(err)
	}
	// Run has returned: every loop it started, executors included, is done.
	if _, started := watch.snapshot(); len(started) != 0 {
		t.Fatalf("a follower started leader-only workers: %v", started)
	}
	row, err := a.store.InTenant(store.DefaultTenantID).GetBatch("batch_running")
	if err != nil {
		t.Fatal(err)
	}
	if row.Status != store.BatchInProgress || row.ErrorCode != "" || row.FailedAt != nil {
		t.Fatalf("a follower changed the running batch: status=%s code=%q", row.Status, row.ErrorCode)
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
}
