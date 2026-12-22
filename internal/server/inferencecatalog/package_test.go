package inferencecatalog

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"gpuworks.ai/gpuworks/internal/server/inferencecatalog/catalogtest"
	"gpuworks.ai/gpuworks/pkg/catalogasset"
)

func packageFixture(t *testing.T) fstest.MapFS {
	t.Helper()
	model := flatFixture().Models[0]
	model.ModelID = "org/model"
	model.Specs[0].Assets = []Asset{{File: "assets/serve.py", SHA256: "e13cdff7de4a58aa927d0812d424a163af37d0619bebb12c0e68f042cd02a511", UnpackTo: "/opt/gpuworks/serve.py"}}
	data, err := MarshalModelYAML(model)
	if err != nil {
		t.Fatal(err)
	}
	return fstest.MapFS{
		"manifest.yaml":                    {Data: []byte("schema_version: 1\npublished_at: 2026-08-31T00:00:00Z\nmodels: 1\nspecs: 1\n")},
		"models/org/model/model.yaml":      {Data: data},
		"models/org/model/README.zh-CN.md": {Data: []byte("# 使用说明\n")},
		"models/org/model/assets/serve.py": {Data: []byte("print('ready')\n")},
	}
}

func TestLoadPackageValidatesModelOwnedLayoutAndSummary(t *testing.T) {
	loaded, err := LoadPackage(packageFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Manifest.Models != 1 || loaded.Catalog.Models[0].ModelID != "org/model" {
		t.Fatalf("loaded=%+v", loaded)
	}
	if got := loaded.Catalog.Models[0].Specs[0].Assets[0].SizeBytes; got != int64(len("print('ready')\n")) {
		t.Fatalf("asset size_bytes=%d", got)
	}

	wrongPath := packageFixture(t)
	wrongPath["models/wrong/model/model.yaml"] = wrongPath["models/org/model/model.yaml"]
	delete(wrongPath, "models/org/model/model.yaml")
	if _, err := LoadPackage(wrongPath); err == nil || !strings.Contains(err.Error(), "must be stored") {
		t.Fatalf("wrong path error=%v", err)
	}

	wrongCount := packageFixture(t)
	wrongCount["manifest.yaml"] = &fstest.MapFile{Data: []byte("schema_version: 1\npublished_at: 2026-08-31T00:00:00Z\nmodels: 2\nspecs: 1\n")}
	if _, err := LoadPackage(wrongCount); err == nil || !strings.Contains(err.Error(), "manifest says") {
		t.Fatalf("wrong count error=%v", err)
	}

	wrongSize := packageFixture(t)
	model, err := parseModelYAML(wrongSize["models/org/model/model.yaml"].Data)
	if err != nil {
		t.Fatal(err)
	}
	model.Specs[0].Assets[0].SizeBytes = 1
	wrongSize["models/org/model/model.yaml"].Data, err = MarshalModelYAML(model)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := LoadPackage(wrongSize); err == nil || !strings.Contains(err.Error(), "actual size") {
		t.Fatalf("wrong asset size error=%v", err)
	}
}

func TestLoadPackageRejectsUnknownFieldsAndEscapingIdentity(t *testing.T) {
	unknown := packageFixture(t)
	unknown["manifest.yaml"] = &fstest.MapFile{Data: []byte("schema_version: 1\npublished_at: 2026-08-31T00:00:00Z\nmodels: 1\nspecs: 1\nunknown: true\n")}
	if _, err := LoadPackage(unknown); err == nil {
		t.Fatal("unknown manifest field was accepted")
	}

	unexpected := packageFixture(t)
	unexpected["models/org/model/dependency.whl"] = &fstest.MapFile{Data: []byte("wheel")}
	if _, err := LoadPackage(unexpected); err == nil || !strings.Contains(err.Error(), "unexpected model file") {
		t.Fatalf("unexpected file error=%v", err)
	}

	catalog := flatFixture()
	catalog.Models[0].ModelID = "org/../escape"
	if err := ValidateFlatCatalog(&catalog); err == nil {
		t.Fatal("dot-segment model id was accepted")
	}
}

func TestPackPackageIsDeterministicAndContainsOnlyRegularFiles(t *testing.T) {
	fixture := packageFixture(t)
	var first, second bytes.Buffer
	if err := PackPackage(&first, fixture); err != nil {
		t.Fatal(err)
	}
	if err := PackPackage(&second, fixture); err != nil {
		t.Fatal(err)
	}
	if sha256.Sum256(first.Bytes()) != sha256.Sum256(second.Bytes()) {
		t.Fatal("deterministic package hashes differ")
	}

	gz, err := gzip.NewReader(bytes.NewReader(first.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	tarReader := tar.NewReader(gz)
	var names []string
	for {
		header, err := tarReader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if header.Typeflag != tar.TypeReg || header.Mode != 0o644 || !header.ModTime.Equal(time.Unix(0, 0).UTC()) {
			t.Fatalf("non-canonical header=%+v", header)
		}
		names = append(names, header.Name)
	}
	if !strings.Contains(strings.Join(names, "\n"), "models/org/model/model.yaml") {
		t.Fatalf("archive names=%v", names)
	}

	withSymlink := packageFixture(t)
	withSymlink["models/org/model/assets/link.py"] = &fstest.MapFile{Mode: fs.ModeSymlink}
	if err := PackPackage(io.Discard, withSymlink); err == nil {
		t.Fatal("non-regular package file was accepted")
	}
}

func TestWritePackageDirectoryRoundTrips(t *testing.T) {
	root := t.TempDir() + "/catalog"
	if err := WritePackageDirectory(root, "2026-08-31T00:00:00Z", flatFixture()); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadPackageDirectory(root)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Catalog.Models[0].ModelID != "org/model" || loaded.Manifest.Specs != 1 {
		t.Fatalf("loaded=%+v", loaded)
	}
	if err := WritePackageDirectory(root, "2026-08-31T00:00:00Z", flatFixture()); err == nil {
		t.Fatal("existing package directory was overwritten")
	}
}

func TestWritePackageDirectoryRoundTripsCrossModelComponentReferences(t *testing.T) {
	catalog := flatFixture()
	target := catalog.Models[0]
	target.ModelID = "org/target"
	target.Specs[0].Args = append(target.Specs[0].Args,
		"--speculative-config", `{"model":"/models/draft"}`)
	target.Specs[0].Components = []Component{
		{
			Name: "target", Role: "primary", Weights: target.Specs[0].Weights,
			WeightBytes: target.Specs[0].WeightBytes, MountPath: "/models/target",
		},
		{
			Name: "draft", Role: "speculative_draft", ModelID: "org/draft",
			Weights: target.Specs[0].Weights, WeightBytes: target.Specs[0].WeightBytes,
			MountPath: "/models/draft",
		},
	}
	draft := target
	draft.ModelID = "org/draft"
	draft.Specs = nil
	catalog.Models = []InferenceModel{target, draft}

	root := t.TempDir() + "/catalog"
	if err := WritePackageDirectory(root, "2026-08-31T00:00:00Z", catalog); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadPackageDirectory(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.Catalog.Models) != 2 || loaded.Manifest.Specs != 1 {
		t.Fatalf("loaded=%+v", loaded)
	}
}

func TestWritePackageDirectoryCopiesOnlyDeclaredModelFiles(t *testing.T) {
	fixture := packageFixture(t)
	model, err := parseModelYAML(fixture["models/org/model/model.yaml"].Data)
	if err != nil {
		t.Fatal(err)
	}
	source := t.TempDir()
	for _, name := range []string{"models/org/model/assets/serve.py", "models/org/model/README.zh-CN.md"} {
		file := fixture[name]
		target := source + "/" + name
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, file.Data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	root := t.TempDir() + "/catalog"
	if err := WritePackageDirectoryWithFiles(root, "2026-08-31T00:00:00Z", FlatCatalog{Models: []InferenceModel{model}}, os.DirFS(source)); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadPackageDirectory(root)
	if err != nil || loaded.Catalog.Models[0].ReadmeZHCN != "README.zh-CN.md" {
		t.Fatalf("loaded=%+v err=%v", loaded, err)
	}
	if _, err := os.Stat(root + "/models/org/model/assets/serve.py"); err != nil {
		t.Fatal(err)
	}
	if err := WritePackageDirectory(t.TempDir()+"/missing", "2026-08-31T00:00:00Z", FlatCatalog{Models: []InferenceModel{model}}); err == nil || !strings.Contains(err.Error(), "requires a package files source") {
		t.Fatalf("missing files source error=%v", err)
	}
}

func TestReadPackageArchiveRoundTripsAndRejectsLinks(t *testing.T) {
	var packed bytes.Buffer
	if err := PackPackage(&packed, packageFixture(t)); err != nil {
		t.Fatal(err)
	}
	archive, err := ReadPackageArchive(bytes.NewReader(packed.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	if archive.Package.Manifest.Models != 1 || archive.Package.Catalog.Models[0].ModelID != "org/model" {
		t.Fatalf("archive=%+v", archive.Package)
	}

	var malicious bytes.Buffer
	gz := gzip.NewWriter(&malicious)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "manifest.yaml", Typeflag: tar.TypeSymlink, Linkname: "outside"}); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadPackageArchive(bytes.NewReader(malicious.Bytes())); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("symlink archive error=%v", err)
	}
}

// TestReadPackageArchiveRejectsOversizedPackage is the GWKS-278 regression: a
// package whose compressed size passes the 16 MiB cap must fail with the
// size-limit error rather than the gzip/tar truncation errors. The two cases
// cover the cut-off point inside an entry and after both tar end blocks.
func TestReadPackageArchiveRejectsOversizedPackage(t *testing.T) {
	for _, test := range []struct {
		name  string
		build func(t *testing.T) []byte
	}{
		{name: "mid-entry", build: oversizedPackageArchive},
		{name: "after tar end blocks", build: oversizedPackageEndingAfterTar},
	} {
		t.Run(test.name, func(t *testing.T) {
			archive := test.build(t)
			_, err := ReadPackageArchive(bytes.NewReader(archive))
			assertOversizedPackageError(t, err)
			_, _, err = ReadPackageArchiveTolerant(bytes.NewReader(archive))
			assertOversizedPackageError(t, err)
		})
	}
}

func TestReadPackageArchiveKeepsCorruptionErrorWhenTruncatedBelowLimit(t *testing.T) {
	for _, test := range []struct {
		name  string
		build func(t *testing.T) []byte
	}{
		{name: "mid-stream", build: truncatedPackageArchive},
		{name: "after tar end blocks", build: truncatedPackageEndingAfterTar},
	} {
		t.Run(test.name, func(t *testing.T) {
			truncated := test.build(t)
			if int64(len(truncated)) > catalogasset.MaxPackageBytes {
				t.Fatalf("truncated fixture is %d bytes, want <= %d", len(truncated), catalogasset.MaxPackageBytes)
			}
			_, err := ReadPackageArchive(bytes.NewReader(truncated))
			if err == nil {
				t.Fatal("truncated package was accepted")
			}
			if strings.Contains(err.Error(), "exceeds") {
				t.Fatalf("truncated package error=%v, want corruption error", err)
			}
			if !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("truncated package error=%v, want io.ErrUnexpectedEOF", err)
			}
		})
	}
}

func TestReadPackageArchiveRejectsTrailingCompressedBytes(t *testing.T) {
	var archive bytes.Buffer
	if err := PackPackage(&archive, packageFixture(t)); err != nil {
		t.Fatal(err)
	}
	padding := int(catalogasset.MaxPackageBytes) - archive.Len() + 1
	if padding <= 0 {
		t.Fatalf("fixture archive is %d bytes, want <= %d", archive.Len(), catalogasset.MaxPackageBytes)
	}
	padded := append(bytes.Clone(archive.Bytes()), make([]byte, padding)...)
	if int64(len(padded)) <= catalogasset.MaxPackageBytes {
		t.Fatalf("padded fixture is %d bytes, want > %d", len(padded), catalogasset.MaxPackageBytes)
	}
	_, err := ReadPackageArchive(bytes.NewReader(padded))
	assertOversizedPackageError(t, err)
}

func TestReadPackageArchiveVerifiesGzipFooter(t *testing.T) {
	var valid bytes.Buffer
	if err := PackPackage(&valid, packageFixture(t)); err != nil {
		t.Fatal(err)
	}
	archive := bytes.Clone(valid.Bytes())
	archive[len(archive)-1] ^= 0xff
	if _, err := ReadPackageArchive(bytes.NewReader(archive)); err == nil || !errors.Is(err, gzip.ErrChecksum) {
		t.Fatalf("corrupt gzip error=%v, want gzip.ErrChecksum", err)
	}

	archive = bytes.Clone(valid.Bytes())
	archive[len(archive)-5] ^= 0xff
	if _, err := ReadPackageArchive(bytes.NewReader(archive)); err == nil || !errors.Is(err, gzip.ErrChecksum) {
		t.Fatalf("corrupt gzip size error=%v, want gzip.ErrChecksum", err)
	}
}

func truncatedPackageArchive(t *testing.T) []byte {
	t.Helper()
	var archive bytes.Buffer
	if err := PackPackage(&archive, packageFixture(t)); err != nil {
		t.Fatal(err)
	}
	return archive.Bytes()[:archive.Len()/2]
}

func truncatedPackageEndingAfterTar(t *testing.T) []byte {
	t.Helper()
	return catalogtest.TruncatedEndingAfterTar(t)
}

func assertOversizedPackageError(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("oversized package was accepted")
	}
	want := fmt.Sprintf("compressed inference catalog package exceeds %d bytes", catalogasset.MaxPackageBytes)
	if err.Error() != want {
		t.Fatalf("oversized package error=%v, want %q", err, want)
	}
}

func oversizedPackageArchive(t *testing.T) []byte {
	t.Helper()
	files := packageFixture(t)
	blob := make([]byte, catalogasset.MaxPackageBytes+2<<20)
	if _, err := rand.New(rand.NewSource(1)).Read(blob); err != nil {
		t.Fatal(err)
	}
	archive := packRawPackage(t, files, "models/org/model/assets/blob.bin", blob)
	if int64(archive.Len()) <= catalogasset.MaxPackageBytes {
		t.Fatalf("fixture archive is %d bytes, want > %d", archive.Len(), catalogasset.MaxPackageBytes)
	}
	return archive.Bytes()
}

func oversizedPackageEndingAfterTar(t *testing.T) []byte {
	t.Helper()
	return catalogtest.OversizedEndingAfterTar(t)
}

// packRawPackage writes a deterministic gzip+tar archive of files plus one
// extra entry, bypassing PackPackage's size validation so the reader's own cap
// is what the test exercises.
func packRawPackage(t *testing.T, files fstest.MapFS, extraName string, extra []byte) bytes.Buffer {
	t.Helper()
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	var archive bytes.Buffer
	gz := gzip.NewWriter(&archive)
	gz.Header.ModTime = time.Unix(0, 0).UTC()
	tw := tar.NewWriter(gz)
	write := func(name string, data []byte) {
		header := &tar.Header{Name: name, Mode: 0o644, Size: int64(len(data)), ModTime: time.Unix(0, 0).UTC(), Typeflag: tar.TypeReg, Format: tar.FormatPAX}
		if err := tw.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range names {
		write(name, files[name].Data)
	}
	write(extraName, extra)
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return archive
}

// Packages written before display names (schema 1) still load; one newer
// than this server's format is refused rather than half-read. A server that
// only knows schema 1 sees the current packages as newer and skips them,
// instead of failing on display_name_zh_cn in the strict model.yaml parser.
func TestLoadPackageAcceptsOlderSchemaAndRefusesNewer(t *testing.T) {
	for _, version := range []int{oldestPackageSchemaVersion, PackageSchemaVersion} {
		pkg := packageFixture(t)
		pkg["manifest.yaml"] = &fstest.MapFile{Data: []byte(fmt.Sprintf("schema_version: %d\npublished_at: 2026-08-31T00:00:00Z\nmodels: 1\nspecs: 1\n", version))}
		if _, err := LoadPackage(pkg); err != nil {
			t.Fatalf("schema_version %d: %v", version, err)
		}
	}
	for _, version := range []int{0, PackageSchemaVersion + 1} {
		pkg := packageFixture(t)
		pkg["manifest.yaml"] = &fstest.MapFile{Data: []byte(fmt.Sprintf("schema_version: %d\npublished_at: 2026-08-31T00:00:00Z\nmodels: 1\nspecs: 1\n", version))}
		if _, err := LoadPackage(pkg); err == nil || !strings.Contains(err.Error(), "unsupported inference catalog package schema_version") {
			t.Fatalf("schema_version %d: err = %v", version, err)
		}
	}
	if PackageSchemaVersion < 2 {
		t.Fatal("display names need package schema 2 so schema-1 servers skip these packages")
	}
}
