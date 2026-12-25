package app

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// clusterBackupMaterialCase is one path a material class is read from.
// restoreRebuilds marks the identity paths a restore writes anew for the
// restored member instead of taking them from the archive.
type clusterBackupMaterialCase struct {
	path            string
	restoreRebuilds bool
}

// clusterBackupMaterialCases names, for every material class, where its
// consumer reads it. A class added to requiredMaterialClasses without a case
// here fails TestClusterBackupCoversEveryMaterialClass (GWKS-736).
var clusterBackupMaterialCases = map[MaterialClass][]clusterBackupMaterialCase{
	MaterialMasterSecret: {{path: "master.key"}},
	MaterialMemberIdentity: {
		{path: enrollmentDirectory + "/ca.key"},
		{path: "gpuworks.db.dqlite/.transport/policy.json", restoreRebuilds: true},
		{path: "gpuworks.db.join/member.key", restoreRebuilds: true},
	},
	MaterialCatalogPackage:  {{path: "catalog-packages/" + strings.Repeat("a", 64) + "/package.yaml"}},
	MaterialRuntimeAsset:    {{path: "catalog-packages/" + strings.Repeat("a", 64) + "/assets/runtime.bin"}},
	MaterialOfflineImage:    {{path: "images/offline.tar"}},
	MaterialBenchmarkInput:  {{path: "benchmark-artifacts/tokenizer-upload.json"}},
	MaterialBenchmarkDetail: {{path: "benchmark-artifacts/run-1-point-1-" + strings.Repeat("e", 64) + ".jsonl.gz"}},
	MaterialModelLogo:       {{path: "model-logos/logo.png"}},
	MaterialSSHHostKeys:     {{path: "ssh-hostkeys.json"}},
	MaterialAgentOverride:   {{path: "dl/gpuworks-agent-linux-amd64"}},
	MaterialBatchFile:       {{path: "batch-files/file-0123456789abcdef01234567"}},
	MaterialCatalogOriginal: {{path: "catalog-packages/received/" + strings.Repeat("d", 64)}},
}

// Every class of material a member replicates is also in a cluster backup,
// at the path its consumer reads. Before GWKS-736 the archive held offline
// images, benchmark files, SSH host pins and agent overrides only inside the
// replication cache, and a restore left their paths empty.
func TestClusterBackupCoversEveryMaterialClass(t *testing.T) {
	dataDir := t.TempDir()
	var materialPaths []string
	for _, class := range requiredMaterialClasses {
		cases, ok := clusterBackupMaterialCases[class]
		if !ok {
			t.Fatalf("material class %q has no backup case: archive its path in a cluster backup and add it here", class)
		}
		for _, c := range cases {
			if !validMaterialConsumerPath(class, c.path) {
				t.Fatalf("%s case %s is not a path its consumer reads", class, c.path)
			}
			switch {
			case c.restoreRebuilds:
				if validClusterBackupName(c.path) || validClusterBackupName("data/"+c.path) {
					t.Errorf("%s path %s is rebuilt by a restore, but an archive may carry it", class, c.path)
				}
			case class == MaterialMasterSecret || class == MaterialMemberIdentity:
				// BackupCluster archives these under their own names.
				if !validClusterBackupName(c.path) {
					t.Errorf("%s path %s cannot be archived", class, c.path)
				}
			default:
				path := filepath.Join(dataDir, filepath.FromSlash(c.path))
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(class), 0600); err != nil {
					t.Fatal(err)
				}
				materialPaths = append(materialPaths, "data/"+c.path)
			}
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
	for _, name := range materialPaths {
		if !slices.Contains(archived, name) {
			t.Errorf("a cluster backup leaves out %s; archived %v", name, archived)
		}
	}
}
