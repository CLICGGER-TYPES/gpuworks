// Command refusalwriters counts the places in non-test code that set
// Retry-After or X-Gpuworks-Refusal on a response, the budget
// cluster_refusal_writers of ADR 0147 decision 2 (scripts/arch-constraints.md).
//
// A place is a call of Set or Add on an http.Header that is a response's:
// the result of a Header() method call, directly (w.Header().Set) or through
// a local variable it was assigned to (h := w.Header(); h.Set). A request's
// headers (req.Header, a field) and a response read by a client
// (resp.Header) are not counted. The header name is the call's first
// argument resolved with go/types, so a constant (proto.RefusalHeader)
// counts as its value does; the comparison is case-insensitive, as HTTP's
// is. The packages are loaded with GOOS=linux once without build tags and
// once with -tags, and a place both builds hold counts once.
//
// Usage: go run ./scripts/refusalwriters [-tags dqlite] [-v] [pattern ...]
// (default pattern ./internal/server/...). It prints the count; -v prints
// each place first, as file:line relative to the working directory.
package main

import (
	"flag"
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/tools/go/packages"
)

// refusalHeaders are the response headers that say "not now, ask again" or
// why: the budget counts who sets them.
var refusalHeaders = map[string]bool{"retry-after": true, "x-gpuworks-refusal": true}

func main() {
	tags := flag.String("tags", "", "build tags of the second load")
	verbose := flag.Bool("v", false, "print each place")
	flag.Parse()
	patterns := flag.Args()
	if len(patterns) == 0 {
		patterns = []string{"./internal/server/..."}
	}
	wd, err := os.Getwd()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	places, err := count(wd, patterns, *tags, nil)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if *verbose {
		for _, p := range places {
			fmt.Fprintln(os.Stderr, p)
		}
	}
	fmt.Println(len(places))
}

// count loads patterns from dir, with the files of overlay in place of what
// is on disk (go/packages' Overlay), and returns the places, sorted.
func count(dir string, patterns []string, tags string, overlay map[string][]byte) ([]string, error) {
	found := map[string]bool{}
	builds := []string{""}
	if tags != "" {
		builds = append(builds, tags)
	}
	for _, build := range builds {
		cfg := &packages.Config{
			Mode:    packages.NeedName | packages.NeedFiles | packages.NeedSyntax | packages.NeedTypes | packages.NeedTypesInfo,
			Dir:     dir,
			Env:     append(os.Environ(), "GOOS=linux", "CGO_ENABLED=0"),
			Overlay: overlay,
		}
		if build != "" {
			cfg.BuildFlags = []string{"-tags=" + build}
		}
		pkgs, err := packages.Load(cfg, patterns...)
		if err != nil {
			return nil, err
		}
		for _, pkg := range pkgs {
			if len(pkg.Errors) > 0 {
				return nil, fmt.Errorf("%s does not type-check: %v", pkg.PkgPath, pkg.Errors[0])
			}
			for _, file := range pkg.Syntax {
				path := pkg.Fset.Position(file.Pos()).Filename
				if strings.HasSuffix(path, "_test.go") {
					continue
				}
				rel, err := filepath.Rel(dir, path)
				if err != nil {
					rel = path
				}
				for _, line := range writersIn(file, pkg.TypesInfo, pkg.Fset.Position) {
					found[fmt.Sprintf("%s:%d", filepath.ToSlash(rel), line)] = true
				}
			}
		}
	}
	places := make([]string, 0, len(found))
	for p := range found {
		places = append(places, p)
	}
	sort.Strings(places)
	return places, nil
}

// writersIn returns the lines of file that set a refusal header on a
// response.
func writersIn(file *ast.File, info *types.Info, position func(token.Pos) token.Position) []int {
	var lines []int
	ast.Inspect(file, func(n ast.Node) bool {
		// Each function's body is counted with its own variables, and
		// the walk goes on into it: a function literal inside is counted
		// on its own (writersInBody skips it).
		if fn, ok := n.(*ast.FuncDecl); ok && fn.Body != nil {
			lines = append(lines, writersInBody(fn.Body, info, position)...)
		}
		if lit, ok := n.(*ast.FuncLit); ok {
			lines = append(lines, writersInBody(lit.Body, info, position)...)
		}
		return true
	})
	return lines
}

func writersInBody(body *ast.BlockStmt, info *types.Info, position func(token.Pos) token.Position) []int {
	// Local variables holding a response's headers: h := w.Header().
	responseHeaders := map[types.Object]bool{}
	ast.Inspect(body, func(n ast.Node) bool {
		assign, ok := n.(*ast.AssignStmt)
		if !ok || len(assign.Lhs) != len(assign.Rhs) {
			return true
		}
		for i, rhs := range assign.Rhs {
			id, ok := assign.Lhs[i].(*ast.Ident)
			if !ok || !headerCall(rhs, info) {
				continue
			}
			if obj := info.ObjectOf(id); obj != nil {
				responseHeaders[obj] = true
			}
		}
		return true
	})
	var lines []int
	ast.Inspect(body, func(n ast.Node) bool {
		if _, ok := n.(*ast.FuncLit); ok {
			// Counted on its own, with its own variables.
			return false
		}
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) == 0 {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || (sel.Sel.Name != "Set" && sel.Sel.Name != "Add") || !isHTTPHeader(info.TypeOf(sel.X)) {
			return true
		}
		response := headerCall(sel.X, info)
		if id, ok := sel.X.(*ast.Ident); ok && responseHeaders[info.ObjectOf(id)] {
			response = true
		}
		if !response {
			return true
		}
		tv, ok := info.Types[call.Args[0]]
		if !ok || tv.Value == nil || tv.Value.Kind() != constant.String {
			return true
		}
		if refusalHeaders[strings.ToLower(constant.StringVal(tv.Value))] {
			lines = append(lines, position(call.Pos()).Line)
		}
		return true
	})
	return lines
}

// headerCall reports whether e is a call of a Header() method returning
// http.Header: a response writer's headers.
func headerCall(e ast.Expr, info *types.Info) bool {
	call, ok := e.(*ast.CallExpr)
	if !ok || len(call.Args) != 0 {
		return false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	return ok && sel.Sel.Name == "Header" && isHTTPHeader(info.TypeOf(call))
}

func isHTTPHeader(t types.Type) bool {
	named, ok := t.(*types.Named)
	if !ok {
		return false
	}
	obj := named.Obj()
	return obj.Name() == "Header" && obj.Pkg() != nil && obj.Pkg().Path() == "net/http"
}
