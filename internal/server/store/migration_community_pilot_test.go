package store

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"gorm.io/gorm"
)

func communityPilot(t *testing.T, first, version int) *gorm.DB {
	t.Helper()
	_, db := databaseThrough(t, first-1)
	catalog := migrationByName(t, communityCatalogMarker)
	catalog.Version = first
	if err := migrateDB(db, []migration{catalog}); err != nil {
		t.Fatal(err)
	}
	model := InferenceModel{ModelID: "pilot/model", Source: CommunitySpecSource, Specs: []InferenceSpecRow{
		{Source: CommunitySpecSource, Name: "local", Image: "pilot/image", WeightSources: "[]", GPUs: "{}"},
	}}
	if err := db.Create(&model).Error; err != nil {
		t.Fatal(err)
	}
	copy := CommunityCopy{CopyID: "pilot", HubID: "hub", PlanID: "plan", PublisherKind: "individual", PublisherID: "author", TemplateID: model.ID}
	release := CommunityRelease{CopyID: copy.CopyID, ReleaseID: "release", TemplateID: model.ID, ManifestSHA: "digest",
		ReceivedFileSHA: "original", PackageDigest: "package", Manifest: []byte("signed"), LocalSpecName: "local"}
	if err := db.Create(&copy).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&release).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&copy).Update("current_local_release_id", release.ID).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&DeploymentOrigin{DeploymentID: 42, TenantID: 1, OwnerAccountID: 1,
		CopyID: copy.CopyID, LocalReleaseID: release.ID, EffectiveConfigSHA: "config",
		EffectiveParams: []byte("params"), ArtifactRefs: []byte("refs")}).Error; err != nil {
		t.Fatal(err)
	}
	for i, name := range []string{"community_release_bindings", "community_release_pins", "inference_clone_model_key"} {
		if first+i+1 > version {
			break
		}
		step := migrationByName(t, name)
		step.Version = first + i + 1
		if err := migrateDB(db, []migration{step}); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

func TestCommunityPilotUpgrade(t *testing.T) {
	for _, history := range []struct{ first, last int }{{325, 326}, {331, 333}, {333, 336}, {335, 338}} {
		for version := history.first; version <= history.last; version++ {
			t.Run(fmt.Sprintf("%d-%d", history.first, version), func(t *testing.T) {
				db := communityPilot(t, history.first, version)
				for range 2 {
					if err := migrateDB(db, migrations); err != nil {
						t.Fatal(err)
					}
					for _, m := range migrations {
						if m.Version < 325 {
							continue
						}
						var marker SchemaMigration
						if err := db.First(&marker, m.Version).Error; err != nil || marker.Name != m.Name {
							t.Fatalf("marker %d: %q, %v", m.Version, marker.Name, err)
						}
					}
					var left int64
					if err := db.Model(&SchemaMigration{}).Where("version = ?", 335).Count(&left).Error; err != nil || left != 0 {
						t.Fatalf("marker 335 left behind: %d, %v", left, err)
					}
					m := db.Migrator()
					if !m.HasColumn("cluster_admissions", "member_id") || !m.HasColumn("cluster_invitations", "replaces_key_fingerprint") ||
						!m.HasIndex("cluster_admissions", "idx_cluster_admission_member_id") || !m.HasIndex("cluster_invitations", "idx_cluster_invitation_replaces") ||
						!m.HasTable(&BatchResultSegment{}) || !m.HasColumn(&Image{}, "PDIPC") ||
						!m.HasTable(&RetiredCacheDisposition{}) || !m.HasColumn(&ModelFile{}, "RemovalNodeID") ||
						!m.HasColumn(&ModelFile{}, "RemovalMount") || !m.HasIndex(&InferenceModel{}, "CloneModelKey") ||
						!m.HasIndex("deployment_origins", "idx_deployment_origin_release") {
						t.Fatal("missing upstream schema")
					}
					var n int
					err := db.Raw(`SELECT count(*) FROM community_copies c
					JOIN community_releases r ON c.current_local_release_id=r.id
					JOIN deployment_origins o ON o.local_release_id=r.id
					JOIN community_release_digests d ON d.hub_id=c.hub_id AND d.release_id=r.release_id
					WHERE d.manifest_sha='digest' AND r.received_file_sha='original' AND r.package_digest='package'
					AND CAST(r.manifest AS TEXT)='signed' AND o.deployment_id=42 AND o.effective_config_sha='config'
					AND CAST(o.effective_params AS TEXT)='params' AND CAST(o.artifact_refs AS TEXT)='refs'`).Row().Scan(&n)
					if err != nil || n != 1 {
						t.Fatalf("pilot data changed: %d, %v", n, err)
					}
				}
			})
		}
	}
}

func TestCommunityRelocationRollback(t *testing.T) {
	db := communityPilot(t, 331, 333)
	const oldCommand = "exec vllm serve /model --port 30000"
	if err := db.Exec("UPDATE inference_specs SET manual_command = ? WHERE name='local'", oldCommand).Error; err != nil {
		t.Fatal(err)
	}
	model := InferenceModel{ModelID: "user/model", Source: "user", Specs: []InferenceSpecRow{
		{Source: "user", Name: "custom", Image: "user/image", ManualCommand: oldCommand, WeightSources: "[]", GPUs: "{}"},
		{Source: "user", Name: "derived", Image: "user/image", ManualCommand: oldCommand, WeightSources: "[]", GPUs: "{}"},
	}}
	if err := db.Create(&model).Error; err != nil {
		t.Fatal(err)
	}
	var original CommunityRelease
	if err := db.First(&original).Error; err != nil {
		t.Fatal(err)
	}
	digest, err := privateConfigSHA(model.Specs[1])
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&PrivateOrigin{TenantID: 1, OwnerAccountID: 1, PrivateID: model.Specs[1].ID, LocalReleaseID: original.ID, ConfigSHA: digest}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`CREATE TRIGGER fail_port_marker BEFORE INSERT ON schema_migrations WHEN NEW.version=332
		BEGIN SELECT RAISE(ABORT,'injected failure'); END`).Error; err != nil {
		t.Fatal(err)
	}
	var before, after []SchemaMigration
	if err := db.Where("version >= ?", 331).Order("version").Find(&before).Error; err != nil {
		t.Fatal(err)
	}
	if err := migrateDB(db, migrations); err == nil {
		t.Fatal("accepted a failed port migration")
	}
	checkCommands := func(custom string) {
		t.Helper()
		for name, want := range map[string]string{"local": oldCommand, "custom": custom, "derived": oldCommand} {
			var got string
			if err := db.Raw("SELECT manual_command FROM inference_specs WHERE name=?", name).Row().Scan(&got); err != nil || got != want {
				t.Fatalf("%s manual command = %q, want %q: %v", name, got, want, err)
			}
		}
	}
	checkCommands(oldCommand)
	if err := db.Where("version >= ?", 331).Order("version").Find(&after).Error; err != nil || !slices.Equal(before, after) {
		t.Fatalf("changed markers on failure: %+v, %v", after, err)
	}
	if err := db.Exec("DROP TRIGGER fail_port_marker").Error; err != nil {
		t.Fatal(err)
	}
	if err := migrateDB(db, migrations); err != nil {
		t.Fatal(err)
	}
	checkCommands("exec vllm serve /model --port ${GPUWORKS_API_PORT}")
	for _, old := range before {
		var moved SchemaMigration
		if err := db.First(&moved, old.Version+5).Error; err != nil || moved.Name != old.Name || !moved.AppliedAt.Equal(old.AppliedAt) {
			t.Fatalf("lost applied migration %+v: %+v, %v", old, moved, err)
		}
	}
}

func TestCommunityRelocationFrom333Rollback(t *testing.T) {
	db := communityPilot(t, 333, 336)
	if err := db.Exec(`CREATE TRIGGER fail_removal_marker BEFORE INSERT ON schema_migrations WHEN NEW.version=334
		BEGIN SELECT RAISE(ABORT,'injected failure'); END`).Error; err != nil {
		t.Fatal(err)
	}
	var before, after []SchemaMigration
	if err := db.Where("version >= ?", 333).Order("version").Find(&before).Error; err != nil {
		t.Fatal(err)
	}
	if err := migrateDB(db, migrations); err == nil {
		t.Fatal("accepted a failed shared model removal migration")
	}
	if err := db.Where("version >= ?", 333).Order("version").Find(&after).Error; err != nil || !slices.Equal(before, after) ||
		db.Migrator().HasTable(&RetiredCacheDisposition{}) {
		t.Fatalf("partial relocation after failure: %+v, %v", after, err)
	}
	if err := db.Exec("DROP TRIGGER fail_removal_marker").Error; err != nil {
		t.Fatal(err)
	}
	if err := migrateDB(db, migrations); err != nil {
		t.Fatal(err)
	}
	for _, old := range before {
		var moved SchemaMigration
		if err := db.First(&moved, old.Version+3).Error; err != nil || moved.Name != old.Name || !moved.AppliedAt.Equal(old.AppliedAt) {
			t.Fatalf("lost applied migration %+v: %+v, %v", old, moved, err)
		}
	}
}

// 335 belongs to another migration. A database that has it is left alone; one
// whose 335 an earlier build of the marketplace took gives it back, with this
// build's list or with one that has the owner.
func TestCommunityRelocationLeaves335ToItsOwner(t *testing.T) {
	const owner = "deployment_generated_task_args"
	list := slices.Clone(migrations)
	catalog := slices.IndexFunc(list, func(m migration) bool { return m.Name == communityCatalogMarker })
	if catalog < 1 || list[catalog-1].Version >= 335 {
		t.Fatalf("community catalog at %d", catalog)
	}
	applied := 0
	withOwner := slices.Insert(list, catalog, migration{Version: 335, Name: owner, Apply: func(*gorm.DB) error { applied++; return nil }})
	marker := func(t *testing.T, db *gorm.DB, version int) SchemaMigration {
		t.Helper()
		var row SchemaMigration
		if err := db.First(&row, version).Error; err != nil {
			t.Fatalf("marker %d: %v", version, err)
		}
		return row
	}
	checkCommunity := func(t *testing.T, db *gorm.DB) {
		t.Helper()
		for i, name := range []string{communityCatalogMarker, "community_release_bindings", "community_release_pins", "inference_clone_model_key"} {
			if row := marker(t, db, 336+i); row.Name != name {
				t.Fatalf("marker %d is %q, want %q", 336+i, row.Name, name)
			}
		}
	}

	t.Run("recorded by its owner", func(t *testing.T) {
		_, db := databaseThrough(t, 334)
		at := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
		if err := db.Create(&SchemaMigration{Version: 335, Name: owner, AppliedAt: at}).Error; err != nil {
			t.Fatal(err)
		}
		for _, steps := range [][]migration{migrations, withOwner} {
			if err := migrateDB(db, steps); err != nil {
				t.Fatal(err)
			}
			if row := marker(t, db, 335); row.Name != owner || !row.AppliedAt.Equal(at) {
				t.Fatalf("changed marker: %+v", row)
			}
			checkCommunity(t, db)
		}
		if applied != 0 {
			t.Fatalf("applied the recorded migration %d times", applied)
		}
	})
	for version := 335; version <= 338; version++ {
		t.Run(fmt.Sprintf("taken through %d", version), func(t *testing.T) {
			applied = 0
			db := communityPilot(t, 335, version)
			before := marker(t, db, version)
			for range 2 {
				if err := migrateDB(db, withOwner); err != nil {
					t.Fatal(err)
				}
				if row := marker(t, db, 335); row.Name != owner || applied != 1 {
					t.Fatalf("marker %+v, applied %d times", row, applied)
				}
				checkCommunity(t, db)
			}
			if moved := marker(t, db, version+1); moved.Name != before.Name || !moved.AppliedAt.Equal(before.AppliedAt) {
				t.Fatalf("moved %+v to %+v", before, moved)
			}
		})
	}
	t.Run("an unknown schema is refused", func(t *testing.T) {
		db := communityPilot(t, 335, 338)
		if err := db.Exec("DROP INDEX idx_community_stage_release").Error; err != nil {
			t.Fatal(err)
		}
		if err := migrateDB(db, migrations); err == nil {
			t.Fatal("accepted an incomplete community schema")
		}
		if row := marker(t, db, 335); row.Name != communityCatalogMarker {
			t.Fatalf("changed marker after refusing: %+v", row)
		}
	})
}

func TestCommunityRelocationRejectsMissingCloneIndex(t *testing.T) {
	db := communityPilot(t, 333, 336)
	if err := db.Migrator().DropIndex(&InferenceModel{}, "CloneModelKey"); err != nil {
		t.Fatal(err)
	}
	if err := migrateDB(db, migrations); err == nil || db.Migrator().HasTable(&RetiredCacheDisposition{}) {
		t.Fatal("accepted incomplete clone schema")
	}
}

func TestCommunityRelocationRejectsUnknownState(t *testing.T) {
	for name, sql := range map[string]string{
		"marker": "UPDATE schema_migrations SET name='unknown' WHERE version=332",
		"gap":    "DELETE FROM schema_migrations WHERE version=332",
		"index":  "DROP INDEX idx_community_stage_release",
		"digest": "UPDATE community_release_digests SET manifest_sha='wrong'",
	} {
		t.Run(name, func(t *testing.T) {
			db := communityPilot(t, 331, 333)
			if err := db.Exec(sql).Error; err != nil {
				t.Fatal(err)
			}
			if err := migrateDB(db, migrations); err == nil {
				t.Fatal("accepted an unknown community schema")
			}
			var row SchemaMigration
			if err := db.First(&row, 331).Error; err != nil || row.Name != communityCatalogMarker {
				t.Fatalf("changed marker after refusing repair: %+v, %v", row, err)
			}
		})
	}
}

func TestCommunityPilotRollback(t *testing.T) {
	db := communityPilot(t, 325, 326)
	if err := db.Exec(`CREATE TRIGGER fail_marker BEFORE UPDATE ON schema_migrations WHEN OLD.version=326
		BEGIN SELECT RAISE(ABORT,'injected failure'); END`).Error; err != nil {
		t.Fatal(err)
	}
	if err := migrateDB(db, migrations); err == nil {
		t.Fatal("marked a partial upgrade")
	}
	var row SchemaMigration
	if err := db.First(&row, 325).Error; err != nil || row.Name != communityCatalogMarker ||
		db.Migrator().HasColumn("cluster_admissions", "member_id") || db.Migrator().HasTable(&BatchResultSegment{}) {
		t.Fatalf("partial schema after rollback: %v, %v", row, err)
	}
	if err := db.Exec("DROP TRIGGER fail_marker").Error; err != nil {
		t.Fatal(err)
	}
	if err := migrateDB(db, migrations); err != nil {
		t.Fatal(err)
	}
}

func TestCommunityPilotRejectsUnknownState(t *testing.T) {
	for name, sql := range map[string]string{
		"marker": "UPDATE schema_migrations SET name='unknown' WHERE version=326",
		"schema": "DROP INDEX idx_community_operations_expiry",
		"digest": "UPDATE community_release_digests SET manifest_sha='wrong'",
	} {
		t.Run(name, func(t *testing.T) {
			db := communityPilot(t, 325, 326)
			if err := db.Exec(sql).Error; err != nil {
				t.Fatal(err)
			}
			if err := migrateDB(db, migrations); err == nil || db.Migrator().HasTable(&BatchResultSegment{}) {
				t.Fatalf("accepted unexpected pilot %s", name)
			}
		})
	}
}
