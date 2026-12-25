package app

import (
	"fmt"
	"go/ast"
	"go/token"
	"maps"
	"path"
	"slices"
	"strings"
	"testing"
)

// A handler can also answer a path without registering it: a router built apart
// and mounted elsewhere, or a function that compares the request's path itself.
// Neither is in a route inventory, so each is listed here.

// serverRouters are the functions that build a router outside the packages
// scanMemberRoutes reads, by "package function", with who knows its routes.
var serverRouters = map[string]string{
	"api routerAt":                 "the api package's coverage test walks it",
	"api ClusterEnrollmentRouter":  "the api package's coverage test walks it",
	"api apiHandlers.mountDynamic": "a table of the extension routes, to give them priority; it serves none",
	"batch Service.V1Handler":      "batch.V1Routes, which the api package's coverage test reads",
}

// pathReaders are the functions of the server that read a request's path, by
// "package receiver.function", with how often each does. A branch added to one
// changes its number: whoever changes it here says that the branch leaves no
// write without its audit event.
var pathReaders = map[string]int{
	// They name, count, limit or refuse a request, or pass it on; the routes
	// behind them are in the inventories.
	"api apiHandlers.countUsage":                     1,
	"api apiHandlers.platformGuard":                  8,
	"api apiHandlers.routingError":                   5,
	"api apiHandlers.securityHeaders":                1,
	"api apiHandlers.streamConnectionTest":           1,
	"api matchedPattern":                             1,
	"api withHealthAuthBound":                        1,
	"app agentConnect":                               1,
	"app businessHandlerGate.installBusinessHandler": 1,
	"app enrollmentHandlerGate.ServeHTTP":            1,
	"app forwardCancelRetryable":                     10,
	"app isInferenceRequest":                         2,
	"app isManagementWrite":                          1,
	"app isStorageFileTransfer":                      4,
	"app isStreamingRequest":                         3,
	"app livenessProbe":                              1,
	"app memberForward.handleForwardError":           3,
	"app memberForward.refuseStorageFull":            1,
	"app memberProbe":                                5,
	"app memberRoutePath":                            1,
	"app memberServiceHandler":                       2,
	"app notServedHere":                              2,
	"app servedHere":                                 1,
	"app serverAccessLog":                            2,
	"app sessionRequest":                             1,
	"app wantsUpgradePage":                           4,
	"batch v1.fail":                                  1,

	// They answer some paths themselves, none of them with a write: the
	// readiness, entry and upgrade progress documents, and the agent binaries.
	"app businessHandlerGate.ServeHTTP": 6,
	"app memberForward.wrap":            2,
	"app withDL":                        4,

	// They pick the handler of a route that is listed: the gateway's (* /v1/*
	// and batch.V1Routes), the member route's (serveOwn, which
	// TestMemberRouteSourcesAreClassified reads) and the modules' questions.
	"app dataPlane":                       6,
	"app memberForward.serveOwn":          9,
	"app memberForward.serveAsk":          1,
	"app memberForward.serveBundleStream": 1,
	"app memberForward.serveFile":         1,
	"app closedMemberExtensionsHandler":   4,

	// The routes of extensions, which no coverage list has yet
	// (scripts/arch-constraints.md, audit_routes_pending).
	"api dynamicEndpoint.ServeHTTP": 4,
	"app pluginRoutes.forward":      5,
}

// pathDispatchScan is what the sources hold of the two forms.
type pathDispatchScan struct {
	routers map[string]string // where each is
	readers map[string]int
}

func newPathDispatchScan() pathDispatchScan {
	return pathDispatchScan{routers: map[string]string{}, readers: map[string]int{}}
}

func (s pathDispatchScan) scan(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	routes := newRouteScan(func(string) map[string]string { return nil })
	for name, file := range routes.parse(t, dir, files) {
		for _, decl := range file.Decls {
			owner := dir + " package variable"
			if fn, ok := decl.(*ast.FuncDecl); ok {
				owner = dir + " " + funcName(fn)
			}
			s.decl(owner, path.Base(name), routes.fset, decl)
		}
	}
}

func funcName(fn *ast.FuncDecl) string {
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return fn.Name.Name
	}
	recv := fn.Recv.List[0].Type
	if star, ok := recv.(*ast.StarExpr); ok {
		recv = star.X
	}
	return fmt.Sprint(recv) + "." + fn.Name.Name
}

// decl counts the reads of a request's path in one declaration, those through a
// variable it was assigned to included.
func (s pathDispatchScan) decl(owner, file string, fset *token.FileSet, decl ast.Decl) {
	aliases, defined := map[string]bool{}, map[*ast.Ident]bool{}
	ast.Inspect(decl, func(n ast.Node) bool {
		assign, ok := n.(*ast.AssignStmt)
		if !ok || len(assign.Lhs) != len(assign.Rhs) {
			return true
		}
		for i, value := range assign.Rhs {
			if name, ok := assign.Lhs[i].(*ast.Ident); ok && readsPath(value) {
				aliases[name.Name], defined[name] = true, true
			}
		}
		return true
	})
	ast.Inspect(decl, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CallExpr:
			fun, ok := n.Fun.(*ast.SelectorExpr)
			// scanMemberRoutes reads every registration in these two.
			registered := strings.HasPrefix(owner, "app ") || strings.HasPrefix(owner, "materials ")
			if ok && !registered && (fun.Sel.Name == "NewRouter" || fun.Sel.Name == "NewMux" || fun.Sel.Name == "NewServeMux") {
				s.routers[owner] = fmt.Sprintf("%s:%d", file, fset.Position(n.Pos()).Line)
			}
		case *ast.SelectorExpr:
			if readsPath(n) {
				s.readers[owner]++
			}
		case *ast.Ident:
			if aliases[n.Name] && !defined[n] {
				s.readers[owner]++
			}
		}
		return true
	})
}

// readsPath reports r.URL.Path, or another form of the request's path.
func readsPath(expr ast.Expr) bool {
	selector, ok := expr.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	switch selector.Sel.Name {
	case "RequestURI":
		return true
	case "Path", "RawPath", "EscapedPath":
		url, ok := selector.X.(*ast.SelectorExpr)
		return ok && url.Sel.Name == "URL"
	}
	return false
}

func (s pathDispatchScan) problems(routers map[string]string, readers map[string]int) []string {
	var problems []string
	for owner, where := range s.routers {
		if routers[owner] == "" {
			problems = append(problems, fmt.Sprintf("%s (%s) builds a router no coverage test walks: walk it, and list it in serverRouters", owner, where))
		}
	}
	for owner := range routers {
		if s.routers[owner] == "" {
			problems = append(problems, owner+" is in serverRouters, but builds no router")
		}
	}
	for _, owner := range slices.Sorted(maps.Keys(s.readers)) {
		if n := s.readers[owner]; n != readers[owner] {
			problems = append(problems, fmt.Sprintf("%s reads the request's path %d times, pathReaders has %d: a write answered there is in no route inventory", owner, n, readers[owner]))
		}
	}
	for owner := range readers {
		if s.readers[owner] == 0 {
			problems = append(problems, owner+" is in pathReaders, but reads no path")
		}
	}
	slices.Sort(problems)
	return problems
}

// Every router and every function that answers by the request's path is known.
func TestPathsAreAnsweredOnlyWhereRoutesAreKnown(t *testing.T) {
	load, scan := sourcesOnDisk(t), newPathDispatchScan()
	for _, dir := range []string{"api", "app", "batch", "materials"} {
		scan.scan(t, dir, load(dir))
	}
	for _, problem := range scan.problems(serverRouters, pathReaders) {
		t.Error(problem)
	}
}

func TestThePathScanFailsAGap(t *testing.T) {
	const source = `package api
func Router() { r := chi.NewRouter(); _ = r }
func (g *gate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/a" {
	}
	path := r.URL.Path
	switch path { case "/b": }
}
`
	known, reads := map[string]string{"api Router": "why"}, map[string]int{"api gate.ServeHTTP": 3}
	for name, c := range map[string]struct {
		add  string
		want []string
	}{
		"complete":         {"", nil},
		"a router":         {"func other() { m := http.NewServeMux(); _ = m }", []string{"api other (a.go:9) builds a router"}},
		"another function": {`func with(r *http.Request) bool { return strings.HasPrefix(r.URL.Path, "/c") }`, []string{"api with reads the request's path 1 times, pathReaders has 0"}},
		"the request line": {`func with(r *http.Request) bool { return r.RequestURI == "/c" }`, []string{"api with reads the request's path 1 times"}},
		"in a variable":    {`var h = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _ = r.URL.EscapedPath() })`, []string{"api package variable reads"}},
	} {
		t.Run(name, func(t *testing.T) {
			scan := newPathDispatchScan()
			scan.scan(t, "api", map[string]string{"a.go": source + c.add})
			checkProblems(t, scan.problems(known, reads), c.want)
		})
	}
	for name, change := range map[string]string{
		"a branch":              strings.Replace(source, `"/a" {`, `"/a" || r.URL.Path == "/new" {`, 1),
		"a branch on the alias": strings.Replace(source, `case "/b": }`, `case "/b": }; if path == "/new" {}`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			scan := newPathDispatchScan()
			scan.scan(t, "api", map[string]string{"a.go": change})
			checkProblems(t, scan.problems(known, reads), []string{"api gate.ServeHTTP reads the request's path 4 times, pathReaders has 3"})
		})
	}
	checkProblems(t, newPathDispatchScan().problems(known, reads), []string{"builds no router", "reads no path"})
}

// checkProblems fails unless problems are exactly those that contain want.
func checkProblems(t *testing.T, problems, want []string) {
	t.Helper()
	if len(problems) != len(want) {
		t.Errorf("problems = %q, want %d", problems, len(want))
	}
	for _, w := range want {
		if !slices.ContainsFunc(problems, func(p string) bool { return strings.Contains(p, w) }) {
			t.Errorf("problems = %q, want one with %q", problems, w)
		}
	}
}
