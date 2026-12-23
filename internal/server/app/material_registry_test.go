package app

import (
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/memberdata"
)

// registeredExample is a concrete file the registered path p covers, as a
// slash path relative to the data directory: each pattern element filled in
// and, for a directory, a file below it in the shape its class's consumer
// writes.
func registeredExample(p memberdata.Path) string {
	elements := strings.Split(strings.TrimSuffix(p.Name, "/"), "/")
	for i, element := range elements {
		switch {
		case element == "**" && elements[0] == "catalog-packages":
			elements[i] = strings.Repeat("a", 64) + "/models/qwen"
		case strings.Contains(element, "*"):
			elements[i] = strings.Replace(element, "*", "0123456789abcdef", 1)
			if path.Ext(elements[i]) == "" && elements[0] == "benchmark-artifacts" {
				elements[i] += ".json"
			}
		}
	}
	name := strings.Join(elements, "/")
	if !p.Dir() {
		return name
	}
	switch p.Class {
	case memberdata.ClassBatchFile:
		return name + "/file-0123456789abcdef01234567"
	case memberdata.ClassCatalogOriginal:
		return name + "/" + strings.Repeat("d", 64)
	case memberdata.ClassCatalogPackage:
		return name + "/" + strings.Repeat("a", 64) + "/package.yaml"
	case memberdata.ClassBenchmarkDetail:
		return name + "/run-1-point-1-" + strings.Repeat("e", 64) + ".jsonl.gz"
	case "":
		if p.Kind == memberdata.KindMaterial { // the canonical copies, by digest
			return name + "/" + strings.Repeat("c", 2) + "/" + strings.Repeat("c", 64)
		}
	}
	return name + "/example"
}

// Every material class is read from registered paths, and every registered
// material path is one its class's consumer reads (what the inventory
// publishes and a receiver installs), is in a cluster backup the way the
// registry says, and is put back by a restore; nothing else is archived.
// The backup and restore lists are the registry's, so a material path
// registered with its class is backed up and restored without another list
// to edit (ADR 0120).
func TestEveryMaterialClassIsInventoriedBackedUpAndRestored(t *testing.T) {
	for _, class := range requiredMaterialClasses {
		if len(memberdata.ClassPaths(class)) == 0 {
			t.Errorf("material class %q has no registered path: register where its consumer reads it", class)
		}
	}
	dataDir := t.TempDir()
	type archivedPath struct{ registered, name string }
	var underData []archivedPath
	for _, p := range memberdata.Registry() {
		example := registeredExample(p)
		if got, ok := memberdata.Lookup(example); !ok || got.Name != p.Name {
			t.Errorf("%s: example %s is covered by %q, not by its own path", p.Name, example, got.Name)
			continue
		}
		if p.Kind != memberdata.KindMaterial {
			if validClusterBackupName(example) || validClusterBackupName("data/"+example) {
				t.Errorf("%s path %s is archived by a cluster backup", p.Kind, p.Name)
			}
			continue
		}
		if p.Class != "" && !validMaterialConsumerPath(p.Class, example) {
			t.Errorf("%s path %s (%s) is not a path the material inventory publishes for its class", p.Class, p.Name, example)
		}
		top := p.TopLevel()
		switch p.Backup {
		case memberdata.BackupUnderData:
			if !slices.Contains(clusterBackupMaterialDirectories, top) && !slices.Contains(clusterBackupMaterialFiles, top) {
				t.Errorf("%s: a restore does not put %s back", p.Name, top)
			}
			if !validClusterBackupName("data/" + example) {
				t.Errorf("%s: an archive may not carry data/%s", p.Name, example)
			}
			file := filepath.Join(dataDir, filepath.FromSlash(example))
			if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(file, []byte(p.Name), 0o600); err != nil {
				t.Fatal(err)
			}
			underData = append(underData, archivedPath{p.Name, "data/" + example})
		case memberdata.BackupOwnName:
			if !slices.Contains(clusterBackupOwnDirectories, top) && !slices.Contains(clusterBackupOwnFiles, top) {
				t.Errorf("%s: a restore does not put %s back", p.Name, top)
			}
			if !validClusterBackupName(example) {
				t.Errorf("%s: an archive may not carry %s", p.Name, example)
			}
		case memberdata.BackupRebuilt:
			if validClusterBackupName(example) || validClusterBackupName("data/"+example) {
				t.Errorf("%s is rebuilt by a restore, but an archive may carry it", p.Name)
			}
		default:
			t.Errorf("%s has no backup rule", p.Name)
		}
	}
	entries, err := clusterBackupMaterial(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	var archived []string
	for _, entry := range entries {
		archived = append(archived, entry.name)
	}
	for _, want := range underData {
		if !slices.Contains(archived, want.name) {
			t.Errorf("a cluster backup leaves out %s (%s); archived %v", want.name, want.registered, archived)
		}
	}
}
