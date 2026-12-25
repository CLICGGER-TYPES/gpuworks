package app

import (
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// handoverCells are the rows of the three-member handover matrix
// (TestEveryControllerHandsOverOnEveryWayLeadershipEnds in
// internal/server/cli, hamatrix tag) whose work a leader-only worker carries
// across a leadership change, or a gap: no row drives its work in flight
// through an event yet, and why.
type handoverCells struct {
	rows []string
	gap  string
}

func handoverRows(rows ...string) handoverCells { return handoverCells{rows: rows} }

// handoverGap is a leader-only worker no row of the matrix exercises yet.
// The count of these is the budget leader_workers_without_handover_cell
// (scripts/arch-constraints.md): it only goes down, so a new leader-only
// worker comes with its row, or with a recorded loosening.
func handoverGap(why string) handoverCells { return handoverCells{gap: why} }

// leaderHandoverCells has one entry per leader-only worker of a community
// server's plan (businessWorkerPlan), extension services included, and per
// leader-only worker package app registers only on a cluster member or with
// a module that holds nodes (leaderRegistrations).
var leaderHandoverCells = map[string]handoverCells{
	// Placement kept and fresh, a scale-up across the event, a sleep in
	// flight, and the standing PD and multi-node deployments.
	"controller": handoverRows("C1", "C2", "C3 in flight", "C4", "C5"),
	// A scheduled order claimed and carried out across the event.
	"automation": handoverRows("C3 schedule"),
	// The new leader's first round of checks.
	"health_checks": handoverRows("C11"),
	// A server-origin evaluation running at the event.
	"benchmarks":                 handoverRows("K1"),
	"cluster_admission_release":  handoverRows("A1"),
	"debug_session":              handoverRows("T1"),
	"metering":                   handoverRows("M1"),
	"stale_nodes":                handoverGap("no row lets a node go stale across an event"),
	"event_retention":            handoverGap("no row has events past the retention cutoff"),
	"cluster_nodes":              handoverGap("the matrix runs no Kubernetes or Slurm entry"),
	"server_dial_redial":         handoverGap("the matrix's agents dial the entry; none listens for server_dial"),
	"ssh_recovery":               handoverGap("the matrix drives no SSH; TestAnOfflineNodeIsRecoveredByOneMember (dqlite) covers the claim, not a round cut by an event"),
	"pd_verifier":                handoverGap("C4 runs a PD deployment but checks no KV handoff verification"),
	"card_health":                handoverGap("no row raises a card failure across an event"),
	"usage_report":               handoverGap("O5 checks the trace export only; the daily delivery is not driven"),
	"notices":                    handoverGap("the matrix publishes no distribution channel"),
	"batches":                    handoverGap("no row runs a batch across an event"),
	"usage_rollup":               handoverGap("no row has a finished day to roll up during the run"),
	"usage_backfill":             handoverGap("no row has a request log to fill from"),
	"extension_plugins":          handoverGap("the matrix installs no plugin, so no row pushes state across an event; the read-back is TestATermReadsBackWhatAnEarlierLeaderCommitted (pushstate) and TestATermReadsPushedStateBeforeItStartsAPlugin (pluginbridge), the fence TestASupersededTermCommitsNothingAndSaysSo"),
	"extension_scheduling_holds": handoverGap("the matrix runs no module that holds nodes"),
	"database_steps":             handoverGap("each database step has its own record of being done and embedded catalog replay is idempotent until seeded_build is recorded; TestALeaderTermRunsTheDatabaseStepsAGenerationSkips and TestEmbeddedCatalogReplayHandoverRetriesCleanlyOnNewLeader cover the term runs"),
	"replicated_settings_seed":   handoverGap("the matrix's cluster has every settings row from its first term, so no row cuts a seed with rows still missing"),
}

// matrixRows reads the row names the handover matrix defines from its source
// (the files carry the hamatrix tag, which this test does not build): each
// `row: "..."` field and each `[]probe{{"...", ...}}` element.
func matrixRows(t *testing.T) []string {
	t.Helper()
	dir := filepath.Join("..", "cli")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	seen := map[string]bool{}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, "_dqlite_test.go") || !strings.Contains(name, "handover") || strings.Contains(name, "_rules_") {
			continue
		}
		file, err := parser.ParseFile(fset, filepath.Join(dir, name), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		lit := func(e ast.Expr) {
			if b, ok := e.(*ast.BasicLit); ok && b.Kind == token.STRING {
				if v, err := strconv.Unquote(b.Value); err == nil {
					seen[v] = true
				}
			}
		}
		ast.Inspect(file, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.KeyValueExpr:
				if k, ok := n.Key.(*ast.Ident); ok && k.Name == "row" {
					lit(n.Value)
				}
			case *ast.CompositeLit:
				if arr, ok := n.Type.(*ast.ArrayType); ok {
					if elt, ok := arr.Elt.(*ast.Ident); ok && elt.Name == "probe" {
						for _, el := range n.Elts {
							if c, ok := el.(*ast.CompositeLit); ok && len(c.Elts) > 0 {
								lit(c.Elts[0])
							}
						}
					}
				}
			}
			return true
		})
	}
	return slices.Sorted(maps.Keys(seen))
}

// Every leader-only worker says what the next term makes of its work in
// flight (leaderterm.Resumes or Forgets, NewPlan refuses neither), and has
// the rows of the three-member handover matrix that carry that work across
// an event, or is a recorded gap (ADR 0109 decision 2, the term handover
// amendment). The workers are the test app's plan and every registration
// in package app's source, so one registered only on a cluster member is
// held to the same. A new leader-only worker fails here until it has an entry; an
// entry naming a row the matrix does not define fails too, so a renamed or
// removed row is noticed.
func TestEveryLeaderWorkerHasAHandoverCell(t *testing.T) {
	a, _ := newTestApp(t, "gpuworks-test-password-2026")
	plan, err := a.businessWorkerPlan()
	if err != nil {
		t.Fatal(err)
	}
	rows := matrixRows(t)
	if len(rows) == 0 {
		t.Fatal("no rows read from the handover matrix")
	}
	leaders := map[string]bool{}
	for _, w := range plan.LeaderOnly() {
		leaders[w.Name] = true
		if strings.TrimSpace(w.Handover.Text()) == "" {
			t.Errorf("%s declares no handover", w.Name)
		}
	}
	// A worker registered only on a cluster member, or only with a module
	// that holds nodes, is not in the test app's plan, so NewPlan never
	// refused it: its registration and handover are read from the source.
	files, _ := appSources(t)
	for name, handover := range leaderRegistrations(t, files) {
		leaders[name] = true
		if strings.TrimSpace(handover) == "" {
			t.Errorf("%s declares no handover: pass leaderterm.Resumes or leaderterm.Forgets with what the next term makes of its work", name)
		}
	}
	for name := range leaders {
		cells, ok := leaderHandoverCells[name]
		switch {
		case !ok:
			t.Errorf("leader-only worker %s has no entry in leaderHandoverCells: name the handover matrix rows that carry its work across an event, or record it as a gap", name)
		case len(cells.rows) > 0 && cells.gap != "":
			t.Errorf("%s has rows and a gap", name)
		case len(cells.rows) == 0 && strings.TrimSpace(cells.gap) == "":
			t.Errorf("%s has neither rows nor a gap", name)
		}
		for _, row := range cells.rows {
			if !slices.Contains(rows, row) {
				t.Errorf("%s names matrix row %q, which the matrix does not define (rows: %v)", name, row, rows)
			}
		}
	}
	for name := range leaderHandoverCells {
		if !leaders[name] {
			t.Errorf("leaderHandoverCells lists %s, which is no leader-only worker of the plan or registered in package app", name)
		}
	}
}
