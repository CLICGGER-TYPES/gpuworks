package app

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The member and admin-session routes are behind the dqlite build tag, which
// the core's CI compiles but does not run. So they are found by reading the
// sources, whatever the build tag of a file.

// routeScan reads the route registrations of Go sources.
type routeScan struct {
	fset *token.FileSet
	// consts are the package-level string constants, by package directory
	// and name.
	consts map[string]map[string]ast.Expr
	// load reads the sources of a package of this module, by directory
	// relative to internal/server; nil files for one that is not there.
	load func(dir string) map[string]string

	// routes are the paths found, as "METHOD path", each with where it is.
	// Mounts are the routers mounted, as "file argument".
	routes, mounts map[string]string
	problems       []string
}

const scannedModule = "gpuworks.ai/gpuworks/internal/server/"

func newRouteScan(load func(dir string) map[string]string) *routeScan {
	return &routeScan{fset: token.NewFileSet(), consts: map[string]map[string]ast.Expr{}, load: load,
		routes: map[string]string{}, mounts: map[string]string{}}
}

// sourcesOnDisk reads the non-test files of a directory of internal/server.
func sourcesOnDisk(t *testing.T) func(dir string) map[string]string {
	return func(dir string) map[string]string {
		names, err := filepath.Glob(filepath.Join("..", dir, "*.go"))
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		for _, name := range names {
			if !strings.HasSuffix(name, "_test.go") {
				source, err := os.ReadFile(name)
				if err != nil {
					t.Fatal(err)
				}
				out[name] = string(source)
			}
		}
		return out
	}
}

// scan adds the registrations of the files in dir.
func (s *routeScan) scan(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	parsed := s.parse(t, dir, files)
	for _, name := range slices.Sorted(maps.Keys(parsed)) {
		file := &scannedFile{routeScan: s, t: t, dir: dir, name: filepath.Base(name), file: parsed[name]}
		file.find()
	}
}

func (s *routeScan) parse(t *testing.T, dir string, files map[string]string) map[string]*ast.File {
	t.Helper()
	parsed, consts := map[string]*ast.File{}, map[string]ast.Expr{}
	for name, source := range files {
		file, err := parser.ParseFile(s.fset, name, source, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		parsed[name] = file
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.CONST {
				continue
			}
			for _, spec := range gen.Specs {
				values := spec.(*ast.ValueSpec)
				for i, name := range values.Names {
					if i < len(values.Values) {
						consts[name.Name] = values.Values[i]
					}
				}
			}
		}
	}
	s.consts[dir] = consts
	return parsed
}

// scannedFile is one file of a scan.
type scannedFile struct {
	*routeScan
	t         *testing.T
	dir, name string
	file      *ast.File
	loops     []*ast.RangeStmt
}

// registrations are the router methods that register a route, with the method
// they register it for and how many arguments they take.
var registrations = map[string]struct {
	method string
	args   int
}{
	"Post": {"POST", 2}, "Put": {"PUT", 2}, "Patch": {"PATCH", 2}, "Delete": {"DELETE", 2}, "Connect": {"CONNECT", 2}, "Trace": {"TRACE", 2},
	"Handle": {"*", 2}, "HandleFunc": {"*", 2}, "Method": {"", 3}, "MethodFunc": {"", 3}, "Mount": {"mount", 2}, "Route": {"mount", 2},
}

func (f *scannedFile) find() {
	ast.Inspect(f.file, func(n ast.Node) bool {
		if loop, ok := n.(*ast.RangeStmt); ok {
			f.loops = append(f.loops, loop)
		}
		return true
	})
	ast.Inspect(f.file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CallExpr:
			f.registration(n)
		case *ast.FuncDecl:
			if n.Recv != nil && n.Name.Name == "serveOwn" {
				f.memberSwitch(n)
			}
		}
		return true
	})
}

func (f *scannedFile) registration(call *ast.CallExpr) {
	fun, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return
	}
	kind, ok := registrations[fun.Sel.Name]
	if !ok || len(call.Args) != kind.args {
		return
	}
	methods, at := []string{kind.method}, call.Args[0]
	if kind.method == "" {
		if methods, ok = f.strings(call.Args[0]); !ok {
			f.problem(call, "registers a route for a method that cannot be read")
			return
		}
		at = call.Args[1]
	}
	paths, ok := f.strings(at)
	switch {
	case !ok:
		f.problem(call, "registers a route whose path cannot be read; use constants, or a loop over a list of them")
	case kind.method == "mount" && fun.Sel.Name == "Mount" && slices.Equal(paths, []string{"/"}):
		if arg, ok := call.Args[1].(*ast.Ident); ok {
			f.mounts[f.name+" "+arg.Name] = f.where(call)
			return
		}
		f.problem(call, "mounts a router that cannot be told apart")
	case kind.method == "mount":
		f.problem(call, "registers routes under a prefix, so their paths cannot be read; register each with its full path")
	default:
		for _, method := range methods {
			for _, p := range paths {
				f.route(call, method, p)
			}
		}
	}
}

func (f *scannedFile) route(at ast.Node, method, path string) {
	switch method {
	case "GET", "HEAD", "OPTIONS":
		return
	}
	f.routes[method+" "+path] = f.where(at)
}

// memberSwitch adds the paths serveOwn answers. Its whole body is one switch
// whose cases compare the path or test its prefix.
func (f *scannedFile) memberSwitch(fn *ast.FuncDecl) {
	var cases *ast.SwitchStmt
	if len(fn.Body.List) == 1 {
		cases, _ = fn.Body.List[0].(*ast.SwitchStmt)
	}
	if cases == nil || cases.Tag != nil {
		f.problem(fn, "is no longer one switch over the path; keep it one, or teach this test the new form")
		return
	}
	for _, clause := range cases.Body.List {
		for _, expr := range clause.(*ast.CaseClause).List {
			f.memberCase(expr)
		}
	}
}

func (f *scannedFile) memberCase(expr ast.Expr) {
	var at ast.Expr
	suffix := ""
	switch e := expr.(type) {
	case *ast.BinaryExpr:
		if e.Op == token.LOR {
			f.memberCase(e.X)
			f.memberCase(e.Y)
			return
		}
		if id, ok := e.X.(*ast.Ident); ok && id.Name == "path" && e.Op == token.EQL {
			at = e.Y
		}
	case *ast.CallExpr:
		fun, ok := e.Fun.(*ast.SelectorExpr)
		if ok && fun.Sel.Name == "HasPrefix" && len(e.Args) == 2 {
			at, suffix = e.Args[1], "*"
		}
	}
	if at == nil {
		f.problem(expr, "is a case of serveOwn whose path cannot be read")
		return
	}
	paths, ok := f.strings(at)
	if !ok {
		f.problem(expr, "is a case of serveOwn whose path cannot be read")
	}
	for _, p := range paths {
		f.route(expr, "*", p+suffix)
	}
}

// strings are the values of a constant string expression, several for the
// variable of a loop over a list of them.
func (f *scannedFile) strings(expr ast.Expr) ([]string, bool) {
	switch e := expr.(type) {
	case *ast.ParenExpr:
		return f.strings(e.X)
	case *ast.BasicLit:
		value, err := strconv.Unquote(e.Value)
		return []string{value}, e.Kind == token.STRING && err == nil
	case *ast.BinaryExpr:
		left, ok := f.strings(e.X)
		right, ok2 := f.strings(e.Y)
		if e.Op != token.ADD || !ok || !ok2 {
			return nil, false
		}
		var out []string
		for _, l := range left {
			for _, r := range right {
				out = append(out, l+r)
			}
		}
		return out, true
	case *ast.Ident:
		for _, loop := range slices.Backward(f.loops) {
			if v, ok := loop.Value.(*ast.Ident); ok && v.Name == e.Name && loop.Body.Pos() <= e.Pos() && e.End() <= loop.Body.End() {
				list, ok := loop.X.(*ast.CompositeLit)
				if !ok {
					return nil, false
				}
				var out []string
				for _, element := range list.Elts {
					values, ok := f.strings(element)
					if !ok {
						return nil, false
					}
					out = append(out, values...)
				}
				return out, true
			}
		}
		return f.constant(f.dir, e.Name)
	case *ast.SelectorExpr:
		pkg, ok := e.X.(*ast.Ident)
		if !ok {
			return nil, false
		}
		imported := f.importPath(pkg.Name)
		if imported == "net/http" && strings.HasPrefix(e.Sel.Name, "Method") {
			return []string{strings.ToUpper(strings.TrimPrefix(e.Sel.Name, "Method"))}, true
		}
		dir, ok := strings.CutPrefix(imported, scannedModule)
		if !ok {
			return nil, false
		}
		return f.constant(dir, e.Sel.Name)
	}
	return nil, false
}

// constant is a constant of a package of internal/server. One that is made of
// other packages' constants cannot be read.
func (f *scannedFile) constant(dir, name string) ([]string, bool) {
	if f.consts[dir] == nil {
		f.parse(f.t, dir, f.load(dir))
	}
	value, ok := f.consts[dir][name]
	if !ok {
		return nil, false
	}
	return (&scannedFile{routeScan: f.routeScan, t: f.t, dir: dir, file: &ast.File{}}).strings(value)
}

func (f *scannedFile) importPath(name string) string {
	for _, spec := range f.file.Imports {
		imported, _ := strconv.Unquote(spec.Path.Value)
		if spec.Name != nil && spec.Name.Name == name || spec.Name == nil && path.Base(imported) == name {
			return imported
		}
	}
	return ""
}

func (f *scannedFile) where(n ast.Node) string {
	return fmt.Sprintf("%s:%d", f.name, f.fset.Position(n.Pos()).Line)
}

func (f *scannedFile) problem(n ast.Node, what string) {
	f.problems = append(f.problems, f.where(n)+" "+what)
}
