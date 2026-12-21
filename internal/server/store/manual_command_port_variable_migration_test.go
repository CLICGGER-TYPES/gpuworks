package store

import (
	"errors"
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// A single-node manual command stored when every port number it wrote was
// replaced by the assigned port keeps running on the assigned port once a
// number is the port asked for: the migration writes each number as the API
// port variable, which expands to the assigned port. Multi-node and PD rows,
// variables, JSON argv, other modes, and every other key of the document are
// untouched; specs are rewritten alike; a failure rolls rows and marker back.
func TestManualCommandPortVariableMigration(t *testing.T) {
	const (
		seeded   = `{"command_mode":"manual","cmd_display":"set -eu\nexport A=1\nexec vllm serve /model --port 30000 --served-model-name q","command_includes_preparation":true,"future_key":{"kept":true}}`
		equals   = `{"command_mode":"manual","cmd_display":"exec sglang serve --port=31002"}`
		variable = `{"command_mode":"manual","cmd_display":"exec vllm serve /model --port ${GPUWORKS_API_PORT}"}`
		shellVar = `{"command_mode":"manual","cmd_display":"exec vllm serve /model --port $PORT"}`
		argv     = `{"command_mode":"manual","cmd_display":"[\"vllm\",\"serve\",\"--port\",\"30000\"]"}`
		engine   = `{"cmd_display":"vllm serve --port 30000"}`
		broken   = `{"command_mode":"manual","cmd_display":`
	)
	open := func(name string) *gorm.DB {
		db, err := gorm.Open(sqlite.Open(memdb.DSN(t, name)), &gorm.Config{})
		if err != nil {
			t.Fatal(err)
		}
		if err := db.AutoMigrate(&SchemaMigration{}); err != nil {
			t.Fatal(err)
		}
		for _, statement := range []string{
			"CREATE TABLE deployments (id INTEGER PRIMARY KEY, n_nodes INTEGER, placement TEXT, container_overrides TEXT)",
			"CREATE TABLE inference_specs (id INTEGER PRIMARY KEY, manual_command TEXT, multi_node TEXT, pd_mode TEXT)",
		} {
			if err := db.Exec(statement).Error; err != nil {
				t.Fatal(err)
			}
		}
		for id, row := range []struct {
			nnodes              int
			placement, override string
		}{
			{1, `{"tp":1}`, seeded},
			{0, "", equals},
			{1, "", variable},
			{1, "", shellVar},
			{1, "", argv},
			{1, "", engine},
			{1, "", broken},
			{2, "", seeded},
			{1, `{"pd":{"mode":"vllm-nixl"}}`, seeded},
			{1, `{"pd":null}`, equals},
		} {
			if err := db.Exec("INSERT INTO deployments (id, n_nodes, placement, container_overrides) VALUES (?, ?, ?, ?)", id+1, row.nnodes, row.placement, row.override).Error; err != nil {
				t.Fatal(err)
			}
		}
		for id, row := range []struct{ command, multiNode, pdMode string }{
			{"exec vllm serve /model --port 30000", "", ""},
			{"exec vllm serve /model --port 30000", `{"nodes":2}`, ""},
			{"exec vllm serve /model --port 30000", "", "vllm-nixl"},
			{"exec vllm serve /model --port 30000", `{"nodes":1}`, ""},
		} {
			if err := db.Exec("INSERT INTO inference_specs (id, manual_command, multi_node, pd_mode) VALUES (?, ?, ?, ?)", id+1, row.command, row.multiNode, row.pdMode).Error; err != nil {
				t.Fatal(err)
			}
		}
		return db
	}
	column := func(db *gorm.DB, table, name string, id int) string {
		var value string
		if err := db.Raw("SELECT "+name+" FROM "+table+" WHERE id = ?", id).Scan(&value).Error; err != nil {
			t.Fatal(err)
		}
		return value
	}
	m := migrationByName(t, "manual_command_port_variable")

	db := open("manual-command-port-variable")
	if err := migrateDB(db, []migration{m}); err != nil {
		t.Fatal(err)
	}
	wantDeployments := map[int]string{
		1:  `{"cmd_display":"set -eu\nexport A=1\nexec vllm serve /model --port ${GPUWORKS_API_PORT} --served-model-name q","command_includes_preparation":true,"command_mode":"manual","future_key":{"kept":true}}`,
		2:  `{"cmd_display":"exec sglang serve --port ${GPUWORKS_API_PORT}","command_mode":"manual"}`,
		3:  variable,
		4:  shellVar,
		5:  argv,
		6:  engine,
		7:  broken,
		8:  seeded,
		9:  seeded,
		10: `{"cmd_display":"exec sglang serve --port ${GPUWORKS_API_PORT}","command_mode":"manual"}`,
	}
	for id, want := range wantDeployments {
		if got := column(db, "deployments", "container_overrides", id); got != want {
			t.Fatalf("deployment %d = %s\nwant %s", id, got, want)
		}
	}
	for id, want := range map[int]string{
		1: "exec vllm serve /model --port ${GPUWORKS_API_PORT}",
		2: "exec vllm serve /model --port 30000",
		3: "exec vllm serve /model --port 30000",
		4: "exec vllm serve /model --port ${GPUWORKS_API_PORT}",
	} {
		if got := column(db, "inference_specs", "manual_command", id); got != want {
			t.Fatalf("spec %d = %s, want %s", id, got, want)
		}
	}
	var marker SchemaMigration
	if err := db.First(&marker, m.Version).Error; err != nil || marker.Name != "manual_command_port_variable" {
		t.Fatalf("marker = %+v err=%v", marker, err)
	}
	// Run again, the variables are no numbers and nothing changes.
	if err := db.Transaction(m.Apply); err != nil {
		t.Fatal(err)
	}
	for id, want := range wantDeployments {
		if got := column(db, "deployments", "container_overrides", id); got != want {
			t.Fatalf("not idempotent: deployment %d = %s", id, got)
		}
	}
	if err := migrateDB(db, []migration{m}); err != nil {
		t.Fatalf("marker skip: %v", err)
	}

	rollback := open("manual-command-port-variable-rollback")
	want := errors.New("injected manual port failure")
	failing := migration{Version: m.Version, Name: m.Name, Apply: func(tx *gorm.DB) error {
		if err := m.Apply(tx); err != nil {
			return err
		}
		return want
	}}
	if err := applyMigration(rollback, failing); !errors.Is(err, want) {
		t.Fatalf("error = %v", err)
	}
	if got := column(rollback, "deployments", "container_overrides", 1); got != seeded {
		t.Fatalf("failed migration kept its rewrite: %s", got)
	}
	var count int64
	if err := rollback.Model(&SchemaMigration{}).Where("version = ?", m.Version).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("marker count = %d err=%v", count, err)
	}
	if err := migrateDB(rollback, []migration{m}); err != nil {
		t.Fatalf("restart after rollback: %v", err)
	}
	if got := column(rollback, "deployments", "container_overrides", 1); got != wantDeployments[1] {
		t.Fatalf("restart after rollback did not migrate: %s", got)
	}
}
