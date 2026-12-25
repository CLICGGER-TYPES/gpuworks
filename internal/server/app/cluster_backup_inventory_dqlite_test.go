//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/materials"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/testport"
)

// GWKS-750, GWKS-1195, ADR 0148: a member missing a trust-root file writes no
// archive and refuses with CLUSTER_BACKUP_MATERIAL_MISSING naming every
// missing trust-root file; an unreadable or symlinked trust-root file refuses
// with CLUSTER_BACKUP_MATERIAL_INVALID. Missing a data-tier file (such as an
// offline image) never refuses a backup: when no peer holds it, the backup
// succeeds, omits it from the archive, and lists it in
// Manifest.MissingMaterials with MATERIAL_NOT_ON_THIS_MEMBER.
func TestClusterBackupRefusesAMemberMissingAReferencedFile(t *testing.T) {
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

	// 1. Missing a trust-root file (master.key) refuses backup and writes no archive.
	masterFrom := filepath.Join(cfg.DataDir, "master.key")
	masterTo := filepath.Join(t.TempDir(), "master.key")
	if err := os.Rename(masterFrom, masterTo); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	_, err = BackupCluster(ctx, cfg, ClusterBackupOptions{Dir: dir, Timeout: 60 * time.Second})
	var product *messages.ProductError
	if !errors.As(err, &product) || product.Code() != messages.ErrorClusterBackupMaterialMissing {
		t.Fatalf("backup of a member missing master.key = %v, want %s", err, messages.ErrorClusterBackupMaterialMissing)
	}
	if got := product.Params(); got["paths"] != "master.key" || got["count"] != 1 {
		t.Fatalf("refused backup names %v, want master.key alone", got)
	}
	if left, err := os.ReadDir(dir); err != nil || len(left) != 0 {
		t.Fatalf("a refused backup left %v in its directory (%v)", left, err)
	}
	if err := os.Rename(masterTo, masterFrom); err != nil {
		t.Fatal(err)
	}

	// 2. An invalid trust-root file (symlink under dl/) refuses backup with CLUSTER_BACKUP_MATERIAL_INVALID.
	overrideLink := filepath.Join(cfg.DataDir, "dl", "bad-link")
	if err := os.Symlink("/etc/hosts", overrideLink); err != nil {
		t.Fatal(err)
	}
	_, err = BackupCluster(ctx, cfg, ClusterBackupOptions{Dir: dir, Timeout: 60 * time.Second})
	if !errors.As(err, &product) || product.Code() != messages.ErrorClusterBackupMaterialInvalid {
		t.Fatalf("backup with symlinked agent override = %v, want %s", err, messages.ErrorClusterBackupMaterialInvalid)
	}
	if left, err := os.ReadDir(dir); err != nil || len(left) != 0 {
		t.Fatalf("a refused invalid backup left %v in its directory (%v)", left, err)
	}
	if err := os.Remove(overrideLink); err != nil {
		t.Fatal(err)
	}

	// 3. Missing a data-tier file (offline image) succeeds, omits it, and reports MATERIAL_NOT_ON_THIS_MEMBER.
	offlineFrom := filepath.Join(cfg.DataDir, "images", "offline.tar")
	offlineBytes, err := os.ReadFile(offlineFrom)
	if err != nil {
		t.Fatal(err)
	}
	offlineTo := filepath.Join(t.TempDir(), "offline.tar")
	if err := os.Rename(offlineFrom, offlineTo); err != nil {
		t.Fatal(err)
	}
	partialBackup, err := BackupCluster(ctx, cfg, ClusterBackupOptions{Dir: t.TempDir(), Timeout: 60 * time.Second})
	if err != nil {
		t.Fatalf("backup missing a data-tier offline image failed: %v", err)
	}
	for _, f := range partialBackup.Manifest.Files {
		if f.Name == "data/images/offline.tar" {
			t.Fatal("missing offline image was unexpectedly listed in archive files")
		}
	}
	wantMissing := ClusterBackupMissingMaterial{
		Class: string(MaterialOfflineImage),
		Key:   materialTestDigest(offlineBytes),
		Code:  messages.ErrorMaterialNotOnThisMember,
	}
	if len(partialBackup.Manifest.MissingMaterials) != 1 || partialBackup.Manifest.MissingMaterials[0] != wantMissing {
		t.Fatalf("missing_materials = %+v, want [%+v]", partialBackup.Manifest.MissingMaterials, wantMissing)
	}
	inspected, err := InspectClusterBackup(partialBackup.Path)
	if err != nil {
		t.Fatal(err)
	}
	if len(inspected.Manifest.MissingMaterials) != 1 || inspected.Manifest.MissingMaterials[0] != wantMissing {
		t.Fatalf("inspected missing_materials = %+v, want [%+v]", inspected.Manifest.MissingMaterials, wantMissing)
	}

	// 4. Once the offline image is back locally, backup succeeds with no missing materials.
	if err := os.Rename(offlineTo, offlineFrom); err != nil {
		t.Fatal(err)
	}
	backup, err := BackupCluster(ctx, cfg, ClusterBackupOptions{Dir: dir, Timeout: 60 * time.Second})
	if err != nil {
		t.Fatalf("backup once the files are back: %v", err)
	}
	if len(backup.Manifest.MissingMaterials) != 0 {
		t.Fatalf("complete backup missing_materials = %+v, want none", backup.Manifest.MissingMaterials)
	}
	if _, err := InspectClusterBackup(backup.Path); err != nil {
		t.Fatal(err)
	}
}

// A file removed after the inventory and before the copy is left out of the
// archive by its writer; the backup removes that archive and refuses with the
// same code, naming the file.
func TestClusterBackupRemovesAnArchiveThatLostARequiredFile(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "cluster-backup.tar")
	if err := os.WriteFile(dest, []byte("archive"), 0600); err != nil {
		t.Fatal(err)
	}
	written := ClusterBackupManifest{Files: []ClusterBackupFile{{Name: "data/model-logos/logo.png"}}}
	required := []string{"data/images/offline.tar", "data/model-logos/logo.png"}
	err := clusterBackupHoldsRequired(dest, written, required)
	var product *messages.ProductError
	if !errors.As(err, &product) || product.Code() != messages.ErrorClusterBackupMaterialMissing || product.Params()["paths"] != "images/offline.tar" {
		t.Fatalf("archive without a required file = %v, want %s naming images/offline.tar", err, messages.ErrorClusterBackupMaterialMissing)
	}
	if _, err := os.Lstat(dest); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the archive that lost a required file was kept: %v", err)
	}
	if err := clusterBackupHoldsRequired(dest, ClusterBackupManifest{Files: []ClusterBackupFile{{Name: "data/images/offline.tar"}}}, required[:1]); err != nil {
		t.Fatalf("complete archive refused: %v", err)
	}
}

// Only the first names fit in the code's parameter; the count is complete.
func TestClusterBackupMissingNamesAreBounded(t *testing.T) {
	var files []MaterialFile
	for i := range materialsMissingNamed + 3 {
		files = append(files, MaterialFile{Class: MaterialBenchmarkDetail, Path: fmt.Sprintf("benchmark-artifacts/d%02d", i)})
	}
	missing := materials.NewMissingError(files)
	var product *messages.ProductError
	if !errors.As(clusterBackupMaterialMissing(missing, missing), &product) {
		t.Fatal("not a product error")
	}
	paths, _ := product.Params()["paths"].(string)
	if product.Params()["count"] != materialsMissingNamed+3 || !strings.HasSuffix(paths, "(+3)") || strings.Count(paths, ",") != materialsMissingNamed-1 {
		t.Fatalf("params = %v", product.Params())
	}
	if !strings.HasSuffix(missing.Error(), "and 3 more") {
		t.Fatalf("error = %q", missing.Error())
	}
}
