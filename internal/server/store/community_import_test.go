package store

import (
	"path/filepath"
	"testing"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/bus"
)

// A database holding a marketplace release is copied into an empty one that
// enforces foreign keys: community_releases refers to a template version by a
// key that only a separate unique index provides.
//
//	go test ./internal/server/store -run TestASQLiteImportCopiesMarketReleases
func TestASQLiteImportCopiesMarketReleases(t *testing.T) {
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "source.db")
	src, err := Open(srcPath, bus.New())
	if err != nil {
		t.Fatal(err)
	}
	release, _, err := src.StoreCommunitySpec(communityInput("P1", "r1"))
	if err != nil {
		t.Fatal(err)
	}
	if err := src.Close(); err != nil {
		t.Fatal(err)
	}

	g := openTestSQLiteFile(t, filepath.Join(dir, "target.db"), &gorm.Config{})
	raw, err := g.DB()
	if err != nil {
		t.Fatal(err)
	}
	raw.SetMaxOpenConns(1) // the pragma holds for one connection
	if err := g.Exec("PRAGMA foreign_keys = ON").Error; err != nil {
		t.Fatal(err)
	}
	empty := &Store{db: g, storeState: &storeState{}}
	if err := empty.ImportSQLite(t.Context(), srcPath, filepath.Join(dir, "backup.db")); err != nil {
		t.Fatal(err)
	}
	var got CommunityRelease
	if err := g.First(&got, release.ID).Error; err != nil || got.ReceivedFileSHA != release.ReceivedFileSHA {
		t.Fatalf("imported release %+v, %v", got, err)
	}
}
