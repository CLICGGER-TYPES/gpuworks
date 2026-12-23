//go:build linux && dqlite

package app

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/benchexec"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog/packages"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog/seed"
	"gpuworks.ai/gpuworks/internal/server/provision"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/testport"
)

// clusterRestoreSeed is what seedEveryMaterial wrote and later reads back.
type clusterRestoreSeed struct {
	runID       uint
	detail      []byte
	sshEndpoint string
	sshPin      string
}

// seedEveryMaterial gives the member one database-referenced file of every
// material class, written where the product writes it.
func seedEveryMaterial(t *testing.T, dataDir string, st *store.Store) clusterRestoreSeed {
	t.Helper()
	write := func(name string, body []byte) string {
		t.Helper()
		path := filepath.Join(dataDir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, body, 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	cache, err := packages.New(filepath.Join(dataDir, "catalog-packages"))
	if err != nil {
		t.Fatal(err)
	}
	archive, err := seed.Archive()
	if err != nil {
		t.Fatal(err)
	}
	digest, _, err := cache.PutArchive(bytes.NewReader(archive))
	if err != nil {
		t.Fatal(err)
	}
	original := []byte("signed original")
	write("catalog-packages/received/"+materialTestDigest(original), original)
	installMarketRelease(t, st, "P1", "sha256:"+materialTestDigest(original))
	offline := []byte("offline image bytes")
	write("images/offline.tar", offline)
	write("benchmark-artifacts/tokenizer-restore.json", []byte(`{"model":{}}`))
	write("model-logos/logo.png", []byte("logo bytes"))
	write("dl/gpuworks-agent-linux-amd64", []byte("operator agent override"))
	batchInput := []byte(`{"custom_id":"r","method":"POST","url":"/v1/embeddings","body":{}}` + "\n")
	write("batch-files/file-000000000000000000000736", batchInput)
	pins, err := provision.NewFileHostKeyStore(filepath.Join(dataDir, "ssh-hostkeys.json"))
	if err != nil {
		t.Fatal(err)
	}
	seeded := clusterRestoreSeed{sshEndpoint: "192.0.2.20:22", sshPin: "SHA256:restore-pin"}
	if err := pins.Put(seeded.sshEndpoint, seeded.sshPin); err != nil {
		t.Fatal(err)
	}
	run := &store.BenchmarkRun{TenantID: store.DefaultTenantID, Name: "restore", TokenizerRef: "artifact://tokenizer-restore.json", KeepDetail: true, State: "completed"}
	for _, row := range []any{
		&store.InferenceModel{ModelID: "restore-catalog", PackageDigest: digest},
		&store.Image{ImageRef: "restore:offline", OfflineBlobPath: "offline.tar", OfflineBlobSHA256: materialTestDigest(offline), OfflineBlobBytes: int64(len(offline))},
		&store.Model{Source: "local", SourceID: "restore-logo", LogoPath: "logo.png"},
		&store.BatchFile{TenantID: store.DefaultTenantID, ID: "file-000000000000000000000736", Purpose: store.BatchFilePurposeInput, Filename: "in.jsonl", Bytes: int64(len(batchInput)), Lines: 1, SHA256: materialTestDigest(batchInput)},
		run,
	} {
		if err := st.DB().Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	var compressed bytes.Buffer
	gz := gzip.NewWriter(&compressed)
	fmt.Fprintf(gz, `{"version":1,"run_id":%d,"point_seq":1,"session_id":"s","turn":1}`+"\n", run.ID)
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	seeded.runID, seeded.detail = run.ID, compressed.Bytes()
	root := filepath.Join(dataDir, "benchmark-artifacts")
	staged := write("benchmark-artifacts/"+filepath.Base(benchexec.DetailStagingPath("", run.ID, 1)), seeded.detail)
	detail, err := benchexec.PublishDetail(root, run.ID, 1, staged)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(staged); err != nil {
		t.Fatal(err)
	}
	if err := st.DB().Create(&store.BenchmarkPoint{RunID: run.ID, Seq: 1, DetailPath: detail}).Error; err != nil {
		t.Fatal(err)
	}
	return seeded
}

// rewriteClusterBackup writes a copy of archive whose manifest still matches
// its entries, without the entry drop and with the entries in replace holding
// other bytes: an archive an earlier backup could have written.
func rewriteClusterBackup(t *testing.T, archive, drop string, replace map[string][]byte) string {
	t.Helper()
	unpacked := t.TempDir()
	backup, err := readClusterBackup(archive, unpacked)
	if err != nil {
		t.Fatal(err)
	}
	var entries []clusterBackupEntry
	for _, file := range backup.Manifest.Files {
		if file.Name == drop {
			continue
		}
		path := filepath.Join(unpacked, filepath.FromSlash(file.Name))
		if body, ok := replace[file.Name]; ok {
			if err := os.WriteFile(path, body, 0600); err != nil {
				t.Fatal(err)
			}
		}
		entries = append(entries, clusterBackupEntry{name: file.Name, path: path})
	}
	dest := filepath.Join(t.TempDir(), filepath.Base(archive))
	if _, err := writeClusterBackupArchive(dest, backup.Manifest, entries); err != nil {
		t.Fatal(err)
	}
	return dest
}

// GWKS-736: a member restored offline from a cluster backup finds every
// material the restored database names at the path its consumer reads, with
// the bytes it had: benchmark detail is served, SSH host pins load, and the
// member's own material inventory has nothing missing, so material
// replication does not close it once the others join again. An archive that
// lacks such a file, or holds other bytes for it, is refused and leaves
// nothing behind.
func TestClusterRestorePutsEveryMaterialAtItsPath(t *testing.T) {
	cfg, enrollmentAddress := enrollmentNativeConfig(t)
	if err := os.Chmod(cfg.DataDir, 0750); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 240*time.Second)
	defer cancel()
	if _, err := InitializeEnrollment(ctx, cfg, enrollmentAddress, "https://"+enrollmentAddress); err != nil {
		t.Fatal(err)
	}
	if _, err := ActivateDatabaseAddress(ctx, cfg, testport.Address(t)); err != nil {
		t.Fatal(err)
	}
	running, err := store.OpenRuntime(ctx, filepath.Join(cfg.DataDir, "gpuworks.db"), bus.New(), store.ReplicatedBackend())
	if err != nil {
		t.Fatal(err)
	}
	closed := false
	defer func() {
		if !closed {
			_ = running.Close()
		}
	}()
	seeded := seedEveryMaterial(t, cfg.DataDir, running)
	before, err := InspectRequiredMaterials(ctx, cfg.DataDir, running)
	if err != nil {
		t.Fatal(err)
	}
	for _, class := range requiredMaterialClasses {
		if !slices.ContainsFunc(before.Files, func(file MaterialFile) bool { return file.Class == class }) {
			t.Fatalf("the member holds no %s material: seed one so the restore of every class is proven", class)
		}
	}
	backup, err := BackupCluster(ctx, cfg, ClusterBackupOptions{Dir: t.TempDir(), Timeout: 60 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if err := running.Close(); err != nil {
		t.Fatal(err)
	}
	closed = true
	// The operator moves the old data directory aside and restores into the
	// same path.
	if err := os.Rename(cfg.DataDir, cfg.DataDir+".before-restore"); err != nil {
		t.Fatal(err)
	}
	options := ClusterRestoreOptions{Timeout: 120 * time.Second}
	nothingLeft := func(t *testing.T) {
		t.Helper()
		if _, err := os.Lstat(cfg.DataDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("a refused restore left the data directory: %v", err)
		}
		if stages, _ := filepath.Glob(filepath.Join(filepath.Dir(cfg.DataDir), ".cluster-restore-*")); len(stages) != 0 {
			t.Fatalf("a refused restore left %v", stages)
		}
	}
	// ADR 0148, GWKS-1195: a missing data-tier file (offline image) does not
	// refuse a restore; it is fetched by completion once a holder is online.
	// A missing trust-root file (master.key) still refuses the restore and
	// leaves nothing behind.
	t.Run("an archive without a data-tier offline image restores cleanly", func(t *testing.T) {
		withoutOffline := rewriteClusterBackup(t, backup.Path, "data/images/offline.tar", nil)
		target := filepath.Join(t.TempDir(), "data")
		if _, err := RestoreClusterMember(ctx, Config{DataDir: target}, withoutOffline, options); err != nil {
			t.Fatalf("restore without data-tier offline image = %v, want success", err)
		}
		if _, err := os.Lstat(filepath.Join(target, "images", "offline.tar")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("offline image should remain absent until completion fetches it: %v", err)
		}
	})
	t.Run("an archive without a trust-root master key is refused", func(t *testing.T) {
		withoutMaster := rewriteClusterBackup(t, backup.Path, "master.key", nil)
		if _, err := RestoreClusterMember(ctx, Config{DataDir: cfg.DataDir}, withoutMaster, options); !errors.Is(err, ErrClusterBackupInvalid) {
			t.Fatalf("restore without master.key = %v, want %v", err, ErrClusterBackupInvalid)
		}
		nothingLeft(t)
	})
	// A benchmark detail reference resolves by name in the staged directory
	// (ADR 0095 decision 18) and the tokenizer is artifact://, so no benchmark
	// row ties the archive to the backed-up data directory any more.
	t.Run("another data directory than the backed-up one", func(t *testing.T) {
		elsewhere := filepath.Join(t.TempDir(), "data")
		if _, err := RestoreClusterMember(ctx, Config{DataDir: elsewhere}, backup.Path, options); err != nil {
			t.Fatalf("restore elsewhere = %v, want the benchmark files found by name", err)
		}
		restored, err := store.OpenRuntime(ctx, filepath.Join(elsewhere, "gpuworks.db"), bus.New(), store.ReplicatedBackend())
		if err != nil {
			t.Fatalf("the member restored elsewhere does not open: %v", err)
		}
		defer func() { _ = restored.Close() }()
		inventory, err := InspectRequiredMaterials(ctx, elsewhere, restored)
		if err != nil || len(inventory.Pending) != 0 || len(inventory.RowFaults) != 0 {
			t.Fatalf("the member restored elsewhere: inventory pending=%v faults=%v err=%v", inventory.Pending, inventory.RowFaults, err)
		}
		requireRestoredEnrollment(ctx, t, cfg.DataDir+".before-restore", elsewhere, restored)
	})

	if _, err := RestoreClusterMember(ctx, Config{DataDir: cfg.DataDir}, backup.Path, options); err != nil {
		t.Fatal(err)
	}
	reopened, err := store.OpenRuntime(ctx, filepath.Join(cfg.DataDir, "gpuworks.db"), bus.New(), store.ReplicatedBackend())
	if err != nil {
		t.Fatalf("the restored member does not open: %v", err)
	}
	defer func() {
		if err := reopened.Close(); err != nil {
			t.Error(err)
		}
	}()
	after, err := InspectRequiredMaterials(ctx, cfg.DataDir, reopened)
	if err != nil {
		t.Fatalf("the restored member's material inventory: %v", err)
	}
	if len(after.Pending) != 0 {
		t.Fatalf("the restored member waits for %v", after.Pending)
	}
	// The restore writes a new cluster generation into the enrollment
	// configuration (ADR 0137 decision 11), so that file is checked field by
	// field below rather than by the backed-up digest.
	enrollmentConfig := filepath.Join(cfg.DataDir, enrollmentDirectory, "config.json")
	for _, file := range before.Files {
		if file.Path == enrollmentConfig {
			if !slices.ContainsFunc(after.Files, func(restored MaterialFile) bool {
				return restored.Class == file.Class && restored.Path == file.Path
			}) {
				t.Errorf("after the restore %s material %s is not there", file.Class, file.Path)
			}
			continue
		}
		rebuilt := slices.ContainsFunc(clusterBackupMaterialCases[MaterialMemberIdentity], func(c clusterBackupMaterialCase) bool {
			return c.restoreRebuilds && strings.HasPrefix(file.Path, filepath.Join(cfg.DataDir, filepath.Dir(filepath.FromSlash(c.path)))+string(filepath.Separator))
		})
		if rebuilt {
			continue
		}
		// The restore writes each file anew, so the modification time the
		// restored member's scan records is not the one the backed-up member's
		// scan saw (ScanSize and ScanModTime are diagnostics); a material is
		// the same when its class, path and digest are (GWKS-954).
		if !slices.ContainsFunc(after.Files, func(restored MaterialFile) bool {
			return restored.Class == file.Class && restored.Path == file.Path && restored.SHA256 == file.SHA256
		}) {
			t.Errorf("after the restore %s material %s is not there with digest %s", file.Class, file.Path, file.SHA256)
		}
		if digest, err := hashFile(file.Path); err != nil || digest != file.SHA256 {
			t.Errorf("restored %s material %s = %s, %v; want %s", file.Class, file.Path, digest, err, file.SHA256)
		}
	}

	requireRestoredEnrollment(ctx, t, cfg.DataDir+".before-restore", cfg.DataDir, reopened)

	signer, token := adminSession(t, reopened)
	router := api.Router(api.Deps{Store: reopened, AuthSigner: signer, Benchmarks: api.BenchmarkHooks{ArtifactDir: filepath.Join(cfg.DataDir, "benchmark-artifacts")}})
	request := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/v1/benchmarks/%d/points/1/detail", seeded.runID), nil)
	request.Header.Set("Authorization", "Bearer "+token)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusOK || !bytes.Equal(response.Body.Bytes(), seeded.detail) {
		t.Fatalf("benchmark detail after the restore = %d (%d bytes), want 200 with the archived stream", response.Code, response.Body.Len())
	}
	pins, err := provision.NewFileHostKeyStore(filepath.Join(cfg.DataDir, "ssh-hostkeys.json"))
	if err != nil {
		t.Fatal(err)
	}
	if pin, ok := pins.Get(seeded.sshEndpoint); !ok || pin != seeded.sshPin {
		t.Fatalf("SSH host pin after the restore = %q, %v", pin, ok)
	}
}

// requireRestoredEnrollment checks the one member-identity file a restore
// rewrites on purpose: the enrollment configuration carries the new cluster
// generation the restore wrote into the database (ADR 0137 decision 11), and
// every other field is the backed-up member's, whichever data directory the
// restore went into.
func requireRestoredEnrollment(ctx context.Context, t *testing.T, backedUpDir, restoredDir string, restored *store.Store) {
	t.Helper()
	want, ok, err := readStatusEnrollment(backedUpDir)
	if err != nil || !ok {
		t.Fatalf("the backed-up enrollment configuration = %v, %v", ok, err)
	}
	got, ok, err := readStatusEnrollment(restoredDir)
	if err != nil || !ok {
		t.Fatalf("the restored enrollment configuration = %v, %v", ok, err)
	}
	generation, err := restored.ClusterGeneration(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got.Generation <= want.Generation || got.Generation != generation {
		t.Fatalf("restored enrollment generation = %d, want above the backed-up %d and equal to the database's %d", got.Generation, want.Generation, generation)
	}
	got.Generation = want.Generation
	if got != want {
		t.Fatalf("restored enrollment configuration = %+v, want the backed-up %+v apart from the generation", got, want)
	}
}
