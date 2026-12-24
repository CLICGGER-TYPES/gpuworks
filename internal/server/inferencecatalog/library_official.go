package inferencecatalog

import (
	"bytes"
	"errors"
	"io/fs"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// OfficialApplied is what applying an official catalog did.
type OfficialApplied struct {
	Models        int
	PackageDigest string
	// Version names the package as the distribution index does.
	Version string
	// Skipped is what this build left out of the package.
	Skipped []Skipped
}

// ApplyOfficial reconciles the upstream specs to the official catalog package
// raw (ADR 0011: user specs are untouched). The last import wins; the embedded
// catalog comes back only when the server build changes (ADR 0040). It is
// KindInvalid for what is no package archive, KindUnreadable for a package
// this server cannot read, validate or store, and KindInternal when the
// catalog is not written. A signed market release is refused with
// ErrMarketEnvelope inside.
func (l *Library) ApplyOfficial(raw []byte) (*OfficialApplied, error) {
	if !isPackageArchive(raw) {
		if HasMarketEnvelope(raw) {
			return nil, invalid(ErrMarketEnvelope)
		}
		return nil, invalid(productError(messages.ErrorOfficialCatalogPackageRequired, "an official inference template catalog must be a .tar.gz catalog package", nil))
	}
	if l.packages == nil {
		return nil, unreadable(errPackageStorageUnavailable)
	}
	// An official package is read tolerantly: the models and specs this build
	// cannot read are left out and reported, the rest is applied (a user's own
	// import stays strict, see readDocument).
	archive, _, err := ReadPackageArchiveTolerant(bytes.NewReader(raw))
	if err != nil {
		return nil, unreadable(err)
	}
	var applied OfficialApplied
	err = l.Update(func(change *Change) error {
		pkg, skipped, err := change.PutOfficial(archive.FS)
		if err != nil {
			return unreadable(err)
		}
		models, err := l.StoreModels(pkg.Catalog)
		if err != nil {
			return unreadable(err)
		}
		change.Attach(models)
		for i := range models {
			models[i].Source = "upstream"
			for j := range models[i].Specs {
				models[i].Specs[j].Source = "upstream"
			}
		}
		// What was skipped keeps the row this server already has, if any: an
		// update must not take away a spec that works today.
		keep := make([]store.InferenceCatalogKeep, len(skipped))
		for index, item := range skipped {
			keep[index] = store.InferenceCatalogKeep{ModelID: item.ModelID, Spec: item.Spec}
		}
		if err := l.store.ReconcileInferenceCatalogKeeping(models, keep); err != nil {
			return internal(err)
		}
		applied = OfficialApplied{Models: len(models), PackageDigest: change.Digest, Version: l.Version(change.Digest), Skipped: skipped}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &applied, nil
}

// Version names the package the upstream specs come from, the same way the
// distribution index names a published one; "" without a digest.
func (l *Library) Version(digest string) string {
	if digest == "" {
		return ""
	}
	publishedAt := ""
	if l.packages != nil {
		if pkg, err := l.packages.Load(digest); err == nil {
			publishedAt = pkg.Manifest.PublishedAt
		}
	}
	return CatalogVersion(publishedAt, digest)
}

// OnlineSpec is one spec chosen from a channel's signed publication.
type OnlineSpec struct {
	// Rows are the spec's model first, then the models it mounts.
	Rows []store.InferenceModel
	// Files is the package of the choice alone.
	Files            fs.FS
	Channel, Version string
}

// ImportOnline adds the chosen spec to the user's own and answers the row ID
// of its template. A user spec of that name is KindConflict, unless overwrite
// is set or it came from the same publication, and so is a model ID that
// somebody's private copy has; docker args no import may state
// (ValidateWrittenDockerArgs) are KindInvalid, since a publication is read as
// a stored package is; anything else that stops it is KindInternal.
func (l *Library) ImportOnline(spec OnlineSpec, overwrite bool) (templateID uint, err error) {
	if err := validateWrittenRows(spec.Rows); err != nil {
		return 0, err
	}
	err = l.Update(func(change *Change) error {
		if err := change.Put(spec.Files); err != nil {
			return err
		}
		change.Attach(spec.Rows)
		return l.store.ImportOnlineInferenceSpec(spec.Rows, overwrite, spec.Channel, spec.Version)
	})
	if errors.Is(err, store.ErrInferenceCatalogConflict) {
		return 0, conflict(productError(messages.ErrorOnlineSpecConflict, "a user spec with this name already exists", nil))
	}
	// The import is of the shared library, which does not see private copies:
	// say that the ID is taken, not by whom.
	if errors.Is(err, store.ErrNotFound) {
		return 0, conflict(productError(messages.ErrorOnlineModelIDTaken, "a template outside the shared library already uses this model ID", nil))
	}
	if err != nil {
		return 0, internal(err)
	}
	return spec.Rows[0].ID, nil
}
