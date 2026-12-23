package store

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"gorm.io/gorm"
)

// Pilot builds used the two membership and batch migration numbers. Only
// repair those exact schemas. All changes including the marker writes roll
// back together. The ordinary catalog migrations later recheck the bindings.
func repairCommunityPilot(db *gorm.DB) error {
	return db.Transaction(func(tx *gorm.DB) error {
		var rows []SchemaMigration
		if err := tx.Where("version >= ?", 325).Order("version").Find(&rows).Error; err != nil {
			return err
		}
		if len(rows) == 0 || len(rows) > 2 || rows[0].Version != 325 || rows[0].Name != communityCatalogMarker ||
			len(rows) == 2 && (rows[1].Version != 326 || rows[1].Name != "community_release_bindings") {
			return fmt.Errorf("unexpected migration history after community_catalog at 325")
		}
		if err := checkPilotSchema(tx, len(rows)); err != nil {
			return err
		}
		if !tx.Migrator().HasTable("cluster_admissions") || !tx.Migrator().HasTable("cluster_invitations") {
			return fmt.Errorf("missing cluster tables from the pre-pilot schema")
		}
		if err := addClusterAdmissionMemberIDAndReplacement(tx); err != nil {
			return err
		}
		if err := createBatchResultSegments(tx); err != nil {
			return err
		}
		now := time.Now().UTC()
		for i, name := range []string{"cluster_admission_member_id_and_replacement", "batch_result_segments"} {
			version := 325 + i
			if i == len(rows) {
				return tx.Create(&SchemaMigration{Version: version, Name: name, AppliedAt: now}).Error
			}
			result := tx.Model(&SchemaMigration{}).Where("version = ? AND name = ?", version, rows[i].Name).
				Updates(SchemaMigration{Name: name, AppliedAt: now})
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected != 1 {
				return fmt.Errorf("lost pilot marker %d", version)
			}
		}
		return nil
	})
}

// relocateCommunityFrom335 moves the markers of a marketplace build that
// used 335-338, before the first of steps that owns 335 or follows it. Any
// other migration recorded at 335 is not the marketplace's and stays.
func relocateCommunityFrom335(db *gorm.DB, steps []migration) (moved bool, err error) {
	const first = 335
	owner := steps[0].Version == first && steps[0].Name != communityCatalogMarker
	if !owner && (steps[0].Version <= first || steps[0].Name != communityCatalogMarker) {
		return false, nil
	}
	var recorded int64
	if err := db.Model(&SchemaMigration{}).Where("version = ? AND name = ?", first, communityCatalogMarker).Count(&recorded).Error; err != nil || recorded == 0 {
		return false, err
	}
	return true, relocateCommunityMigrations(db, first, steps)
}

// Earlier marketplace builds used 331–333, 333–336 or 335–338. Move only a
// known prefix, highest first because the ranges overlap. Keep the original
// timestamps and apply the missing upstream steps in the same transaction.
// steps are the migrations from first on.
func relocateCommunityMigrations(db *gorm.DB, first int, steps []migration) error {
	upstream := []string{"image_pd_ipc", "manual_command_port_variable", "retired_cache_dispositions", "shared_model_removal_target"}
	if first != 331 && first != 333 && first != 331+len(upstream) {
		return fmt.Errorf("unexpected community migration start")
	}
	for i, name := range upstream[first-331:] {
		if i >= len(steps) || steps[i].Version != first+i || steps[i].Name != name {
			return fmt.Errorf("missing upstream migration %d (%s)", first+i, name)
		}
	}
	catalog := slices.IndexFunc(steps, func(m migration) bool { return m.Name == communityCatalogMarker })
	if catalog < 0 {
		return fmt.Errorf("missing community migrations")
	}
	pending, targets := steps[:catalog], steps[catalog:]
	return db.Transaction(func(tx *gorm.DB) error {
		var rows []SchemaMigration
		if err := tx.Where("version >= ?", first).Order("version").Find(&rows).Error; err != nil {
			return err
		}
		names := []string{communityCatalogMarker, "community_release_bindings", "community_release_pins"}
		if first != 331 {
			names = append(names, "inference_clone_model_key")
		}
		if len(rows) == 0 || len(rows) > len(names) || len(targets) < len(rows) {
			return fmt.Errorf("unexpected migration history after community_catalog at %d", first)
		}
		for i, row := range rows {
			target := targets[i]
			if row.Version != first+i || row.Name != names[i] || target.Version != 336+i || target.Name != row.Name {
				return fmt.Errorf("unexpected community migration %d (%s)", row.Version, row.Name)
			}
		}
		if err := checkPilotSchema(tx, len(rows)); err != nil {
			return err
		}
		for i := len(rows) - 1; i >= 0; i-- {
			row := rows[i]
			result := tx.Model(&SchemaMigration{}).Where("version = ? AND name = ?", row.Version, row.Name).
				Update("version", targets[i].Version)
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected != 1 {
				return fmt.Errorf("lost community marker %d", row.Version)
			}
		}
		for _, step := range pending {
			if err := applyMigrationInTx(tx, step); err != nil {
				return fmt.Errorf("migration %d (%s): %w", step.Version, step.Name, err)
			}
		}
		return nil
	})
}

func checkPilotSchema(tx *gorm.DB, steps int) error {
	schema := communityCatalogSchema()
	if steps >= 2 {
		schema = append(schema, communityBindingsSchema)
	} else if tx.Migrator().HasTable("community_release_digests") {
		return fmt.Errorf("community digest table without a pilot binding marker")
	}
	if steps >= 3 {
		schema = append(schema, communityPinSchema()...)
	}
	if steps >= 4 && (!tx.Migrator().HasColumn(&InferenceModel{}, "CloneModelKey") || !tx.Migrator().HasIndex(&InferenceModel{}, "CloneModelKey")) {
		return fmt.Errorf("missing pilot clone model key column or index")
	}
	// SQLite stores the original DDL without IF NOT EXISTS. Require the full
	// column, constraint and index definitions from the pilot, not just names.
	for _, ddl := range schema {
		want := strings.Fields(strings.Replace(ddl, " IF NOT EXISTS ", " ", 1))
		name := want[2]
		var got string
		if err := tx.Raw("SELECT sql FROM sqlite_master WHERE name = ?", name).Row().Scan(&got); err != nil {
			return fmt.Errorf("pilot schema %s: %w", name, err)
		}
		if strings.Join(strings.Fields(got), " ") != strings.Join(want, " ") {
			return fmt.Errorf("unexpected pilot schema for %s", name)
		}
	}
	var invalid int
	if err := tx.Raw(`SELECT EXISTS (SELECT 1 FROM community_releases r LEFT JOIN community_copies c ON c.copy_id=r.copy_id
		WHERE c.copy_id IS NULL OR c.template_id<>r.template_id OR r.manifest_sha='')`).Row().Scan(&invalid); err != nil {
		return err
	}
	if invalid != 0 {
		return fmt.Errorf("orphan or incomplete pilot release")
	}
	if steps >= 2 {
		if err := tx.Raw(`SELECT EXISTS (SELECT 1 FROM community_releases r JOIN community_copies c ON c.copy_id=r.copy_id
			LEFT JOIN community_release_digests d ON d.hub_id=c.hub_id AND d.release_id=r.release_id
			WHERE d.manifest_sha IS NULL OR d.manifest_sha<>r.manifest_sha)`).Row().Scan(&invalid); err != nil {
			return err
		}
		if invalid != 0 {
			return fmt.Errorf("pilot release digest missing or inconsistent")
		}
	}
	// A historical hub/release pair with conflicting digests fails the
	// unique constraint even on a pilot that predates the bindings table.
	return addCommunityReleaseDigests(tx)
}
