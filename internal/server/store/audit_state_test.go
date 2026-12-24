package store

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/auditlog"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

func TestAuditStateValues(t *testing.T) {
	var off *auditState
	if off.enabled() || off.bound() != nil {
		t.Error("the state bound from off is not off")
	}
	on := newAuditState(OpenOptions{Audit: true})
	if !on.enabled() || on.inner {
		t.Errorf("on = %+v", on)
	}
	inner := on.bound()
	if !inner.enabled() || !inner.inner || on.inner {
		t.Errorf("bound = %+v, from %+v", inner, on)
	}
	if again := inner.bound(); !again.inner {
		t.Errorf("bound twice = %+v", again)
	}
}

// Only OpenWith with the switch turns audit on; every other way to a store
// leaves it off, and a scheduling transaction's store is bound.
func TestAuditIsOffOnEveryOtherStore(t *testing.T) {
	plain := newTestStore(t)
	defer plain.Close()
	normal, err := openRawMemory(t, "normal").DB()
	if err != nil {
		t.Fatal(err)
	}
	scheduling, err := openRawMemory(t, "scheduling").DB()
	if err != nil {
		t.Fatal(err)
	}
	replicated, err := OpenReplicated(t.Context(), normal, scheduling, bus.New(), RuntimeBackend{})
	if err != nil {
		t.Fatal(err)
	}
	path, db := databaseThrough(t, LatestMigration(false))
	closeGorm(t, db)
	migrated, err := OpenRuntimeForMigration(t.Context(), path, bus.New(), RuntimeBackend{})
	if err != nil {
		t.Fatal(err)
	}
	defer migrated.Close()
	for name, s := range map[string]*Store{"OpenWith": plain, "OpenReplicated": replicated, "openForMigration": migrated} {
		if s.audit != nil || s.keepsAudit() {
			t.Errorf("%s: audit is on", name)
		}
	}
	if (&Store{}).keepsAudit() {
		t.Error("a zero store keeps audit events")
	}

	on := newAuditStore(t)
	if !on.keepsAudit() || on.audit.inner {
		t.Errorf("a store opened with audit = %+v", on.audit)
	}
	for _, c := range []struct {
		s     *Store
		bound bool
	}{{plain, false}, {on, true}} {
		if err := c.s.WithSchedulingTx(t.Context(), func(tx *SchedulingTx) error {
			if state := tx.store.audit; state.enabled() != c.bound || (c.bound && !state.inner) {
				t.Errorf("scheduling store state = %+v, want bound %v", state, c.bound)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}

// fixtureStorage is an audit storage outside the main database.
type fixtureStorage struct {
	auditlog.Storage
	transactional bool
	chain         bool
}

func (s fixtureStorage) Capabilities() auditlog.Capabilities {
	return auditlog.Capabilities{Transactional: s.transactional, Chain: s.chain}
}

type txFixtureStorage struct{ fixtureStorage }

func (txFixtureStorage) appendAuditTx(context.Context, *gorm.DB, []auditlog.Event, time.Time) error {
	return nil
}

func TestAuditOptionsAreValidated(t *testing.T) {
	outside, transactional := fixtureStorage{}, fixtureStorage{transactional: true}
	for name, c := range map[string]struct {
		o    OpenOptions
		want string
	}{
		"off":                              {OpenOptions{}, ""},
		"main database":                    {OpenOptions{Audit: true}, ""},
		"another storage":                  {OpenOptions{Audit: true, AuditStorage: outside}, ""},
		"a transactional one":              {OpenOptions{Audit: true, AuditStorage: txFixtureStorage{transactional}}, ""},
		"a storage without audit":          {OpenOptions{AuditStorage: outside}, "keeps no audit events"},
		"a chain it cannot verify":         {OpenOptions{Audit: true, AuditStorage: fixtureStorage{chain: true}}, "cannot verify one"},
		"transactional, takes no business": {OpenOptions{Audit: true, AuditStorage: transactional}, "cannot take one"},
	} {
		s, err := OpenWith(memdb.DSN(t, name), bus.New(), c.o)
		if err == nil {
			_ = s.Close()
		}
		if (err == nil) != (c.want == "") || err != nil && !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
}

// The replicated database keeps no audit events yet: every runtime open says
// so before it touches a file.
func TestAuditIsRefusedOnTheReplicatedDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gpuworks.db")
	o := OpenOptions{Audit: true, Backend: RuntimeBackend{database: sqliteRuntimeDatabase{}}}
	for name, open := range map[string]func(context.Context, string, *bus.Bus, OpenOptions) (*Store, error){
		"runtime": OpenRuntimeWith, "expanded runtime": OpenExpandedRuntimeWith, "maintenance": OpenMaintenance,
	} {
		if _, err := open(t.Context(), path, bus.New(), o); err == nil || !strings.Contains(err.Error(), "not supported on the replicated database") {
			t.Errorf("%s open = %v, want the refusal", name, err)
		}
	}
	if left, err := filepath.Glob(filepath.Dir(path) + "/*"); err != nil || len(left) != 0 {
		t.Errorf("a refused open left %v (%v)", left, err)
	}
}

// storesWithoutAudit are the functions that make a store state without saying
// what its audit state is, so it is off: how many each makes, and why that
// hides no event. A store that changes business rows takes s.audit.bound()
// instead.
var storesWithoutAudit = map[string]struct {
	states int
	why    string
}{
	"benchmark_term.go: BenchmarkExecutionWrites":                        {1, "stands in for the state a store built by hand lacks; a real store's state is shared"},
	"business_maintenance_phase.go: readBusinessServingMaintenancePhase": {1, "reads the maintenance phase"},
	"business_readiness.go: CheckBusinessReads":                          {1, "reads the readiness tables"},
	"cache_deletion.go: BeginCacheDeletion":                              {1, "reads the file to evict"},
	"cluster_compatibility.go: CheckClusterCompatibility":                {1, "reads the cluster identity"},
	"cluster_serving_write.go: requireUnchangedServingClusterPhase":      {1, "reads the maintenance phase"},
	"cluster_serving_write.go: servingClusterWriteTransaction":           {1, "reads the maintenance phase"},
	"cluster_upgrade_status.go: readClusterUpgradeStatus":                {1, "reads the maintenance phase"},
	"legacy_expanded_compatibility.go: classifyJoinedSchemaClass":        {2, "reads the phase and the cluster identity"},
	"remote_cluster_materials.go: readClosedClusterMaterials":            {1, "reads the maintenance phase"},
	"remote_material_progress.go: readClosedClusterMaterialProgress":     {1, "reads the maintenance phase"},
	"replicated.go: OpenReplicated":                                      {1, "opens the replicated database, which keeps no audit events"},
	"runtime_sqlite.go: openForMigration":                                {1, "applies schema migrations only"},
	"zz_ha_dqlite_only.go: checkLegacyExpandedCompatibility":             {1, "reads the cluster identity"},
	"zz_ha_dqlite_only.go: readClosedClusterFactsDB":                     {1, "reads the maintenance phase"},
}

// A store made beside another one cannot drop its events unnoticed: each
// store is made with a state, and each place that makes a state names its
// audit state, or is listed with a reason.
func TestEveryStoreStateNamesItsAuditState(t *testing.T) {
	files := parseProduction(t, ".")
	for _, place := range storesWithoutState(files) {
		t.Errorf("%s makes a Store without storeState, which keeps no audit events; give it a state", place)
	}
	got := map[string]int{}
	for _, place := range storeStates(files, false) {
		got[place]++
	}
	for place, n := range got {
		if n != storesWithoutAudit[place].states {
			t.Errorf("%s makes %d store states without their audit state, %d are listed; pass s.audit.bound(), or list it with the reason no event is lost", place, n, storesWithoutAudit[place].states)
		}
	}
	for place := range storesWithoutAudit {
		if got[place] == 0 {
			t.Errorf("%s makes no store state without audit; drop it from the list", place)
		}
	}
	want := []string{"database_open.go: OpenWith", "maintenance_migrate.go: migrateSchemaOffline", "replicated.go: InitializeSchema", "scheduling.go: WithSchedulingTx"}
	if got := storeStates(files, true); !slices.Equal(got, want) {
		t.Errorf("states with an audit state are made by %v, want %v", got, want)
	}
}

// The scan above finds every way to make a store or a state, and only those.
func TestTheStoreStateScanSeesEachWay(t *testing.T) {
	const source = `package store

var global Store
func bare() { _ = &Store{db: tx} }
func empty() { _ = Store{} }
func byNew() { _ = new(Store) }
func declared() { var s Store; use(&s) }
func shared(s *Store) { _ = &Store{db: tx, storeState: s.storeState} }
func off() { _ = (&Store{storeState: &storeState{}}).Read() }
func twice() { use(&Store{storeState: &storeState{}}, &Store{storeState: &storeState{backend: b}}) }
func newState() { _ = &Store{storeState: new(storeState)} }
func declaredState() { var state storeState; use(&state) }
func otherAudit(a *auditState) { _ = storeState{audit: a} }
func bound(s *Store) { _ = &Store{storeState: &storeState{audit: s.audit.bound()}} }
func opened(o OpenOptions) { _ = &storeState{audit: newAuditState(o)} }
func others(s *Store, state *storeState) { var p *Store; _ = &TenantStore{s: s}; _ = new(TenantStore); use(p) }
`
	file, err := parser.ParseFile(token.NewFileSet(), "sample.go", source, 0)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]*ast.File{"sample.go": file}
	for name, c := range map[string]struct{ got, want []string }{
		"stores without a state": {storesWithoutState(files), []string{"bare", "byNew", "declared", "empty", "global"}},
		"states without audit":   {storeStates(files, false), []string{"declaredState", "newState", "off", "otherAudit", "twice", "twice"}},
		"states with audit":      {storeStates(files, true), []string{"bound", "opened"}},
	} {
		for i := range c.want {
			c.want[i] = "sample.go: " + c.want[i]
		}
		if !slices.Equal(c.got, c.want) {
			t.Errorf("%s = %v, want %v", name, c.got, c.want)
		}
	}
}

// storesWithoutState names the declaration of each Store made without its
// storeState.
func storesWithoutState(files map[string]*ast.File) []string {
	return declarationOfEach(files, func(_ string, n ast.Node) bool {
		lit, made := madeValue(n, "Store")
		return made && fieldValue(lit, "storeState") == nil
	})
}

// storeStates names the declaration of each storeState made, those that name
// their audit state or those that do not.
func storeStates(files map[string]*ast.File, named bool) []string {
	return declarationOfEach(files, func(_ string, n ast.Node) bool {
		lit, made := madeValue(n, "storeState")
		return made && namesAuditState(lit) == named
	})
}

// madeValue reports whether n makes a value of the package's type name: a
// literal, which it returns, new(name), or a variable declared without a value.
func madeValue(n ast.Node, name string) (*ast.CompositeLit, bool) {
	is := func(e ast.Expr) bool {
		id, ok := e.(*ast.Ident)
		return ok && id.Name == name
	}
	switch n := n.(type) {
	case *ast.CompositeLit:
		return n, is(n.Type)
	case *ast.CallExpr:
		fun, ok := n.Fun.(*ast.Ident)
		return nil, ok && fun.Name == "new" && len(n.Args) == 1 && is(n.Args[0])
	case *ast.ValueSpec:
		return nil, is(n.Type) && len(n.Values) == 0
	}
	return nil, false
}

// fieldValue is what the literal sets the field to; nil when it does not.
func fieldValue(lit *ast.CompositeLit, name string) ast.Expr {
	if lit == nil {
		return nil
	}
	for _, e := range lit.Elts {
		if field, ok := e.(*ast.KeyValueExpr); ok {
			if key, ok := field.Key.(*ast.Ident); ok && key.Name == name {
				return field.Value
			}
		}
	}
	return nil
}

// namesAuditState reports whether the literal sets audit to the state of the
// open options or to another store's bound state.
func namesAuditState(lit *ast.CompositeLit) bool {
	call, ok := fieldValue(lit, "audit").(*ast.CallExpr)
	if !ok {
		return false
	}
	switch fun := call.Fun.(type) {
	case *ast.Ident:
		return fun.Name == "newAuditState"
	case *ast.SelectorExpr:
		return fun.Sel.Name == "bound"
	}
	return false
}
