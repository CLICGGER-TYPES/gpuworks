package api

import (
	"go/ast"
	"go/token"
	"go/types"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/tools/go/packages"
)

// nilDependencyAnswers are the places a handler answers 2xx because a
// dependency is missing, read from the package's type-checked non-test
// sources so a new one is found without a list to keep: in a method of
// *apiHandlers, an if whose condition compares a value with nil (alone or
// as an operand of ||) and whose body writes a 2xx status (writeJSON or
// WriteHeader with http.StatusOK, StatusCreated, StatusAccepted or
// StatusNoContent, or a literal 200-299). The value is a dependency when its
// type is the type of a field of Deps (nested structs such as Extensions
// included): read straight off the deps (a.d.Notices == nil) it is that
// field; held in a variable first (svc, _, _ := a.monitorWindow(...); svc ==
// nil) it is every field of that type. It returns the handlers per field
// path ("Notices", "Extensions.CountLimits").
func nilDependencyAnswers(t *testing.T) map[string][]string {
	t.Helper()
	pkgs, err := packages.Load(&packages.Config{Mode: packages.NeedName | packages.NeedSyntax | packages.NeedTypes | packages.NeedTypesInfo, Dir: "."}, ".")
	if err != nil {
		t.Fatal(err)
	}
	if len(pkgs) != 1 || len(pkgs[0].Errors) > 0 {
		t.Fatalf("package api does not load: %v", pkgs)
	}
	pkg := pkgs[0]
	depsType, ok := pkg.Types.Scope().Lookup("Deps").Type().Underlying().(*types.Struct)
	if !ok {
		t.Fatal("Deps is not a struct")
	}
	type field struct {
		path string
		typ  types.Type
	}
	var fields []field
	var walk func(prefix string, st *types.Struct)
	walk = func(prefix string, st *types.Struct) {
		for i := 0; i < st.NumFields(); i++ {
			f := st.Field(i)
			switch u := f.Type().Underlying().(type) {
			case *types.Struct:
				if _, named := f.Type().(*types.Named); named {
					walk(prefix+f.Name()+".", u)
				}
			case *types.Interface, *types.Signature, *types.Pointer:
				fields = append(fields, field{prefix + f.Name(), f.Type()})
			}
		}
	}
	walk("", depsType)

	found := map[string][]string{}
	for _, file := range pkg.Syntax {
		if strings.HasSuffix(pkg.Fset.Position(file.Pos()).Filename, "_test.go") {
			continue
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil || fn.Recv == nil || len(fn.Recv.List) != 1 {
				continue
			}
			if star, ok := fn.Recv.List[0].Type.(*ast.StarExpr); !ok || !isIdent(star.X, "apiHandlers") {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				stmt, ok := n.(*ast.IfStmt)
				if !ok || !answers2xx(stmt.Body) {
					return true
				}
				for _, e := range nilCompared(stmt.Cond) {
					if path := depsPath(e); path != "" {
						found[path] = append(found[path], fn.Name.Name)
						continue
					}
					typ := pkg.TypesInfo.TypeOf(e)
					for _, f := range fields {
						if typ != nil && types.Identical(typ, f.typ) {
							found[f.path] = append(found[f.path], fn.Name.Name)
						}
					}
				}
				return true
			})
		}
	}
	return found
}

func isIdent(e ast.Expr, name string) bool {
	id, ok := e.(*ast.Ident)
	return ok && id.Name == name
}

// nilCompared are the expressions cond compares with nil: E == nil, as cond
// or as an operand of ||.
func nilCompared(cond ast.Expr) []ast.Expr {
	bin, ok := cond.(*ast.BinaryExpr)
	if !ok {
		return nil
	}
	switch bin.Op {
	case token.LOR:
		return append(nilCompared(bin.X), nilCompared(bin.Y)...)
	case token.EQL:
		if isIdent(bin.Y, "nil") {
			return []ast.Expr{bin.X}
		}
	}
	return nil
}

// depsPath is the field path of e when e reads a field off the handler's
// deps (x.d.A.B is "A.B"), else "".
func depsPath(e ast.Expr) string {
	var names []string
	for {
		sel, ok := e.(*ast.SelectorExpr)
		if !ok {
			return ""
		}
		if inner, ok := sel.X.(*ast.SelectorExpr); ok && inner.Sel.Name == "d" {
			if _, recv := inner.X.(*ast.Ident); recv {
				names = append([]string{sel.Sel.Name}, names...)
				return strings.Join(names, ".")
			}
		}
		names = append([]string{sel.Sel.Name}, names...)
		e = sel.X
	}
}

var successStatuses = map[string]bool{"StatusOK": true, "StatusCreated": true, "StatusAccepted": true, "StatusNoContent": true}

// answers2xx reports whether body writes a 2xx status.
func answers2xx(body *ast.BlockStmt) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || found {
			return !found
		}
		var status ast.Expr
		switch fun := call.Fun.(type) {
		case *ast.Ident:
			if fun.Name == "writeJSON" && len(call.Args) >= 2 {
				status = call.Args[1]
			}
		case *ast.SelectorExpr:
			if fun.Sel.Name == "WriteHeader" && len(call.Args) == 1 {
				status = call.Args[0]
			}
		}
		switch s := status.(type) {
		case *ast.SelectorExpr:
			found = isIdent(s.X, "http") && successStatuses[s.Sel.Name]
		case *ast.BasicLit:
			code, err := strconv.Atoi(s.Value)
			found = s.Kind == token.INT && err == nil && code >= 200 && code <= 299
		}
		return !found
	})
	return found
}

// depsField is the value at path in d, or the zero Value when there is none.
func depsField(d Deps, path string) reflect.Value {
	v := reflect.ValueOf(d)
	for _, name := range strings.Split(path, ".") {
		v = v.FieldByName(name)
		if !v.IsValid() {
			return v
		}
	}
	return v
}

// The sweep proves a read route only by running its handler's real path:
// a handler that answers 2xx because a dependency is nil proves nothing.
// So every Deps field some handler answers 2xx without (nilDependencyAnswers)
// is wired in the sweep's rig, and TestReadRoutesSendNothing cannot pass a
// read route whose handler stopped at a nil dependency: there is none.
func TestTheSweepWiresEveryDependencyAHandlerAnswersWithout(t *testing.T) {
	answers := nilDependencyAnswers(t)
	if len(answers["Notices"]) == 0 {
		t.Fatal("the scan did not find getNotices answering without Deps.Notices: it no longer matches the sources")
	}
	rig := newSweepRig(t)
	var missing []string
	for path, handlers := range answers {
		v := depsField(rig.deps, path)
		if !v.IsValid() {
			t.Errorf("Deps has no field %s (handlers %v)", path, handlers)
			continue
		}
		if _, recorded := rig.reached.n[path]; v.IsNil() || !recorded {
			sort.Strings(handlers)
			missing = append(missing, path+" (answered without by "+strings.Join(handlers, ", ")+")")
		}
	}
	sort.Strings(missing)
	for _, m := range missing {
		t.Errorf("the sweep's rig has no recording fake for Deps.%s: add one in wireRecordingDeps", m)
	}
}
