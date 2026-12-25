package app

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// leaderStore is the store a leader-only worker is built on: the
// leadership term's view (App.termStore, store.WithTermContext), whose
// calls end with the term and its final-write limit, or the member's store
// with the reason it may outlive the term.
type leaderStore struct{ member string }

// termView is a worker built on App.termStore.
func termView() leaderStore { return leaderStore{} }

// memberStore is a worker built on the member's store (App.store). The count
// of these is the budget leader_workers_on_member_store
// (scripts/arch-constraints.md): it only goes down, so a new leader-only
// worker is built on the term's view, or comes with a recorded loosening.
func memberStore(why string) leaderStore { return leaderStore{member: why} }

// leaderWorkerStores has one entry per leader-only worker of a community
// server's plan (businessWorkerPlan), extension services included, and per
// leader-only worker package app registers only on a cluster member or with
// a module that holds nodes (leaderRegistrations). It names
// the store the worker itself is built on; the writes of the shared
// services it calls (the hub's sessions, the provider service, the
// gateway's route table) are those services' and are not counted here.
var leaderWorkerStores = map[string]leaderStore{
	"controller":                termView(),
	"stale_nodes":               termView(),
	"event_retention":           termView(),
	"cluster_nodes":             termView(),
	"server_dial_redial":        termView(),
	"ssh_recovery":              termView(),
	"pd_verifier":               termView(),
	"automation":                termView(),
	"health_checks":             termView(),
	"card_health":               termView(),
	"usage_report":              termView(),
	"notices":                   termView(),
	"debug_session":             termView(),
	"batches":                   termView(),
	"benchmarks":                termView(),
	"cluster_admission_release": termView(),
	// The day roll-ups, retention and fill write through the term's view;
	// the roll-up first flushes this member's own request counts, which
	// ops_statistics writes on every member.
	"usage_rollup":               termView(),
	"usage_backfill":             termView(),
	"metering":                   termView(),
	"extension_plugins":          termView(),
	"extension_scheduling_holds": termView(),
	// The once-per-database data rewrites and once-per-build embedded catalog
	// replay, through the term's view.
	"database_steps": termView(),
	// On a cluster only: the seed writes through the rows it is given.
	"replicated_settings_seed": termView(),
}

// leaderStoreProblem is what is wrong with the leaderWorkerStores entry of
// the leader-only worker name (ok says it has one), or "".
func leaderStoreProblem(name string, entry leaderStore, ok bool) string {
	switch {
	case !ok:
		return fmt.Sprintf("leader-only worker %s has no entry in leaderWorkerStores: build it on App.termStore (termView), or record why it uses the member's store (memberStore)", name)
	case entry.member != "" && strings.TrimSpace(entry.member) == "":
		return fmt.Sprintf("%s uses the member's store without a reason", name)
	}
	return ""
}

// An entry passes when it names the term's view, or the member's store with
// a reason; a missing entry, or the member's store with a blank reason,
// fails. No worker uses the member's store today, so this is where the
// memberStore form is checked.
//
//	go test ./internal/server/app -count=1 -run '^TestALeaderWorkerOnTheMemberStoreNeedsAReason$'
func TestALeaderWorkerOnTheMemberStoreNeedsAReason(t *testing.T) {
	for _, tc := range []struct {
		name  string
		entry leaderStore
		ok    bool
		fails bool
	}{
		{"term view", termView(), true, false},
		{"member store with a reason", memberStore("writes only this member's own counts"), true, false},
		{"member store with a blank reason", memberStore(" \t"), true, true},
		{"no entry", leaderStore{}, false, true},
	} {
		if got := leaderStoreProblem("w", tc.entry, tc.ok); (got != "") != tc.fails {
			t.Errorf("%s: problem %q, want failing %v", tc.name, got, tc.fails)
		}
	}
}

// Every leader-only worker is built on the leadership term's view of the
// store (ADR 0109 decision 2), so what it writes as a term ends stops with
// the term's final-write limit instead of landing after another member's
// term began (GWKS-914), or says why it is not. The workers are the test
// app's plan and every registration in package app's source, so one
// registered only on a cluster member is held to the same. A worker the app runs
// directly, as a function literal or an App method, is also read: its body
// may not reach for the member's store (a.store) when its entry says it is
// built on the term's view. The plugins' pushed state and the debug
// sessions' records and the collections' sources, built outside the plan,
// are checked where they are built.
//
//	go test ./internal/server/app -count=1 -run '^TestEveryLeaderWorkerIsBuiltOnTheTermStore$'
func TestEveryLeaderWorkerIsBuiltOnTheTermStore(t *testing.T) {
	a, _ := newTestApp(t, "gpuworks-test-password-2026")
	plan, err := a.businessWorkerPlan()
	if err != nil {
		t.Fatal(err)
	}
	files, methods := appSources(t)
	leaders := map[string]bool{}
	for _, w := range plan.LeaderOnly() {
		leaders[w.Name] = true
	}
	// A worker registered only on a cluster member, or only with a module
	// that holds nodes, is not in the test app's plan: its registration is
	// read from the source.
	for name := range leaderRegistrations(t, files) {
		leaders[name] = true
	}
	for name := range leaders {
		entry, ok := leaderWorkerStores[name]
		if problem := leaderStoreProblem(name, entry, ok); problem != "" {
			t.Error(problem)
		}
	}
	for name := range leaderWorkerStores {
		if !leaders[name] {
			t.Errorf("leaderWorkerStores lists %s, which is no leader-only worker of the plan or registered in package app", name)
		}
	}

	plugins, built := 0, false
	for _, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || !isSelector(call.Fun, "leaderterm", "Leader") || len(call.Args) != 3 {
				return true
			}
			name := stringLit(call.Args[0])
			entry, ok := leaderWorkerStores[name]
			if !ok || entry.member != "" {
				return true
			}
			var body ast.Node
			switch run := call.Args[2].(type) {
			case *ast.FuncLit:
				body = run.Body
			case *ast.SelectorExpr:
				if m := methods[run.Sel.Name]; m != nil {
					if x, ok := run.X.(*ast.Ident); ok && x.Name == "a" {
						body = m.Body
					}
				}
			}
			if body != nil && usesMemberStore(body) {
				t.Errorf("leader-only worker %s reaches for the member's store (a.store) though leaderWorkerStores builds it on the term's view: use a.termStore", name)
			}
			return true
		})
	}
	for _, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			if id, ok := call.Fun.(*ast.Ident); ok && id.Name == "newDiagnostics" && len(call.Args) > 2 && !isSelector(call.Args[2], "a", "termStore") {
				t.Error("the debug sessions' records are not built on the term's view of the store (newDiagnostics' term argument is not a.termStore)")
			}
			return true
		})
		for _, d := range f.Decls {
			if fn, ok := d.(*ast.FuncDecl); ok && fn.Name.Name == "newDiagnostics" && fn.Recv == nil {
				built = true
				checkDiagnosticsOnTerm(t, fn)
			}
		}
		ast.Inspect(f, func(n ast.Node) bool {
			lit, ok := n.(*ast.CompositeLit)
			if !ok {
				return true
			}
			if id, isIdent := lit.Type.(*ast.Ident); !isIdent || id.Name != "pluginsModule" {
				return true
			}
			plugins++
			for _, el := range lit.Elts {
				if kv, ok := el.(*ast.KeyValueExpr); ok {
					if k, ok := kv.Key.(*ast.Ident); ok && k.Name == "term" && isSelector(kv.Value, "a", "termStore") {
						return true
					}
				}
			}
			t.Error("pushed state and the plugins are not built on the term's view of the store (pluginsModule's term is not a.termStore)")
			return true
		})
	}
	if plugins != 1 {
		t.Errorf("found %d constructions of pluginsModule, want 1", plugins)
	}
	if !built {
		t.Error("newDiagnostics not found in package app")
	}
}

// checkDiagnosticsOnTerm reads newDiagnostics: the debug sessions' records
// (m.SetRecords) and the collections' sources (diagnostics.ServerSources)
// it builds are on its term parameter, not the member's store.
func checkDiagnosticsOnTerm(t *testing.T, fn *ast.FuncDecl) {
	t.Helper()
	isTermRepo := func(e ast.Expr) bool {
		if isIdent(e, "term") {
			return true
		}
		if call, ok := e.(*ast.CallExpr); ok && len(call.Args) == 0 {
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "DiagnosticsRepo" && isIdent(sel.X, "term") {
				return true
			}
		}
		return false
	}
	records, sources := 0, 0
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.CallExpr:
			if sel, ok := node.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "SetRecords" {
				records++
				if len(node.Args) != 1 || !isTermRepo(node.Args[0]) {
					t.Error("newDiagnostics builds the debug sessions' records on something other than its term parameter")
				}
			}
		case *ast.CompositeLit:
			if sel, ok := node.Type.(*ast.SelectorExpr); ok && isIdent(sel.X, "diagnostics") && sel.Sel.Name == "ServerSources" {
				sources++
				onTerm := false
				for _, el := range node.Elts {
					if kv, ok := el.(*ast.KeyValueExpr); ok && isIdent(kv.Key, "Store") && isTermRepo(kv.Value) {
						onTerm = true
					}
				}
				if !onTerm {
					t.Error("newDiagnostics builds the collections' sources on something other than its term parameter (ServerSources.Store is not term.DiagnosticsRepo())")
				}
			}
		}
		return true
	})
	if records != 1 || sources != 1 {
		t.Errorf("newDiagnostics builds %d SetRecords and %d diagnostics.ServerSources, want 1 each", records, sources)
	}
}

func isIdent(e ast.Expr, name string) bool {
	id, ok := e.(*ast.Ident)
	return ok && id.Name == name
}

// appSources parses package app's own files, and indexes the App methods.
func appSources(t *testing.T) ([]*ast.File, map[string]*ast.FuncDecl) {
	t.Helper()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var files []*ast.File
	methods := map[string]*ast.FuncDecl{}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(".", name), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Recv == nil || len(fn.Recv.List) != 1 {
				continue
			}
			if star, ok := fn.Recv.List[0].Type.(*ast.StarExpr); ok {
				if id, ok := star.X.(*ast.Ident); ok && id.Name == "App" {
					methods[fn.Name.Name] = fn
				}
			}
		}
	}
	return files, methods
}

// leaderRegistrations reads the leader-only workers package app registers
// with leaderterm.Leader, whichever branch registers them, by name, with the
// text of the handover each declares: "" when the handover is not a
// leaderterm.Resumes or leaderterm.Forgets call with a literal text. A test
// app's plan has only the workers of a single server with the modules the
// test builds; one registered only on a cluster member, or only with a
// module that holds nodes, is in no plan a test builds and is read here. A
// registration whose name is not a string literal fails: no entry could be
// checked for it. Module services (moduleService) take their names from the
// modules and are checked through the plan.
func leaderRegistrations(t *testing.T, files []*ast.File) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, f := range files {
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || !isSelector(call.Fun, "leaderterm", "Leader") {
				return true
			}
			if len(call.Args) != 3 {
				t.Errorf("a leaderterm.Leader call with %d arguments, want name, handover and run", len(call.Args))
				return true
			}
			name := stringLit(call.Args[0])
			if name == "" {
				t.Error("a leaderterm.Leader call whose name is not a string literal: name the worker with a literal so its entries can be checked")
				return true
			}
			if _, dup := out[name]; dup {
				t.Errorf("leader-only worker %s is registered twice", name)
			}
			text := ""
			if h, ok := call.Args[1].(*ast.CallExpr); ok && len(h.Args) == 1 &&
				(isSelector(h.Fun, "leaderterm", "Resumes") || isSelector(h.Fun, "leaderterm", "Forgets")) {
				text = stringLit(h.Args[0])
			}
			out[name] = text
			return true
		})
	}
	return out
}

func isSelector(e ast.Expr, x, sel string) bool {
	s, ok := e.(*ast.SelectorExpr)
	if !ok || s.Sel.Name != sel {
		return false
	}
	id, ok := s.X.(*ast.Ident)
	return ok && id.Name == x
}

func stringLit(e ast.Expr) string {
	if b, ok := e.(*ast.BasicLit); ok && b.Kind == token.STRING {
		if v, err := strconv.Unquote(b.Value); err == nil {
			return v
		}
	}
	return ""
}

// usesMemberStore reports whether n mentions a.store.
func usesMemberStore(n ast.Node) bool {
	found := false
	ast.Inspect(n, func(n ast.Node) bool {
		if e, ok := n.(ast.Expr); ok && isSelector(e, "a", "store") {
			found = true
		}
		return !found
	})
	return found
}
