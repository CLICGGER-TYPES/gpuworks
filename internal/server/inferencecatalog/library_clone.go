package inferencecatalog

import (
	"context"
	"fmt"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// CloneRequest names a template to copy and what the copy is called.
type CloneRequest struct {
	SourceModelID string
	// SpecSource and SpecName choose one spec together (SelectPortableSpecs);
	// both empty take all.
	SpecSource, SpecName string
	// ModelID is the copy's, in any case; blank takes the next free
	// "<source>-copy".
	ModelID string
	// DisplayTitle is the copy's; blank takes the source's with " Copy".
	DisplayTitle string
}

// Clone copies a template, with its documentation and assets, as a user's own
// and answers the copy as it is stored. It is KindNotFound when the source
// does not read, refuses a choice as SelectPortableSpecs does, and is
// KindInvalid for docker args no import may state (ValidateWrittenDockerArgs),
// for a model ID no template can have and for a failed write, KindConflict when
// the copy's specs exist or the source must be copied from its market release,
// KindNotFound when the model ID is somebody else's, and KindInternal
// otherwise. A KindInternal can also be the copy, already written, not reading
// back.
func (l *Library) Clone(ctx context.Context, req CloneRequest) (*store.InferenceModel, error) {
	var created *store.InferenceModel
	var lookupErr error
	err := l.Update(func(change *Change) error {
		source, err := l.store.InferenceModelByModelID(req.SourceModelID)
		if err != nil {
			return notFound(err)
		}
		if err := SelectPortableSpecs(source, req.SpecSource, req.SpecName); err != nil {
			return err
		}
		if err := validateWrittenRows([]store.InferenceModel{*source}); err != nil {
			return err
		}
		modelID := strings.ToLower(strings.TrimSpace(req.ModelID))
		if modelID == "" {
			modelID, err = l.nextCopyID(source.ModelID)
			if err != nil {
				return internal(err)
			}
		}
		if err := ValidateModelID(modelID); err != nil {
			return invalid(err)
		}
		clone := copyOf(source, modelID, req.DisplayTitle)
		change.Digest, change.Created, err = l.persistClone(*source, clone)
		if err != nil {
			return internal(err)
		}
		models := []store.InferenceModel{clone}
		change.Attach(models)
		if err := l.store.ImportTemplateCopy(ctx, *source, models); err != nil {
			return importRefused(err)
		}
		// The insert has committed. A failed readback cannot roll it back.
		created, lookupErr = l.store.InferenceModelByModelID(modelID)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if lookupErr != nil {
		return nil, internal(lookupErr)
	}
	return created, nil
}

func (l *Library) nextCopyID(sourceID string) (string, error) {
	id := sourceID + "-copy"
	for suffix := 2; ; suffix++ {
		taken, err := l.store.InferenceModelIDTaken(id)
		if err != nil {
			return "", err
		}
		if !taken {
			return id, nil
		}
		id = fmt.Sprintf("%s-copy-%d", sourceID, suffix)
	}
}

func copyOf(source *store.InferenceModel, modelID, title string) store.InferenceModel {
	clone := *source
	clone.ID, clone.ModelID, clone.Source = 0, modelID, "user"
	if source.Source != "user" || clone.CloneModelKey == "" {
		clone.CloneModelKey = source.ModelID
	}
	clone.PackageDigest = ""
	clone.Specs = append([]store.InferenceSpecRow(nil), source.Specs...)
	title = strings.TrimSpace(title)
	if title != "" {
		clone.DisplayTitle = title
	} else {
		clone.DisplayTitle = strings.TrimSpace(source.DisplayTitle + " Copy")
	}
	for index := range clone.Specs {
		clone.Specs[index].ID = 0
		clone.Specs[index].ModelID = 0
	}
	return clone
}

// persistClone materializes model-local files under the new model identity. A
// clone must not keep the source package digest: assets are addressed by both
// digest and model_id, so doing so would create a catalog row that previews
// correctly but fails only when the controller reads assets.
func (l *Library) persistClone(source, clone store.InferenceModel) (digest string, created bool, err error) {
	files, err := l.TemplateFiles(source, clone.ModelID)
	if err != nil {
		return "", false, err
	}
	if len(files) == 0 {
		return "", false, nil
	}
	// Without package storage no file was read, so there is some here.
	model, err := FromFlatStoreModel(clone)
	if err != nil {
		return "", false, err
	}
	return l.PersistPackage(FlatCatalog{Models: []InferenceModel{model}}, files, "cloned")
}
