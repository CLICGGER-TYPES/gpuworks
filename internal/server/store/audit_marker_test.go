package store

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/pkg/extapi"
)

// refusalCode is the product code of err, of either kind that carries one.
func refusalCode(err error) string {
	var product *messages.ProductError
	if errors.As(err, &product) {
		return product.Code()
	}
	return extapi.CodeOf(err)
}

// auditDatabase is a closed database file that keeps audit events, its marker
// at version, with an event, a node and a cluster identity in it.
func auditDatabase(t *testing.T, version int, identity ClusterIdentity) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "gpuworks.db")
	s, err := OpenWith(path, bus.New(), OpenOptions{Audit: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.CreateNodePending("kept"); err != nil {
		t.Fatal(err)
	}
	if err := s.db.Create(&identity).Error; err != nil {
		t.Fatal(err)
	}
	if err := insertAuditRow(s.db, auditRow(nil)); err != nil {
		t.Fatal(err)
	}
	if version != 1 {
		if err := s.SetPluginMarker(extapi.Marker{Name: "audit", Version: version, WrittenBy: "v99.1.0"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func openSilently(t *testing.T, path string) *gorm.DB {
	t.Helper()
	return openTestSQLiteFile(t, path, &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
}

func databaseDump(t *testing.T, path string) []string {
	t.Helper()
	db := openSilently(t, path)
	defer closeGorm(t, db)
	dump, err := dumpDatabase(db)
	if err != nil {
		t.Fatal(err)
	}
	return dump
}

// Every path of a build that records no audit events refuses a database that
// keeps them, before it changes a row: AUDIT_REQUIRED at the version this
// build reads, PLUGIN_STATE_TOO_NEW above it.
func TestADatabaseWithAuditEventsIsRefusedWithoutThem(t *testing.T) {
	ctx := context.Background()
	identity := ClusterIdentity{ID: 1, ClusterID: strings.Repeat("d", 32), CAFingerprint: strings.Repeat("e", 64), Protocol: ClusterProtocolVersion}
	closed := func(st *Store, err error) error {
		if err == nil {
			_ = st.Close()
		}
		return err
	}
	// over runs fn on a store without audit events bound to the file.
	over := func(fn func(*Store) error) func(*testing.T, string) error {
		return func(t *testing.T, path string) error {
			db := openSilently(t, path)
			defer closeGorm(t, db)
			return fn(&Store{db: db, readDB: db, storeState: &storeState{}})
		}
	}
	// into runs load on an empty target, which must stay empty.
	into := func(load func(*Store, string) error) func(*testing.T, string) error {
		return func(t *testing.T, path string) error {
			target := emptyRestoreTarget(t)
			err := load(target, path)
			if n := targetObjects(t, target); n != 0 {
				t.Errorf("the refused load left %d objects in the target", n)
			}
			return err
		}
	}
	paths := map[string]func(t *testing.T, path string) error{
		"open": func(_ *testing.T, path string) error { return closed(Open(path, bus.New())) },
		"runtime open": func(_ *testing.T, path string) error {
			return closed(OpenRuntimeWith(ctx, path, bus.New(), OpenOptions{}))
		},
		"maintenance open": func(_ *testing.T, path string) error {
			return closed(OpenMaintenance(ctx, path, bus.New(), OpenOptions{}))
		},
		"offline migration": func(_ *testing.T, path string) error {
			return closed(OpenRuntimeForMigration(ctx, path, bus.New(), RuntimeBackend{}))
		},
		"schema initialization": over(func(s *Store) error { return s.InitializeSchema(ctx) }),
		"schema comparison":     over(func(s *Store) error { return s.CheckCurrentSchema(ctx) }),
		"cluster comparison":    over(func(s *Store) error { return s.CheckClusterCompatibility(ctx, identity) }),
		"joined classification": over(func(s *Store) error {
			_, err := classifyJoinedSchema(ctx, s.db, identity)
			return err
		}),
		"backup inspection": func(_ *testing.T, path string) error {
			_, err := InspectBackupSQLiteSchema(ctx, path)
			return err
		},
		"import": into(func(target *Store, path string) error {
			return target.ImportSQLite(ctx, path, filepath.Join(filepath.Dir(path), "import-backup.db"))
		}),
		"restore": into(func(target *Store, path string) error { return target.RestoreDatabaseImage(ctx, path) }),
	}
	for version, want := range map[int]string{1: "AUDIT_REQUIRED", 2: "PLUGIN_STATE_TOO_NEW"} {
		for name, open := range paths {
			t.Run(fmt.Sprintf("%s at version %d", name, version), func(t *testing.T) {
				path := auditDatabase(t, version, identity)
				before := databaseDump(t, path)
				err := open(t, path)
				if refusalCode(err) != want {
					t.Fatalf("%v, want %s", err, want)
				}
				if after := databaseDump(t, path); !slices.Equal(after, before) {
					t.Error("the refused database changed")
				}
				var product *messages.ProductError
				if version == 1 && (!errors.As(err, &product) || fmt.Sprint(product.Params()) != "map[marker:audit stored_version:1]") {
					t.Errorf("params = %v", product.Params())
				}
				var newer *extapi.Error
				if version == 2 && (!errors.As(err, &newer) || newer.Params["needs"] != "v99.1.0" || newer.Params["marker"] != "audit") {
					t.Errorf("params = %v", newer)
				}
			})
		}
	}

	// A build that keeps audit events opens version 1 and refuses version 2.
	path := auditDatabase(t, 1, identity)
	openAuditStore(t, path)
	path = auditDatabase(t, 2, identity)
	before := databaseDump(t, path)
	if err := closed(OpenWith(path, bus.New(), OpenOptions{Audit: true})); refusalCode(err) != "PLUGIN_STATE_TOO_NEW" {
		t.Errorf("a newer audit marker with audit events on = %v", err)
	}
	if after := databaseDump(t, path); !slices.Equal(after, before) {
		t.Error("the refused database changed")
	}
}

// A marker that cannot be read refuses: it is not known to be absent.
func TestAnUnreadableAuditMarkerRefuses(t *testing.T) {
	db := openRawMemory(t, "unreadable")
	if err := checkAuditMarker(db, false); err != nil {
		t.Fatalf("an empty database = %v", err)
	}
	execAll(t, db, `CREATE TABLE plugin_markers (other integer)`)
	if err := checkAuditMarker(db, false); err == nil {
		t.Error("a marker table without its columns passed")
	}
	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	if err := checkSourceAuditMarker(t.Context(), pool, false); err == nil {
		t.Error("a marker table without its columns passed as a source")
	}
}
