package store

import (
	"context"
	"go/ast"
	"path/filepath"
	"slices"
	"strings"
	"testing"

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

func (txFixtureStorage) appendAuditTx(context.Context, *gorm.DB, []auditlog.Event) error { return nil }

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
// what its audit state is, so it is off, and why that hides no event. A store
// that changes business rows takes s.audit.bound() instead.
var storesWithoutAudit = map[string]string{
	"benchmark_term.go: BenchmarkExecutionWrites":                        "stands in for the state a store built by hand lacks; a real store's state is shared",
	"business_maintenance_phase.go: readBusinessServingMaintenancePhase": "reads the maintenance phase",
	"business_readiness.go: CheckBusinessReads":                          "reads the readiness tables",
	"cache_deletion.go: BeginCacheDeletion":                              "reads the file to evict",
	"cluster_compatibility.go: CheckClusterCompatibility":                "reads the cluster identity",
	"cluster_serving_write.go: requireUnchangedServingClusterPhase":      "reads the maintenance phase",
	"cluster_serving_write.go: servingClusterWriteTransaction":           "reads the maintenance phase",
	"cluster_upgrade_status.go: readClusterUpgradeStatus":                "reads the maintenance phase",
	"legacy_expanded_compatibility.go: classifyJoinedSchemaClass":        "reads the phase and the cluster identity",
	"remote_cluster_materials.go: readClosedClusterMaterials":            "reads the maintenance phase",
	"remote_material_progress.go: readClosedClusterMaterialProgress":     "reads the maintenance phase",
	"replicated.go: OpenReplicated":                                      "opens the replicated database, which keeps no audit events",
	"runtime_sqlite.go: openForMigration":                                "applies schema migrations only",
	"zz_ha_dqlite_only.go: checkLegacyExpandedCompatibility":             "reads the cluster identity",
	"zz_ha_dqlite_only.go: readClosedClusterFactsDB":                     "reads the maintenance phase",
}

// A store made beside another one cannot drop its events unnoticed: each
// place that makes a state names its audit state, or is listed with a reason.
func TestEveryStoreStateNamesItsAuditState(t *testing.T) {
	states := func(files map[string]*ast.File, named bool) []string {
		return declarationsWith(files, func(_ string, n ast.Node) bool {
			lit, ok := n.(*ast.CompositeLit)
			if !ok {
				return false
			}
			name, ok := lit.Type.(*ast.Ident)
			return ok && name.Name == "storeState" && namesAuditState(lit) == named
		})
	}
	files := parseProduction(t, ".")
	got := states(files, false)
	for _, place := range got {
		if storesWithoutAudit[place] == "" {
			t.Errorf("%s makes a store state without its audit state; pass s.audit.bound(), or list it with the reason no event is lost", place)
		}
	}
	for place := range storesWithoutAudit {
		if !slices.Contains(got, place) {
			t.Errorf("%s makes no store state without audit; drop it from the list", place)
		}
	}
	want := []string{"database_open.go: OpenWith", "maintenance_migrate.go: migrateSchemaOffline", "replicated.go: InitializeSchema", "scheduling.go: WithSchedulingTx"}
	if got := states(files, true); !slices.Equal(got, want) {
		t.Errorf("states with an audit state are made by %v, want %v", got, want)
	}
}

// namesAuditState reports whether the literal sets audit to the state of the
// open options or to another store's bound state.
func namesAuditState(lit *ast.CompositeLit) bool {
	for _, e := range lit.Elts {
		field, ok := e.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		if key, ok := field.Key.(*ast.Ident); !ok || key.Name != "audit" {
			continue
		}
		call, ok := field.Value.(*ast.CallExpr)
		if !ok {
			return false
		}
		switch fun := call.Fun.(type) {
		case *ast.Ident:
			return fun.Name == "newAuditState"
		case *ast.SelectorExpr:
			return fun.Sel.Name == "bound"
		}
	}
	return false
}
