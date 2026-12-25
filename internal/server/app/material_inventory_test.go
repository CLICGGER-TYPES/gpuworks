//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog/packages"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog/seed"
	"gpuworks.ai/gpuworks/internal/server/memberdata"
	"gpuworks.ai/gpuworks/internal/server/store"
)

type cancelingMaterialReader struct {
	cancel context.CancelFunc
	reads  int
}

func (reader *cancelingMaterialReader) Read(p []byte) (int, error) {
	reader.reads++
	reader.cancel()
	return copy(p, "material bytes"), nil
}

func TestMaterialInventoryHashStopsBetweenChunks(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	reader := &cancelingMaterialReader{cancel: cancel}
	if _, err := hashMaterialReader(ctx, reader); !errors.Is(err, context.Canceled) || reader.reads != 1 {
		t.Fatalf("cancelled inventory scan continued reading: reads=%d err=%v", reader.reads, err)
	}
}

func TestInstalledMaterialHashReturnsCancellation(t *testing.T) {
	rootPath := t.TempDir()
	body := []byte(strings.Repeat("x", 1<<20))
	if err := os.WriteFile(filepath.Join(rootPath, "installed"), body, 0600); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := verifyRootMaterial(ctx, root, "installed", materialTestDigest(body), int64(len(body))); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled installed material hash: %v", err)
	}
}

func TestRequiredMaterialInventoryFindsProductReferencesAndMissingBytes(t *testing.T) {
	root := t.TempDir()
	st, err := store.Open(filepath.Join(root, "gpuworks.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	write := func(name, body string) string {
		t.Helper()
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	write("master.key", "private master")
	write("cluster-enrollment/ca.key", "private authority")
	offline := write("images/offline.tar", "offline image bytes")
	offlineSHA := materialTestDigest([]byte("offline image bytes"))
	tokenizer := write("benchmark-artifacts/tokenizer-inventory.json", `{"model":{}}`)
	unreferencedTokenizer := write("benchmark-artifacts/tokenizer-123.json", `{"model":{}}`)
	detail := write("benchmark-artifacts/run-1-point-1.jsonl.gz", "detail bytes")
	write("model-logos/logo.png", "logo bytes")
	write("ssh-hostkeys.json", "trusted host bytes")
	write("dl/gpuworks-agent-linux-amd64", "operator override bytes")
	write("batch-files/file-inventory", "batch bytes")
	original := materialTestDigest([]byte("signed original"))
	write("catalog-packages/received/"+original, "signed original")
	installMarketRelease(t, st, "P1", "sha256:"+original)
	cache, err := packages.New(filepath.Join(root, "catalog-packages"))
	if err != nil {
		t.Fatal(err)
	}
	archive, err := seed.Archive()
	if err != nil {
		t.Fatal(err)
	}
	digest, _, err := cache.PutArchive(strings.NewReader(string(archive)))
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range []any{
		&store.InferenceModel{ModelID: "inventory-catalog", PackageDigest: digest},
		&store.Image{ImageRef: "inventory:offline", OfflineBlobPath: "offline.tar", OfflineBlobSHA256: offlineSHA, OfflineBlobBytes: int64(len("offline image bytes"))},
		&store.Image{ImageRef: "inventory:offline-alias", OfflineBlobPath: "offline.tar", OfflineBlobSHA256: offlineSHA, OfflineBlobBytes: int64(len("offline image bytes"))},
		&store.Model{Source: "local", SourceID: "inventory-logo", LogoPath: "logo.png"},
		&store.BenchmarkRun{TenantID: store.DefaultTenantID, Name: "inventory", TokenizerRef: tokenizer},
		&store.BenchmarkRun{TenantID: store.DefaultTenantID, Name: "remote-tokenizer", TokenizerRef: "https://example.invalid/tokenizer.json"},
		&store.BenchmarkPoint{RunID: 1, Seq: 1, DetailPath: detail},
		&store.BatchFile{TenantID: store.DefaultTenantID, ID: "file-inventory", Purpose: store.BatchFilePurposeInput, Filename: "in.jsonl", SHA256: materialTestDigest([]byte("batch bytes"))},
	} {
		if err := st.DB().Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	inventory, err := InspectRequiredMaterials(t.Context(), root, st)
	if err != nil {
		t.Fatal(err)
	}
	if err := inventory.CheckCoverage(inventory.Classes); err != nil {
		t.Fatal(err)
	}
	if count := len(slices.DeleteFunc(slices.Clone(inventory.Files), func(file MaterialFile) bool { return file.Class != MaterialOfflineImage })); count != 1 {
		t.Fatalf("shared offline archive appeared %d times in the material inventory", count)
	}
	if err := os.WriteFile(offline, []byte("offline image bytex"), 0600); err != nil {
		t.Fatal(err)
	}
	if partial, err := InspectRequiredMaterials(t.Context(), root, st); err == nil || len(partial.Files) != 0 {
		t.Fatalf("catalog-mismatched offline bytes published: %+v %v", partial, err)
	}
	if err := os.WriteFile(offline, []byte("offline image bytes"), 0600); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(inventory.Files, func(file MaterialFile) bool {
		return file.Class == MaterialBenchmarkInput && file.Path == unreferencedTokenizer
	}) {
		t.Fatal("accepted tokenizer upload disappeared before a run referenced it")
	}
	for _, class := range requiredMaterialClasses {
		if !slices.ContainsFunc(inventory.Files, func(file MaterialFile) bool { return file.Class == class && len(file.SHA256) == 64 }) {
			t.Fatalf("%s source bytes missing from inventory", class)
		}
		covered := slices.DeleteFunc(slices.Clone(inventory.Classes), func(candidate MaterialClass) bool { return candidate == class })
		if err := inventory.CheckCoverage(covered); err == nil || !strings.Contains(err.Error(), string(class)) {
			t.Fatalf("omitted %s class accepted: %v", class, err)
		}
	}
	local, err := persistLocalMaterialInventory(t.Context(), root, st, 7, inventory)
	if err != nil {
		t.Fatalf("ten-class local material persistence failed: %v", err)
	}
	for _, file := range inventory.Files {
		path := local[file.SHA256]
		if memberdata.Secret(file.Class) {
			// The master key and the member identity never enter the
			// canonical copies (ADR 0148 decision 1).
			if _, err := os.Lstat(filepath.Join(root, "material-replicas", file.SHA256[:2], file.SHA256)); path != "" || !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("%s has a canonical copy: %q %v", file.Class, path, err)
			}
			continue
		}
		if path != filepath.Join(root, "material-replicas", file.SHA256[:2], file.SHA256) {
			t.Fatalf("%s lacked a canonical local path", file.Class)
		}
		if digest, err := hashFile(path); err != nil || digest != file.SHA256 {
			t.Fatalf("%s canonical local bytes differ: %v", file.Class, err)
		}
	}
	// A manifest lists the trust roots only (ADR 0148 decision 2): the full
	// scan, which backups and restores take, is no manifest.
	identity := store.ClusterIdentity{ClusterID: strings.Repeat("a", 32)}
	key := strings.Repeat("b", 64)
	if _, err := buildMaterialManifest(root, inventory, local, identity, 7, key); err == nil || !strings.Contains(err.Error(), "not a trust root") {
		t.Fatalf("a manifest of every class = %v, want it refused", err)
	}
	trust, err := inspectTrustRootMaterials(t.Context(), root, st)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(trust.Classes, requiredMaterialClasses) {
		t.Fatalf("trust-root scan classes %v, want every class listed", trust.Classes)
	}
	listed := map[MaterialClass]bool{}
	for _, file := range trust.Files {
		if tier, _ := memberdata.TierOf(file.Class); tier != memberdata.TierTrustRoot {
			t.Fatalf("trust-root scan took %s material %s", file.Class, file.Path)
		}
		listed[file.Class] = true
	}
	for _, class := range []MaterialClass{MaterialMasterSecret, MaterialMemberIdentity, MaterialSSHHostKeys, MaterialAgentOverride} {
		if !listed[class] {
			t.Fatalf("trust-root scan missed %s", class)
		}
	}
	rawManifest, err := buildMaterialManifest(root, trust, local, identity, 7, key)
	if err != nil {
		t.Fatalf("trust-root manifest failed: %v", err)
	}
	manifest, err := parseMaterialManifest(rawManifest, identity, 7, key)
	if err != nil || len(manifest.Files) != len(trust.Files) {
		t.Fatalf("trust-root manifest omitted paths: %d/%d %v", len(manifest.Files), len(trust.Files), err)
	}
	for i, file := range trust.Files {
		rel, err := filepath.Rel(root, file.Path)
		if err != nil || manifest.Files[i].Class != file.Class || manifest.Files[i].Path != filepath.ToSlash(rel) || manifest.Files[i].SHA256 != file.SHA256 {
			t.Fatalf("%s consumer mapping differs: %+v %v", file.Class, manifest.Files[i], err)
		}
	}
	// The trust-root scan reads no data-class row and no data-class file: an
	// offline image whose bytes no longer match its row stops the full scan,
	// not this one.
	if err := os.WriteFile(offline, []byte("offline image bytex"), 0600); err != nil {
		t.Fatal(err)
	}
	if again, err := inspectTrustRootMaterials(t.Context(), root, st); err != nil || len(again.Files) != len(trust.Files) {
		t.Fatalf("trust-root scan with a changed data-class file = %d files, %v; want it unaffected", len(again.Files), err)
	}
	if err := os.WriteFile(offline, []byte("offline image bytes"), 0600); err != nil {
		t.Fatal(err)
	}

	target := t.TempDir()
	if err := os.Mkdir(filepath.Join(target, "material-replicas"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "master.key"), []byte("private master"), 0600); err != nil {
		t.Fatal(err)
	}
	targetIdentity := filepath.Join(target, "cluster-enrollment", "ca.key")
	if err := os.MkdirAll(filepath.Dir(targetIdentity), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(targetIdentity, []byte("target's own authority"), 0600); err != nil {
		t.Fatal(err)
	}
	receiver, err := newMaterialReceiver(filepath.Join(target, "material-replicas"), 8)
	if err != nil {
		t.Fatal(err)
	}
	for digest, source := range local {
		file, err := os.Open(source)
		if err != nil {
			t.Fatal(err)
		}
		_, receivedErr := receiver.Receive(t.Context(), digest, file)
		closeErr := file.Close()
		if err := errors.Join(receivedErr, closeErr); err != nil {
			t.Fatal(err)
		}
	}
	if err := checkInstalledMaterialManifest(t.Context(), receiver, manifest); err == nil {
		t.Fatal("uninstalled consumer paths were reported as installed")
	}
	if err := materializeReceivedManifest(t.Context(), receiver, manifest); err != nil {
		t.Fatalf("receiver could not install the trust-root manifest: %v", err)
	}
	if err := checkInstalledMaterialManifest(t.Context(), receiver, manifest); err != nil {
		t.Fatalf("installed consumer paths were not readable: %v", err)
	}
	if err := materializeReceivedManifest(t.Context(), receiver, manifest); err != nil {
		t.Fatalf("identical material retry was not idempotent: %v", err)
	}
	for _, file := range manifest.Files {
		installed := filepath.Join(target, filepath.FromSlash(file.Path))
		switch file.Class {
		case MaterialMemberIdentity:
			if file.Path == "cluster-enrollment/ca.key" {
				if retained, err := os.ReadFile(targetIdentity); err != nil || string(retained) != "target's own authority" {
					t.Fatalf("target enrollment identity was replaced: %q %v", retained, err)
				}
				continue
			}
			if _, err := os.Lstat(installed); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("source member identity was installed at %s: %v", file.Path, err)
			}
		case MaterialMasterSecret:
			if got, err := os.ReadFile(installed); err != nil || string(got) != "private master" {
				t.Fatalf("the master secret is only compared: %q %v", got, err)
			}
		default:
			if got, err := hashFile(installed); err != nil || got != file.SHA256 {
				t.Fatalf("%s installed bytes differ at %s: %v", file.Class, file.Path, err)
			}
		}
	}
	conflict := filepath.Join(target, "ssh-hostkeys.json")
	if err := os.WriteFile(conflict, []byte("different pins"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := checkInstalledMaterialManifest(t.Context(), receiver, manifest); err == nil {
		t.Fatal("damaged consumer path was reported as installed")
	}
	if err := materializeReceivedManifest(t.Context(), receiver, manifest); err == nil {
		t.Fatal("conflicting consumer file was overwritten or accepted")
	}
	if actual, err := os.ReadFile(conflict); err != nil || string(actual) != "different pins" {
		t.Fatalf("conflicting consumer file was replaced: %q %v", actual, err)
	}
	if err := os.Remove(detail); err != nil {
		t.Fatal(err)
	}
	// A committed detail with nothing at its path has not been replicated
	// here yet: it is pending, not missing (ADR 0095 decision 13).
	if partial, err := InspectRequiredMaterials(t.Context(), root, st); err != nil || !slices.Equal(partial.Pending, []string{"benchmark-artifacts/run-1-point-1.jsonl.gz"}) || slices.ContainsFunc(partial.Files, func(file MaterialFile) bool { return file.Class == MaterialBenchmarkDetail }) {
		t.Fatalf("absent committed detail = %+v %v, want it pending", partial, err)
	}
	// Every absent file is named, not only the first: whoever repairs the
	// member (or refuses its backup) sees the whole list at once.
	if err := os.Remove(offline); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(tokenizer); err != nil {
		t.Fatal(err)
	}
	_, err = InspectRequiredMaterials(t.Context(), root, st)
	var missing *materialsMissingError
	if !errors.As(err, &missing) || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("absent referenced files = %v, want them named as missing", err)
	}
	want := []string{"benchmark-artifacts/tokenizer-inventory.json", "images/offline.tar"}
	if got := missing.Paths(); !slices.Equal(got, want) {
		t.Fatalf("missing material paths = %v, want %v", got, want)
	}
	// A dangling link where a referenced file was is not an absence.
	if err := os.Symlink(filepath.Join(root, "nowhere"), offline); err != nil {
		t.Fatal(err)
	}
	if _, err := InspectRequiredMaterials(t.Context(), root, st); err == nil || errors.As(err, &missing) || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("dangling link at a referenced path = %v, want it refused as a link", err)
	}
}

func TestRequiredMaterialInventoryRejectsEscapingReferencesAndMissingIdentity(t *testing.T) {
	root := t.TempDir()
	st, err := store.Open(filepath.Join(root, "gpuworks.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := os.WriteFile(filepath.Join(root, "master.key"), []byte("master"), 0600); err != nil {
		t.Fatal(err)
	}
	image := store.Image{ImageRef: "inventory:escape", OfflineBlobPath: "../outside.tar", OfflineBlobSHA256: strings.Repeat("a", 64), OfflineBlobBytes: 7}
	if err := st.DB().Create(&image).Error; err != nil {
		t.Fatal(err)
	}
	// A name that leaves the image directory is a fault of the row alone,
	// the same on every member: left out and reported, no verdict (ADR 0095
	// decision 12, GWKS-792). The link below is this member's and stays one.
	inventory, err := InspectRequiredMaterials(t.Context(), root, st)
	if want := []MaterialRowFault{{Class: MaterialOfflineImage, Row: fmt.Sprintf("image %d", image.ID), Reason: "offline_blob_path is not a plain file name"}}; err != nil || !slices.Equal(inventory.RowFaults, want) {
		t.Fatalf("escaping image reference: %+v %v, want the row fault %+v", inventory.RowFaults, err, want)
	}
	if err := st.DB().Model(&store.Image{}).Where("image_ref = ?", "inventory:escape").Update("offline_blob_path", "").Error; err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "outside.tar")
	if err := os.WriteFile(outside, []byte("outside"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "images"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "images", "linked.tar")); err != nil {
		t.Fatal(err)
	}
	if err := st.DB().Model(&store.Image{}).Where("image_ref = ?", "inventory:escape").Update("offline_blob_path", "linked.tar").Error; err != nil {
		t.Fatal(err)
	}
	if _, err := InspectRequiredMaterials(t.Context(), root, st); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("linked image reference accepted: %v", err)
	}
	if err := st.DB().Model(&store.Image{}).Where("image_ref = ?", "inventory:escape").Update("offline_blob_path", "").Error; err != nil {
		t.Fatal(err)
	}
	if _, err := InspectRequiredMaterials(t.Context(), root, st); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "master.key")); err != nil {
		t.Fatal(err)
	}
	if _, err := InspectRequiredMaterials(t.Context(), root, st); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing master secret accepted: %v", err)
	}
}

// GWKS-782: the scope of benchmark-input material narrowed to references of
// the managed shape, and only the scope. A managed reference whose file is
// missing, or that names another member's artifact directory, is still a
// negative verdict; a reference of any other shape is no verdict, and a
// server-origin one is reported.
func TestRequiredMaterialInventoryKeepsVerdictsOnManagedTokenizersOnly(t *testing.T) {
	root := t.TempDir()
	st, err := store.Open(filepath.Join(root, "gpuworks.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := os.WriteFile(filepath.Join(root, "master.key"), []byte("master"), 0600); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "tokenizer.json")
	if err := os.WriteFile(outside, []byte(`{"model":{}}`), 0600); err != nil {
		t.Fatal(err)
	}
	harmless := []store.BenchmarkRun{
		{Name: "typed path", LoadOrigin: "server", TokenizerRef: outside},
		{Name: "bad artifact name", LoadOrigin: "server", TokenizerRef: "artifact://../tokenizer-x.json"},
		{Name: "engine", LoadOrigin: "server", TokenizerRef: "engine:"},
		{Name: "node path", LoadOrigin: "node-a", TokenizerRef: "engine:/models/m/tokenizer.json"},
		{Name: "node path shaped like an upload", LoadOrigin: "node-a", TokenizerRef: "/srv/benchmark-artifacts/tokenizer-1.json"},
		{Name: "unclean upload path", LoadOrigin: "server", TokenizerRef: filepath.Join(root, "benchmark-artifacts") + "//tokenizer-1.json"},
	}
	for i := range harmless {
		harmless[i].TenantID = store.DefaultTenantID
		if err := st.DB().Create(&harmless[i]).Error; err != nil {
			t.Fatal(err)
		}
	}
	inventory, err := InspectRequiredMaterials(t.Context(), root, st)
	if err != nil {
		t.Fatalf("references that are not server tokenizers failed the inventory: %v", err)
	}
	if want := []uint{harmless[0].ID, harmless[1].ID, harmless[5].ID}; !slices.Equal(inventory.UnmanagedTokenizerRuns, want) {
		t.Fatalf("unmanaged server tokenizer runs = %v, want %v", inventory.UnmanagedTokenizerRuns, want)
	}
	for _, tc := range []struct {
		name, ref string
		verdict   func(error) bool
	}{
		{"missing in this member's directory", filepath.Join(root, "benchmark-artifacts", "tokenizer-gone.json"), func(err error) bool { return errors.Is(err, os.ErrNotExist) }},
		{"missing behind the engine", "engine:" + filepath.Join(root, "benchmark-artifacts", "tokenizer-gone.json"), func(err error) bool { return errors.Is(err, os.ErrNotExist) }},
		{"another member's directory", "/elsewhere/benchmark-artifacts/tokenizer-1.json", func(err error) bool { return err != nil && strings.Contains(err.Error(), "escapes") }},
		{"missing artifact name", "artifact://tokenizer-gone.json", func(err error) bool { return errors.Is(err, os.ErrNotExist) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := store.BenchmarkRun{TenantID: store.DefaultTenantID, Name: tc.name, LoadOrigin: "server", TokenizerRef: tc.ref}
			if err := st.DB().Create(&run).Error; err != nil {
				t.Fatal(err)
			}
			defer st.DB().Delete(&store.BenchmarkRun{}, run.ID)
			if _, err := InspectRequiredMaterials(t.Context(), root, st); !tc.verdict(err) {
				t.Fatalf("managed reference %q lost its verdict: %v", tc.ref, err)
			}
		})
	}
}
