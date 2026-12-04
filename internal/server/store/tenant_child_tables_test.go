//go:build tenantguard

package store

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"

	"gorm.io/gorm/schema"
)

// childOwnershipLine reads the `// Ownership: tenant, from P.` line of a
// tenant child table (ADR 0099 decision 2): `P and Q` is two foreign keys,
// one to each parent; `P or Q` is one key whose parent row is in either.
var childOwnershipLine = regexp.MustCompile(`(?m)^Ownership: tenant, from ([A-Z][A-Za-z0-9_]*)(?: (and|or) ([A-Z][A-Za-z0-9_]*))?\.$`)

// childEntities are the store's child types and their parents, by name, so
// the test can find their tables. The test fails when a type's comment
// names a child or a parent missing here.
var childEntities = map[string]any{
	// Children.
	"DeploymentNodeRequirement": DeploymentNodeRequirement{},
	"LifecycleSchedule":         LifecycleSchedule{},
	"InstanceEvent":             InstanceEvent{},
	"InstanceModelFile":         InstanceModelFile{},
	"BenchmarkPoint":            BenchmarkPoint{},
	"BatchMetadata":             BatchMetadata{},
	"APIKeyDeployment":          APIKeyDeployment{},
	"NoticeRead":                NoticeRead{},
	// Their parents.
	"Deployment":        Deployment{},
	"DeletedDeployment": DeletedDeployment{},
	"Instance":          Instance{},
	"BenchmarkRun":      BenchmarkRun{},
	"Batch":             Batch{},
	"APIKey":            APIKey{},
	"User":              User{},
}

// A child's shape: its table and, per key, the parent tables it points into.
type childShape struct {
	table string
	keys  [][]string // parent tables per key, sorted
}

func shapeOf(c tenantChildTable) childShape {
	out := childShape{table: c.table}
	for _, k := range c.keys {
		out.keys = append(out.keys, slices.Sorted(slices.Values(k.parents)))
	}
	sort.Slice(out.keys, func(i, j int) bool { return strings.Join(out.keys[i], ",") < strings.Join(out.keys[j], ",") })
	return out
}

// The dynamic check's child mapping (tenantChildTables) agrees with the
// entities' comments: every mapped child is a type whose comment says
// `tenant, from ...`, with one key per parent for `and`, one key with both
// parents for `or`, and one key with its one parent otherwise. A child
// joins the mapping in step 3 of ADR 0099, a group at a time, so a child
// may be unmapped; until then this records which are. The parents of a
// mapped child are tenant-owned (newGuardTables checks it at start).
//
//	CGO_ENABLED=0 go test -tags tenantguard -run TestTenantChildTablesAgreeWithTheEntityComments ./internal/server/store/
func TestTenantChildTablesAgreeWithTheEntityComments(t *testing.T) {
	paths, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	comments := map[string][]string{} // child type -> [first, join, second]
	for _, p := range paths {
		if strings.HasSuffix(p, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, p, nil, parser.ParseComments|parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			g, ok := d.(*ast.GenDecl)
			if !ok || g.Tok != token.TYPE {
				continue
			}
			for _, s := range g.Specs {
				ts := s.(*ast.TypeSpec)
				doc := ts.Doc
				if doc == nil && len(g.Specs) == 1 {
					doc = g.Doc
				}
				if doc == nil {
					continue
				}
				if m := childOwnershipLine.FindStringSubmatch(doc.Text()); m != nil {
					comments[ts.Name.Name] = m[1:]
				}
			}
		}
	}
	if len(comments) == 0 {
		t.Fatal("no entity says `Ownership: tenant, from ...`; the comments are what this test reads")
	}

	cache := &sync.Map{}
	tableOf := func(name string) string {
		t.Helper()
		v, ok := childEntities[name]
		if !ok {
			t.Fatalf("%s is named by a child's ownership comment but missing from childEntities", name)
		}
		s, err := schema.Parse(v, cache, schema.NamingStrategy{})
		if err != nil {
			t.Fatal(err)
		}
		return s.Table
	}
	want := map[string]childShape{}
	for child, m := range comments {
		shape := childShape{table: tableOf(child)}
		switch m[1] {
		case "and":
			shape.keys = [][]string{{tableOf(m[0])}, {tableOf(m[2])}}
		case "or":
			shape.keys = [][]string{slices.Sorted(slices.Values([]string{tableOf(m[0]), tableOf(m[2])}))}
		default:
			shape.keys = [][]string{{tableOf(m[0])}}
		}
		sort.Slice(shape.keys, func(i, j int) bool { return strings.Join(shape.keys[i], ",") < strings.Join(shape.keys[j], ",") })
		want[shape.table] = shape
	}
	// The comments of today: two children with two parents, each form once.
	if got := want["api_key_deployments"]; len(got.keys) != 2 {
		t.Errorf("api_key_deployments = %+v, want two keys (from APIKey and Deployment)", got)
	}
	if got := want["instance_events"]; len(got.keys) != 1 || len(got.keys[0]) != 2 {
		t.Errorf("instance_events = %+v, want one key with two parents (from Deployment or DeletedDeployment)", got)
	}

	problems, unmapped := compareChildMapping(tenantChildTables, want)
	for _, p := range problems {
		t.Error(p)
	}
	// Until step 3 moves a group onto the handles, its children stay out of
	// the mapping; this list only shrinks.
	if strings.Join(unmapped, ",") != "api_key_deployments,batch_metadata,benchmark_points,deployment_node_requirements,instance_events,instance_model_files,lifecycle_schedules,notice_reads" {
		t.Errorf("children not yet in tenantChildTables = %v; when a group joins, take it off this list", unmapped)
	}

	// A mapping that disagrees with the comments is caught: a key too few,
	// a parent missing from an `or` key, and a table no comment names.
	key := func(column string, parents ...string) tenantParentKey {
		return tenantParentKey{column: column, parents: parents}
	}
	problems, _ = compareChildMapping([]tenantChildTable{
		{table: "api_key_deployments", keys: []tenantParentKey{key("api_key_id", "api_keys")}},
		{table: "instance_events", keys: []tenantParentKey{key("deployment_id", "deployments")}},
		{table: "deployments", keys: []tenantParentKey{key("id", "users")}},
	}, want)
	if len(problems) != 3 {
		t.Errorf("a wrong mapping gave %d problems, want 3:\n%s", len(problems), strings.Join(problems, "\n"))
	}
}

// compareChildMapping lists where mapping disagrees with the children the
// comments describe (want, by table), and the children it does not map yet.
func compareChildMapping(mapping []tenantChildTable, want map[string]childShape) (problems, unmapped []string) {
	mapped := map[string]bool{}
	for _, c := range mapping {
		mapped[c.table] = true
		w, ok := want[c.table]
		if !ok {
			problems = append(problems, "the mapping names "+c.table+", which no entity's comment calls a child")
			continue
		}
		if got := shapeOf(c); !slices.EqualFunc(got.keys, w.keys, slices.Equal) {
			problems = append(problems, fmt.Sprintf("the mapping gives %s the parents %v, its comment says %v", c.table, got.keys, w.keys))
		}
	}
	for table := range want {
		if !mapped[table] {
			unmapped = append(unmapped, table)
		}
	}
	sort.Strings(unmapped)
	return problems, unmapped
}
