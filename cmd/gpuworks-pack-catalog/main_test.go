package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog/seed"
)

// TestPackCatalogProcess is not a test: TestPackCatalogJudgesDockerArgs runs
// it in a process of its own, because the command ends the process.
func TestPackCatalogProcess(t *testing.T) {
	for i, arg := range os.Args {
		if arg == "--" {
			os.Args = append(os.Args[:1], os.Args[i+1:]...)
			main()
			return
		}
	}
	t.Skip("runs only as the child of TestPackCatalogJudgesDockerArgs")
}

// The command packs a catalog whose docker_args are complete, and refuses one
// that ends them with an option whose value is missing, without leaving a file.
func TestPackCatalogJudgesDockerArgs(t *testing.T) {
	catalog, err := seed.Catalog()
	if err != nil {
		t.Fatal(err)
	}
	var model inferencecatalog.InferenceModel
	for _, candidate := range catalog.Models {
		if len(candidate.Specs) > 0 && len(candidate.Specs[0].Assets) == 0 {
			model = candidate
			break
		}
	}
	if model.ModelID == "" {
		t.Fatal("no built-in model whose first spec has no assets")
	}
	model.Specs = slices.Clone(model.Specs[:1])
	for _, tc := range []struct {
		name, refusal string
		args          []string
	}{
		{"complete", "", []string{"--hostname", "x"}},
		{"value missing", "option --hostname takes a value", []string{"--hostname"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model.Specs[0].DockerArgs = tc.args
			data, err := inferencecatalog.MarshalModelYAML(model)
			if err != nil {
				t.Fatal(err)
			}
			root := t.TempDir()
			directory := filepath.Join(root, "models", filepath.FromSlash(model.ModelID))
			if err := os.MkdirAll(directory, 0o755); err != nil {
				t.Fatal(err)
			}
			for path, content := range map[string]string{
				filepath.Join(root, "manifest.yaml"):   "schema_version: 1\npublished_at: 2026-08-31T00:00:00Z\nmodels: 1\nspecs: 1\n",
				filepath.Join(directory, "model.yaml"): string(data),
			} {
				if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			output := filepath.Join(t.TempDir(), "catalog.tar.gz")
			out, err := exec.Command(os.Args[0], "-test.run=^TestPackCatalogProcess$", "--", "--catalog", root, "--output", output).CombinedOutput()
			_, statErr := os.Stat(output)
			if tc.refusal == "" {
				if err != nil || statErr != nil {
					t.Fatalf("pack = %v, output %v:\n%s", err, statErr, out)
				}
				return
			}
			if err == nil || !strings.Contains(string(out), tc.refusal) || !os.IsNotExist(statErr) {
				t.Fatalf("pack = %v, output %v, want a refusal with %q:\n%s", err, statErr, tc.refusal, out)
			}
		})
	}
}
