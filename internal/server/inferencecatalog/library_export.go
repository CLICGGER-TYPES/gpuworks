package inferencecatalog

import (
	"errors"
	"slices"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Snapshot owns all inputs of an exported archive, including documentation
// and assets. No reads from the store or the original packages are needed to
// validate and compress it, even if another request has since retired those
// packages.
type Snapshot struct {
	Catalog FlatCatalog
	Files   map[string][]byte
}

// Snapshot reads a template to export, whole or the one spec that source and
// name choose, with its rows and files under one hold of the catalog lock. It
// is KindInvalid without a model ID and for a template whose rows or files do
// not read back, KindNotFound when there is no such template, and refuses a
// choice as SelectPortableSpecs does.
func (l *Library) Snapshot(modelID, source, name string) (*Snapshot, error) {
	if strings.TrimSpace(modelID) == "" {
		return nil, modelRequired()
	}
	l.lock.Lock()
	defer l.lock.Unlock()
	row, err := l.store.InferenceModelByModelID(modelID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, notFound(err)
		}
		return nil, internal(err)
	}
	if err := SelectPortableSpecs(row, source, name); err != nil {
		return nil, err
	}
	snapshot, err := l.collect(row)
	if err != nil {
		return nil, invalid(DocumentInvalid(err))
	}
	return snapshot, nil
}

func (l *Library) collect(row *store.InferenceModel) (*Snapshot, error) {
	model, err := FromFlatStoreModel(*row)
	if err != nil {
		return nil, err
	}
	catalog, err := l.withComponentModels(FlatCatalog{Models: []InferenceModel{model}})
	if err != nil {
		return nil, err
	}
	files, err := l.TemplateFiles(*row, row.ModelID)
	if err != nil {
		return nil, err
	}
	return &Snapshot{Catalog: catalog, Files: files}, nil
}

// Archive validates the snapshot and compresses it into a fresh, importable
// package; it takes no lock. It is KindInvalid when the template does not
// make a valid package on its own.
func (s *Snapshot) Archive() ([]byte, error) {
	archive, err := BuildPackageArchive(s.Catalog, s.Files)
	if err != nil {
		return nil, invalid(DocumentInvalid(err))
	}
	return archive, nil
}

// IncludesCommunity reports whether a template carries managed specs whose
// signed originals must be exported separately.
func IncludesCommunity(row *store.InferenceModel) bool {
	return slices.ContainsFunc(row.Specs, func(s store.InferenceSpecRow) bool { return s.Source == store.CommunitySpecSource })
}

// SelectPortableSpecs leaves in row the specs a clone or an export takes: all
// of them, or the one that source and name choose together. Both flatten the
// source dimension, so it never picks between an identically named built-in
// and user spec on the user's behalf. It is KindInvalid for half a choice or
// an unknown source, KindNotFound for a spec row does not have, and
// KindConflict for managed specs or when all are asked for and two share a name.
func SelectPortableSpecs(row *store.InferenceModel, source, name string) error {
	if source == store.CommunitySpecSource || source == "" && name == "" && IncludesCommunity(row) {
		return conflict(productError(messages.ErrorCommunityManaged, "select a single managed copy", nil))
	}
	if (source != "" && source != "user" && source != "upstream") || (source == "") != (name == "") {
		return invalid(productError(messages.ErrorTemplateExportSelection, "choose a spec and its source together", nil))
	}
	if name != "" {
		i := slices.IndexFunc(row.Specs, func(s store.InferenceSpecRow) bool { return s.Source == source && s.Name == name })
		if i < 0 {
			return notFound(store.ErrInferenceSpecNotFound)
		}
		row.Specs = row.Specs[i : i+1]
	} else if DuplicateSpecNames(row.Specs) {
		return conflict(productError(messages.ErrorTemplateExportSelection, "select one spec when built-in and user specs share a name", nil))
	}
	return nil
}

// DuplicateSpecNames reports whether two specs share a name. Installed
// identity includes source. The portable catalog instead requires a unique
// name within a model, so same-name variants must travel separately.
func DuplicateSpecNames(specs []store.InferenceSpecRow) bool {
	seen := make(map[string]bool, len(specs))
	for _, spec := range specs {
		if seen[spec.Name] {
			return true
		}
		seen[spec.Name] = true
	}
	return false
}
