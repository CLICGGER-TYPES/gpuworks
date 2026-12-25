//go:build linux && dqlite

package app

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/testport"
)

// GWKS-452: during a cluster upgrade, the new binary backs up the running
// cluster before any member is replaced or any schema migration runs. When
// the running cluster predates migrations 311 (cluster_identities.generation),
// 312 (batch_files.sha256), 325 (cluster_admissions.member_id), 326
// (batch_result_segments), and 328 (material_wanted_indexes), BackupCluster
// must still verify trust-root and data-tier materials, archive local files
// (including pre-312 batch files on disk), and write a valid archive that
// InspectClusterBackup accepts.
func TestClusterBackupSucceedsOnPreMigration312Schema(t *testing.T) {
	cfg, enrollmentAddress := enrollmentNativeConfig(t)
	if err := os.Chmod(cfg.DataDir, 0750); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 240*time.Second)
	defer cancel()
	if _, err := InitializeEnrollment(ctx, cfg, enrollmentAddress, "https://"+enrollmentAddress); err != nil {
		t.Fatal(err)
	}
	if _, err := ActivateDatabaseAddress(ctx, cfg, testport.Address(t)); err != nil {
		t.Fatal(err)
	}
	running, err := store.OpenRuntime(ctx, filepath.Join(cfg.DataDir, "gpuworks.db"), bus.New(), store.ReplicatedBackend())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = running.Close() }()
	seedEveryMaterial(t, cfg.DataDir, running)

	// Downgrade the live replicated schema to a pre-311 / pre-312 snapshot
	// while keeping the seeded rows and local files intact.
	db := running.DB().WithContext(ctx)
	for _, stmt := range []string{
		"DROP INDEX IF EXISTS idx_image_versions_material_id",
		"DROP INDEX IF EXISTS idx_image_versions_material_updated",
		"DROP INDEX IF EXISTS idx_inference_models_material_id",
		"DROP INDEX IF EXISTS idx_inference_models_material_updated",
		"DROP INDEX IF EXISTS idx_inference_specs_material_id",
		"DROP INDEX IF EXISTS idx_inference_specs_material_updated",
		"DROP INDEX IF EXISTS idx_deployments_material_id",
		"DROP INDEX IF EXISTS idx_deployments_material_updated",
		"DROP INDEX IF EXISTS idx_instances_material_id",
		"DROP INDEX IF EXISTS idx_instances_material_updated",
		"DROP INDEX IF EXISTS idx_benchmark_points_material_id",
		"DROP INDEX IF EXISTS idx_benchmark_points_material_updated",
		"DROP INDEX IF EXISTS idx_models_material_id",
		"DROP INDEX IF EXISTS idx_models_material_updated",
		"DROP INDEX IF EXISTS idx_benchmark_runs_material_id",
		"DROP INDEX IF EXISTS idx_benchmark_runs_material_updated",
		"DROP INDEX IF EXISTS idx_batch_files_material_id",
		"DROP INDEX IF EXISTS idx_cluster_admission_member_id",
		"ALTER TABLE cluster_identities DROP COLUMN generation",
		"ALTER TABLE batch_files DROP COLUMN sha256",
		"ALTER TABLE cluster_admissions DROP COLUMN member_id",
		"DROP TABLE batch_result_segments",
		"DELETE FROM schema_migrations WHERE version >= 311",
	} {
		if err := db.Exec(stmt).Error; err != nil {
			t.Fatalf("downgrade schema (%s): %v", stmt, err)
		}
	}

	backups := t.TempDir()
	backup, err := BackupCluster(ctx, cfg, ClusterBackupOptions{Dir: backups, Timeout: 60 * time.Second})
	if err != nil {
		t.Fatalf("BackupCluster on pre-migration-312 cluster failed: %v", err)
	}
	if len(backup.Manifest.Migrations) == 0 || backup.Manifest.Migrations[len(backup.Manifest.Migrations)-1] >= 311 {
		t.Fatalf("manifest migrations = %v, want pre-311 snapshot", backup.Manifest.Migrations)
	}
	if len(backup.Manifest.MissingMaterials) != 0 {
		t.Fatalf("missing_materials = %+v, want none", backup.Manifest.MissingMaterials)
	}
	archived := make(map[string]bool, len(backup.Manifest.Files))
	for _, f := range backup.Manifest.Files {
		archived[f.Name] = true
	}
	for _, want := range []string{
		"database/gpuworks.db",
		"master.key",
		"cluster-enrollment/ca.key",
		"cluster-enrollment/server.key",
		"data/images/offline.tar",
		"data/model-logos/logo.png",
		"data/batch-files/file-000000000000000000000736",
	} {
		if !archived[want] {
			t.Errorf("archive missing expected file %s", want)
		}
	}
	if _, err := InspectClusterBackup(backup.Path); err != nil {
		t.Fatalf("InspectClusterBackup failed: %v", err)
	}
}
