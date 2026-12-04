// Command structcount measures how much state and behaviour one struct type
// carries, for the architecture ratchet (scripts/check_architecture.sh,
// ADR 0066). It parses the package's non-test files and prints one number:
//
//	-measure fields   field names, counting inside anonymous structs (wrapping
//	                  fields in one does not make them leave the type)
//	-measure mutexes  sync.Mutex / sync.RWMutex fields, by value or pointer,
//	                  inside anonymous structs too
//	-measure maps     map fields, sync.Map fields and fields of a map type
//	                  declared in the package, inside anonymous structs too
//	-measure methods  functions with the type as receiver (value or pointer)
//	                  or as a parameter, whatever their own receiver
//	-measure rpcs     distinct proto.RPC* constants the package dispatches on:
//	                  switch case values (a helper switch counts too),
//	                  operands of == and !=, and keys of a map literal whose
//	                  value type names the type or that sits in a function
//	                  taking the type. A method of another type that does
//	                  not take the type is not looked into
//	-measure uniquekeys
//	                  text columns some unique key holds without the tenant,
//	                  over the comma-separated -type list, less the
//	                  Type.Field pairs in -exempt (see uniquekeys.go)
//	-measure ownership
//	                  exported GORM entity types of -dir whose doc comment
//	                  lacks the `// Ownership:` line of ADR 0094 decision
//	                  9.1, or disagrees with -tenant, -child and -platform,
//	                  the comma-separated closed lists of decision 9 as ADR
//	                  0099 decision 1 classifies them; a child's line names
//	                  parents on -tenant (see ownership.go); -v prints each
//	                  one
//	-measure tenantqueries
//	                  reads, updates and deletes of the -type entities in
//	                  -dir (type-checked, also with -tags when set) whose
//	                  GORM chain calls none of the -helpers, in files whose
//	                  base name does not match -skip; statements on the
//	                  -child types (tenant child tables, ADR 0099) count
//	                  unless the chain calls one of that type's helpers in
//	                  -childhelpers, Type:helper pairs: the
//	                  static layer of ADR 0094 decision 5 for statements
//	                  that do not name the table in text (see
//	                  tenantqueries.go); -v prints each one
//
// A field of a named struct type counts once: moving state into a type of
// its own is how it leaves the composition root.
package main

import (
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

func main() {
	dir := flag.String("dir", "", "package directory")
	typ := flag.String("type", "", "struct type name")
	measure := flag.String("measure", "", "fields | mutexes | maps | methods | rpcs | uniquekeys | ownership | tenantqueries")
	exempt := flag.String("exempt", "", "uniquekeys: comma-separated Type.Field pairs not counted")
	tenant := flag.String("tenant", "", "ownership: comma-separated tenant-owned types that store their tenant")
	child := flag.String("child", "", "ownership, tenantqueries: comma-separated tenant child types, which take the tenant from a parent")
	childHelpers := flag.String("childhelpers", "", "tenantqueries: comma-separated Type:helper pairs, the functions and methods that scope a statement on that child type to its parent rows")
	platform := flag.String("platform", "", "ownership: comma-separated platform-owned types")
	helpers := flag.String("helpers", "", "tenantqueries: comma-separated functions and methods that scope a statement to a tenant")
	skip := flag.String("skip", "", "tenantqueries: regular expression of file base names not read")
	tags := flag.String("tags", "", "tenantqueries: build tags of a second build to read")
	verbose := flag.Bool("v", false, "ownership, tenantqueries: print each finding on stderr")
	flag.Parse()
	var n int
	var err error
	report := func(string) {}
	if *verbose {
		report = func(line string) { fmt.Fprintln(os.Stderr, "  "+line) }
	}
	switch *measure {
	case "ownership":
		n, err = ownership(*dir, splitSet(*tenant), splitSet(*child), splitSet(*platform), report)
	case "tenantqueries":
		var skipFiles *regexp.Regexp
		if *skip != "" {
			if skipFiles, err = regexp.Compile(*skip); err != nil {
				break
			}
		}
		var pairs map[string]map[string]bool
		if pairs, err = splitPairs(*childHelpers); err != nil {
			break
		}
		n, err = tenantQueries(*dir, splitSet(*typ), splitSet(*helpers), splitSet(*child), pairs, skipFiles, *tags, report)
	default:
		n, err = countWith(*dir, *typ, *measure, splitSet(*exempt))
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "structcount:", err)
		os.Exit(1)
	}
	fmt.Println(n)
}

func count(dir, typ, measure string) (int, error) {
	return countWith(dir, typ, measure, nil)
}

func countWith(dir, typ, measure string, exempt map[string]bool) (int, error) {
	files, err := parsePackage(dir)
	if err != nil {
		return 0, err
	}
	switch measure {
	case "uniquekeys":
		return uniqueKeys(files, typ, exempt)
	case "methods":
		return countMethods(files, typ), nil
	case "rpcs":
		return countRPCCases(files, typ), nil
	case "fields", "mutexes", "maps":
	default:
		return 0, fmt.Errorf("unknown measure %q", measure)
	}
	types := localTypes(files)
	spec, ok := types[typ]
	if !ok {
		return 0, fmt.Errorf("type %s not found in %s", typ, dir)
	}
	st, ok := spec.Type.(*ast.StructType)
	if !ok {
		return 0, fmt.Errorf("%s is not a struct", typ)
	}
	return countFields(st, measure, types), nil
}

func splitSet(list string) map[string]bool {
	out := map[string]bool{}
	for _, item := range strings.Split(list, ",") {
		if item = strings.TrimSpace(item); item != "" {
			out[item] = true
		}
	}
	return out
}

// splitPairs reads comma-separated Type:name pairs into the names per type.
func splitPairs(list string) (map[string]map[string]bool, error) {
	out := map[string]map[string]bool{}
	for _, item := range strings.Split(list, ",") {
		if item = strings.TrimSpace(item); item == "" {
			continue
		}
		typ, name, ok := strings.Cut(item, ":")
		if !ok || typ == "" || name == "" {
			return nil, fmt.Errorf("%q is not a Type:helper pair", item)
		}
		if out[typ] == nil {
			out[typ] = map[string]bool{}
		}
		out[typ][name] = true
	}
	return out, nil
}

func parsePackage(dir string) ([]*ast.File, error) {
	paths, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		return nil, err
	}
	fset := token.NewFileSet()
	var files []*ast.File
	for _, p := range paths {
		if strings.HasSuffix(p, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, p, nil, parser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}
		files = append(files, f)
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("no Go files in %s", dir)
	}
	return files, nil
}

func localTypes(files []*ast.File) map[string]*ast.TypeSpec {
	out := map[string]*ast.TypeSpec{}
	for _, f := range files {
		for _, d := range f.Decls {
			g, ok := d.(*ast.GenDecl)
			if !ok || g.Tok != token.TYPE {
				continue
			}
			for _, s := range g.Specs {
				ts := s.(*ast.TypeSpec)
				out[ts.Name.Name] = ts
			}
		}
	}
	return out
}

func countFields(st *ast.StructType, measure string, types map[string]*ast.TypeSpec) int {
	n := 0
	for _, f := range st.Fields.List {
		names := len(f.Names)
		if names == 0 {
			names = 1 // embedded
		}
		t := f.Type
		if star, ok := t.(*ast.StarExpr); ok {
			t = star.X
		}
		if inner, ok := t.(*ast.StructType); ok {
			n += names * countFields(inner, measure, types)
			if measure == "fields" {
				n += names
			}
			continue
		}
		switch measure {
		case "fields":
			n += names
		case "mutexes":
			if isSync(t, "Mutex") || isSync(t, "RWMutex") {
				n += names
			}
		case "maps":
			if isMap(t, types) {
				n += names
			}
		}
	}
	return n
}

func isSync(t ast.Expr, name string) bool {
	sel, ok := t.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	return ok && pkg.Name == "sync" && sel.Sel.Name == name
}

func isMap(t ast.Expr, types map[string]*ast.TypeSpec) bool {
	switch t := t.(type) {
	case *ast.MapType:
		return true
	case *ast.SelectorExpr:
		return isSync(t, "Map")
	case *ast.Ident:
		if spec, ok := types[t.Name]; ok {
			_, isMapType := spec.Type.(*ast.MapType)
			return isMapType
		}
	}
	return false
}

func countMethods(files []*ast.File, typ string) int {
	n := 0
	for _, f := range files {
		for _, d := range f.Decls {
			if fn, ok := d.(*ast.FuncDecl); ok && takes(fn, typ) {
				n++
			}
		}
	}
	return n
}

// takes reports whether fn has typ as its receiver or as a parameter.
func takes(fn *ast.FuncDecl, typ string) bool {
	for _, list := range []*ast.FieldList{fn.Recv, fn.Type.Params} {
		if list == nil {
			continue
		}
		for _, field := range list.List {
			if mentions(field.Type, typ) {
				return true
			}
		}
	}
	return false
}

// mentions reports whether a type expression names typ.
func mentions(expr ast.Expr, typ string) bool {
	found := false
	ast.Inspect(expr, func(node ast.Node) bool {
		if id, ok := node.(*ast.Ident); ok && id.Name == typ {
			found = true
		}
		return !found
	})
	return found
}

func countRPCCases(files []*ast.File, typ string) int {
	seen := map[string]bool{}
	see := func(e ast.Expr) {
		sel, ok := e.(*ast.SelectorExpr)
		if !ok {
			return
		}
		if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "proto" && strings.HasPrefix(sel.Sel.Name, "RPC") {
			seen[sel.Sel.Name] = true
		}
	}
	// inspect counts the RPCs dispatched under root. anyMap is set inside a
	// function that takes typ, where a table of closures reaches it too.
	inspect := func(root ast.Node, anyMap bool) {
		ast.Inspect(root, func(node ast.Node) bool {
			switch n := node.(type) {
			case *ast.CaseClause:
				for _, e := range n.List {
					see(e)
				}
			case *ast.BinaryExpr:
				if n.Op == token.EQL || n.Op == token.NEQ {
					see(n.X)
					see(n.Y)
				}
			case *ast.CompositeLit:
				if m, ok := n.Type.(*ast.MapType); ok && (anyMap || mentions(m.Value, typ)) {
					for _, e := range n.Elts {
						if kv, ok := e.(*ast.KeyValueExpr); ok {
							see(kv.Key)
						}
					}
				}
			}
			return true
		})
	}
	for _, f := range files {
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			switch {
			case !ok:
				inspect(d, false)
			case takes(fn, typ):
				inspect(fn, true)
			case fn.Recv == nil:
				inspect(fn, false)
			}
			// A method of another type that does not take typ dispatches
			// that type's own RPCs.
		}
	}
	return len(seen)
}
