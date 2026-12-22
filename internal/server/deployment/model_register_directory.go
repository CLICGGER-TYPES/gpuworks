package deployment

import (
	"context"
	"errors"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/modelmeta"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// DirectoryReader reads an HTTP directory as a model repository
// (modelmeta.PreviewDirectoryWithClient); how it reaches the directory and
// how long it may take are the caller's.
type DirectoryReader func(ctx context.Context, rawURL string) (*modelmeta.DirectoryPreview, error)

// DirectoryModel is what a registration of a model served from an HTTP
// directory asks for.
type DirectoryModel struct {
	SourceURL string
	// SourceID and Name are the directory's own when empty.
	SourceID, Name string
}

// Directory registers the model an HTTP directory serves, or refreshes the
// facts of the one registered under its source id. The directory is read
// again rather than trusted from the request: the preview the operator
// confirmed may be minutes old, and registering a directory that no longer
// holds a model would produce a row nothing can deploy.
//
// It is KindInvalid for a name that cannot be stored and a missing URL or
// source id, what DirectoryRefusal says of a directory that could not be read,
// and KindConflict when another model has the source id. A refused registration
// writes nothing; one whose facts could not be written (KindInternal) may have
// moved the model's address by then.
func (r *ModelRegistrar) Directory(ctx context.Context, read DirectoryReader, req DirectoryModel) (*RegisteredModel, error) {
	if err := modelNameRefusal(req.Name); err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.SourceURL) == "" {
		return nil, invalid(productError(messages.ErrorModelSourceURLRequired, "source_url is required", nil))
	}
	preview, err := read(ctx, req.SourceURL)
	if err != nil {
		return nil, DirectoryRefusal(req.SourceURL, err)
	}
	sourceID := strings.TrimSpace(req.SourceID)
	if sourceID == "" {
		sourceID = preview.SourceID
	}
	if sourceID == "" {
		return nil, invalid(productError(messages.ErrorModelSourceIDRequired, "source_id is required", nil))
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = preview.Name
	}
	if name == "" {
		name = sourceID
	}
	if err := modelNameRefusal(name); err != nil {
		return nil, err
	}
	if err := r.followDirectory(sourceID, preview); err != nil {
		return nil, err
	}
	// A directory index has no commit history, so the revision stays empty and
	// the artifact path keeps the unpinned identity. Everything else comes from
	// the same metadata path a Hugging Face registration uses, with the
	// directory itself as the endpoint.
	entity := &store.Model{
		Source: modelmeta.SourceURL, SourceID: sourceID, SourceURL: preview.SourceURL,
		Revision: "", Name: name,
	}
	var notice *dto.ProductMessage
	if meta, err := r.source.RegisteredModelMeta(ctx, entity); err == nil {
		notice = ModelSourceNotice(r.store, meta, entity)
		ApplyModelMeta(ctx, r.logos, entity, meta)
	}
	SeedModelContract(entity)
	model, err := r.store.UpsertModel(entity)
	if err != nil {
		return nil, internal(err)
	}
	return &RegisteredModel{Model: model, Notice: notice}, nil
}

// followDirectory settles who has sourceID. A model already registered under
// it from another address is the same model only when the directory holds the
// same weights: a file server that moved or changed its port. Its address
// then follows the directory, so nodes that hold the files keep them and
// later downloads read the new address. Anything else is another model asking
// for a taken id.
func (r *ModelRegistrar) followDirectory(sourceID string, preview *modelmeta.DirectoryPreview) error {
	existing, err := r.store.FindModelArtifact(sourceID, modelmeta.SourceURL, "", "")
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return internal(err)
	}
	if existing.SourceURL == preview.SourceURL {
		return nil
	}
	if existing.WeightBytes <= 0 || existing.WeightBytes != preview.WeightBytes {
		return conflict(productError(messages.ErrorModelSourceIDTaken,
			"another model is registered under this source id from a different directory", map[string]any{"model_id": existing.ID}))
	}
	return internal(r.store.SetModelSourceURL(existing.ID, preview.SourceURL))
}

// DirectoryRefusal is a directory at rawURL that could not be read as a
// model, for a preview and a registration. It distinguishes invalid input
// (KindInvalid) from a directory that gave no answer (KindUpstream) using the
// product errors a client renders, so the operator is told what to change
// rather than being shown a transport message.
func DirectoryRefusal(rawURL string, err error) error {
	params := map[string]any{"url": strings.TrimSpace(rawURL), "detail": "the model source could not be read"}
	switch {
	case errors.Is(err, modelmeta.ErrDirectoryURLInvalid):
		return invalid(productError(messages.ErrorModelSourceURLInvalid,
			"model directory URL must be an absolute HTTP or HTTPS URL without embedded credentials", nil))
	case errors.Is(err, modelmeta.ErrDirectoryNotAModel):
		return invalid(productError(messages.ErrorHTTPDirectoryNotAModel,
			"the directory lists no files, or its config.json does not parse", params))
	case errors.Is(err, modelmeta.ErrDirectoryTooLarge):
		return invalid(productError(messages.ErrorHTTPDirectoryTooLarge,
			"the directory has more files or nesting than a model repository can have", params))
	}
	return upstream(productError(messages.ErrorHTTPDirectoryUnreachable,
		"the directory could not be read as an HTTP directory index", params))
}
