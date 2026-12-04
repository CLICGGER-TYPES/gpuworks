package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// ownershipAny finds the `// Ownership:` line ADR 0094 decision 9.1 puts in
// the doc comment of every core entity type; ownershipForm reads it. The line
// says one of:
//
//	Ownership: tenant.                    tenant data that stores tenant_id
//	Ownership: platform.                  platform data
//	Ownership: tenant, from P.            a tenant child table (ADR 0099
//	Ownership: tenant, from P and Q.      decision 2): no tenant_id, the
//	Ownership: tenant, from P or Q.       tenant is the parent row's
//
// "and" names two foreign keys, each to its own parent (both parents hold
// the row); "or" names one foreign key whose parent row is in either table.
var (
	ownershipAny  = regexp.MustCompile(`(?m)^Ownership:.*$`)
	ownershipForm = regexp.MustCompile(`^Ownership: (?:(tenant|platform)|tenant, from ([A-Z][A-Za-z0-9_]*)(?: (and|or) ([A-Z][A-Za-z0-9_]*))?)\.$`)
)

// ownershipClaim is what one entity's `// Ownership:` line says.
type ownershipClaim struct {
	kind    string // "tenant", "platform" or "child"; "" when there is no line
	parents []string
	join    string // "and" or "or" between two parents
	bad     string // the line, when it is not one of the forms
}

func readOwnership(doc *ast.CommentGroup) ownershipClaim {
	if doc == nil {
		return ownershipClaim{}
	}
	line := ownershipAny.FindString(doc.Text())
	if line == "" {
		return ownershipClaim{}
	}
	m := ownershipForm.FindStringSubmatch(line)
	switch {
	case m == nil:
		return ownershipClaim{bad: line}
	case m[1] != "":
		return ownershipClaim{kind: m[1]}
	case m[4] != "":
		return ownershipClaim{kind: "child", parents: []string{m[2], m[4]}, join: m[3]}
	}
	return ownershipClaim{kind: "child", parents: []string{m[2]}}
}

func (c ownershipClaim) String() string {
	if c.kind == "child" {
		return "tenant, from " + strings.Join(c.parents, " "+c.join+" ")
	}
	return c.kind
}

// ownership counts, over the package in dir, the exported struct types that
// carry a GORM tag and whose `// Ownership:` line is missing, is not one of
// the forms above, or disagrees with the closed lists of ADR 0094 decision 9
// as ADR 0099 decision 1 classifies them: tenant names the tenant data that
// stores its tenant, child the tenant child tables, platform the platform
// data. A child's line names its parents, and each parent must be an entity
// of this package on the tenant list: a child takes its tenant from a row
// that stores one. A type in no list, or in two, counts too, and so does a
// listed name that is no entity here. It reports each finding.
//
// A type is an entity when one of its fields carries a gorm:"..." tag; types
// without such a tag (DTO-like structs, scan targets) are not tables.
func ownership(dir string, tenant, child, platform map[string]bool, report func(string)) (int, error) {
	paths, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		return 0, err
	}
	fset := token.NewFileSet()
	found := map[string]bool{}
	claims := map[string]ownershipClaim{}
	var problems []string
	for _, p := range paths {
		if strings.HasSuffix(p, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, p, nil, parser.ParseComments|parser.SkipObjectResolution)
		if err != nil {
			return 0, err
		}
		for _, d := range f.Decls {
			g, ok := d.(*ast.GenDecl)
			if !ok || g.Tok != token.TYPE {
				continue
			}
			for _, s := range g.Specs {
				ts := s.(*ast.TypeSpec)
				st, ok := ts.Type.(*ast.StructType)
				if !ok || !ts.Name.IsExported() || !hasGormTag(st) {
					continue
				}
				doc := ts.Doc
				if doc == nil && len(g.Specs) == 1 {
					doc = g.Doc
				}
				found[ts.Name.Name] = true
				claims[ts.Name.Name] = readOwnership(doc)
			}
		}
	}
	for name, got := range claims {
		var lists []string
		for _, l := range []struct {
			name string
			set  map[string]bool
		}{{"tenant", tenant}, {"child", child}, {"platform", platform}} {
			if l.set[name] {
				lists = append(lists, l.name)
			}
		}
		if len(lists) == 0 {
			problems = append(problems, name+": in no ownership list (ADR 0094 decision 9, ADR 0099 decision 1)")
			continue
		}
		if len(lists) > 1 {
			problems = append(problems, name+": in the "+strings.Join(lists, " and the ")+" list")
			continue
		}
		want := lists[0]
		switch {
		case got.bad != "":
			problems = append(problems, fmt.Sprintf("%s: `// %s` is none of the ownership forms", name, got.bad))
		case got.kind == "" && want == "child":
			problems = append(problems, name+": no `// Ownership: tenant, from <parent>.` line")
		case got.kind == "":
			problems = append(problems, name+": no `// Ownership: "+want+".` line")
		case got.kind != want && want == "child":
			problems = append(problems, fmt.Sprintf("%s: says %s, the list says tenant, from its parent", name, got))
		case got.kind != want:
			problems = append(problems, fmt.Sprintf("%s: says %s, the list says %s", name, got, want))
		case want == "child":
			if len(got.parents) == 2 && got.parents[0] == got.parents[1] {
				problems = append(problems, name+": names the parent "+got.parents[0]+" twice")
				break
			}
			for _, p := range got.parents {
				switch {
				case !found[p]:
					problems = append(problems, name+": parent "+p+" is no entity type in "+dir)
				case !tenant[p]:
					problems = append(problems, name+": parent "+p+" is not on the tenant list (a child takes its tenant from a row that stores one)")
				}
			}
		}
	}
	// A listed name that is not an entity here is a stale list entry; only
	// names that belong to this package are expected, so the caller passes
	// the lists for this package alone.
	for _, list := range []map[string]bool{tenant, child, platform} {
		for name := range list {
			if !found[name] {
				problems = append(problems, name+": listed, but no such entity type in "+dir)
			}
		}
	}
	sort.Strings(problems)
	for _, p := range problems {
		report(p)
	}
	return len(problems), nil
}

func hasGormTag(st *ast.StructType) bool {
	for _, f := range st.Fields.List {
		if f.Tag != nil && strings.Contains(f.Tag.Value, `gorm:"`) {
			return true
		}
	}
	return false
}
