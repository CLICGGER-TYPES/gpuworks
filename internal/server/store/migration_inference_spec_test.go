package store

import (
	"errors"
	"testing"

	"gorm.io/gorm"
)

func TestInferenceSpecMigrationsSkipAbsentTable(t *testing.T) {
	db := openRawMemory(t, "no-inference-specs")
	for _, name := range []string{"inference_spec_multi_node", "inference_spec_pd_policy", "inference_spec_catalog_origin"} {
		t.Run(name, func(t *testing.T) {
			if err := migrationByName(t, name).Apply(db); err != nil {
				t.Fatal(err)
			}
			if db.Migrator().HasTable(&InferenceSpecRow{}) {
				t.Fatal("migration created the missing inference_specs table")
			}
		})
	}
}

// Use the production migration runner, including the version marker, so an
// interrupted upgrade can be retried on the original database.
func TestTemplateLayoutAndOriginMigrationRecovery(t *testing.T) {
	for _, tc := range []struct {
		name    string
		columns []string
	}{
		{"inference_spec_multi_node", []string{"multi_node"}},
		{"inference_spec_pd_policy", []string{"pd_policy"}},
		{"inference_spec_catalog_origin", []string{"catalog_channel", "catalog_version"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			t.Cleanup(func() { _ = s.Close() })
			m := migrationByName(t, tc.name)
			model := InferenceModel{ModelID: "org/upgrade", Source: "user"}
			if err := s.db.Create(&model).Error; err != nil {
				t.Fatal(err)
			}
			original := InferenceSpecRow{ModelID: model.ID, Source: "user", Name: "unchanged"}
			if err := s.db.Create(&original).Error; err != nil {
				t.Fatal(err)
			}
			for _, column := range tc.columns {
				if err := s.db.Migrator().DropColumn(&InferenceSpecRow{}, column); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.db.Delete(&SchemaMigration{}, "version = ?", m.Version).Error; err != nil {
				t.Fatal(err)
			}
			check := func(applied bool) {
				t.Helper()
				for _, field := range tc.columns {
					if s.db.Migrator().HasColumn(&InferenceSpecRow{}, field) != applied {
						t.Fatalf("wrong column state %s, applied=%t", field, applied)
					}
				}
				var rows []SchemaMigration
				if err := s.db.Where("version = ?", m.Version).Find(&rows).Error; err != nil {
					t.Fatal(err)
				}
				if applied && (len(rows) != 1 || rows[0].Name != m.Name) || !applied && len(rows) != 0 {
					t.Fatalf("wrong marker after applied=%t: %v", applied, rows)
				}
			}
			check(false)
			interrupted := m
			stop := errors.New("interrupted before recording version")
			interrupted.Apply = func(tx *gorm.DB) error {
				if err := m.Apply(tx); err != nil {
					return err
				}
				return stop
			}
			if err := applyMigration(s.db, interrupted); !errors.Is(err, stop) {
				t.Fatalf("expected interrupted migration: %v", err)
			}
			check(false)
			for range 2 {
				if err := migrateDB(s.db, []migration{m}); err != nil {
					t.Fatal(err)
				}
				check(true)
				var got InferenceSpecRow
				if err := s.db.First(&got, original.ID).Error; err != nil {
					t.Fatal(err)
				}
				if got.Name != original.Name || got.CatalogChannel != "" || got.CatalogVersion != "" || got.PDPolicy != nil || got.MultiNode != nil {
					t.Fatal("old spec changed during recovery")
				}
			}
		})
	}
}
