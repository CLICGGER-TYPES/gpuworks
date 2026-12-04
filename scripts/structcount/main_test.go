package main

import (
	"fmt"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
)

// The fixture holds every way of hiding state the line-matching ratchet let
// through: several names on one line, a lock by pointer, sync.Map, a map type
// of the package, fields wrapped in an anonymous struct, RPC cases with
// several values or moved to a helper switch, compared with == or keyed in a
// table of handlers on the type or of closures over it, methods on a value
// receiver, a function or another type's method that takes the type. Methods
// in test files, a constructor, and a named subsystem's own fields, handler
// table and methods that do not take the type do not count.
func TestCountSeesHiddenState(t *testing.T) {
	for _, tc := range []struct {
		measure string
		want    int
	}{
		// aMu bMu cMu m1 m2 cache seen nested(+dMu byID) images Mutex
		{"fields", 12},
		// aMu bMu cMu nested.dMu Mutex(embedded)
		{"mutexes", 5},
		// m1 m2 cache seen nested.byID
		{"maps", 5},
		// OnRPC more testOnlyTarget helper route table
		{"methods", 6},
		// Ping Doctor Smoke Restart Upgrade Route Closure
		{"rpcs", 7},
	} {
		got, err := count("testdata/root", "Root", tc.measure)
		if err != nil {
			t.Fatal(err)
		}
		if got != tc.want {
			t.Errorf("%s = %d, want %d", tc.measure, got, tc.want)
		}
	}
}

func TestCountRefusesWhatItCannotMeasure(t *testing.T) {
	for _, tc := range []struct{ dir, typ, measure string }{
		{"testdata/root", "Missing", "fields"},
		{"testdata/root", "uuidSet", "fields"},
		{"testdata/root", "Root", "lines"},
		{"testdata/none", "Root", "fields"},
	} {
		if _, err := count(tc.dir, tc.typ, tc.measure); err == nil {
			t.Errorf("count(%q, %q, %q) succeeded", tc.dir, tc.typ, tc.measure)
		}
	}
}

// Every spelling of a global unique key on a text column counts, and only a
// key that has the tenant_id column is held with the tenant. A line-matching
// count missed several names on one line, a tenant-named index without the
// tenant, a text primary key, an embedded struct and a type in another file;
// it also exempted any field called Hash. Here only the listed Type.Field
// pairs are exempt.
func TestUniqueKeysCountEveryGlobalTextKey(t *testing.T) {
	for _, tc := range []struct {
		typ, exempt string
		want        int
	}{
		// A B C D E F G H
		{"Spellings", "", 8},
		// Both Misnamed (Name has the tenant; Both counts once)
		{"Scoping", "", 2},
		// Email Phone Left Right Login Hash Token Nickname (Counter is an id)
		{"Shapes", "", 8},
		{"Shapes", "Shapes.Token", 7},
		// Slug Raw
		{"Elsewhere", "", 2},
		{"Spellings,Scoping,Shapes,Elsewhere", "Shapes.Token", 19},
		// ByHandle ByAlias ByNull OldPrimary UniqueOne TypeUnique ByPointer
		// Extra.Nick Pointed.Tag
		{"More", "", 9},
		// ID is the implicit primary key, and text
		{"ImplicitID", "", 1},
		// Code has the tenant through column:tenant_id; Other does not, the
		// TenantID beside it is ignored by GORM
		{"TenantColumn", "", 1},
		// name, code, ref, slug, legacy_code and serial, each through one
		// form of DDL: lower case, across lines, quotes escaped in a Go
		// string, a table UNIQUE and a column UNIQUE in a rebuild's
		// temporary table (legacy_code only the DDL has, typed by its SQL
		// type), and a table-level primary key; not the index with
		// tenant_id, the integer keys, or other tables
		{"Ledger", "", 6},
		// Migration and Unknown; Gone and GoneAll are not columns
		{"Ignore", "", 2},
		// Code is the primary key through type:
		{"TypePrimary", "", 1},
		// owner_handle and buyer_handle: prefixed, and embedded twice
		{"Prefixed", "", 2},
		// both indexes merge with the tenant
		{"Merged", "", 0},
		// nick (tag and DDL, once), mail, phone; not role_id
		{"Units", "", 3},
		// concatenated and schema-qualified DDL
		{"Joined", "", 2},
		// Email through the unique index its unnamed index merges with
		{"UnnamedMerge", "", 1},
		// Nick's unnamed unique index merges with the tenant's index
		{"UnnamedTenant", "", 0},
		// a TableName that returns a + of a constant and a literal
		{"Gadget", "", 1},
		// another type's unreadable TableName does not stop this one
		{"Spellings", "", 8},
		// Name, once, though Loop embeds itself
		{"Loop", "", 1},
		// code, through DDL on a table named by a constant of a constant
		{"Chain", "", 1},
		// Twin.Name, TwinView.Name and Alias; twinFrozen is not measured
		{"Twin,TwinView", "", 3},
	} {
		got, err := countWith("testdata/accounts", tc.typ, "uniquekeys", splitSet(tc.exempt))
		if err != nil {
			t.Fatal(err)
		}
		if got != tc.want {
			t.Errorf("uniquekeys(%s, exempt %q) = %d, want %d", tc.typ, tc.exempt, got, tc.want)
		}
	}
	// What it cannot read it refuses: a missing type, a type that is not a
	// struct, an embedded struct of another package or an embedded name that
	// is no type of the package, a unique key on a column it cannot classify,
	// a DDL key on a column neither the type nor the DDL types, another
	// exported type on a measured table, and an exemption that names no
	// column.
	for _, tc := range []struct{ typ, exempt string }{
		{"Builtin", ""},
		{"Phantom", ""},
		{"Twin", ""},
		{"Missing", ""},
		{"notAStruct", ""},
		{"Spellings,Missing", ""},
		{"Foreign", ""},
		{"Opaque", ""},
		{"Shapes", "Shapes.Tokn"},
		// an exemption for a column that no unique key holds is stale
		{"Spellings", "Spellings.NotUnique"},
	} {
		if _, err := countWith("testdata/accounts", tc.typ, "uniquekeys", splitSet(tc.exempt)); err == nil {
			t.Errorf("uniquekeys(%s, exempt %q) succeeded", tc.typ, tc.exempt)
		}
	}
	if _, err := count("testdata/badtable", "Account", "uniquekeys"); err == nil {
		t.Error("uniquekeys succeeded with a TableName that is not a constant")
	}
	if _, err := count("testdata/accounts", "Widget", "uniquekeys"); err == nil {
		t.Error("uniquekeys succeeded for a measured type whose TableName is not a constant")
	}
}

// The ownership measure counts every entity type whose `// Ownership:` line
// is missing, malformed or disagrees with the lists, every child whose
// parents are not entities on the tenant list, every entity in no list or in
// two, and every listed name that is no entity; types without a GORM tag and
// unexported types are not entities.
func TestOwnershipCountsMissingWrongAndUnlistedEntities(t *testing.T) {
	set := func(names ...string) map[string]bool {
		out := map[string]bool{}
		for _, n := range names {
			out[n] = true
		}
		return out
	}
	tenant := set("Account", "Session", "Token", "Gone", "Ledger")
	child := set("Entry", "Grant", "Link", "Event", "Nested", "Step", "Twin", "Odd", "Bare")
	platform := set("Node", "Grouped")
	var found []string
	n, err := ownership("testdata/ownership", tenant, child, platform,
		func(line string) { found = append(found, line) })
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"Bare: no `// Ownership: tenant, from <parent>.` line",
		"Event: parent Missing is no entity type in testdata/ownership",
		"Gone: listed, but no such entity type in testdata/ownership",
		"Ledger: says tenant, from Account, the list says tenant",
		"Link: parent Node is not on the tenant list (a child takes its tenant from a row that stores one)",
		"Nested: parent Entry is not on the tenant list (a child takes its tenant from a row that stores one)",
		"Odd: `// Ownership: tenant, from account.` is none of the ownership forms",
		"Orphan: in no ownership list (ADR 0094 decision 9, ADR 0099 decision 1)",
		"Session: says platform, the list says tenant",
		"Step: says tenant, the list says tenant, from its parent",
		"Token: no `// Ownership: tenant.` line",
		"Twin: names the parent Account twice",
	}
	if n != len(want) || strings.Join(found, "\n") != strings.Join(want, "\n") {
		t.Fatalf("ownership = %d\n%s\nwant %d\n%s", n, strings.Join(found, "\n"), len(want), strings.Join(want, "\n"))
	}
	// Entry (one parent) and Grant (two, by "and") pass; so does a child
	// whose parent is right, whatever its connective.
	for _, ok := range []string{"Entry", "Grant"} {
		for _, line := range found {
			if strings.HasPrefix(line, ok+":") {
				t.Errorf("%s was counted: %s", ok, line)
			}
		}
	}
	// Listed twice is an error of the lists themselves.
	found = nil
	if _, err := ownership("testdata/ownership", set("Account", "Session", "Token", "Orphan", "Node", "Ledger"), set("Entry", "Account"), platform,
		func(line string) { found = append(found, line) }); err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{"Node: in the tenant and the platform list", "Account: in the tenant and the child list"} {
		if !slices.Contains(found, line) {
			t.Errorf("listed twice: %q missing from\n%s", line, strings.Join(found, "\n"))
		}
	}
}

// The tenantqueries measure counts exactly the statements of the fixture
// marked "counted": every read, update and delete of a tenant-owned entity
// whose chain calls no helper (a destination or a Model of the entity, a
// field of it, a variable one of whose values is unscoped, a parameter),
// every one of a child table whose chain calls no child-table helper (a
// tenant helper does not scope a table without tenant_id), and none of the
// scoped forms, inserts or other entities.
//
//	CGO_ENABLED=0 go test -run TestTenantQueriesCountStatementsOutsideTheHelpers ./scripts/structcount/
func TestTenantQueriesCountStatementsOutsideTheHelpers(t *testing.T) {
	var want []string
	for _, file := range []string{"queries.go", "children.go"} {
		src, err := os.ReadFile("testdata/tenantqueries/" + file)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(src), "\n") {
			if strings.HasSuffix(line, "// counted") {
				want = append(want, fmt.Sprintf("%s:%d", file, i+1))
			}
		}
	}
	sort.Strings(want)
	entities := map[string]bool{"User": true, "UserIdentity": true}
	helpers := map[string]bool{"users": true, "credentialOwners": true}
	children := map[string]bool{"Event": true, "Point": true}
	childHelpers := map[string]map[string]bool{"Event": {"events": true}, "Point": {"points": true}}
	var got []string
	n, err := tenantQueries("testdata/tenantqueries", entities, helpers, children, childHelpers, nil, "", func(line string) {
		file, rest, _ := strings.Cut(line, ":")
		at, _, _ := strings.Cut(rest, ":")
		got = append(got, file+":"+at)
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(got)
	if n != len(want) || fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("tenantqueries = %d at %v, want %d at %v", n, got, len(want), want)
	}
	// Without the helpers every statement on the entities counts; without
	// the child-table helper, every statement on the child does.
	if n, err := tenantQueries("testdata/tenantqueries", entities, map[string]bool{}, children, childHelpers, nil, "", func(string) {}); err != nil || n <= len(want) {
		t.Fatalf("with no helpers = %d (%v), want more than %d", n, err, len(want))
	}
	if n, err := tenantQueries("testdata/tenantqueries", entities, helpers, children, nil, nil, "", func(string) {}); err != nil || n != len(want)+3 {
		t.Fatalf("with no child-table helpers = %d (%v), want %d", n, err, len(want)+3)
	}
	// A helper given to every child would scope the statement on Point that
	// goes through Event's helper.
	if n, err := tenantQueries("testdata/tenantqueries", entities, helpers, children,
		map[string]map[string]bool{"Event": {"events": true, "points": true}, "Point": {"points": true, "events": true}}, nil, "", func(string) {}); err != nil || n != len(want)-1 {
		t.Fatalf("with each child's helpers given to both = %d (%v), want %d", n, err, len(want)-1)
	}
	if _, err := tenantQueries("testdata/tenantqueries", entities, helpers, children,
		map[string]map[string]bool{"User": {"users": true}}, nil, "", func(string) {}); err == nil {
		t.Fatal("child-table helpers for a type that is not a child were not an error")
	}
	if _, err := splitPairs("Event:events,points"); err == nil {
		t.Fatal("a -childhelpers item without its type was accepted")
	}
	if got, err := splitPairs("Event:events, Point:points,Event:more"); err != nil || len(got["Event"]) != 2 || !got["Point"]["points"] {
		t.Fatalf("splitPairs = %v (%v)", got, err)
	}
	// A skipped file is not read; an entity the package lacks is an error,
	// and so is a type on both lists.
	if n, err := tenantQueries("testdata/tenantqueries", map[string]bool{"User": true}, map[string]bool{"users": true}, children, childHelpers,
		regexp.MustCompile(`^(queries|children)\.go$`), "", func(string) {}); err != nil || n != 0 {
		t.Fatalf("with the files skipped = %d (%v), want 0", n, err)
	}
	if _, err := tenantQueries("testdata/tenantqueries", map[string]bool{"Account": true}, nil, nil, nil, nil, "", func(string) {}); err == nil {
		t.Fatal("an entity type the package lacks was not an error")
	}
	if _, err := tenantQueries("testdata/tenantqueries", map[string]bool{"Event": true}, nil, children, nil, nil, "", func(string) {}); err == nil {
		t.Fatal("a type both tenant-owned and a child was not an error")
	}
}
