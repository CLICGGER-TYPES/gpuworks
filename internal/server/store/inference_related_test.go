package store

import (
	"errors"
	"testing"

	"gorm.io/gorm"
)

func TestInferenceCloneModelKeyMigration(t *testing.T) {
	_, db := databaseThrough(t, 337)
	m := migrationByName(t, "inference_clone_model_key")
	if db.Migrator().HasColumn(&InferenceModel{}, "CloneModelKey") {
		if err := db.Migrator().DropIndex(&InferenceModel{}, "CloneModelKey"); err != nil {
			t.Fatal(err)
		}
		if err := db.Exec("ALTER TABLE inference_models DROP COLUMN clone_model_key").Error; err != nil {
			t.Fatal(err)
		}
	}
	for i, key := range []string{"acme/main", "acme/main-copy", "acme/main-copy-copy-2", "acme/main-copy-3"} {
		repo := "acme/main"
		if i == 3 {
			repo = "acme/another"
		}
		if err := db.Exec("INSERT INTO inference_models (model_id,source) VALUES (?, 'user')", key).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Exec(`INSERT INTO inference_specs(model_id,source,name,engine,image,quantization,gpus,weight_sources)
			SELECT id,'user','fp8','vllm','runtime','fp8','{}',? FROM inference_models WHERE model_id=?`,
			`[{"provider":"huggingface","repo_id":"`+repo+`"}]`, key).Error; err != nil {
			t.Fatal(err)
		}
	}
	fail := m
	fail.Apply = func(tx *gorm.DB) error {
		if err := m.Apply(tx); err != nil {
			t.Fatal(err)
		}
		return errors.New("fail after backfill")
	}
	var markers int64
	if migrateDB(db, []migration{fail}) == nil || db.Migrator().HasColumn(&InferenceModel{}, "CloneModelKey") ||
		db.Model(&SchemaMigration{}).Where("version = ?", m.Version).Count(&markers).Error != nil || markers != 0 {
		t.Fatal("schema and marker must roll back together")
	}
	for range 2 {
		if err := migrateDB(db, []migration{m}); err != nil {
			t.Fatal(err)
		}
		if !db.Migrator().HasIndex(&InferenceModel{}, "CloneModelKey") ||
			db.Model(&SchemaMigration{}).Where("version = ? AND name = ?", 338, m.Name).Count(&markers).Error != nil || markers != 1 {
			t.Fatal("missing clone index or migration marker")
		}
		var rows []InferenceModel
		if err := db.Where("model_id LIKE 'acme/main%'").Order("id").Find(&rows).Error; err != nil || len(rows) != 4 ||
			rows[0].CloneModelKey != "" || rows[1].CloneModelKey != "acme/main" || rows[2].CloneModelKey != "acme/main" || rows[3].CloneModelKey != "" {
			t.Fatalf("unexpected legacy links: %+v %v", rows, err)
		}
	}
}

func TestRelatedInferenceModelsExcludeTemporaryReleases(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	in := communityInput("staged", "v1")
	in.DeploymentOnly = true
	if _, _, err := s.StoreCommunitySpec(in); err != nil {
		t.Fatal(err)
	}
	if _, rows, err := s.InTenant(1).RelatedInferenceModels(7, in.Model.ModelID); err != nil || len(rows) != 0 {
		t.Fatalf("unexpected temporary model: %+v %v", rows, err)
	}
}

func TestRelatedInferenceModelsRespectPrivateOrigins(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	rel, _, err := s.StoreCommunitySpec(communityInput("P1", "R12"))
	if err != nil {
		t.Fatal(err)
	}
	tenant := s.InTenant(1)
	copy := communityInput("P1", "R12").Model
	copy.ModelID = "custom/unrelated-name"
	if err := s.DB().Transaction(func(tx *gorm.DB) error {
		_, err := tenant.insertDerived(tx, 7, copy, PrivateOrigin{LocalReleaseID: rel.ID})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		tenant   TenantID
		owner    uint
		id, want string
		count    int
	}{
		{1, 7, copy.ModelID, "qwen/qwen3-8b", 2},
		{1, 7, "qwen/qwen3-8b", "qwen/qwen3-8b", 2},
		{1, 8, "qwen/qwen3-8b", "qwen/qwen3-8b", 1},
		{2, 7, copy.ModelID, copy.ModelID, 0},
	} {
		key, rows, err := s.InTenant(tc.tenant).RelatedInferenceModels(tc.owner, tc.id)
		if err != nil || key != tc.want || len(rows) != tc.count {
			t.Fatalf("%+v got %q, %d rows: %v", tc, key, len(rows), err)
		}
	}
}
