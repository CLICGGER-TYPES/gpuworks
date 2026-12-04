package store

import (
	"errors"
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// Migration 259 adds the container limit columns of deployments and template
// specs (ADR 0121). Existing rows state nothing, which is 0 (inherit); the
// marker is written with the columns, a rerun changes nothing, and a failure
// midway leaves neither.
func TestContainerResourceColumnsMigration(t *testing.T) {
	open := func(name string) *gorm.DB {
		db, err := gorm.Open(sqlite.Open(memdb.DSN(t, name)), &gorm.Config{})
		if err != nil {
			t.Fatal(err)
		}
		if err := db.AutoMigrate(&SchemaMigration{}); err != nil {
			t.Fatal(err)
		}
		for _, stmt := range []string{
			"CREATE TABLE deployments (id INTEGER PRIMARY KEY, name TEXT)",
			"INSERT INTO deployments (id, name) VALUES (1, 'chat')",
			"CREATE TABLE inference_specs (id INTEGER PRIMARY KEY, name TEXT)",
			"INSERT INTO inference_specs (id, name) VALUES (1, 'bf16')",
		} {
			if err := db.Exec(stmt).Error; err != nil {
				t.Fatal(err)
			}
		}
		return db
	}
	m := migrationByVersion(t, 259)
	if m.Name != "container_resource_limits" {
		t.Fatalf("migration 259 = %q", m.Name)
	}
	columns := []struct {
		table  string
		model  any
		fields []string
	}{
		{"deployments", &Deployment{}, []string{"CPULimitMillis", "MemoryLimitBytes"}},
		{"inference_specs", &InferenceSpecRow{}, []string{"CPULimitMillis", "MemoryLimitBytes"}},
	}

	db := open("container-resource-columns")
	if err := migrateDB(db, []migration{m}); err != nil {
		t.Fatal(err)
	}
	for _, c := range columns {
		var row struct{ CPU, Memory int64 }
		if err := db.Raw("SELECT cpu_limit_millis AS cpu, memory_limit_bytes AS memory FROM " + c.table + " WHERE id = 1").Scan(&row).Error; err != nil || row.CPU != 0 || row.Memory != 0 {
			t.Fatalf("%s existing row = %+v err=%v, want both 0 (inherit)", c.table, row, err)
		}
		if err := db.Exec("INSERT INTO " + c.table + " (id, name) VALUES (2, 'new')").Error; err != nil {
			t.Fatal(err)
		}
		var nulls int64
		if err := db.Raw("SELECT COUNT(*) FROM " + c.table + " WHERE cpu_limit_millis IS NULL OR memory_limit_bytes IS NULL").Scan(&nulls).Error; err != nil || nulls != 0 {
			t.Fatalf("%s rows with a NULL limit = %d err=%v; the columns are NOT NULL DEFAULT 0", c.table, nulls, err)
		}
	}
	var marker SchemaMigration
	if err := db.First(&marker, 259).Error; err != nil || marker.Name != "container_resource_limits" {
		t.Fatalf("marker = %+v err=%v", marker, err)
	}
	if err := migrateDB(db, []migration{m}); err != nil {
		t.Fatalf("not idempotent: %v", err)
	}

	rollback := open("container-resource-columns-rollback")
	want := errors.New("injected container limit failure")
	failing := migration{Version: m.Version, Name: m.Name, Apply: func(tx *gorm.DB) error {
		if err := m.Apply(tx); err != nil {
			return err
		}
		return want
	}}
	if err := applyMigration(rollback, failing); !errors.Is(err, want) {
		t.Fatalf("error = %v", err)
	}
	for _, c := range columns {
		for _, field := range c.fields {
			if rollback.Migrator().HasColumn(c.model, field) {
				t.Fatalf("%s.%s survived the failed migration", c.table, field)
			}
		}
	}
	var count int64
	if err := rollback.Model(&SchemaMigration{}).Where("version = ?", 259).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("marker count = %d err=%v", count, err)
	}
	if err := migrateDB(rollback, []migration{m}); err != nil {
		t.Fatalf("restart after rollback: %v", err)
	}
	for _, c := range columns {
		for _, field := range c.fields {
			if !rollback.Migrator().HasColumn(c.model, field) {
				t.Fatalf("%s.%s missing after the restart", c.table, field)
			}
		}
	}
}

// The limits a deployment and a template spec state are kept as written,
// including -1 (no limit).
func TestContainerResourceColumnsRoundTrip(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	dep, err := s.CreateDeployment(&Deployment{Name: "limited", ServedName: "limited-served", State: "active", CPULimitMillis: 2500, MemoryLimitBytes: -1})
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.GetDeployment(dep.ID)
	if err != nil || got.CPULimitMillis != 2500 || got.MemoryLimitBytes != -1 {
		t.Fatalf("deployment = %+v err=%v", got, err)
	}

	model := InferenceModel{ModelID: "gpuworks/limits", Source: "user"}
	if err := s.DB().Create(&model).Error; err != nil {
		t.Fatal(err)
	}
	spec := InferenceSpecRow{ModelID: model.ID, Source: "user", Name: "limited", Engine: "vllm", Image: "image", Quantization: "bf16", WeightSources: `[]`, GPUs: `{}`, MemoryLimitBytes: 64 << 30}
	if err := s.UpsertInferenceSpec(&spec); err != nil {
		t.Fatal(err)
	}
	// A later save of the same spec replaces the limits it states, -1
	// included, rather than keeping the first ones.
	again := spec
	again.ID, again.CPULimitMillis, again.MemoryLimitBytes = 0, -1, 0
	if err := s.UpsertInferenceSpec(&again); err != nil {
		t.Fatal(err)
	}
	var row InferenceSpecRow
	if err := s.DB().Where("model_id = ? AND name = ?", model.ID, "limited").First(&row).Error; err != nil || row.CPULimitMillis != -1 || row.MemoryLimitBytes != 0 {
		t.Fatalf("spec = cpu %d memory %d err=%v, want -1 and 0", row.CPULimitMillis, row.MemoryLimitBytes, err)
	}
}

// The site default is one value under container_resources: whole amounts per
// card, none negative. A refused value is refused at write by the same
// decoder the reader uses, and an absent or unreadable one reads as no
// default.
func TestContainerResourcePolicySetting(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	if got := s.ContainerResourcePolicy(); got != (ContainerResourcePolicy{}) {
		t.Fatalf("absent policy = %+v, want zero", got)
	}
	for _, bad := range []string{`null`, `[]`, `{"cpu_per_card_millis":-1}`, `{"memory_per_card_bytes":-5}`, `{"memory_per_card_bytes":1.5}`} {
		if err := CheckSettingValue(SettingContainerResources, bad); !IsInvalidSetting(err) {
			t.Fatalf("%s accepted: %v", bad, err)
		}
	}
	if err := CheckSettingValue(SettingContainerResources, `{"cpu_per_card_millis":4000,"memory_per_card_bytes":34359738368}`); err != nil {
		t.Fatal(err)
	}
	if err := s.SetContainerResourcePolicy(ContainerResourcePolicy{CPUPerCardMillis: 4000, MemoryPerCardBytes: 32 << 30}); err != nil {
		t.Fatal(err)
	}
	if got := s.ContainerResourcePolicy(); got.CPUPerCardMillis != 4000 || got.MemoryPerCardBytes != 32<<30 {
		t.Fatalf("policy = %+v", got)
	}
	if err := s.SetContainerResourcePolicy(ContainerResourcePolicy{CPUPerCardMillis: -1}); err == nil {
		t.Fatal("a negative default was stored")
	}
	if err := s.SetSetting(SettingContainerResources, `{"cpu_per_card_millis":"x"}`); err != nil {
		t.Fatal(err)
	}
	if got := s.ContainerResourcePolicy(); got != (ContainerResourcePolicy{}) {
		t.Fatalf("unreadable policy = %+v, want zero", got)
	}
}
