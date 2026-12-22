package inferencecatalog

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// TemplateFiles collects the selected specs' assets from their own packages
// and the model's documentation from its canonical package, by their path in
// a package of modelID. A clone writes these under its new model ID, an export
// under the original ID.
func (l *Library) TemplateFiles(source store.InferenceModel, modelID string) (map[string][]byte, error) {
	files := map[string][]byte{}
	for _, file := range []string{source.ReadmeZHCN, source.ReadmeEN} {
		if strings.TrimSpace(file) == "" {
			continue
		}
		data, err := l.ReadDocumentation(source, file)
		if err != nil {
			return nil, err
		}
		files[path.Join("models", modelID, file)] = data
	}
	for _, spec := range source.Specs {
		var assets []Asset
		if strings.TrimSpace(spec.Assets) != "" {
			if err := json.Unmarshal([]byte(spec.Assets), &assets); err != nil {
				return nil, fmt.Errorf("decode source template %s/%s assets: %w", source.ModelID, spec.Name, err)
			}
		}
		for _, asset := range assets {
			data, err := l.ReadSpecAsset(source, spec, asset.File)
			if err != nil {
				return nil, err
			}
			name := path.Join("models", modelID, asset.File)
			if existing, ok := files[name]; ok && !bytes.Equal(existing, data) {
				return nil, fmt.Errorf("catalog sources for %s use different content at %s; give each user spec a unique asset path", source.ModelID, asset.File)
			}
			files[name] = data
		}
	}
	return files, nil
}

// ReadSpecAsset reads an asset of one spec from the spec's own package, the
// model's when the spec names none.
func (l *Library) ReadSpecAsset(source store.InferenceModel, spec store.InferenceSpecRow, file string) ([]byte, error) {
	packageDigest := strings.TrimSpace(spec.PackageDigest)
	if packageDigest == "" {
		packageDigest = strings.TrimSpace(source.PackageDigest)
	}
	if l.packages == nil || packageDigest == "" {
		return nil, errors.New("catalog package storage is unavailable")
	}
	data, err := l.packages.ReadAsset(packageDigest, source.ModelID, file)
	if err != nil {
		return nil, fmt.Errorf("read source template %s %s asset %s: %w", source.ModelID, spec.Source, file, err)
	}
	if data == nil {
		return nil, fs.ErrNotExist
	}
	return data, nil
}

// ReadDocumentation reads a template's documentation, which belongs to the
// canonical model package. Assets may instead belong to an individual spec and
// use ReadSpecAsset.
func (l *Library) ReadDocumentation(source store.InferenceModel, file string) ([]byte, error) {
	if l.packages == nil || source.PackageDigest == "" {
		return nil, errors.New("catalog package storage is unavailable")
	}
	data, err := l.packages.ReadDocumentation(source.PackageDigest, source.ModelID, file)
	if err != nil {
		return nil, fmt.Errorf("read source template %s documentation %s: %w", source.ModelID, file, err)
	}
	if data == nil {
		return nil, fs.ErrNotExist
	}
	return data, nil
}

// PersistPackage builds and stores the package of an edited or cloned
// template; operation names which in an error. Both must carry the referenced
// models and validate every file before the caller can commit the new package
// digest to the library, so it is called within Update, whose Change takes the
// digest and whether this call stored it.
func (l *Library) PersistPackage(catalog FlatCatalog, files map[string][]byte, operation string) (digest string, created bool, err error) {
	packageCatalog, err := l.withComponentModels(catalog)
	if err != nil {
		return "", false, err
	}
	packageFS, err := BuildPackageFS(l.now().UTC().Format(time.RFC3339), packageCatalog, files)
	if err != nil {
		return "", false, fmt.Errorf("assemble %s inference catalog package: %w", operation, err)
	}
	if l.packages == nil {
		return "", false, fmt.Errorf("persist %s inference catalog package: %w", operation, errNoPackageStore)
	}
	digest, created, err = l.packages.Put(packageFS)
	if err != nil {
		return "", false, fmt.Errorf("persist %s inference catalog package: %w", operation, err)
	}
	return digest, created, nil
}
