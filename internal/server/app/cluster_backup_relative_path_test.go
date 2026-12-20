//go:build linux && dqlite

package app

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/serverconfig"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestClusterBackupTrustRootInventoryAcceptsRelativeDataDir(t *testing.T) {
	installDir := t.TempDir()
	dataDir := filepath.Join(installDir, "data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(dataDir, "gpuworks.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	write := func(rel, body string) {
		t.Helper()
		full := filepath.Join(dataDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("master.key", "private master")
	write("cluster-enrollment/ca.key", "private authority")
	write("ssh-hostkeys.json", "trusted host bytes")

	// Regression for GWKS-868: with a relative data directory ("data" / "./data"),
	// inspectTrustRootMaterials produces absolute file paths while EvalSymlinks("data")
	// stayed relative, causing filepath.Rel("data", "/.../data/...") to fail.
	t.Chdir(installDir)
	for _, relDir := range []string{"data", "./data"} {
		required, err := clusterBackupTrustRootInventory(t.Context(), relDir, st)
		if err != nil {
			t.Fatalf("clusterBackupTrustRootInventory(%q) failed: %v", relDir, err)
		}
		for _, want := range []string{"master.key", "cluster-enrollment/ca.key", "data/ssh-hostkeys.json"} {
			if !slices.Contains(required, want) {
				t.Fatalf("clusterBackupTrustRootInventory(%q) = %v, missing %q", relDir, required, want)
			}
		}
	}
}

func TestResolveClusterBackupDataDir(t *testing.T) {
	installDir := t.TempDir()
	dataDir := filepath.Join(installDir, "data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfgPath := serverconfig.Path(installDir)
	if err := serverconfig.Write(cfgPath, serverconfig.File{
		Listen:  serverconfig.Listen{Console: []string{"127.0.0.1:8800"}},
		DataDir: dataDir,
	}, 0o600); err != nil {
		t.Fatal(err)
	}

	t.Run("relative cfg.DataDir resolves to absolute path", func(t *testing.T) {
		t.Chdir(installDir)
		got, err := resolveClusterBackupDataDir(Config{DataDir: "./data"}, ClusterBackupOptions{ConfigFile: cfgPath})
		if err != nil {
			t.Fatalf("resolveClusterBackupDataDir: %v", err)
		}
		if !filepath.IsAbs(got) || got != dataDir {
			t.Fatalf("got %q, want %q", got, dataDir)
		}
	})

	t.Run("empty cfg.DataDir resolves from server.yaml", func(t *testing.T) {
		got, err := resolveClusterBackupDataDir(Config{}, ClusterBackupOptions{ConfigFile: cfgPath})
		if err != nil {
			t.Fatalf("resolveClusterBackupDataDir: %v", err)
		}
		if got != dataDir {
			t.Fatalf("got %q, want %q", got, dataDir)
		}
	})

	t.Run("relative data_dir in server.yaml resolves against config directory", func(t *testing.T) {
		relInstall := t.TempDir()
		relCfg := serverconfig.Path(relInstall)
		if err := serverconfig.Write(relCfg, serverconfig.File{
			Listen:  serverconfig.Listen{Console: []string{"127.0.0.1:8800"}},
			DataDir: "./member-data",
		}, 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := resolveClusterBackupDataDir(Config{}, ClusterBackupOptions{ConfigFile: relCfg})
		if err != nil {
			t.Fatalf("resolveClusterBackupDataDir: %v", err)
		}
		want := filepath.Join(relInstall, "member-data")
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("default ./data absent in cwd falls back to server.yaml data_dir", func(t *testing.T) {
		elsewhere := t.TempDir()
		t.Chdir(elsewhere)
		got, err := resolveClusterBackupDataDir(DefaultConfig(), ClusterBackupOptions{ConfigFile: cfgPath})
		if err != nil {
			t.Fatalf("resolveClusterBackupDataDir: %v", err)
		}
		if got != dataDir {
			t.Fatalf("got %q, want %q", got, dataDir)
		}
	})

	t.Run("server.yaml without data_dir fails clearly before backup starts", func(t *testing.T) {
		emptyCfg := filepath.Join(t.TempDir(), "server.yaml")
		if err := os.WriteFile(emptyCfg, []byte("listen:\n  console: [\"127.0.0.1:8800\"]\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := resolveClusterBackupDataDir(Config{}, ClusterBackupOptions{ConfigFile: emptyCfg}); err == nil || !strings.Contains(err.Error(), "sets no data_dir") {
			t.Fatalf("expected clear error for missing data_dir, got %v", err)
		}
	})

	t.Run("unreadable server.yaml fails clearly before backup starts", func(t *testing.T) {
		missingCfg := filepath.Join(t.TempDir(), "missing.yaml")
		if _, err := resolveClusterBackupDataDir(Config{}, ClusterBackupOptions{ConfigFile: missingCfg}); err == nil || !strings.Contains(err.Error(), "could not read") {
			t.Fatalf("expected clear error for unreadable server.yaml, got %v", err)
		}
	})
}
