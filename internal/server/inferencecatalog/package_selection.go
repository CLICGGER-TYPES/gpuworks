package inferencecatalog

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"path"
	"slices"
)

// SelectSpec builds a self-contained package for one deployable spec. A model
// referenced by a component contributes its metadata, not its own deployments.
func (a Archive) SelectSpec(modelID, specName string) (FlatCatalog, fs.FS, error) {
	models := a.Package.Catalog.Models
	i := slices.IndexFunc(models, func(m InferenceModel) bool { return m.ModelID == modelID })
	if i < 0 {
		return FlatCatalog{}, nil, fs.ErrNotExist
	}
	model := models[i]
	j := slices.IndexFunc(model.Specs, func(s InferenceSpec) bool { return s.Name == specName })
	if j < 0 {
		return FlatCatalog{}, nil, fs.ErrNotExist
	}
	spec := model.Specs[j]
	model.Specs = []InferenceSpec{spec}
	selected := FlatCatalog{Models: []InferenceModel{model}}
	dependencies := map[string]bool{}
	for _, component := range spec.Components {
		dependencies[component.ModelID] = true
	}
	for _, component := range models {
		if component.ModelID == modelID || !dependencies[component.ModelID] {
			continue
		}
		component.Specs = nil
		component.ReadmeEN, component.ReadmeZHCN = "", ""
		selected.Models = append(selected.Models, component)
	}
	files := map[string][]byte{}
	names := []string{model.ReadmeEN, model.ReadmeZHCN}
	for _, asset := range spec.Assets {
		names = append(names, asset.File)
	}
	for _, name := range names {
		if name == "" {
			continue
		}
		key := path.Join("models", modelID, name)
		data, err := fs.ReadFile(a.FS, key)
		if err != nil {
			return FlatCatalog{}, nil, fmt.Errorf("read template file %s: %w", key, err)
		}
		files[key] = data
	}
	// Validation normalizes nested fields in place. Copy just these models
	// using the same JSON representation as the embedded catalog cache.
	raw, err := json.Marshal(selected)
	if err != nil {
		return FlatCatalog{}, nil, err
	}
	var isolated FlatCatalog
	if err := json.Unmarshal(raw, &isolated); err != nil {
		return FlatCatalog{}, nil, err
	}
	tree, err := BuildPackageFS(a.Package.Manifest.PublishedAt, isolated, files)
	return isolated, tree, err
}
