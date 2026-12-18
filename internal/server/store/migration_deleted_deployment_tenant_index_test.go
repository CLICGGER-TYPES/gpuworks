package store

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// Run with the tag the store's tests take, as make test does:
//
//	CGO_ENABLED=0 go test -tags tenantguard -run 'TestDeletedDeploymentTenantIndex' ./internal/server/store/

// deletedDeploymentsBefore274 is a database at 273 whose 265 ran before the
// entity named the tenant index: no idx_deleted_deployments_tenant, and two
// tenants' deleted deployments.
func deletedDeploymentsBefore274(t *testing.T) (string, *gorm.DB) {
	t.Helper()
	path, db := databaseThrough(t, 273)
	execAll(t, db,
		`DROP INDEX IF EXISTS idx_deleted_deployments_tenant`,
		`INSERT INTO deleted_deployments (id, tenant_id, name, served_name, deleted_at) VALUES (8, 1, 'gone', 'gone', '2026-11-01 00:00:00'), (12, 2, 'theirs', 'theirs', '2026-11-02 00:00:00')`)
	if db.Migrator().HasIndex("deleted_deployments", "idx_deleted_deployments_tenant") {
		t.Fatal("the seeded database already has the index")
	}
	return path, db
}

func deletedDeploymentRows(t *testing.T, db *gorm.DB) []string {
	t.Helper()
	var rows []string
	if err := db.Raw(`SELECT id || '|' || tenant_id || '|' || name || '|' || served_name FROM deleted_deployments ORDER BY id`).Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}
	return rows
}

// deploymentScopePlan is the query plan of the statement DeploymentScope
// runs on deleted_deployments, built by the same scope.
func deploymentScopePlan(t *testing.T, db *gorm.DB) string {
	t.Helper()
	sql := db.ToSQL(func(tx *gorm.DB) *gorm.DB {
		var ids []uint
		return tenantDeletedDeployments(tx, 2).Pluck("id", &ids)
	})
	return queryPlan(t, db, sql, nil)
}

// Migration 274 adds the tenant index to deleted_deployments and keeps the
// rows: the database then has a new database's tables and indexes, the
// tenant's read of its deleted deployments searches only the index, and a
// re-open, or a rerun without the marker, changes nothing.
func TestDeletedDeploymentTenantIndexMigration(t *testing.T) {
	fresh, err := Open(memdb.DSN(t, ""), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fresh.Close() })
	want := resourceSchema(t, fresh.DB())
	if got := want["idx_deleted_deployments_tenant"]; got != "CREATE INDEX `idx_deleted_deployments_tenant` ON `deleted_deployments`(`tenant_id`)" {
		t.Fatalf("a new database's index = %q, want deleted_deployments(tenant_id)", got)
	}

	_, db274 := databaseThrough(t, 274)
	want274 := resourceSchema(t, db274)
	if got := want274["idx_deleted_deployments_tenant"]; got != want["idx_deleted_deployments_tenant"] {
		t.Fatalf("schema-274 index = %q, want %q", got, want["idx_deleted_deployments_tenant"])
	}

	path, db := deletedDeploymentsBefore274(t)
	rows := deletedDeploymentRows(t, db)
	m := migrationByVersion(t, 274)
	if err := migrateDB(db, []migration{m}); err != nil {
		t.Fatal(err)
	}
	assertSchemaMatches(t, resourceSchema(t, db), want274)
	if got := deletedDeploymentRows(t, db); !reflect.DeepEqual(got, rows) {
		t.Fatalf("rows = %v, want %v", got, rows)
	}
	if plan := deploymentScopePlan(t, db); !strings.Contains(plan, "COVERING INDEX idx_deleted_deployments_tenant") || strings.Contains(plan, "SCAN") || strings.Contains(plan, "TEMP B-TREE") {
		t.Fatalf("plan %q, want a search of idx_deleted_deployments_tenant alone", plan)
	}
	var marker SchemaMigration
	if err := db.First(&marker, 274).Error; err != nil || marker.Name != "deleted_deployment_tenant_index" {
		t.Fatalf("marker = %+v err=%v", marker, err)
	}

	reopened, err := Open(path, bus.New())
	if err != nil {
		t.Fatalf("re-open: %v", err)
	}
	assertSchemaMatches(t, resourceSchema(t, reopened.DB()), want)
	if err := reopened.Close(); err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("DELETE FROM schema_migrations WHERE version = 274").Error; err != nil {
		t.Fatal(err)
	}
	if err := migrateDB(db, []migration{m}); err != nil {
		t.Fatalf("rerun without marker: %v", err)
	}
	assertSchemaMatches(t, resourceSchema(t, db), want)
}

// A failure after the index is made rolls back the index and the marker
// together, and the next start applies the migration.
func TestDeletedDeploymentTenantIndexMigrationRollsBack(t *testing.T) {
	_, db := deletedDeploymentsBefore274(t)
	m := migrationByVersion(t, 274)
	injected := errors.New("injected deleted_deployment_tenant_index failure")
	failing := migration{Version: m.Version, Name: m.Name, Apply: func(tx *gorm.DB) error {
		if err := m.Apply(tx); err != nil {
			return err
		}
		if !tx.Migrator().HasIndex("deleted_deployments", "idx_deleted_deployments_tenant") {
			t.Error("the migration made no index before the injected failure")
		}
		return injected
	}}
	if err := applyMigration(db, failing); !errors.Is(err, injected) {
		t.Fatalf("error = %v, want the injected one", err)
	}
	if db.Migrator().HasIndex("deleted_deployments", "idx_deleted_deployments_tenant") {
		t.Fatal("the index survived the failed migration")
	}
	var count int64
	if err := db.Model(&SchemaMigration{}).Where("version = ?", 274).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("marker count = %d err=%v", count, err)
	}
	if err := migrateDB(db, []migration{m}); err != nil || !db.Migrator().HasIndex("deleted_deployments", "idx_deleted_deployments_tenant") {
		t.Fatalf("restart after rollback: err=%v", err)
	}
}
