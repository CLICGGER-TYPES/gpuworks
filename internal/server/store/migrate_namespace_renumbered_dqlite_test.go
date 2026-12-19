//go:build linux && dqlite

package store

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/bus"
)

func TestReplicatedRenumberedNamespaceMigrationsUpgradeAndClusterRoll(t *testing.T) {
	ctx := dqliteTestContext(t)
	_, oldSet, canonicalSet := renumberedFixtures()

	t.Run("single-member replicated open rewrites markers preserving applied_at", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "gpuworks.db")
		st, err := OpenRuntimeWith(ctx, path, bus.New(), OpenOptions{Extensions: []MigrationSet{oldSet}, Backend: ReplicatedBackend()})
		if err != nil {
			t.Fatal(err)
		}
		tsAlpha := time.Date(2026, 12, 1, 10, 11, 12, 0, time.UTC)
		if err := st.db.Exec(`UPDATE namespace_migrations SET applied_at = ? WHERE namespace = 'quota' AND version = 2`, tsAlpha).Error; err != nil {
			t.Fatal(err)
		}
		if err := st.db.Exec(`INSERT INTO ee_quota_alpha (id, label) VALUES (1, 'dqlite-row')`).Error; err != nil {
			t.Fatal(err)
		}
		if err := st.Close(); err != nil {
			t.Fatal(err)
		}

		upgraded, err := OpenRuntimeWith(ctx, path, bus.New(), OpenOptions{Extensions: []MigrationSet{canonicalSet}, Backend: ReplicatedBackend()})
		if err != nil {
			t.Fatalf("reopen replicated store with canonical set: %v", err)
		}
		t.Cleanup(func() { _ = upgraded.Close() })

		got := markers(t, upgraded, "quota")
		if len(got) != 5 || got[2].Version != 5 || got[3].Version != 6 || got[4].Version != 7 {
			t.Fatalf("markers = %+v, want versions 1,4,5,6,7", got)
		}
		if !got[2].AppliedAt.UTC().Equal(tsAlpha) {
			t.Fatalf("version 5 applied_at = %v, want %v", got[2].AppliedAt, tsAlpha)
		}
		var label string
		if err := upgraded.db.Raw(`SELECT label FROM ee_quota_alpha WHERE id = 1`).Scan(&label).Error; err != nil || label != "dqlite-row" {
			t.Fatalf("alpha row = %q, %v; want dqlite-row", label, err)
		}
	})

	t.Run("replicated cluster upgrade migrates renumbered markers", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "gpuworks.db")
		st, err := OpenRuntimeWith(ctx, path, bus.New(), OpenOptions{Extensions: []MigrationSet{oldSet}, Backend: ReplicatedBackend()})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close() })
		keys := admitUpgradeMembers(t, st)

		next := st.ClusterUpgradeFor([]MigrationSet{canonicalSet})
		status, err := next.Status(ctx)
		if err != nil || status.Pending() != 3 || status.AppliedExtensions != 2 {
			t.Fatalf("Status = pending %d appliedExt %d, %v", status.Pending(), status.AppliedExtensions, err)
		}
		for _, key := range keys {
			if err := next.Report(ctx, key); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := next.Begin(ctx); err != nil {
			t.Fatalf("Begin: %v", err)
		}
		if status, err = next.Migrate(ctx); err != nil || status.Pending() != 0 {
			t.Fatalf("Migrate = pending %d, %v", status.Pending(), err)
		}
		if status, err = next.Finish(ctx); err != nil || status.Phase.Phase != MaintenanceServing {
			t.Fatalf("Finish = %+v, %v", status.Phase, err)
		}
		if err := st.AdoptExtensionSchemas(ctx, []MigrationSet{canonicalSet}); err != nil {
			t.Fatalf("AdoptExtensionSchemas: %v", err)
		}
	})
}
