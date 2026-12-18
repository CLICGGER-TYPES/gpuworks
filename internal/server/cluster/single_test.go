package cluster

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSingleDatabaseRefusesAmbiguousIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, info, members, want string
	}{
		{"missing-identity", "", "- ID: 1\n  Address: 127.0.0.1:19000\n", "identity is missing"},
		{"multiple-members", "ID: 1\nAddress: 127.0.0.1:19000\n", "- ID: 1\n  Address: 127.0.0.1:19000\n- ID: 2\n  Address: 127.0.0.1:19001\n", "not an established single-member"},
		{"different-member", "ID: 1\nAddress: 127.0.0.1:19000\n", "- ID: 2\n  Address: 127.0.0.1:19000\n", "not an established single-member"},
		{"mismatched-non-ephemeral-address", "ID: 1\nAddress: 127.0.0.1:19000\n", "- ID: 1\n  Address: 127.0.0.1:19001\n", "not an established single-member"},
		{"missing-membership", "ID: 1\nAddress: 127.0.0.1:19000\n", "", "read database membership"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, content := range map[string]string{"info.yaml": tc.info, "cluster.yaml": tc.members} {
				if content != "" {
					if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
						t.Fatal(err)
					}
				}
			}
			if _, err := OpenSingleDatabase(t.Context(), dir, "gpuworks.db"); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected %q, got %v", tc.want, err)
			}
		})
	}
}

func TestCanMigrateSingleDatabasePort(t *testing.T) {
	setup := func(t *testing.T) string {
		t.Helper()
		dir := t.TempDir()
		for name, content := range map[string]string{
			"info.yaml":    "ID: 1\nAddress: 127.0.0.1:45123\nRole: 0\n",
			"cluster.yaml": "- ID: 1\n  Address: 127.0.0.1:45123\n  Role: 0\n",
			"metadata1":    strings.Repeat("x", 32),
		} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}

	t.Run("plain established single member", func(t *testing.T) {
		ok, err := canMigrateSingleDatabasePort(setup(t))
		if err != nil || !ok {
			t.Fatalf("canMigrateSingleDatabasePort = %v, %v; want true, nil", ok, err)
		}
	})

	t.Run("metadata2 only", func(t *testing.T) {
		dir := setup(t)
		if err := os.Rename(filepath.Join(dir, "metadata1"), filepath.Join(dir, "metadata2")); err != nil {
			t.Fatal(err)
		}
		ok, err := canMigrateSingleDatabasePort(dir)
		if err != nil || !ok {
			t.Fatalf("canMigrateSingleDatabasePort = %v, %v; want true, nil", ok, err)
		}
	})

	t.Run("missing Raft metadata", func(t *testing.T) {
		dir := setup(t)
		if err := os.Remove(filepath.Join(dir, "metadata1")); err != nil {
			t.Fatal(err)
		}
		ok, err := canMigrateSingleDatabasePort(dir)
		if err != nil || ok {
			t.Fatalf("canMigrateSingleDatabasePort = %v, %v; want false, nil", ok, err)
		}
	})

	for _, marker := range []string{".transport-required", ".transport", "join"} {
		t.Run("marker "+marker, func(t *testing.T) {
			dir := setup(t)
			if err := os.WriteFile(filepath.Join(dir, marker), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			ok, err := canMigrateSingleDatabasePort(dir)
			if err != nil || ok {
				t.Fatalf("canMigrateSingleDatabasePort with %s = %v, %v; want false, nil", marker, ok, err)
			}
		})
	}

	t.Run("symlinked info.yaml", func(t *testing.T) {
		dir := setup(t)
		target := filepath.Join(t.TempDir(), "info.yaml")
		if err := os.WriteFile(target, []byte("ID: 1\nAddress: 127.0.0.1:45123\nRole: 0\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(dir, "info.yaml")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(dir, "info.yaml")); err != nil {
			t.Fatal(err)
		}
		ok, err := canMigrateSingleDatabasePort(dir)
		if err != nil || ok {
			t.Fatalf("canMigrateSingleDatabasePort with symlink = %v, %v; want false, nil", ok, err)
		}
	})

	t.Run("symlinked dir", func(t *testing.T) {
		realDir := setup(t)
		linkDir := filepath.Join(t.TempDir(), "linked.dqlite")
		if err := os.Symlink(realDir, linkDir); err != nil {
			t.Fatal(err)
		}
		ok, err := canMigrateSingleDatabasePort(linkDir)
		if err != nil || ok {
			t.Fatalf("canMigrateSingleDatabasePort with symlinked dir = %v, %v; want false, nil", ok, err)
		}
	})

	t.Run("symlinked metadata1 with regular metadata2", func(t *testing.T) {
		dir := setup(t)
		if err := os.Rename(filepath.Join(dir, "metadata1"), filepath.Join(dir, "metadata2")); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(t.TempDir(), "outside-metadata")
		if err := os.WriteFile(target, []byte(strings.Repeat("y", 32)), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(dir, "metadata1")); err != nil {
			t.Fatal(err)
		}
		ok, err := canMigrateSingleDatabasePort(dir)
		if err != nil || ok {
			t.Fatalf("canMigrateSingleDatabasePort with symlinked metadata1 = %v, %v; want false, nil", ok, err)
		}
	})
}
