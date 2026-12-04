//go:build tenantguard

package store

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
)

// The tables the dynamic check of ADR 0094 decision 5 knows: the
// tenant-owned ones (tenantOwnedTables) and the tenant child tables with
// their parents (tenantChildTables, ADR 0099 decision 2), checked once at
// start and held as one immutable value. The check's own tests swap in a set
// with fixture tables (useGuardTables in the tests).

// guardTables is what the check knows of the tables: the tenant-owned ones
// and the child tables, with the patterns that find their names in SQL.
type guardTables struct {
	owned     map[string]bool
	children  map[string]tenantChildTable
	ownedName *regexp.Regexp
	anyName   *regexp.Regexp
	// childName finds one child's name; qualified a column qualified by
	// one guarded table (`users.id`), which names a column, not a read.
	childName map[string]*regexp.Regexp
	qualified map[string]*regexp.Regexp
	// For raw SQL on a child (tenant_guard_raw.go), over lowercased SQL:
	// childRef a reference to it as a table after FROM, JOIN or UPDATE (the
	// name is group 1), childBare every word that is its name, childInsert
	// an insert into it, keyColumn each of its key columns as a word.
	childRef    map[string]*regexp.Regexp
	childBare   map[string]*regexp.Regexp
	childInsert map[string]*regexp.Regexp
	keyColumn   map[string]map[string]*regexp.Regexp
}

var guardTablesNow atomic.Pointer[guardTables]

func init() {
	g, err := newGuardTables(tenantOwnedTables, tenantChildTables)
	if err != nil {
		panic(err)
	}
	guardTablesNow.Store(g)
}

func guarded() *guardTables { return guardTablesNow.Load() }

// guards reports whether name is a tenant-owned or a tenant child table.
func (g *guardTables) guards(name string) bool {
	_, child := g.children[name]
	return g.owned[name] || child
}

// namesGuarded reports whether a table name, in any case and quoted or
// not (SQLite reads table names so), is a tenant-owned or a tenant child
// table.
func (g *guardTables) namesGuarded(name string) bool {
	return g.guards(strings.ToLower(strings.Trim(strings.TrimSpace(name), "`\"[]")))
}

// mentions reports whether sql names a guarded table other than in a
// column qualified by one of own (`users.id` in a statement on users).
func (g *guardTables) mentions(sql string, own []string) bool {
	for _, t := range own {
		if re := g.qualified[t]; re != nil {
			sql = re.ReplaceAllString(sql, "$1")
		}
	}
	return g.anyName.MatchString(sql)
}

// childrenNamedIn lists the child tables sql names, by name.
func (g *guardTables) childrenNamedIn(sql string) []tenantChildTable {
	var out []tenantChildTable
	for name, re := range g.childName {
		if re.MatchString(sql) {
			out = append(out, g.children[name])
		}
	}
	slices.SortFunc(out, func(a, b tenantChildTable) int { return strings.Compare(a.table, b.table) })
	return out
}

func tableNamePattern(names []string) *regexp.Regexp {
	if len(names) == 0 {
		return regexp.MustCompile(`[^\s\S]`) // matches nothing
	}
	quoted := make([]string, len(names))
	for i, n := range names {
		quoted[i] = regexp.QuoteMeta(n)
	}
	return regexp.MustCompile("(?i)(^|[^a-z0-9_])[`\"\\[]?(" + strings.Join(quoted, "|") + ")[`\"\\]]?([^a-z0-9_]|$)")
}

// newGuardTables checks the mapping and builds the check's view of it. A
// child is not tenant-owned itself, has at least one key, its keys are
// distinct columns, and every parent is a tenant-owned table: a child takes
// its tenant from a row that stores one.
func newGuardTables(owned []string, children []tenantChildTable) (*guardTables, error) {
	g := &guardTables{owned: map[string]bool{}, children: map[string]tenantChildTable{},
		childName: map[string]*regexp.Regexp{}, qualified: map[string]*regexp.Regexp{},
		childRef: map[string]*regexp.Regexp{}, childBare: map[string]*regexp.Regexp{}, childInsert: map[string]*regexp.Regexp{},
		keyColumn: map[string]map[string]*regexp.Regexp{}}
	for _, t := range owned {
		g.owned[t] = true
	}
	all := slices.Clone(owned)
	for _, c := range children {
		switch {
		case c.table == "":
			return nil, fmt.Errorf("a tenant child table without a name")
		case g.owned[c.table]:
			return nil, fmt.Errorf("%s is both tenant-owned and a tenant child table", c.table)
		case g.guards(c.table):
			return nil, fmt.Errorf("%s is mapped twice", c.table)
		case len(c.keys) == 0:
			return nil, fmt.Errorf("%s names no parent", c.table)
		}
		columns := map[string]bool{}
		for _, k := range c.keys {
			if k.column == "" || columns[k.column] {
				return nil, fmt.Errorf("%s: key column %q is empty or named twice", c.table, k.column)
			}
			columns[k.column] = true
			if len(k.parents) == 0 {
				return nil, fmt.Errorf("%s.%s names no parent table", c.table, k.column)
			}
			for i, p := range k.parents {
				if !g.owned[p] {
					return nil, fmt.Errorf("%s.%s: parent %s is not tenant-owned", c.table, k.column, p)
				}
				if slices.Contains(k.parents[:i], p) {
					return nil, fmt.Errorf("%s.%s: parent %s named twice", c.table, k.column, p)
				}
			}
		}
		g.children[c.table] = c
		g.childName[c.table] = tableNamePattern([]string{c.table})
		name := regexp.QuoteMeta(strings.ToLower(c.table))
		g.childRef[c.table] = regexp.MustCompile(`\b(?:from|join|update)\s+[` + "`" + `"]?(` + name + `)[` + "`" + `"]?(?:[^a-z0-9_.` + "`" + `"]|$)`)
		g.childBare[c.table] = regexp.MustCompile(`\b` + name + `\b`)
		g.keyColumn[c.table] = map[string]*regexp.Regexp{}
		for _, k := range c.keys {
			g.keyColumn[c.table][k.column] = regexp.MustCompile(`\b` + regexp.QuoteMeta(strings.ToLower(k.column)) + `\b`)
		}
		g.childInsert[c.table] = regexp.MustCompile(`\b(?:insert|replace)\b[^;]*\binto\s+[` + "`" + `"]?` + name + `\b`)
		all = append(all, c.table)
	}
	g.ownedName = tableNamePattern(owned)
	g.anyName = tableNamePattern(all)
	for _, t := range all {
		g.qualified[t] = regexp.MustCompile("(?i)(^|[^a-z0-9_])[`\"\\[]?" + regexp.QuoteMeta(t) + "[`\"\\]]?\\.[`\"\\[]?[a-z0-9_*]+[`\"\\]]?")
	}
	return g, nil
}
