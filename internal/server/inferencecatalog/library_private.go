package inferencecatalog

import (
	"bytes"
	"io/fs"
	"path"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// ReadOneSpec decodes raw, the export of one deployment: a YAML document or a
// package archive with one model of one spec. files is nil for a document.
// Docker args no import may state (ValidateWrittenDockerArgs) are KindInvalid;
// anything else is store.ErrCommunityConflict.
func (l *Library) ReadOneSpec(raw []byte) (catalog FlatCatalog, files fs.FS, err error) {
	if isPackageArchive(raw) && l.packages == nil {
		return FlatCatalog{}, nil, store.ErrCommunityConflict
	}
	catalog, files, err = l.readDocument(raw)
	if refused := ValidateWrittenDockerArgs(catalog); refused != nil {
		return FlatCatalog{}, nil, refused
	}
	if err != nil || len(catalog.Models) != 1 || len(catalog.Models[0].Specs) != 1 {
		return FlatCatalog{}, nil, store.ErrCommunityConflict
	}
	return catalog, files, nil
}

// PrivateModel makes the one template of catalog a user's own under the next
// free copy ID, with its assets, the files of the source's package, stored as
// the change's package. No other version's mutable catalog selection is read.
// The caller writes the row. Docker args no import may state are KindInvalid:
// a market release was only read as stored.
func (l *Library) PrivateModel(change *Change, catalog FlatCatalog, files fs.FS) (*store.InferenceModel, error) {
	if err := ValidateWrittenDockerArgs(catalog); err != nil {
		return nil, err
	}
	model := &catalog.Models[0]
	source := model.ModelID
	target, err := l.nextCopyID(source)
	if err != nil {
		return nil, err
	}
	model.ModelID, model.Source = target, "user"
	model.ReadmeEN, model.ReadmeZHCN = "", ""
	assets := map[string][]byte{}
	for _, asset := range model.Specs[0].Assets {
		if files == nil {
			return nil, store.ErrCommunityConflict
		}
		data, err := fs.ReadFile(files, path.Join("models", source, asset.File))
		if err != nil {
			return nil, err
		}
		assets[path.Join("models", target, asset.File)] = data
	}
	if len(assets) > 0 {
		change.Digest, change.Created, err = l.PersistPackage(catalog, assets, "private copy")
		if err != nil {
			return nil, err
		}
	}
	models, err := l.StoreModels(catalog)
	if err != nil {
		return nil, err
	}
	change.Attach(models)
	return &models[0], nil
}

// PrivateCopy is PrivateModel for a market release. Two publishers can share
// one catalog parent but ship different model facts, so it reads the
// digest-checked original of at most limit bytes, with its own attachments.
func (l *Library) PrivateCopy(change *Change, rel store.CommunityRelease, limit int64) (*store.InferenceModel, error) {
	if l.packages == nil {
		return nil, errPackageStorageUnavailable
	}
	raw, err := l.packages.ReadReceived(rel.ReceivedFileSHA, limit)
	if err != nil {
		return nil, err
	}
	var catalog FlatCatalog
	var files fs.FS
	if rel.PackageDigest != "" {
		archive, err := ReadPackageArchive(bytes.NewReader(raw))
		if err != nil {
			return nil, err
		}
		catalog, files = archive.Package.Catalog, archive.FS
	} else {
		catalog, err = ParseYAML(raw)
		if err != nil {
			return nil, err
		}
	}
	if len(catalog.Models) != 1 || len(catalog.Models[0].Specs) != 1 || catalog.Models[0].Specs[0].Name != rel.OriginalSpecName {
		return nil, store.ErrCommunityConflict
	}
	model := &catalog.Models[0]
	parent, err := l.store.InferenceModelByID(rel.TemplateID)
	if err != nil {
		return nil, err
	}
	if parent.ModelID != model.ModelID {
		return nil, store.ErrCommunityConflict
	}
	for _, spec := range parent.Specs {
		if spec.Source == store.CommunitySpecSource && spec.Name == rel.LocalSpecName && spec.PackageDigest == rel.PackageDigest {
			model.DisplayTitle = strings.TrimSpace(model.DisplayTitle + " Copy")
			return l.PrivateModel(change, catalog, files)
		}
	}
	return nil, store.ErrCommunityConflict
}
