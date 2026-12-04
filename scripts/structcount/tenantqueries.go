package main

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"regexp"
	"sort"

	"golang.org/x/tools/go/packages"
)

// gormFinishers are the methods of *gorm.DB that run a read, an update or a
// delete. Inserts (Create, CreateInBatches) are not here: a tenant handle
// writes the tenant on the row and the dynamic check and the column's CHECK
// refuse one that does not (ADR 0094 decisions 5 and 6).
var gormFinishers = map[string]bool{
	"First": true, "Take": true, "Last": true, "Find": true, "FindInBatches": true,
	"FirstOrInit": true, "FirstOrCreate": true, "Count": true, "Pluck": true,
	"Scan": true, "Row": true, "Rows": true, "Delete": true, "Save": true,
	"Update": true, "Updates": true, "UpdateColumn": true, "UpdateColumns": true,
}

// tenantQueries counts, over the package in dir, the statements that read,
// update or delete rows of a tenant-owned entity type (entities) without
// going through a tenant helper (helpers): a call of a gorm.DB finisher
// whose destination, or whose Model further up the chain, is one of the
// entity types (a struct, a pointer to one, a slice of them), while no call
// in the chain is one of the helper functions or methods of the package. A
// chain that starts from a local variable is followed to every value
// assigned to it. Files whose base name matches skip are not read (the
// helpers themselves, the migrations). It loads the package with go/types,
// once without build tags and once with tags when it is not empty, and
// counts a statement once if both builds hold it. report gets each one.
//
// Tenant child tables (ADR 0099 decision 2) are in children: they store no
// tenant, so a helper that adds `tenant_id = ?` does not scope them. A
// statement on a child counts unless its chain calls one of that child's
// helpers in childHelpers (by type), the handle methods that bind the parent
// rows the handle read: a helper of one child does not scope another.
//
// This is the static layer of ADR 0094 decision 5 for the GORM forms that
// do not name the table in text: `tx.First(&u, id)`, `Find(&users)`,
// `Model(&user).Update(...)`. Table names written in SQL text or in Table()
// are counted by text (scripts/check_architecture.sh, tenant_table_hits).
func tenantQueries(dir string, entities, helpers, children map[string]bool, childHelpers map[string]map[string]bool, skip *regexp.Regexp, tags string, report func(string)) (int, error) {
	found := map[string]bool{}
	for typ := range childHelpers {
		if !children[typ] {
			return 0, fmt.Errorf("child-table helpers for %s, which is not a child type", typ)
		}
	}
	builds := []string{""}
	if tags != "" {
		builds = append(builds, tags)
	}
	for _, build := range builds {
		cfg := &packages.Config{
			Mode: packages.NeedName | packages.NeedFiles | packages.NeedSyntax | packages.NeedTypes | packages.NeedTypesInfo,
			Dir:  dir,
			// The server is built for Linux; the cluster runtime's files
			// are Linux-only.
			Env: append(os.Environ(), "GOOS=linux", "CGO_ENABLED=0"),
		}
		if build != "" {
			cfg.BuildFlags = []string{"-tags=" + build}
		}
		pkgs, err := packages.Load(cfg, ".")
		if err != nil {
			return 0, err
		}
		if len(pkgs) != 1 {
			return 0, fmt.Errorf("%s: want one package, got %d", dir, len(pkgs))
		}
		pkg := pkgs[0]
		if len(pkg.Errors) > 0 {
			return 0, fmt.Errorf("%s does not type-check: %v", dir, pkg.Errors[0])
		}
		for _, list := range []map[string]bool{entities, children} {
			for _, name := range sortedKeys(list) {
				if entities[name] && children[name] {
					return 0, fmt.Errorf("entity type %s is both tenant-owned and a child table", name)
				}
				if obj, ok := pkg.Types.Scope().Lookup(name).(*types.TypeName); !ok || obj == nil {
					return 0, fmt.Errorf("entity type %s not found in %s", name, dir)
				}
			}
		}
		for _, file := range pkg.Syntax {
			path := pkg.Fset.Position(file.Pos()).Filename
			if skip != nil && skip.MatchString(filepath.Base(path)) {
				continue
			}
			q := &queryScan{pkg: pkg, entities: entities, helpers: helpers, children: children, childHelpers: childHelpers, assigned: assignments(file, pkg.TypesInfo)}
			ast.Inspect(file, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				if what := q.unscoped(call); what != "" {
					pos := pkg.Fset.Position(call.Pos())
					found[fmt.Sprintf("%s:%d: %s", filepath.Base(pos.Filename), pos.Line, what)] = true
				}
				return true
			})
		}
	}
	lines := sortedKeys(found)
	for _, line := range lines {
		report(line)
	}
	return len(lines), nil
}

type queryScan struct {
	pkg      *packages.Package
	entities map[string]bool
	helpers  map[string]bool
	// children are the tenant child tables, each scoped only by its own
	// helpers in childHelpers.
	children     map[string]bool
	childHelpers map[string]map[string]bool
	// assigned is every value assigned to each local variable of the file.
	assigned map[types.Object][]ast.Expr
}

// unscoped names the entity a finisher call reads or changes outside the
// helpers, or is empty.
func (q *queryScan) unscoped(call *ast.CallExpr) string {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || !gormFinishers[sel.Sel.Name] || !q.isGormMethod(sel) {
		return ""
	}
	entity := ""
	for _, arg := range call.Args {
		if e := q.entityOf(arg); e != "" {
			entity = e
		}
	}
	if e := q.modelInChain(sel.X, map[types.Object]bool{}); e != "" {
		entity = e
	}
	if entity == "" {
		return ""
	}
	helpers, which := q.helpers, "tenant"
	if q.children[entity] {
		helpers, which = q.childHelpers[entity], entity+" child-table"
	}
	if q.scoped(sel.X, map[types.Object]bool{}, helpers) {
		return ""
	}
	return fmt.Sprintf("%s on %s outside the %s helpers", sel.Sel.Name, entity, which)
}

func (q *queryScan) isGormMethod(sel *ast.SelectorExpr) bool {
	s, ok := q.pkg.TypesInfo.Selections[sel]
	if !ok {
		return false
	}
	fn, ok := s.Obj().(*types.Func)
	if !ok {
		return false
	}
	recv := fn.Type().(*types.Signature).Recv()
	if recv == nil {
		return false
	}
	t := recv.Type()
	if p, ok := t.(*types.Pointer); ok {
		t = p.Elem()
	}
	named, ok := t.(*types.Named)
	return ok && named.Obj().Name() == "DB" && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == "gorm.io/gorm"
}

// entityOf names the entity type of e's type: the type itself, behind
// pointers, in a slice or an array.
func (q *queryScan) entityOf(e ast.Expr) string {
	t := q.pkg.TypesInfo.TypeOf(e)
	for t != nil {
		switch u := t.(type) {
		case *types.Pointer:
			t = u.Elem()
			continue
		case *types.Slice:
			t = u.Elem()
			continue
		case *types.Array:
			t = u.Elem()
			continue
		case *types.Named:
			if u.Obj().Pkg() == q.pkg.Types && (q.entities[u.Obj().Name()] || q.children[u.Obj().Name()]) {
				return u.Obj().Name()
			}
		}
		return ""
	}
	return ""
}

// modelInChain names the entity of a Model call in the chain that builds e.
func (q *queryScan) modelInChain(e ast.Expr, visiting map[types.Object]bool) string {
	found := ""
	q.walkChain(e, visiting, func(call *ast.CallExpr, name string) {
		if name == "Model" && len(call.Args) == 1 {
			if m := q.entityOf(call.Args[0]); m != "" {
				found = m
			}
		}
	})
	return found
}

// scoped reports whether the chain that builds e calls one of helpers. A
// chain that starts from a local variable is scoped only when every value
// assigned to it is.
func (q *queryScan) scoped(e ast.Expr, visiting map[types.Object]bool, helpers map[string]bool) bool {
	switch x := ast.Unparen(e).(type) {
	case *ast.CallExpr:
		if q.isHelper(x.Fun, helpers) {
			return true
		}
		if sel, ok := x.Fun.(*ast.SelectorExpr); ok {
			return q.scoped(sel.X, visiting, helpers)
		}
		return false
	case *ast.SelectorExpr:
		return q.scoped(x.X, visiting, helpers)
	case *ast.Ident:
		obj := q.pkg.TypesInfo.Uses[x]
		values := q.assigned[obj]
		if obj == nil || len(values) == 0 {
			return false
		}
		// A value built from the variable itself (q = q.Where(...)) adds
		// nothing: the variable's other values decide.
		if visiting[obj] {
			return true
		}
		visiting[obj] = true
		defer delete(visiting, obj)
		for _, v := range values {
			if v == nil || !q.scoped(v, visiting, helpers) {
				return false
			}
		}
		return true
	}
	return false
}

// walkChain calls fn for every method or function call in the chain that
// builds e, following local variables to the values assigned to them.
func (q *queryScan) walkChain(e ast.Expr, visiting map[types.Object]bool, fn func(*ast.CallExpr, string)) {
	switch x := ast.Unparen(e).(type) {
	case *ast.CallExpr:
		switch f := x.Fun.(type) {
		case *ast.SelectorExpr:
			fn(x, f.Sel.Name)
			q.walkChain(f.X, visiting, fn)
		case *ast.Ident:
			fn(x, f.Name)
		}
	case *ast.SelectorExpr:
		q.walkChain(x.X, visiting, fn)
	case *ast.Ident:
		obj := q.pkg.TypesInfo.Uses[x]
		if obj == nil || visiting[obj] {
			return
		}
		visiting[obj] = true
		defer delete(visiting, obj)
		for _, v := range q.assigned[obj] {
			if v != nil {
				q.walkChain(v, visiting, fn)
			}
		}
	}
}

// isHelper reports whether fun names a function or method of the package
// listed in helpers.
func (q *queryScan) isHelper(fun ast.Expr, helpers map[string]bool) bool {
	var id *ast.Ident
	switch f := fun.(type) {
	case *ast.Ident:
		id = f
	case *ast.SelectorExpr:
		id = f.Sel
	default:
		return false
	}
	obj, ok := q.pkg.TypesInfo.Uses[id].(*types.Func)
	return ok && obj.Pkg() == q.pkg.Types && helpers[obj.Name()]
}

// assignments maps each local variable of file to every value assigned to
// it with = or :=, or in its var declaration. A parameter or a result gets
// a nil value too: what it starts with is not known to be scoped.
func assignments(file *ast.File, info *types.Info) map[types.Object][]ast.Expr {
	out := map[types.Object][]ast.Expr{}
	add := func(lhs ast.Expr, rhs ast.Expr) {
		id, ok := lhs.(*ast.Ident)
		if !ok {
			return
		}
		obj := info.Defs[id]
		if obj == nil {
			obj = info.Uses[id]
		}
		if v, ok := obj.(*types.Var); ok && !v.IsField() && v.Parent() != v.Pkg().Scope() {
			out[obj] = append(out[obj], rhs)
		}
	}
	ast.Inspect(file, func(n ast.Node) bool {
		switch s := n.(type) {
		case *ast.AssignStmt:
			if (s.Tok == token.DEFINE || s.Tok == token.ASSIGN) && len(s.Lhs) == len(s.Rhs) {
				for i := range s.Lhs {
					add(s.Lhs[i], s.Rhs[i])
				}
			}
		case *ast.ValueSpec:
			if len(s.Names) == len(s.Values) {
				for i := range s.Names {
					add(s.Names[i], s.Values[i])
				}
			}
		case *ast.FuncType:
			for _, list := range []*ast.FieldList{s.Params, s.Results} {
				if list == nil {
					continue
				}
				for _, f := range list.List {
					for _, name := range f.Names {
						add(name, nil)
					}
				}
			}
		}
		return true
	})
	return out
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
