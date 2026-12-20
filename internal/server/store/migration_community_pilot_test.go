package store

import (
	"fmt"
	"testing"

	"gorm.io/gorm"
)

func communityPilot(t *testing.T, version int) *gorm.DB {
	t.Helper()
	_, db := databaseThrough(t, 324)
	catalog := migrationByName(t, communityCatalogMarker)
	catalog.Version = 325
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
	if version == 326 {
		bindings := migrationByName(t, "community_release_bindings")
		bindings.Version = 326
		if err := migrateDB(db, []migration{bindings}); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

func TestCommunityPilotUpgrade(t *testing.T) {
	for _, version := range []int{325, 326} {
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			db := communityPilot(t, version)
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
				m := db.Migrator()
				if !m.HasColumn("cluster_admissions", "member_id") || !m.HasColumn("cluster_invitations", "replaces_key_fingerprint") ||
					!m.HasIndex("cluster_admissions", "idx_cluster_admission_member_id") || !m.HasIndex("cluster_invitations", "idx_cluster_invitation_replaces") ||
					!m.HasTable(&BatchResultSegment{}) {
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

func TestCommunityPilotRollback(t *testing.T) {
	db := communityPilot(t, 326)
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
			db := communityPilot(t, 326)
			if err := db.Exec(sql).Error; err != nil {
				t.Fatal(err)
			}
			if err := migrateDB(db, migrations); err == nil || db.Migrator().HasTable(&BatchResultSegment{}) {
				t.Fatalf("accepted unexpected pilot %s", name)
			}
		})
	}
}
