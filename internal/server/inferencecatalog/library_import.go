package inferencecatalog

import (
	"bytes"
	"context"
	"errors"
	"io/fs"

	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/modelmeta"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// FetchModelMeta reads what a repository says of its files from its site;
// sourceURL is only an HTTP directory's.
type FetchModelMeta func(ctx context.Context, source, repo, revision, subfolder, sourceURL string) (*modelmeta.Meta, error)

// Imported is what an import wrote.
type Imported struct {
	Models int
	// PackageDigest is the package the imported templates' files are in, ""
	// when they have none.
	PackageDigest string
	// Warnings is what the author should still check; nil when nothing.
	Warnings []messages.Issue
}

// Evaluation is what an import of a document would find; a document without
// Errors is valid.
type Evaluation struct {
	Errors   []messages.Issue
	Warnings []messages.Issue
	// Signed says that the document is a signed market release, which only the
	// marketplace import takes; nothing else is filled in then.
	Signed bool
}

// Import adds a user's templates from raw, a YAML document or a package
// archive; a user spec that exists is replaced only with overwrite. A document
// may name documentation and assets only to keep those an existing user
// template already has, which overwrite asks for. A weight size it leaves out
// is asked of the spec's sources through fetch, before the lock is taken; nil
// asks nobody, and a size nobody gives stays unknown.
//
// It is KindConflict for a user spec that exists or a template that must stay
// as the market published it, KindNotFound for a template of somebody else,
// and KindInvalid for everything else that stops it, a failed write included.
// A signed market release is refused with ErrMarketEnvelope inside.
func (l *Library) Import(ctx context.Context, raw []byte, overwrite bool, fetch FetchModelMeta) (*Imported, error) {
	if isPackageArchive(raw) && l.packages == nil {
		return nil, invalid(DocumentInvalid(errPackageStorageUnavailable))
	}
	catalog, files, err := l.readDocument(raw)
	if errors.Is(err, ErrMarketEnvelope) {
		return nil, invalid(err)
	}
	if err != nil {
		return nil, invalid(DocumentInvalid(err))
	}
	if files == nil {
		// This may contact a remote registry. The write below revalidates
		// component references against the current catalog under the lock.
		fillWeightBytes(ctx, &catalog, fetch)
	}
	needsFiles := files == nil && requiresLocalFiles(catalog)
	if needsFiles && !overwrite {
		return nil, invalid(packageRequired())
	}
	var imported Imported
	err = l.Update(func(change *Change) error {
		if files != nil {
			if err := change.Put(files); err != nil {
				return DocumentInvalid(err)
			}
		} else if needsFiles {
			var err error
			change.Digest, change.Created, err = l.persistEdited(catalog)
			if err != nil {
				return err
			}
			stored, err := l.packages.Load(change.Digest)
			if err != nil {
				return err
			}
			// The package includes dependencies. Write only the edited models.
			catalog = ModelsNamedIn(stored.Catalog, catalog)
		}
		models, err := l.StoreModels(catalog)
		if err != nil {
			return DocumentInvalid(err)
		}
		change.Attach(models)
		imported.Models, imported.PackageDigest = len(models), change.Digest
		return l.store.ImportUserInferenceCatalog(models, overwrite)
	})
	if err != nil {
		return nil, importRefused(err)
	}
	imported.Warnings = warningIssues(catalog)
	return &imported, nil
}

// Evaluate finds what Import would find in raw without writing anything, to
// the store or to the packages, and without the lock. It does not look for a
// user spec of the same name, and asks nobody for a weight size.
func (l *Library) Evaluate(raw []byte, overwrite bool) Evaluation {
	catalog, files, err := l.readDocument(raw)
	if errors.Is(err, ErrMarketEnvelope) {
		return Evaluation{Signed: true}
	}
	if err == nil && files == nil && requiresLocalFiles(catalog) && !overwrite {
		err = packageRequired()
	}
	if err == nil {
		_, err = l.StoreModels(catalog)
	}
	if err != nil {
		return Evaluation{Errors: []messages.Issue{issue(err)}}
	}
	return Evaluation{Warnings: warningIssues(catalog)}
}

// isPackageArchive reports whether raw is a package archive, not YAML: it
// starts as gzip does.
func isPackageArchive(raw []byte) bool {
	return len(raw) >= 2 && raw[0] == 0x1f && raw[1] == 0x8b
}

// readDocument decodes and validates raw. files is the content of a package
// archive, nil for a YAML document, whose component models may be ones the
// server already has. A signed market release is ErrMarketEnvelope: decoding
// would drop its signature as a comment.
func (l *Library) readDocument(raw []byte) (catalog FlatCatalog, files fs.FS, err error) {
	if isPackageArchive(raw) {
		archive, err := ReadImportArchive(bytes.NewReader(raw))
		if err != nil {
			return FlatCatalog{}, nil, err
		}
		return archive.Package.Catalog, archive.FS, ValidateWrittenDockerArgs(archive.Package.Catalog)
	}
	if HasMarketEnvelope(raw) {
		return FlatCatalog{}, nil, ErrMarketEnvelope
	}
	catalog, err = DecodeYAML(raw)
	if err != nil {
		return FlatCatalog{}, nil, err
	}
	if err := l.ValidateDocument(&catalog); err != nil {
		return catalog, nil, err
	}
	return catalog, nil, ValidateWrittenDockerArgs(catalog)
}

// fillWeightBytes asks for the weight size of every spec that states none, of
// its sources in their order, and takes the first one given. It stays unknown
// when every source fails.
func fillWeightBytes(ctx context.Context, catalog *FlatCatalog, fetch FetchModelMeta) {
	if fetch == nil {
		return
	}
	for modelIndex := range catalog.Models {
		for specIndex := range catalog.Models[modelIndex].Specs {
			spec := &catalog.Models[modelIndex].Specs[specIndex]
			if spec.WeightBytes > 0 {
				continue
			}
			for _, source := range spec.Weights.Sources {
				// A rank-scoped spec states one rank's size: rank 0's subfolder.
				subfolder := deploy.ExpandRankSubfolder(source.Subfolder, 0)
				meta, err := fetch(ctx, source.Provider, source.RepoID, source.Revision, subfolder, "")
				if err == nil && meta != nil && meta.WeightBytes > 0 {
					spec.WeightBytes = meta.WeightBytes
					break
				}
			}
		}
	}
}

// requiresLocalFiles reports whether a template of the catalog names
// documentation or assets, whose content only a package has.
func requiresLocalFiles(catalog FlatCatalog) bool {
	for _, model := range catalog.Models {
		if model.ReadmeZHCN != "" || model.ReadmeEN != "" {
			return true
		}
		for _, spec := range model.Specs {
			if len(spec.Assets) > 0 {
				return true
			}
		}
	}
	return false
}

func packageRequired() error {
	return productError(messages.ErrorCatalogPackageRequiredForFiles, "catalog assets and documentation require a .gpuworks-catalog.tar.gz package, or overwrite of an existing packaged model", nil)
}

// importRefused is a write of a user's templates that was not made. An error
// that already says what it is stays as it is.
func importRefused(err error) error {
	var known *kindError
	switch {
	case errors.As(err, &known):
		return err
	case errors.Is(err, store.ErrCommunityReadOnly):
		return conflict(productError(messages.ErrorCommunityManaged, "select a single managed copy", nil))
	case errors.Is(err, store.ErrInferenceCatalogConflict):
		return conflict(err)
	case errors.Is(err, store.ErrNotFound):
		return notFound(err)
	}
	return invalid(err)
}

// issue renders an error the way an error response does: the product error's
// own code and params, or CATALOG_INVALID with the text as fallback and as
// params.detail.
func issue(err error) messages.Issue {
	var product *messages.ProductError
	if errors.As(err, &product) {
		return messages.Issue{Warning: messages.NewWarning(product.Code(), product.Params()), Error: product.Error()}
	}
	return messages.Issue{Warning: messages.NewWarning(messages.ErrorCatalogInvalid, map[string]any{"detail": err.Error()}), Error: err.Error()}
}

// warningIssues is the catalog's non-blocking findings in wire form; nil when
// there are none.
func warningIssues(catalog FlatCatalog) []messages.Issue {
	warnings := CatalogWarnings(catalog)
	if len(warnings) == 0 {
		return nil
	}
	issues := make([]messages.Issue, 0, len(warnings))
	for _, warning := range warnings {
		issues = append(issues, issue(warning))
	}
	return issues
}
