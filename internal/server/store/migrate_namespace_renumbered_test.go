package store

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"
)

func renumberedFixtures() (preSet, oldNumberedSet, canonicalSet MigrationSet) {
	alphaDDL := "CREATE TABLE ee_quota_alpha (id INTEGER PRIMARY KEY, label TEXT NOT NULL)"
	betaDDL := "CREATE TABLE ee_quota_beta (id INTEGER PRIMARY KEY, count INTEGER NOT NULL)"
	gammaDDL := "CREATE TABLE ee_quota_gamma (id INTEGER PRIMARY KEY, note TEXT NOT NULL)"
	deltaDDL := "CREATE TABLE ee_quota_delta (id INTEGER PRIMARY KEY, flag INTEGER NOT NULL)"

	base := []Migration{
		createStep(1, "items", "CREATE TABLE ee_quota_items (id INTEGER PRIMARY KEY AUTOINCREMENT, key TEXT NOT NULL UNIQUE)"),
		createStep(4, "gamma", gammaDDL),
	}
	preSet = MigrationSet{
		Namespace:   "quota",
		TablePrefix: "ee_quota_",
		Migrations:  base,
	}
	oldNumberedSet = MigrationSet{
		Namespace:   "quota",
		TablePrefix: "ee_quota_",
		Migrations: []Migration{
			base[0],
			createStep(2, "alpha", alphaDDL),
			createStep(3, "beta", betaDDL),
			base[1],
		},
	}
	canonicalSet = MigrationSet{
		Namespace:   "quota",
		TablePrefix: "ee_quota_",
		Migrations: []Migration{
			base[0],
			base[1],
			createStep(5, "alpha", alphaDDL),
			createStep(6, "beta", betaDDL),
			createStep(7, "delta", deltaDDL),
		},
		Renumbered: []RenumberedMigration{
			{From: 2, To: 5, Name: "alpha"},
			{From: 3, To: 6, Name: "beta"},
		},
	}
	return preSet, oldNumberedSet, canonicalSet
}

func TestRenumberedMigrationSetValidation(t *testing.T) {
	_, _, base := renumberedFixtures()
	cases := map[string]RenumberedMigration{
		"zero from":             {From: 0, To: 5, Name: "alpha"},
		"negative from":         {From: -1, To: 5, Name: "alpha"},
		"self mapping":          {From: 5, To: 5, Name: "alpha"},
		"empty name":            {From: 2, To: 5, Name: "   "},
		"from is current step":  {From: 4, To: 5, Name: "alpha"},
		"target does not exist": {From: 2, To: 99, Name: "alpha"},
		"target name differs":   {From: 2, To: 5, Name: "beta"},
	}
	for name, bad := range cases {
		t.Run(name, func(t *testing.T) {
			set := base
			set.Renumbered = []RenumberedMigration{bad}
			if err := set.validate(); err == nil {
				t.Fatalf("expected validate to reject %+v", bad)
			}
		})
	}
	t.Run("duplicate from", func(t *testing.T) {
		set := base
		set.Renumbered = []RenumberedMigration{
			{From: 2, To: 5, Name: "alpha"},
			{From: 2, To: 6, Name: "beta"},
		}
		if err := set.validate(); err == nil {
			t.Fatal("expected validate to reject duplicate From")
		}
	})
	t.Run("duplicate to", func(t *testing.T) {
		set := base
		set.Renumbered = []RenumberedMigration{
			{From: 2, To: 5, Name: "alpha"},
			{From: 3, To: 5, Name: "alpha"},
		}
		if err := set.validate(); err == nil {
			t.Fatal("expected validate to reject duplicate To")
		}
	})
}

func TestRenumberedNamespaceMigrationsRewritePreservingDataAndTimestamps(t *testing.T) {
	preSet, oldSet, canonicalSet := renumberedFixtures()

	t.Run("pre-renumbered upgrades directly", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "gpuworks.db")
		st := mustOpenWithSets(t, path, preSet)
		if err := st.db.Exec(`INSERT INTO ee_quota_gamma (id, note) VALUES (1, 'kept')`).Error; err != nil {
			t.Fatal(err)
		}
		upgraded, err := reopen(t, st, path, canonicalSet)
		if err != nil {
			t.Fatalf("upgrade pre-renumbered DB: %v", err)
		}
		got := markers(t, upgraded, "quota")
		wantVersions := []int{1, 4, 5, 6, 7}
		if len(got) != len(wantVersions) {
			t.Fatalf("markers = %+v, want %v", got, wantVersions)
		}
		for i, v := range wantVersions {
			if got[i].Version != v {
				t.Fatalf("marker[%d] = %+v, want version %d", i, got[i], v)
			}
		}
		var note string
		if err := upgraded.db.Raw(`SELECT note FROM ee_quota_gamma WHERE id = 1`).Scan(&note).Error; err != nil || note != "kept" {
			t.Fatalf("gamma row = %q, %v; want kept", note, err)
		}
	})

	t.Run("superseded numbering rewrites in place preserving applied_at and data", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "gpuworks.db")
		st := mustOpenWithSets(t, path, oldSet)
		tsAlpha := time.Date(2026, 12, 1, 10, 11, 12, 0, time.UTC)
		tsBeta := time.Date(2026, 12, 2, 13, 14, 15, 0, time.UTC)
		if err := st.db.Exec(`UPDATE namespace_migrations SET applied_at = ? WHERE namespace = 'quota' AND version = 2`, tsAlpha).Error; err != nil {
			t.Fatal(err)
		}
		if err := st.db.Exec(`UPDATE namespace_migrations SET applied_at = ? WHERE namespace = 'quota' AND version = 3`, tsBeta).Error; err != nil {
			t.Fatal(err)
		}
		if err := st.db.Exec(`INSERT INTO ee_quota_alpha (id, label) VALUES (1, 'a-row')`).Error; err != nil {
			t.Fatal(err)
		}
		if err := st.db.Exec(`INSERT INTO ee_quota_beta (id, count) VALUES (1, 42)`).Error; err != nil {
			t.Fatal(err)
		}

		upgraded, err := reopen(t, st, path, canonicalSet)
		if err != nil {
			t.Fatalf("upgrade renumbered DB: %v", err)
		}
		got := markers(t, upgraded, "quota")
		wantVersions := []int{1, 4, 5, 6, 7}
		if len(got) != len(wantVersions) {
			t.Fatalf("markers = %+v, want %v", got, wantVersions)
		}
		byVersion := map[int]NamespaceMigration{}
		for i, m := range got {
			if m.Version != wantVersions[i] {
				t.Fatalf("marker[%d] = %+v, want version %d", i, m, wantVersions[i])
			}
			byVersion[m.Version] = m
		}
		if !byVersion[5].AppliedAt.UTC().Equal(tsAlpha) {
			t.Fatalf("version 5 applied_at = %v, want %v", byVersion[5].AppliedAt, tsAlpha)
		}
		if !byVersion[6].AppliedAt.UTC().Equal(tsBeta) {
			t.Fatalf("version 6 applied_at = %v, want %v", byVersion[6].AppliedAt, tsBeta)
		}
		var label string
		if err := upgraded.db.Raw(`SELECT label FROM ee_quota_alpha WHERE id = 1`).Scan(&label).Error; err != nil || label != "a-row" {
			t.Fatalf("alpha row = %q, %v; want a-row", label, err)
		}
		var count int
		if err := upgraded.db.Raw(`SELECT count FROM ee_quota_beta WHERE id = 1`).Scan(&count).Error; err != nil || count != 42 {
			t.Fatalf("beta row = %d, %v; want 42", count, err)
		}
		if !upgraded.db.Migrator().HasTable("ee_quota_delta") {
			t.Fatal("step 7 table ee_quota_delta was not created")
		}

		// Re-opening again is an idempotent no-op.
		again, err := reopen(t, upgraded, path, canonicalSet)
		if err != nil {
			t.Fatalf("idempotent reopen: %v", err)
		}
		gotAgain := markers(t, again, "quota")
		if len(gotAgain) != len(got) || !gotAgain[2].AppliedAt.Equal(got[2].AppliedAt) || !gotAgain[3].AppliedAt.Equal(got[3].AppliedAt) {
			t.Fatalf("idempotent reopen changed markers: %+v -> %+v", got, gotAgain)
		}
	})

	t.Run("partial renumbered DB with only step 2 rewrites 2->5 and applies 6 and 7", func(t *testing.T) {
		partial := oldSet
		partial.Migrations = []Migration{oldSet.Migrations[0], oldSet.Migrations[1], oldSet.Migrations[3]} // 1, 2(alpha), 4(gamma)
		path := filepath.Join(t.TempDir(), "gpuworks.db")
		st := mustOpenWithSets(t, path, partial)
		tsAlpha := time.Date(2026, 12, 1, 10, 11, 12, 0, time.UTC)
		if err := st.db.Exec(`UPDATE namespace_migrations SET applied_at = ? WHERE namespace = 'quota' AND version = 2`, tsAlpha).Error; err != nil {
			t.Fatal(err)
		}
		if err := st.db.Exec(`INSERT INTO ee_quota_alpha (id, label) VALUES (1, 'only-alpha')`).Error; err != nil {
			t.Fatal(err)
		}
		upgraded, err := reopen(t, st, path, canonicalSet)
		if err != nil {
			t.Fatalf("upgrade partial step-2 DB: %v", err)
		}
		got := markers(t, upgraded, "quota")
		if len(got) != 5 || got[2].Version != 5 || !got[2].AppliedAt.UTC().Equal(tsAlpha) || got[3].Version != 6 || got[4].Version != 7 {
			t.Fatalf("partial step-2 markers = %+v, want 1,4,5(ts=%v),6,7", got, tsAlpha)
		}
		var label string
		if err := upgraded.db.Raw(`SELECT label FROM ee_quota_alpha WHERE id = 1`).Scan(&label).Error; err != nil || label != "only-alpha" {
			t.Fatalf("alpha row = %q, %v; want only-alpha", label, err)
		}
		if !upgraded.db.Migrator().HasTable("ee_quota_beta") || !upgraded.db.Migrator().HasTable("ee_quota_delta") {
			t.Fatal("missing tables for steps 6 or 7")
		}
	})

	t.Run("partial renumbered DB with only step 3 rewrites 3->6 and applies 5 and 7", func(t *testing.T) {
		partial := oldSet
		partial.Migrations = []Migration{oldSet.Migrations[0], oldSet.Migrations[2], oldSet.Migrations[3]} // 1, 3(beta), 4(gamma)
		path := filepath.Join(t.TempDir(), "gpuworks.db")
		st := mustOpenWithSets(t, path, partial)
		tsBeta := time.Date(2026, 12, 2, 13, 14, 15, 0, time.UTC)
		if err := st.db.Exec(`UPDATE namespace_migrations SET applied_at = ? WHERE namespace = 'quota' AND version = 3`, tsBeta).Error; err != nil {
			t.Fatal(err)
		}
		if err := st.db.Exec(`INSERT INTO ee_quota_beta (id, count) VALUES (1, 99)`).Error; err != nil {
			t.Fatal(err)
		}
		upgraded, err := reopen(t, st, path, canonicalSet)
		if err != nil {
			t.Fatalf("upgrade partial step-3 DB: %v", err)
		}
		got := markers(t, upgraded, "quota")
		if len(got) != 5 || got[2].Version != 5 || got[3].Version != 6 || !got[3].AppliedAt.UTC().Equal(tsBeta) || got[4].Version != 7 {
			t.Fatalf("partial step-3 markers = %+v, want 1,4,5,6(ts=%v),7", got, tsBeta)
		}
		var count int
		if err := upgraded.db.Raw(`SELECT count FROM ee_quota_beta WHERE id = 1`).Scan(&count).Error; err != nil || count != 99 {
			t.Fatalf("beta row = %d, %v; want 99", count, err)
		}
		if !upgraded.db.Migrator().HasTable("ee_quota_alpha") || !upgraded.db.Migrator().HasTable("ee_quota_delta") {
			t.Fatal("missing tables for steps 5 or 7")
		}
	})

	t.Run("hybrid DB with both legacy and canonical markers avoids primary key collision", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "gpuworks.db")
		st := mustOpenWithSets(t, path, oldSet)
		tsCanonical := time.Date(2026, 12, 5, 8, 0, 0, 0, time.UTC)
		if err := st.db.Create(&NamespaceMigration{Namespace: "quota", Version: 5, Name: "alpha", AppliedAt: tsCanonical}).Error; err != nil {
			t.Fatal(err)
		}
		upgraded, err := reopen(t, st, path, canonicalSet)
		if err != nil {
			t.Fatalf("upgrade hybrid DB: %v", err)
		}
		got := markers(t, upgraded, "quota")
		if len(got) != 5 || got[2].Version != 5 || !got[2].AppliedAt.UTC().Equal(tsCanonical) {
			t.Fatalf("hybrid markers = %+v, want 5 canonical markers preserving version 5 applied_at %v", got, tsCanonical)
		}
	})
}

func TestRenumberedNamespaceMigrationsRefuseUnknownAndMisnamedSteps(t *testing.T) {
	_, oldSet, canonicalSet := renumberedFixtures()

	cases := []struct {
		name     string
		mutate   func(t *testing.T, db *gorm.DB)
		wantErr  error
		wantSub  string
		keepVer2 bool
	}{
		{
			name: "wrong name at renumbered version",
			mutate: func(t *testing.T, db *gorm.DB) {
				if err := db.Exec(`UPDATE namespace_migrations SET name = 'other' WHERE namespace = 'quota' AND version = 2`).Error; err != nil {
					t.Fatal(err)
				}
			},
			wantSub:  "migration 2 (other) is recorded but this binary does not have it",
			keepVer2: true,
		},
		{
			name: "swapped names between renumbered versions",
			mutate: func(t *testing.T, db *gorm.DB) {
				if err := db.Exec(`UPDATE namespace_migrations SET name = 'beta' WHERE namespace = 'quota' AND version = 2`).Error; err != nil {
					t.Fatal(err)
				}
				if err := db.Exec(`UPDATE namespace_migrations SET name = 'alpha' WHERE namespace = 'quota' AND version = 3`).Error; err != nil {
					t.Fatal(err)
				}
			},
			wantSub:  "migration 2 (beta) is recorded but this binary does not have it",
			keepVer2: true,
		},
		{
			name: "unknown future step alongside valid renumbered steps",
			mutate: func(t *testing.T, db *gorm.DB) {
				if err := db.Create(&NamespaceMigration{Namespace: "quota", Version: 99, Name: "bogus", AppliedAt: time.Now().UTC()}).Error; err != nil {
					t.Fatal(err)
				}
			},
			wantErr:  ErrNamespaceTooNew,
			keepVer2: true,
		},
		{
			name: "valid version 2 paired with corrupted version 3 rewrites nothing",
			mutate: func(t *testing.T, db *gorm.DB) {
				if err := db.Exec(`UPDATE namespace_migrations SET name = 'corrupt' WHERE namespace = 'quota' AND version = 3`).Error; err != nil {
					t.Fatal(err)
				}
			},
			wantSub:  "migration 3 (corrupt) is recorded but this binary does not have it",
			keepVer2: true,
		},
		{
			name: "existing canonical version with wrong name",
			mutate: func(t *testing.T, db *gorm.DB) {
				if err := db.Create(&NamespaceMigration{Namespace: "quota", Version: 5, Name: "wrong", AppliedAt: time.Now().UTC()}).Error; err != nil {
					t.Fatal(err)
				}
			},
			wantSub:  `migration 5 is recorded as "wrong"`,
			keepVer2: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "gpuworks.db")
			st := mustOpenWithSets(t, path, oldSet)
			tc.mutate(t, st.db)
			if err := st.Close(); err != nil {
				t.Fatal(err)
			}
			if _, err := openWithSets(t, path, canonicalSet); err == nil {
				t.Fatal("expected openWithSets to refuse corrupted markers")
			} else {
				if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				if tc.wantSub != "" && !strings.Contains(err.Error(), tc.wantSub) {
					t.Fatalf("err = %v, want substring %q", err, tc.wantSub)
				}
			}
			// Verify the database was not mutated before validation failed.
			raw, err := openWithSets(t, path)
			if err != nil {
				t.Fatal(err)
			}
			var count int64
			if err := raw.db.Model(&NamespaceMigration{}).Where("namespace = 'quota' AND version = 2").Count(&count).Error; err != nil {
				t.Fatal(err)
			}
			if tc.keepVer2 && count != 1 {
				t.Fatalf("version 2 marker count = %d, want 1 (validation must fail before any rewrite)", count)
			}
		})
	}
}

func TestRenumberedNamespaceClusterUpgradeAndAdopt(t *testing.T) {
	ctx := context.Background()
	_, oldSet, canonicalSet := renumberedFixtures()
	canonicalNoNew := canonicalSet
	canonicalNoNew.Migrations = canonicalSet.Migrations[:4] // 1, 4, 5, 6 (same 4 steps as oldSet)

	t.Run("cluster upgrade rewrites renumbered DB even with zero new steps", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "gpuworks.db")
		st := mustOpenWithSets(t, path, oldSet)
		tsAlpha := time.Date(2026, 12, 1, 10, 11, 12, 0, time.UTC)
		if err := st.db.Exec(`UPDATE namespace_migrations SET applied_at = ? WHERE namespace = 'quota' AND version = 2`, tsAlpha).Error; err != nil {
			t.Fatal(err)
		}
		before := markers(t, st, "quota")
		keys := admitUpgradeMembers(t, st)

		// Even with zero new steps, AdoptExtensionSchemas keeps the member
		// closed (ErrExtensionSchemaNotApplied) until the maintenance window
		// rewrites the legacy markers.
		bound := &Store{db: st.db, storeState: &storeState{}}
		if err := bound.AdoptExtensionSchemas(ctx, []MigrationSet{canonicalNoNew}); !errors.Is(err, ErrExtensionSchemaNotApplied) {
			t.Fatalf("AdoptExtensionSchemas before rewrite = %v, want ErrExtensionSchemaNotApplied", err)
		}
		if after := markers(t, st, "quota"); len(after) != len(before) || after[1].Version != 2 || after[2].Version != 3 {
			t.Fatalf("AdoptExtensionSchemas mutated markers: %+v -> %+v", before, after)
		}

		next := st.ClusterUpgradeFor([]MigrationSet{canonicalNoNew})
		status, err := next.Status(ctx)
		if err != nil {
			t.Fatalf("Status with zero new steps: %v", err)
		}
		if status.AppliedExtensions != 2 || status.KnownExtensions != 4 || status.Pending() != 2 {
			t.Fatalf("status = appliedExt %d knownExt %d pending %d, want 2, 4, 2", status.AppliedExtensions, status.KnownExtensions, status.Pending())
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
		if err := st.AdoptExtensionSchemas(ctx, []MigrationSet{canonicalNoNew}); err != nil {
			t.Fatalf("AdoptExtensionSchemas after zero-new-step rewrite: %v", err)
		}
		got := markers(t, st, "quota")
		if len(got) != 4 || got[2].Version != 5 || !got[2].AppliedAt.UTC().Equal(tsAlpha) || got[3].Version != 6 {
			t.Fatalf("markers after zero-new-step rewrite = %+v, want 1,4,5(ts=%v),6", got, tsAlpha)
		}
	})

	t.Run("cluster upgrade migrates renumbered DB and refuses abort after marker rewrite", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "gpuworks.db")
		st := mustOpenWithSets(t, path, oldSet)
		tsAlpha := time.Date(2026, 12, 1, 10, 11, 12, 0, time.UTC)
		if err := st.db.Exec(`UPDATE namespace_migrations SET applied_at = ? WHERE namespace = 'quota' AND version = 2`, tsAlpha).Error; err != nil {
			t.Fatal(err)
		}
		keys := admitUpgradeMembers(t, st)

		// With rewrites and step 7 pending, AdoptExtensionSchemas returns ErrExtensionSchemaNotApplied.
		bound := &Store{db: st.db, storeState: &storeState{}}
		if err := bound.AdoptExtensionSchemas(ctx, []MigrationSet{canonicalSet}); !errors.Is(err, ErrExtensionSchemaNotApplied) {
			t.Fatalf("AdoptExtensionSchemas before upgrade = %v, want ErrExtensionSchemaNotApplied", err)
		}

		// Fail step 7 on the first Migrate attempt to verify Abort refuses once 2->5, 3->6 are rewritten.
		failOnce := true
		flaky := canonicalSet
		flaky.Migrations = append([]Migration(nil), canonicalSet.Migrations...)
		origApply := flaky.Migrations[4].Apply
		flaky.Migrations[4].Apply = func(tx *gorm.DB) error {
			if failOnce {
				failOnce = false
				return errors.New("injected step 7 failure")
			}
			return origApply(tx)
		}

		next := st.ClusterUpgradeFor([]MigrationSet{flaky})
		status, err := next.Status(ctx)
		if err != nil {
			t.Fatalf("Status on renumbered DB: %v", err)
		}
		if status.AppliedExtensions != 2 || status.KnownExtensions != 5 || status.Pending() != 3 {
			t.Fatalf("status = appliedExt %d knownExt %d pending %d, want 2, 5, 3", status.AppliedExtensions, status.KnownExtensions, status.Pending())
		}
		if byNS := status.AppliedExtensionMarkers(); byNS["quota"] != 2 {
			t.Fatalf("AppliedExtensionMarkers = %v, want quota:2", byNS)
		}
		for _, key := range keys {
			if err := next.Report(ctx, key); err != nil {
				t.Fatal(err)
			}
		}

		// Begin -> Abort BEFORE Migrate must succeed.
		if _, err := next.Begin(ctx); err != nil {
			t.Fatalf("Begin: %v", err)
		}
		if status, err = next.Abort(ctx); err != nil || status.Phase.Phase != MaintenanceServing {
			t.Fatalf("Abort before Migrate = %+v, %v", status.Phase, err)
		}

		// Abort clears member reports; re-report before starting the next window.
		for _, key := range keys {
			if err := next.Report(ctx, key); err != nil {
				t.Fatal(err)
			}
		}

		// Begin -> Migrate (rewrites 2->5, 3->6, then fails step 7) -> Abort MUST refuse!
		if _, err := next.Begin(ctx); err != nil {
			t.Fatalf("second Begin: %v", err)
		}
		if _, err := next.Migrate(ctx); err == nil || !strings.Contains(err.Error(), "injected step 7 failure") {
			t.Fatalf("first Migrate = %v, want injected failure", err)
		}
		if _, err := next.Abort(ctx); !errors.Is(err, ErrClusterUpgradeRefused) {
			t.Fatalf("Abort after markers rewritten = %v, want ErrClusterUpgradeRefused", err)
		}

		// Retry Migrate succeeds and Finish closes the window.
		if status, err = next.Migrate(ctx); err != nil || status.Pending() != 0 {
			t.Fatalf("retry Migrate = pending %d, %v", status.Pending(), err)
		}
		if status, err = next.Finish(ctx); err != nil || status.Phase.Phase != MaintenanceServing {
			t.Fatalf("Finish = %+v, %v", status.Phase, err)
		}
		if err := st.AdoptExtensionSchemas(ctx, []MigrationSet{canonicalSet}); err != nil {
			t.Fatalf("AdoptExtensionSchemas after upgrade: %v", err)
		}
		got := markers(t, st, "quota")
		if len(got) != 5 || got[2].Version != 5 || !got[2].AppliedAt.UTC().Equal(tsAlpha) {
			t.Fatalf("final markers = %+v, want 5 canonical markers preserving applied_at %v", got, tsAlpha)
		}
	})

	t.Run("cluster upgrade status and adopt refuse corrupted marker", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "gpuworks.db")
		st := mustOpenWithSets(t, path, oldSet)
		if err := st.db.Exec(`UPDATE namespace_migrations SET name = 'other' WHERE namespace = 'quota' AND version = 2`).Error; err != nil {
			t.Fatal(err)
		}
		if _, err := st.ClusterUpgradeFor([]MigrationSet{canonicalSet}).Status(ctx); !errors.Is(err, ErrSchemaIncompatible) {
			t.Fatalf("Status with corrupted marker = %v, want ErrSchemaIncompatible", err)
		}
		bound := &Store{db: st.db, storeState: &storeState{}}
		if err := bound.AdoptExtensionSchemas(ctx, []MigrationSet{canonicalSet}); err == nil || !strings.Contains(err.Error(), "migration 2 (other)") {
			t.Fatalf("AdoptExtensionSchemas with corrupted marker = %v, want refusal", err)
		}
	})
}
