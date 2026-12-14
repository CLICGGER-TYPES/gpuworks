package store

import (
	"slices"
	"strings"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/version"
)

// TenancyMarker is the core version marker of the tenant (ADR 0094
// decision 7.4). Migration 257 writes it at OneTenantMarkerVersion in its
// own transaction, so every database whose account tables carry a tenant
// has it, and a release from v26.12.0 on that does not know it refuses to
// start (PLUGIN_STATE_TOO_NEW) instead of failing every account insert on
// the NOT NULL tenant_id. Creating the first other tenant raises it to
// TenancyMarkerVersion (CreateTenant, ADR 0136 decision 8); it is never
// deleted or lowered. TenancyMarkerVersion is the highest version this
// build reads: compat.CoreMarkers lists it, and a test keeps the two equal.
const (
	TenancyMarker          = "tenancy"
	OneTenantMarkerVersion = 1
	TenancyMarkerVersion   = 2
)

// Index names migration 257 replaces and adds (ADR 0094).
const (
	legacyUsernameIndex       = "idx_users_username"
	tenantUsernameIndex       = "idx_users_tenant_username"
	tenantUsersIndex          = "idx_users_tenant"
	legacyIdentityIndex       = "idx_user_identities_source_subject"
	tenantIdentityIndex       = "idx_user_identities_tenant_source_subject"
	legacyIdentitySourceIndex = "idx_user_identities_source"
	tenantIdentitySourceIndex = "idx_user_identities_tenant_source"
)

// addTenants creates tenants with the default tenant and gives users and
// user_identities their tenant (ADR 0094 decisions 2, 3 and 6) by
// rebuilding both tables rather than adding a column: SQLite can only add a
// NOT NULL column with a default, and that default would stay on upgraded
// databases, so an insert that forgot its tenant would land in the default
// tenant there while failing on a new database. Rebuilt, every database has
// the same table: tenant_id NOT NULL with its CHECK and no default, and the
// account keys unique within a tenant. users is built from its frozen shape
// at this migration (usersV257), so the later lock columns come from
// migration 261 on every database. Neither table is referenced by a foreign
// key.
func addTenants(db *gorm.DB) error {
	if err := db.AutoMigrate(&tenantV257{}); err != nil {
		return err
	}
	if err := db.Exec(`INSERT INTO tenants (id, slug, name, created_at) SELECT ?, ?, ?, ? WHERE NOT EXISTS (SELECT 1 FROM tenants WHERE id = ?)`,
		DefaultTenantID, DefaultTenantSlug, "Default", time.Now().UTC(), DefaultTenantID).Error; err != nil {
		return err
	}
	if err := rebuildWithTenant(db, "users", &usersV257{}); err != nil {
		return err
	}
	if err := rebuildWithTenant(db, "user_identities", &UserIdentity{}); err != nil {
		return err
	}
	return writeTenancyMarker(db)
}

// writeTenancyMarker records TenancyMarker at OneTenantMarkerVersion.
func writeTenancyMarker(db *gorm.DB) error {
	return writeCoreMarker(db, TenancyMarker, OneTenantMarkerVersion)
}

// writeCoreMarker records the core marker name at least at v, written by
// this build, in the caller's transaction (ADR 0071 decision 16). A marker
// of that name at v or above is left as it is: a version is never lowered,
// and the build that wrote it stays named.
// tenantV257 is the tenants table as migration 257 creates it, frozen: the
// state columns are migration 318's, added with their constraints, so a new
// database and an upgraded one end with the same table.
type tenantV257 struct {
	ID        TenantID `gorm:"primaryKey"`
	Slug      string   `gorm:"uniqueIndex;size:64;not null"`
	Name      string   `gorm:"size:128;not null"`
	CreatedAt time.Time
}

func (tenantV257) TableName() string { return "tenants" }

func writeCoreMarker(db *gorm.DB, name string, v int) error {
	return db.Exec(`INSERT INTO plugin_markers (name, version, written_by, updated_at) VALUES (?, ?, ?, ?)
		ON CONFLICT(name) DO UPDATE SET version = excluded.version, written_by = excluded.written_by, updated_at = excluded.updated_at
		WHERE plugin_markers.version < excluded.version`,
		name, v, version.Version, time.Now().UTC()).Error
}

// tenantCheck names the CHECK on a table's tenant_id, as GORM names the
// entities' `check:tenant_id > 0` tag.
func tenantCheck(table string) string { return "chk_" + table + "_tenant_id" }

// rebuildWithTenant replaces table with one built from model, which carries
// tenant_id, and copies every row into the default tenant, keeping the
// table's AUTOINCREMENT record (keepIDSequence). A table that
// already has tenant_id was rebuilt by an earlier run and is left alone; a
// missing table has nothing to rebuild (a new database creates it from the
// entity in its own migration). It runs inside the migration's transaction,
// so a failure leaves the old table as it was.
func rebuildWithTenant(db *gorm.DB, table string, model any) error {
	return rebuildTable(db, table, model, tenantRebuild{})
}

// tenantRebuild is how rebuildTable treats what the old table had beyond
// the entity's own schema.
type tenantRebuild struct {
	// extra are columns written with one value on every copied row, beside
	// tenant_id.
	extra []rebuildColumn
	// keepIndexes recreates the old table's indexes that the entity does
	// not declare (ones a migration wrote as SQL), on columns the new table
	// still has. Migration 257 leaves it off: the account tables' old
	// indexes were the global keys it replaces.
	keepIndexes bool
}

// rebuildColumn is a column a rebuild adds with one value on every copied
// row, beside tenant_id.
type rebuildColumn struct {
	name  string
	value any
}

// rebuildTable is rebuildWithTenant with the options of how. It copies the
// columns the old and the new table share: a column the entity no longer
// has (one an old release added and nothing reads) is not carried into the
// rebuilt table, which then has exactly the entity's columns, as on a new
// database.
func rebuildTable(db *gorm.DB, table string, model any, how tenantRebuild) error {
	m := db.Migrator()
	if !m.HasTable(table) || m.HasColumn(table, "tenant_id") {
		return nil
	}
	var oldColumns []string
	if err := db.Raw(`SELECT name FROM pragma_table_info(?) ORDER BY cid`, table).Scan(&oldColumns).Error; err != nil {
		return err
	}
	// The old table's indexes as written, before the rename rewrites them
	// to name the renamed table.
	var oldIndexes []struct {
		Name string
		SQL  string
	}
	if err := db.Raw(`SELECT name, sql FROM sqlite_master WHERE type = 'index' AND tbl_name = ? AND sql IS NOT NULL ORDER BY name`, table).Scan(&oldIndexes).Error; err != nil {
		return err
	}
	old := table + "_before_tenants"
	if err := db.Exec("ALTER TABLE `" + table + "` RENAME TO `" + old + "`").Error; err != nil {
		return err
	}
	// The renamed table keeps its indexes; their names would clash with the
	// ones the new table gets.
	var indexes []string
	if err := db.Raw(`SELECT name FROM sqlite_master WHERE type = 'index' AND tbl_name = ? AND sql IS NOT NULL`, old).Scan(&indexes).Error; err != nil {
		return err
	}
	for _, name := range indexes {
		if err := db.Exec("DROP INDEX `" + name + "`").Error; err != nil {
			return err
		}
	}
	if err := createTableStably(db, table, model); err != nil {
		return err
	}
	var newColumns []string
	if err := db.Raw(`SELECT name FROM pragma_table_info(?) ORDER BY cid`, table).Scan(&newColumns).Error; err != nil {
		return err
	}
	var quoted []string
	for _, c := range oldColumns {
		if slices.Contains(newColumns, c) {
			quoted = append(quoted, "`"+c+"`")
		}
	}
	list := strings.Join(quoted, ", ")
	targets, values := "`tenant_id`", []any{DefaultTenantID}
	for _, c := range how.extra {
		targets += ", `" + c.name + "`"
		values = append(values, c.value)
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?, ", len(values)), ", ")
	if err := db.Exec("INSERT INTO `"+table+"` ("+targets+", "+list+") SELECT "+placeholders+", "+list+" FROM `"+old+"`", values...).Error; err != nil {
		return err
	}
	if err := keepIDSequence(db, old, table); err != nil {
		return err
	}
	if err := db.Exec("DROP TABLE `" + old + "`").Error; err != nil {
		return err
	}
	if !how.keepIndexes {
		return nil
	}
	for _, index := range oldIndexes {
		var present int64
		if err := db.Raw(`SELECT count(*) FROM sqlite_master WHERE type = 'index' AND name = ?`, index.Name).Scan(&present).Error; err != nil {
			return err
		}
		if present > 0 {
			continue
		}
		if !indexColumnsKept(index.SQL, newColumns) {
			continue
		}
		if err := db.Exec(index.SQL).Error; err != nil {
			return err
		}
	}
	return nil
}

// indexColumnsKept reports whether every column the index sql names in its
// column list is among columns: an index of a column the rebuild did not
// carry over is not recreated.
func indexColumnsKept(sql string, columns []string) bool {
	open, end := strings.LastIndex(sql, "("), strings.LastIndex(sql, ")")
	if open < 0 || end < open {
		return false
	}
	for _, part := range strings.Split(sql[open+1:end], ",") {
		name := strings.Trim(strings.Fields(strings.TrimSpace(part) + " ")[0], "`\"[]")
		if !slices.Contains(columns, name) {
			return false
		}
	}
	return true
}

// keepIDSequence carries the AUTOINCREMENT record of the renamed table old
// over to its rebuilt table. AUTOINCREMENT never hands out an id twice, even
// the id of a deleted row: sqlite_sequence keeps the highest one given. The
// rename moved that record to the old name, and the copy only sets the new
// table's to the highest id still present, so without this the next account
// could take the id of a deleted one, and with it the API keys, platform
// tokens and usage still recorded under that id.
func keepIDSequence(db *gorm.DB, old, table string) error {
	var sequences int64
	if err := db.Raw(`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'sqlite_sequence'`).Scan(&sequences).Error; err != nil || sequences == 0 {
		return err
	}
	var given []int64
	if err := db.Raw(`SELECT seq FROM sqlite_sequence WHERE name = ?`, old).Scan(&given).Error; err != nil || len(given) == 0 {
		return err
	}
	if err := db.Exec(`UPDATE sqlite_sequence SET seq = ? WHERE name = ? AND seq < ?`, given[0], table, given[0]).Error; err != nil {
		return err
	}
	return db.Exec(`INSERT INTO sqlite_sequence (name, seq) SELECT ?, ? WHERE NOT EXISTS (SELECT 1 FROM sqlite_sequence WHERE name = ?)`, table, given[0], table).Error
}

// createTableStably creates table from model as GORM would, then rewrites it
// with its CHECK constraints in name order. GORM builds the CHECKs from a map
// (Schema.ParseCheckConstraints), so the same entity can come out with them
// in either order; the schema record the in-memory stores replay, and the
// comparison of new and upgraded databases, need one text. The table is
// still empty here, so dropping and recreating it costs nothing.
func createTableStably(db *gorm.DB, table string, model any) error {
	if err := db.Migrator().CreateTable(model); err != nil {
		return err
	}
	var ddl string
	if err := db.Raw(`SELECT sql FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&ddl).Error; err != nil {
		return err
	}
	stable := sortedCheckConstraints(ddl)
	if stable == ddl {
		return nil
	}
	var indexes []string
	if err := db.Raw(`SELECT sql FROM sqlite_master WHERE type = 'index' AND tbl_name = ? AND sql IS NOT NULL ORDER BY name`, table).Scan(&indexes).Error; err != nil {
		return err
	}
	if err := db.Exec("DROP TABLE `" + table + "`").Error; err != nil {
		return err
	}
	for _, stmt := range append([]string{stable}, indexes...) {
		if err := db.Exec(stmt).Error; err != nil {
			return err
		}
	}
	return nil
}

// sortedCheckConstraints orders a CREATE TABLE's trailing CONSTRAINT clauses
// by their text, which starts with the constraint's name.
func sortedCheckConstraints(ddl string) string {
	i := strings.Index(ddl, ",CONSTRAINT ")
	if i < 0 || !strings.HasSuffix(ddl, ")") {
		return ddl
	}
	parts := strings.Split(ddl[i+len(",CONSTRAINT "):len(ddl)-1], ",CONSTRAINT ")
	slices.Sort(parts)
	return ddl[:i] + ",CONSTRAINT " + strings.Join(parts, ",CONSTRAINT ") + ")"
}
