package store

import (
	"context"
	"database/sql"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/bus"
)

// plainMigrations is the list of a build that keeps no audit events: what Open
// applies.
var plainMigrations = coreMigrations(false)

// optionalStepFixture is a list whose middle step only a build that keeps
// audit events has. ran counts how often each step was applied.
func optionalStepFixture(ran map[string]int) []migration {
	step := func(version int, name string, audit bool) migration {
		return migration{Version: version, Name: name, Audit: audit, Apply: func(db *gorm.DB) error {
			ran[name]++
			return db.Exec(`CREATE TABLE ` + name + ` (id integer PRIMARY KEY)`).Error
		}}
	}
	return []migration{step(1, "first", false), step(2, "optional", true), step(3, "last", false)}
}

func recordedMarkers(t *testing.T, db *gorm.DB) []markerKey {
	t.Helper()
	var rows []SchemaMigration
	if err := db.Order("version").Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	keys := make([]markerKey, len(rows))
	for i, r := range rows {
		keys[i] = markerKey{r.Version, r.Name}
	}
	return keys
}

// A build without the optional step applies the ones above it; a later build
// with it fills the gap and repeats nothing.
func TestAnOptionalMigrationIsAppliedOnceItIsEnabled(t *testing.T) {
	ran := map[string]int{}
	list := optionalStepFixture(ran)
	db := openRawMemory(t, t.Name())
	if err := migrateDB(db, enabledMigrations(list, false)); err != nil {
		t.Fatal(err)
	}
	if got, want := recordedMarkers(t, db), []markerKey{{1, "first"}, {3, "last"}}; !slices.Equal(got, want) {
		t.Fatalf("without the optional step: markers %v, want %v", got, want)
	}
	if db.Migrator().HasTable("optional") {
		t.Fatal("a build without the optional step made its table")
	}
	if pending, err := pendingMigrationsOf(db, enabledMigrations(list, true)); err != nil || pending != 1 {
		t.Fatalf("pending for a build with the step = %d, %v; want 1", pending, err)
	}
	if err := migrateDB(db, enabledMigrations(list, true)); err != nil {
		t.Fatal(err)
	}
	if got, want := recordedMarkers(t, db), []markerKey{{1, "first"}, {2, "optional"}, {3, "last"}}; !slices.Equal(got, want) {
		t.Fatalf("with the optional step: markers %v, want %v", got, want)
	}
	for _, name := range []string{"first", "optional", "last"} {
		if ran[name] != 1 {
			t.Errorf("step %s ran %d times, want once", name, ran[name])
		}
	}
}

// The in-memory record of one build never serves the other.
func TestTheSchemaRecordIsKeptPerBuild(t *testing.T) {
	list := optionalStepFixture(map[string]int{})
	records := &schemaRecords{list: func(audit bool) []migration { return enabledMigrations(list, audit) }}
	for _, audit := range []bool{false, true, false} {
		stmts, err := records.statements(audit)
		if err != nil {
			t.Fatal(err)
		}
		made := slices.ContainsFunc(stmts, func(s string) bool { return strings.HasPrefix(s, "CREATE TABLE optional") })
		if made != audit {
			t.Errorf("the record with audit %v makes the optional table: %v", audit, made)
		}
	}
}

func TestLatestMigrationIsTheHighestOfTheBuild(t *testing.T) {
	for _, audit := range []bool{false, true} {
		highest := 0
		for _, m := range migrations {
			if audit || !m.Audit {
				highest = max(highest, m.Version)
			}
		}
		if got := LatestMigration(audit); got != highest {
			t.Errorf("LatestMigration(%v) = %d, want %d", audit, got, highest)
		}
	}
}

func TestBackupSchemaIsComparedAsASet(t *testing.T) {
	list := optionalStepFixture(map[string]int{})
	for _, c := range []struct {
		name     string
		recorded []markerKey
		audit    bool
		highest  int
		refused  bool
	}{
		{"every step", []markerKey{{1, "first"}, {2, "optional"}, {3, "last"}}, true, 3, false},
		{"an earlier release", []markerKey{{1, "first"}}, true, 1, false},
		{"a gap in the middle", []markerKey{{1, "first"}, {3, "last"}}, true, 3, false},
		{"the build without the step", []markerKey{{1, "first"}, {3, "last"}}, false, 3, false},
		{"a step this build leaves out", []markerKey{{1, "first"}, {2, "optional"}, {3, "last"}}, false, 3, true},
		{"an unknown version", []markerKey{{1, "first"}, {4, "newer"}}, true, 4, true},
		{"another name", []markerKey{{1, "first"}, {3, "other"}}, true, 3, true},
		{"no marker", nil, true, 0, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			db := openRawMemory(t, t.Name())
			if err := db.AutoMigrate(&SchemaMigration{}); err != nil {
				t.Fatal(err)
			}
			for _, m := range c.recorded {
				if err := db.Create(&SchemaMigration{Version: m.Version, Name: m.Name}).Error; err != nil {
					t.Fatal(err)
				}
			}
			pool, err := db.DB()
			if err != nil {
				t.Fatal(err)
			}
			tx, err := pool.BeginTx(t.Context(), &sql.TxOptions{})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback() }()
			highest, err := readBackupSQLiteMigrations(t.Context(), tx, enabledMigrations(list, c.audit))
			if highest != c.highest || errors.Is(err, ErrSchemaIncompatible) != c.refused || (err != nil) != c.refused {
				t.Fatalf("read = %d, %v; want %d, refused %v", highest, err, c.highest, c.refused)
			}
		})
	}
}

func TestInspectBackupSQLiteSchemaAcceptsAGap(t *testing.T) {
	path := filepath.Join(t.TempDir(), "backup.db")
	s, err := Open(path, bus.New())
	if err != nil {
		t.Fatal(err)
	}
	below := plainMigrations[len(plainMigrations)-2].Version
	if err := s.db.Exec(`DELETE FROM schema_migrations WHERE version = ?`, below).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if got, err := InspectBackupSQLiteSchema(context.Background(), path); err != nil || got != LatestMigration(false) {
		t.Fatalf("a backup without migration %d = %d, %v; want %d", below, got, err, LatestMigration(false))
	}
}

// literalAuditCallers is every production function that decides on its own that
// the build keeps no audit events, instead of being told. The list only
// shrinks: a new reader of the schema takes the answer as a parameter.
var literalAuditCallers = []string{
	"internal/server/store/backup_sqlite_schema.go: InspectBackupSQLiteSchema",
	"internal/server/store/cluster_upgrade.go: ClusterUpgradeFor",
	"internal/server/store/cluster_upgrade.go: clusterUpgrader",
	"internal/server/store/cluster_upgrade.go: pendingSchemaMigrations",
	"internal/server/store/import_sqlite_schema.go: validateSQLiteImportMigrations",
	"internal/server/store/legacy_expanded_compatibility.go: checkLegacyExpandedSchema",
	"internal/server/store/legacy_expanded_compatibility.go: classifyJoinedSchemaClass",
	"internal/server/store/restore_image.go: validateRestoreImageMigrations",
	"internal/server/store/runtime_conversion_dqlite.go: InspectRuntimeSQLite",
	"internal/server/store/runtime_conversion_dqlite.go: sqliteMissingMigrations",
}

// Only coreMigrations reads the package's list, in files of every build tag,
// so no path compares a database with steps its build does not have.
func TestOnlyCoreMigrationsReadsTheMigrationList(t *testing.T) {
	storeFiles := parseProduction(t, ".")
	if got, want := migrationListReaders(storeFiles), []string{"migrations.go: coreMigrations"}; !slices.Equal(got, want) {
		t.Errorf("the migration list is read by %v, want %v", got, want)
	}

	root := filepath.Join("..", "..", "..")
	all := map[string]*ast.File{}
	for _, dir := range []string{"cmd", "internal"} {
		for name, file := range parseProduction(t, filepath.Join(root, dir)) {
			relative, err := filepath.Rel(root, name)
			if err != nil {
				t.Fatal(err)
			}
			all[filepath.ToSlash(relative)] = file
		}
	}
	got := literalAuditCalls(all, auditParameters(storeFiles))
	for _, caller := range got {
		if !slices.Contains(literalAuditCallers, caller) {
			t.Errorf("%s passes a literal for audit; take the answer as a parameter", caller)
		}
	}
	for _, caller := range literalAuditCallers {
		if !slices.Contains(got, caller) {
			t.Errorf("%s no longer passes a literal for audit; drop it from the list", caller)
		}
	}
}

// The scan above finds what it looks for, and only that.
func TestTheMigrationListScanSeesEachReader(t *testing.T) {
	const source = `package store

var migrations = []migration{{Version: 1}}
var alias = migrations

func coreMigrations(audit bool) []migration { return enabledMigrations(migrations, audit) }
func reads() int { return len(migrations) }
func closure() { go func() { use(migrations[0]) }() }
func parameter(migrations []migration) int { return len(migrations) }
func local() { migrations := load(); use(migrations) }
func field(x manifest) { use(x.migrations) }

func (r *records) statements(audit bool) {}
func newest(name string, audit bool) {}
func literalOff() { coreMigrations(false) }
func literalOn(r *records) { r.statements(true) }
func second() { newest("a", false) }
func told(audit bool) { coreMigrations(audit); newest("false", audit) }
func unrelated() { other(false) }
`
	file, err := parser.ParseFile(token.NewFileSet(), "sample.go", source, 0)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]*ast.File{"internal/server/store/sample.go": file}
	wantReaders := []string{
		"internal/server/store/sample.go: alias",
		"internal/server/store/sample.go: closure",
		"internal/server/store/sample.go: coreMigrations",
		"internal/server/store/sample.go: reads",
	}
	if got := migrationListReaders(files); !slices.Equal(got, wantReaders) {
		t.Errorf("readers = %v, want %v", got, wantReaders)
	}
	const outside = `package app

func caller() { store.LatestMigration(false) }
func namesake() { queue.LatestMigration(false) }
`
	other, err := parser.ParseFile(token.NewFileSet(), "other.go", outside, 0)
	if err != nil {
		t.Fatal(err)
	}
	files["internal/server/app/other.go"] = other
	parameters := auditParameters(files)
	parameters["LatestMigration"] = 0
	want := []string{
		"internal/server/app/other.go: caller",
		"internal/server/store/sample.go: literalOff",
		"internal/server/store/sample.go: literalOn",
		"internal/server/store/sample.go: second",
	}
	if got := literalAuditCalls(files, parameters); !slices.Equal(got, want) {
		t.Errorf("literal callers = %v, want %v", got, want)
	}
}

// parseProduction parses every non-test Go file under dir, whatever its build
// tags, by path.
func parseProduction(t *testing.T, dir string) map[string]*ast.File {
	t.Helper()
	files := map[string]*ast.File{}
	set := token.NewFileSet()
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if entry.Name() == "testdata" || entry.Name() == "node_modules" || (dir == "." && path != ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		source, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		files[path], err = parser.ParseFile(set, path, source, 0)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatalf("no production file under %s", dir)
	}
	return files
}

// migrationListReaders names the declarations that use the package variable
// migrations. A parameter or a local of that name resolves within its file to
// something else, and a selected field is not an identifier of its own.
func migrationListReaders(files map[string]*ast.File) []string {
	return declarationsWith(files, func(_ string, n ast.Node) bool {
		id, ok := n.(*ast.Ident)
		if !ok || id.Name != "migrations" {
			return false
		}
		if id.Obj == nil {
			return true // declared in another file of the package
		}
		_, packageLevel := id.Obj.Decl.(*ast.ValueSpec)
		return packageLevel && id.Pos() != id.Obj.Pos()
	})
}

// auditParameters is the position of the bool parameter audit in each function
// and method that has one.
func auditParameters(files map[string]*ast.File) map[string]int {
	positions := map[string]int{}
	for _, file := range files {
		for _, d := range file.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok {
				continue
			}
			at := 0
			for _, field := range fn.Type.Params.List {
				for _, name := range field.Names {
					if name.Name == "audit" {
						positions[fn.Name.Name] = at
					}
					at++
				}
			}
		}
	}
	return positions
}

// literalAuditCalls names the declarations that call one of those functions
// with true or false written out. Outside the store only its exported
// functions are meant.
func literalAuditCalls(files map[string]*ast.File, positions map[string]int) []string {
	return declarationsWith(files, func(path string, n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return false
		}
		inStore := strings.HasPrefix(path, "internal/server/store/")
		var name string
		switch fun := call.Fun.(type) {
		case *ast.Ident:
			if inStore {
				name = fun.Name
			}
		case *ast.SelectorExpr:
			if from, ok := fun.X.(*ast.Ident); inStore || (ok && from.Name == "store") {
				name = fun.Sel.Name
			}
		}
		at, takesAudit := positions[name]
		if !takesAudit || at >= len(call.Args) {
			return false
		}
		literal, ok := call.Args[at].(*ast.Ident)
		return ok && (literal.Name == "false" || literal.Name == "true")
	})
}

// declarationsWith names, as "path: name", the top-level declarations that
// hold a node found reports.
func declarationsWith(files map[string]*ast.File, found func(path string, n ast.Node) bool) []string {
	return slices.Compact(declarationOfEach(files, found))
}

// declarationOfEach names the declaration of every node found reports, so one
// that holds two of them is named twice.
func declarationOfEach(files map[string]*ast.File, found func(path string, n ast.Node) bool) []string {
	var names []string
	for path, file := range files {
		for _, d := range file.Decls {
			var visit func(n ast.Node) bool
			visit = func(n ast.Node) bool {
				if n != nil && found(path, n) {
					names = append(names, path+": "+declarationName(d, n))
				}
				if sel, ok := n.(*ast.SelectorExpr); ok {
					// The selected name is not an identifier of its own.
					ast.Inspect(sel.X, visit)
					return false
				}
				return true
			}
			ast.Inspect(d, visit)
		}
	}
	slices.Sort(names)
	return names
}

func declarationName(d ast.Decl, n ast.Node) string {
	switch d := d.(type) {
	case *ast.FuncDecl:
		return d.Name.Name
	case *ast.GenDecl:
		for _, spec := range d.Specs {
			if value, ok := spec.(*ast.ValueSpec); ok && value.Pos() <= n.Pos() && n.End() <= value.End() {
				return value.Names[0].Name
			}
		}
	}
	return "package scope"
}
