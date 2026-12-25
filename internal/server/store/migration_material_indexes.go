package store

import "gorm.io/gorm"

// Material wanted-set derivation (ADR 0148 decision 4) reads only the rows
// whose material reference column is non-empty, both in bounded keyset pages
// ordered by primary key and incrementally by (updated_at, id). Partial
// indexes scoped to each table's exact non-empty predicate let SQLite answer
// full pagination, incremental watermark seeks, and covering row counts
// without scanning non-material rows or perturbing any query that does not
// state that predicate.

type materialIndexSpec struct {
	table string
	name  string
	sql   string
}

var materialWantedIndexes = []materialIndexSpec{
	{"image_versions", "idx_image_versions_material_id", "CREATE INDEX IF NOT EXISTS idx_image_versions_material_id ON image_versions(id) WHERE offline_blob_path <> ''"},
	{"image_versions", "idx_image_versions_material_updated", "CREATE INDEX IF NOT EXISTS idx_image_versions_material_updated ON image_versions(updated_at, id) WHERE offline_blob_path <> ''"},
	{"inference_models", "idx_inference_models_material_id", "CREATE INDEX IF NOT EXISTS idx_inference_models_material_id ON inference_models(id) WHERE package_digest <> ''"},
	{"inference_models", "idx_inference_models_material_updated", "CREATE INDEX IF NOT EXISTS idx_inference_models_material_updated ON inference_models(updated_at, id) WHERE package_digest <> ''"},
	{"inference_specs", "idx_inference_specs_material_id", "CREATE INDEX IF NOT EXISTS idx_inference_specs_material_id ON inference_specs(id) WHERE package_digest <> ''"},
	{"inference_specs", "idx_inference_specs_material_updated", "CREATE INDEX IF NOT EXISTS idx_inference_specs_material_updated ON inference_specs(updated_at, id) WHERE package_digest <> ''"},
	{"deployments", "idx_deployments_material_id", "CREATE INDEX IF NOT EXISTS idx_deployments_material_id ON deployments(id) WHERE template_snapshot <> ''"},
	{"deployments", "idx_deployments_material_updated", "CREATE INDEX IF NOT EXISTS idx_deployments_material_updated ON deployments(updated_at, id) WHERE template_snapshot <> ''"},
	{"instances", "idx_instances_material_id", "CREATE INDEX IF NOT EXISTS idx_instances_material_id ON instances(id) WHERE spec <> ''"},
	{"instances", "idx_instances_material_updated", "CREATE INDEX IF NOT EXISTS idx_instances_material_updated ON instances(updated_at, id) WHERE spec <> ''"},
	{"benchmark_points", "idx_benchmark_points_material_id", "CREATE INDEX IF NOT EXISTS idx_benchmark_points_material_id ON benchmark_points(id) WHERE detail_path <> ''"},
	{"benchmark_points", "idx_benchmark_points_material_updated", "CREATE INDEX IF NOT EXISTS idx_benchmark_points_material_updated ON benchmark_points(updated_at, id) WHERE detail_path <> ''"},
	{"models", "idx_models_material_id", "CREATE INDEX IF NOT EXISTS idx_models_material_id ON models(id) WHERE logo_path <> ''"},
	{"models", "idx_models_material_updated", "CREATE INDEX IF NOT EXISTS idx_models_material_updated ON models(updated_at, id) WHERE logo_path <> ''"},
	{"benchmark_runs", "idx_benchmark_runs_material_id", "CREATE INDEX IF NOT EXISTS idx_benchmark_runs_material_id ON benchmark_runs(id) WHERE tokenizer_ref <> ''"},
	{"benchmark_runs", "idx_benchmark_runs_material_updated", "CREATE INDEX IF NOT EXISTS idx_benchmark_runs_material_updated ON benchmark_runs(updated_at, id) WHERE tokenizer_ref <> ''"},
	{"batch_files", "idx_batch_files_material_id", "CREATE INDEX IF NOT EXISTS idx_batch_files_material_id ON batch_files(id) WHERE sha256 <> ''"},
}

func createMaterialWantedIndexes(db *gorm.DB) error {
	for _, spec := range materialWantedIndexes {
		if !db.Migrator().HasTable(spec.table) {
			continue
		}
		if err := db.Exec(spec.sql).Error; err != nil {
			return err
		}
	}
	return nil
}
