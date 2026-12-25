package cli

import (
	"encoding/json"
	"io"
	"log/slog"
	"path/filepath"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestMigrateNormalizesLegacyLaunchConfigs(t *testing.T) {
	restore := servingBackend
	servingBackend = func() store.RuntimeBackend { return store.RuntimeBackend{} }
	t.Cleanup(func() { servingBackend = restore })

	dbPath := filepath.Join(t.TempDir(), "gpuworks.db")
	st, err := store.Open(dbPath, bus.New())
	if err != nil {
		t.Fatal(err)
	}
	dep := &store.Deployment{
		TenantID:                 store.DefaultTenantID,
		Name:                     "legacy",
		ServedName:               "legacy",
		Engine:                   "vllm",
		State:                    store.DeployActive,
		QuickParams:              `{"max_model_len":4096}`,
		ExtraArgs:                "--max-model-len 8192 --chat-template /model/chat.jinja",
		CatalogSelectionSnapshot: `{"template_id":1,"spec_name":"balanced","extra_args":["--dtype","bfloat16","--load-format","fastsafetensors"]}`,
	}
	if err := st.DB().Create(dep).Error; err != nil {
		_ = st.Close()
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := (Options{}).migrate(log, []string{"--db", dbPath}); err != nil {
		t.Fatalf("migrate failed: %v", err)
	}

	reopened, err := store.Open(dbPath, bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	got, err := reopened.GetDeployment(dep.ID)
	if err != nil {
		t.Fatal(err)
	}
	var quick map[string]any
	if err := json.Unmarshal([]byte(got.QuickParams), &quick); err != nil {
		t.Fatal(err)
	}
	if quick["max_model_len"] != float64(8192) || quick["dtype"] != "bfloat16" {
		t.Fatalf("migrated quick_params = %v, want max_model_len=8192 dtype=bfloat16", quick)
	}
	if got.ExtraArgs != "--chat-template /model/chat.jinja" {
		t.Fatalf("migrated extra_args = %q, want residual only", got.ExtraArgs)
	}
}
