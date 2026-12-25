package inferencecatalog

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"testing/fstest"
	"time"

	"gopkg.in/yaml.v3"

	"gpuworks.ai/gpuworks/pkg/catalogasset"
)

// PackageSchemaVersion is the package format this server writes and the
// newest it reads. A server that sees a newer version on its channel treats
// the catalog as incompatible rather than download it.
//
//   - 2 added spec display names (display_name_zh_cn / display_name_en).
//     Packages of 1 still read here; their retired display_profile keys are
//     ignored with a warning.
//   - 3 marks the catalogs that state gpus.arch_id and api tokenizer_ref.
//     The servers that know only 2 parse model.yaml strictly and fail on
//     them, so they must be told the catalog is not for them.
//
// A server that knows 3 reads an official package tolerantly
// (LoadPackageTolerant), so a field or rule added to model.yaml no longer
// needs a new version. The version moves when the package layout or the
// manifest changes in a way an older server cannot skip.
const PackageSchemaVersion = 3

// oldestPackageSchemaVersion is the oldest package format this server reads.
const oldestPackageSchemaVersion = 1

// PackageManifest describes one executable inference catalog package. Counts
// are a checked summary, not a second model index: model identity comes only
// from models/**/model.yaml.
type PackageManifest struct {
	SchemaVersion int    `yaml:"schema_version" json:"schema_version"`
	PublishedAt   string `yaml:"published_at" json:"published_at"`
	Models        int    `yaml:"models" json:"models"`
	Specs         int    `yaml:"specs" json:"specs"`
}

// Package is the validated catalog plus its distribution metadata.
type Package struct {
	Manifest PackageManifest
	Catalog  FlatCatalog
}

type Archive struct {
	Package Package
	FS      fs.FS
}

// ReadPackageArchive decodes the distribution form without touching disk.
// Link-like entries, ambiguous paths, duplicate names, and oversized streams
// are rejected before the regular package validator sees the files.
func ReadPackageArchive(reader io.Reader) (Archive, error) {
	archive, _, err := readPackageArchive(reader, false, false)
	return archive, err
}

// ReadImportArchive refuses a release envelope before the ordinary catalog
// parser can discard it as a YAML comment. The verifier uses LoadPackage on
// authenticated bytes and does not go through this user import path.
func ReadImportArchive(reader io.Reader) (Archive, error) {
	archive, _, err := readPackageArchive(reader, false, true)
	return archive, err
}

func readPackageArchive(reader io.Reader, tolerant, userImport bool) (Archive, []Skipped, error) {
	limited := &countingReader{reader: io.LimitReader(reader, catalogasset.MaxPackageBytes+1)}
	// exceed reports the size-limit error once the cap has cut the input short.
	// The truncation can surface mid-entry or as gzip's close error after the
	// tar end blocks, which would otherwise hide the real cause: the package is
	// simply larger than the limit (GWKS-278).
	exceed := func() error {
		if limited.bytes > catalogasset.MaxPackageBytes {
			return fmt.Errorf("compressed inference catalog package exceeds %d bytes", catalogasset.MaxPackageBytes)
		}
		return nil
	}
	gz, err := gzip.NewReader(limited)
	if err != nil {
		if limitErr := exceed(); limitErr != nil {
			return Archive{}, nil, limitErr
		}
		return Archive{}, nil, fmt.Errorf("open inference catalog package gzip: %w", err)
	}
	gz.Multistream(false)
	tarReader := tar.NewReader(gz)
	files := fstest.MapFS{}
	var expanded int64
	for {
		header, err := tarReader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			if limitErr := exceed(); limitErr != nil {
				return Archive{}, nil, limitErr
			}
			return Archive{}, nil, fmt.Errorf("read inference catalog package tar: %w", err)
		}
		name := path.Clean(strings.ReplaceAll(header.Name, "\\", "/"))
		if name == "." || name != header.Name || path.IsAbs(header.Name) || !fs.ValidPath(name) || strings.HasPrefix(name, "../") {
			return Archive{}, nil, fmt.Errorf("unsafe inference catalog package path %q", header.Name)
		}
		if header.Typeflag == tar.TypeDir {
			continue
		}
		if header.Typeflag != tar.TypeReg {
			return Archive{}, nil, fmt.Errorf("inference catalog package entry %s is not a regular file", name)
		}
		if _, duplicate := files[name]; duplicate {
			return Archive{}, nil, fmt.Errorf("duplicate inference catalog package path %q", name)
		}
		if header.Size < 0 {
			return Archive{}, nil, fmt.Errorf("inference catalog package entry %s has a negative size", name)
		}
		expanded += header.Size
		if expanded > 64<<20 {
			return Archive{}, nil, errors.New("inference catalog package expands beyond 64 MiB")
		}
		data, err := io.ReadAll(io.LimitReader(tarReader, header.Size+1))
		if err != nil {
			if limitErr := exceed(); limitErr != nil {
				return Archive{}, nil, limitErr
			}
			return Archive{}, nil, fmt.Errorf("read inference catalog package entry %s: %w", name, err)
		}
		if int64(len(data)) != header.Size {
			return Archive{}, nil, fmt.Errorf("short inference catalog package entry %s", name)
		}
		if userImport && (path.Base(name) == "model.yaml" || name == "manifest.yaml") && HasMarketEnvelope(data) {
			return Archive{}, nil, ErrMarketEnvelope
		}
		files[name] = &fstest.MapFile{Data: data, Mode: 0o644}
	}
	// tar.Reader stops at the two zero end blocks without consuming the rest
	// of the gzip stream or the bytes after it. Drain both bounded streams so
	// trailing padding cannot bypass the compressed-size cap and gzip verifies
	// its CRC32/ISIZE footer even when the tar member is complete.
	remaining := int64(64<<20) - expanded
	drained, drainErr := io.Copy(io.Discard, io.LimitReader(gz, remaining+1))
	var finalizeErr error
	if drained > remaining {
		finalizeErr = errors.New("inference catalog package expands beyond 64 MiB")
	} else if drainErr != nil {
		finalizeErr = fmt.Errorf("read inference catalog package gzip: %w", drainErr)
	}
	if err := gz.Close(); err != nil && finalizeErr == nil {
		finalizeErr = fmt.Errorf("close inference catalog package gzip: %w", err)
	}
	if _, err := io.Copy(io.Discard, limited); err != nil && finalizeErr == nil {
		finalizeErr = fmt.Errorf("drain inference catalog package: %w", err)
	}
	if err := exceed(); err != nil {
		return Archive{}, nil, err
	}
	if finalizeErr != nil {
		return Archive{}, nil, finalizeErr
	}
	pkg, skipped, err := loadPackage(files, tolerant)
	if err != nil {
		return Archive{}, nil, err
	}
	return Archive{Package: pkg, FS: files}, skipped, nil
}

// PackageDigest identifies the exact deterministic distribution archive.
// CatalogVersion names a catalog package for display: its publication date
// and the start of its digest, since the date alone may stay the same across
// two different packages. The distribution index and the update view both use
// it (ADR 0040).
func CatalogVersion(publishedAt, digest string) string {
	date := strings.TrimSpace(publishedAt)
	if t, err := time.Parse(time.RFC3339, date); err == nil {
		date = t.UTC().Format("2006-01-02")
	}
	short := digest
	if len(short) > 8 {
		short = short[:8]
	}
	if date == "" {
		return short
	}
	return date + "." + short
}

func PackageDigest(fsys fs.FS) (string, error) {
	_, digest, err := LoadPackageDigest(fsys)
	return digest, err
}

// LoadPackageDigest returns the validated projection and exact archive digest
// after one semantic validation and a complete deterministic archive pass.
// The projection is the tolerant one PackPackage validates: a stored official
// package may hold specs this build skips, and it is digested as published.
// Failure returns neither a projection nor a digest. Mutable filesystem callers
// must retain their directory ownership and content checks around this read.
func LoadPackageDigest(fsys fs.FS) (Package, string, error) {
	hash := sha256.New()
	pkg, err := packPackage(hash, fsys)
	if err != nil {
		return Package{}, "", err
	}
	return pkg, hex.EncodeToString(hash.Sum(nil)), nil
}

// MarshalModelYAML emits the canonical per-model document used inside a
// package. Validation still runs at the whole-catalog boundary after loading,
// where duplicate model identities can be detected.
func MarshalModelYAML(model InferenceModel) ([]byte, error) {
	catalog := FlatCatalog{Models: []InferenceModel{model}}
	if err := validateFlatCatalogStructure(&catalog); err != nil {
		return nil, err
	}
	return yaml.Marshal(catalog.Models[0])
}

// WritePackageDirectory creates a new canonical package directory. Refusing
// to overwrite an existing target keeps release tooling from partially
// replacing the checked-in authority after a failed write.
func WritePackageDirectory(root, publishedAt string, catalog FlatCatalog) error {
	return WritePackageDirectoryWithFiles(root, publishedAt, catalog, nil)
}

// WritePackageDirectoryWithFiles publishes model YAML plus referenced
// model-local assets/readmes from source. The flat candidate remains the
// structured authority; source only supplies bytes whose names and hashes are
// already declared by that candidate.
func WritePackageDirectoryWithFiles(root, publishedAt string, catalog FlatCatalog, source fs.FS) error {
	if err := ValidateFlatCatalog(&catalog); err != nil {
		return err
	}
	if _, err := os.Stat(root); err == nil {
		return fmt.Errorf("inference catalog package output already exists: %s", root)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect inference catalog package output: %w", err)
	}
	if _, err := time.Parse(time.RFC3339, strings.TrimSpace(publishedAt)); err != nil {
		return fmt.Errorf("inference catalog package published_at must be RFC3339: %w", err)
	}
	sort.Slice(catalog.Models, func(i, j int) bool { return catalog.Models[i].ModelID < catalog.Models[j].ModelID })
	manifest := PackageManifest{SchemaVersion: PackageSchemaVersion, PublishedAt: publishedAt, Models: len(catalog.Models), Specs: countSpecs(catalog)}

	parent := filepath.Dir(root)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return fmt.Errorf("create inference catalog package parent: %w", err)
	}
	temporary, err := os.MkdirTemp(parent, ".catalog-package-*")
	if err != nil {
		return fmt.Errorf("create inference catalog package staging directory: %w", err)
	}
	keepTemporary := false
	defer func() {
		if !keepTemporary {
			_ = os.RemoveAll(temporary)
		}
	}()

	manifestData, err := yaml.Marshal(manifest)
	if err != nil {
		return fmt.Errorf("marshal inference catalog package manifest: %w", err)
	}
	if err := os.WriteFile(filepath.Join(temporary, "manifest.yaml"), manifestData, 0o644); err != nil {
		return fmt.Errorf("write inference catalog package manifest: %w", err)
	}
	for _, model := range catalog.Models {
		name, err := modelFileName(model.ModelID)
		if err != nil {
			return err
		}
		destination := filepath.Join(temporary, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(destination), 0o755); err != nil {
			return fmt.Errorf("create inference catalog model directory: %w", err)
		}
		data, err := MarshalModelYAML(model)
		if err != nil {
			return fmt.Errorf("marshal inference catalog model %s: %w", model.ModelID, err)
		}
		if err := os.WriteFile(destination, data, 0o644); err != nil {
			return fmt.Errorf("write inference catalog model %s: %w", model.ModelID, err)
		}
	}
	if err := copyPackageModelFiles(temporary, catalog, source); err != nil {
		return err
	}
	if _, err := LoadPackageDirectory(temporary); err != nil {
		return fmt.Errorf("verify written inference catalog package: %w", err)
	}
	if err := os.Rename(temporary, root); err != nil {
		return fmt.Errorf("publish inference catalog package: %w", err)
	}
	keepTemporary = true
	return nil
}

// PackPackage writes a deterministic tar.gz representation of a validated
// package. It intentionally carries no host timestamps, ownership, or modes.
func PackPackage(writer io.Writer, fsys fs.FS) error {
	_, err := packPackage(writer, fsys)
	return err
}

func packPackage(writer io.Writer, fsys fs.FS) (pkg Package, err error) {
	defer func() {
		if err != nil {
			pkg = Package{}
		}
	}()
	// A stored official package may hold specs this build skips; it is packed
	// as it was published.
	pkg, _, err = loadPackage(fsys, true)
	if err != nil {
		return pkg, err
	}
	var files []string
	if err := fs.WalkDir(fsys, ".", func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if name == "." || entry.IsDir() {
			return nil
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("inference catalog package contains non-regular file %s", name)
		}
		files = append(files, name)
		return nil
	}); err != nil {
		return pkg, err
	}
	sort.Strings(files)

	counted := &countingWriter{writer: writer}
	gz := gzip.NewWriter(counted)
	gz.Header.ModTime = time.Unix(0, 0).UTC()
	gz.Header.OS = 255
	tarWriter := tar.NewWriter(gz)
	for _, name := range files {
		data, err := fs.ReadFile(fsys, name)
		if err != nil {
			return pkg, fmt.Errorf("read package file %s: %w", name, err)
		}
		header := &tar.Header{Name: name, Mode: 0o644, Size: int64(len(data)), ModTime: time.Unix(0, 0).UTC(), Typeflag: tar.TypeReg, Format: tar.FormatPAX}
		if err := tarWriter.WriteHeader(header); err != nil {
			return pkg, fmt.Errorf("write package header %s: %w", name, err)
		}
		if _, err := tarWriter.Write(data); err != nil {
			return pkg, fmt.Errorf("write package file %s: %w", name, err)
		}
	}
	if err := tarWriter.Close(); err != nil {
		return pkg, fmt.Errorf("close inference catalog tar: %w", err)
	}
	if err := gz.Close(); err != nil {
		return pkg, fmt.Errorf("close inference catalog gzip: %w", err)
	}
	if counted.bytes > catalogasset.MaxPackageBytes {
		return pkg, fmt.Errorf("compressed inference catalog package is %d bytes, limit is %d", counted.bytes, catalogasset.MaxPackageBytes)
	}
	return pkg, nil
}

type countingWriter struct {
	writer io.Writer
	bytes  int64
}

type countingReader struct {
	reader io.Reader
	bytes  int64
}

func (reader *countingReader) Read(data []byte) (int, error) {
	read, err := reader.reader.Read(data)
	reader.bytes += int64(read)
	return read, err
}

func (writer *countingWriter) Write(data []byte) (int, error) {
	written, err := writer.writer.Write(data)
	writer.bytes += int64(written)
	return written, err
}

func parsePackageManifest(data []byte, knownFields bool) (PackageManifest, error) {
	var manifest PackageManifest
	if err := decodeManifest(data, &manifest, knownFields, "inference catalog package manifest"); err != nil {
		return PackageManifest{}, err
	}
	if err := validatePackageManifest(manifest); err != nil {
		return PackageManifest{}, err
	}
	return manifest, nil
}

func supportedPackageSchema(version int) bool {
	return oldestPackageSchemaVersion <= version && version <= PackageSchemaVersion
}

func validatePackageManifest(manifest PackageManifest) error {
	if !supportedPackageSchema(manifest.SchemaVersion) {
		return fmt.Errorf("unsupported inference catalog package schema_version %d", manifest.SchemaVersion)
	}
	if _, err := time.Parse(time.RFC3339, strings.TrimSpace(manifest.PublishedAt)); err != nil {
		return fmt.Errorf("inference catalog package published_at must be RFC3339: %w", err)
	}
	if manifest.Models <= 0 || manifest.Specs <= 0 {
		return errors.New("inference catalog package manifest requires positive models and specs")
	}
	return nil
}

func decodeManifest(data []byte, target any, knownFields bool, name string) error {
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(knownFields)
	if err := decoder.Decode(target); err != nil {
		return fmt.Errorf("parse %s: %w", name, err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return fmt.Errorf("%s must contain one document", name)
		}
		return fmt.Errorf("parse %s: %w", name, err)
	}
	return nil
}

func parseModelYAML(data []byte) (InferenceModel, error) {
	var model InferenceModel
	decoder := yaml.NewDecoder(strings.NewReader(string(data)))
	decoder.KnownFields(true)
	if err := decoder.Decode(&model); err != nil {
		return InferenceModel{}, requestDeclarationDecodeError(data, err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return InferenceModel{}, errors.New("model.yaml must contain one document")
		}
		return InferenceModel{}, err
	}
	return model, nil
}

func modelFileName(modelID string) (string, error) {
	modelID = strings.ToLower(strings.TrimSpace(modelID))
	if !validModelIDPath(modelID) {
		return "", fmt.Errorf("model_id %q cannot be represented as a package path", modelID)
	}
	return "models/" + modelID + "/model.yaml", nil
}

func validModelIDPath(modelID string) bool {
	if modelID == "" || !fs.ValidPath(modelID) || strings.Contains(modelID, "\\") {
		return false
	}
	for _, segment := range strings.Split(modelID, "/") {
		if segment == "." || segment == ".." || segment == "" {
			return false
		}
	}
	return true
}

func validatePackageFileName(name string) error {
	if name == "manifest.yaml" {
		return nil
	}
	if !strings.HasPrefix(name, "models/") || !fs.ValidPath(name) {
		return fmt.Errorf("inference catalog package contains unexpected file %s", name)
	}
	base := path.Base(name)
	if base == "model.yaml" || base == "README.zh-CN.md" || base == "README.en.md" {
		return nil
	}
	if !strings.Contains(name, "/assets/") {
		return fmt.Errorf("inference catalog package contains unexpected model file %s", name)
	}
	for _, suffix := range []string{".py", ".sh", ".patch", ".diff", ".json", ".yaml", ".yml", ".toml", ".txt", ".html", ".md", ".tar.gz"} {
		if strings.HasSuffix(base, suffix) {
			return nil
		}
	}
	return fmt.Errorf("inference catalog package asset type is not allowed: %s", name)
}

// validatePackageAssets checks every asset a spec names and refuses a file
// no spec names, except under the model directories in partial: a tolerant
// load left specs of those out, and their assets with them.
func validatePackageAssets(fsys fs.FS, catalog *FlatCatalog, partial map[string]struct{}) error {
	referenced := map[string]struct{}{}
	sizes := map[string]int64{}
	for modelIndex := range catalog.Models {
		model := &catalog.Models[modelIndex]
		var modelBytes int64
		for specIndex := range model.Specs {
			for assetIndex := range model.Specs[specIndex].Assets {
				asset := &model.Specs[specIndex].Assets[assetIndex]
				name := "models/" + model.ModelID + "/" + asset.File
				if _, duplicate := referenced[name]; duplicate {
					asset.SizeBytes = sizes[name]
					continue
				}
				referenced[name] = struct{}{}
				data, err := fs.ReadFile(fsys, name)
				if err != nil {
					return fmt.Errorf("read model %s asset %s: %w", model.ModelID, asset.File, err)
				}
				actualSize := int64(len(data))
				if actualSize > catalogasset.MaxFileBytes {
					return fmt.Errorf("model %s asset %s exceeds %d bytes", model.ModelID, asset.File, catalogasset.MaxFileBytes)
				}
				if asset.SizeBytes != 0 && asset.SizeBytes != actualSize {
					return fmt.Errorf("model %s asset %s size_bytes is %d, actual size is %d", model.ModelID, asset.File, asset.SizeBytes, actualSize)
				}
				asset.SizeBytes = actualSize
				sizes[name] = actualSize
				digest := sha256.Sum256(data)
				if fmt.Sprintf("%x", digest) != asset.SHA256 {
					return fmt.Errorf("model %s asset %s SHA-256 mismatch", model.ModelID, asset.File)
				}
				expanded := int64(len(data))
				if strings.HasSuffix(strings.ToLower(asset.File), ".tar.gz") {
					expanded, err = catalogasset.ValidateTarGzip(bytes.NewReader(data))
					if err != nil {
						return fmt.Errorf("model %s asset %s: %w", model.ModelID, asset.File, err)
					}
				}
				modelBytes += expanded
				if modelBytes > catalogasset.MaxModelExpandedBytes {
					return fmt.Errorf("model %s assets exceed %d expanded bytes", model.ModelID, catalogasset.MaxModelExpandedBytes)
				}
			}
		}
	}
	return fs.WalkDir(fsys, "models", func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil || entry.IsDir() || !strings.Contains(name, "/assets/") {
			return walkErr
		}
		if _, ok := referenced[name]; !ok {
			if _, left := partial[name[:strings.Index(name, "/assets/")]]; left {
				return nil
			}
			return fmt.Errorf("inference catalog package contains unreferenced asset %s", name)
		}
		return nil
	})
}

func countSpecs(catalog FlatCatalog) int {
	total := 0
	for _, model := range catalog.Models {
		total += len(model.Specs)
	}
	return total
}
