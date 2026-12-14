package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"gpuworks.ai/gpuworks/internal/server/bus"
)

// The offline SQLite import copies the installation's own database whole:
// the tenants it finds arrive as they were and no other, and the imported
// database still refuses a tenant past the capacity its creation is given.
// It creates no tenant the source database did not hold; a hand-made
// source file is outside the server's boundary, as editing the data files
// is (ADR 0136, the 2026-12-13 consequence).
//
//	go test -tags tenantguard ./internal/server/store -run TestASQLiteImportCopiesOnlyTheTenantsItFinds
func TestASQLiteImportCopiesOnlyTheTenantsItFinds(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "source.db")
	src, err := Open(srcPath, bus.New())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := src.CreateTenant(ctx, NewTenant{Slug: "east", Name: "East"}, noLimit); err != nil {
		t.Fatal(err)
	}
	if err := src.Close(); err != nil {
		t.Fatal(err)
	}

	targetPath := filepath.Join(dir, "target.db")
	g, err := gorm.Open(sqlite.Open(targetPath), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	empty := &Store{db: g, storeState: &storeState{}}
	if err := empty.ImportSQLite(ctx, srcPath, filepath.Join(dir, "backup.db")); err != nil {
		t.Fatal(err)
	}
	if sqlDB, err := g.DB(); err != nil {
		t.Fatal(err)
	} else if err := sqlDB.Close(); err != nil {
		t.Fatal(err)
	}

	imported, err := Open(targetPath, bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = imported.Close() })
	var slugs []string
	if err := imported.DB().Model(&Tenant{}).Order("id").Pluck("slug", &slugs).Error; err != nil {
		t.Fatal(err)
	}
	if len(slugs) != 2 || slugs[1] != "east" {
		t.Fatalf("imported tenants = %v, want the default and east", slugs)
	}
	if _, err := imported.CreateTenant(ctx, NewTenant{Slug: "west", Name: "West"}, limitOf(1)); !errors.Is(err, ErrTenantCapacityReached) || !errors.Is(err, errFull) || tenantCount(t, imported) != 2 {
		t.Fatalf("a creation past the capacity after the import = %v, %d tenants", err, tenantCount(t, imported))
	}
}
