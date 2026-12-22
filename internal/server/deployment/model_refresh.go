package deployment

import (
	"context"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/modelmeta"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// ModelRefreshStore reads and writes the model a refresh is of, and reads the
// site rules that say where its source is; *store.Store is one.
type ModelRefreshStore interface {
	planning.PullSourceRulesReader
	GetModel(id uint) (*store.Model, error)
	UpsertModel(m *store.Model) (*store.Model, error)
}

// ModelMetaSource reads a registered model's metadata from its own source;
// *Service is one.
type ModelMetaSource interface {
	RegisteredModelMeta(ctx context.Context, model *store.Model) (*modelmeta.Meta, error)
}

// ModelRefresher is the use case of reading a registered model's metadata
// again.
type ModelRefresher struct {
	store  ModelRefreshStore
	source ModelMetaSource
	logos  ModelLogos
}

// NewModelRefresher is the refresh over the store, the read of a model's
// source and the logo files.
func NewModelRefresher(st ModelRefreshStore, source ModelMetaSource, logos ModelLogos) *ModelRefresher {
	return &ModelRefresher{store: st, source: source, logos: logos}
}

// ModelRefresh is the refresh of one model that was found and has a source.
type ModelRefresh struct {
	r     *ModelRefresher
	model *store.Model
}

// Of finds the model to refresh, so a caller can refuse it before it reads
// what the browser found. Any failure to read it is KindNotFound; a local
// model, whose metadata comes from its directory on a node, is KindInvalid.
func (r *ModelRefresher) Of(modelID uint) (*ModelRefresh, error) {
	model, err := r.store.GetModel(modelID)
	if err != nil {
		return nil, notFound(err)
	}
	if strings.EqualFold(strings.TrimSpace(model.Source), "local") {
		return nil, invalid(productError(messages.ErrorLocalModelMetadataRefresh, "Refresh local model metadata by registering its node path again.", nil))
	}
	return &ModelRefresh{r: r, model: model}, nil
}

// Run replaces the model's facts with those its source gives now and returns
// the model as it is stored afterwards. For a Hugging Face model, what a
// browser read there is taken instead when browser is not nil, and the source
// is not read; for any other source browser is ignored.
//
// It is KindInvalid when the browser found nothing, KindUpstream when the
// source could not be read, and when it gave nothing the Kind of the reason
// (ModelSourceNotice): KindNotFound for a repository or revision it does not
// have, KindForbidden for one it refuses, KindUpstream otherwise. A refused
// refresh stores nothing, neither a logo nor the model. A model that could not
// be written is KindInternal, and its logo is stored by then.
func (m *ModelRefresh) Run(ctx context.Context, browser *BrowserMeta) (*store.Model, error) {
	if browser != nil && strings.EqualFold(strings.TrimSpace(m.model.Source), "huggingface") {
		found := *browser
		// The browser sizes the whole repository, which is not the size of a
		// model registered from one subfolder of it; keep the stored size.
		if strings.TrimSpace(m.model.ArtifactSubfolder) != "" {
			found.WeightBytes = 0
		}
		if found.empty() {
			return nil, invalid(productError(messages.ErrorModelMetadataUnavailable, "The browser returned no usable model metadata.", nil))
		}
		ApplyBrowserMeta(ctx, m.r.logos, m.model, found)
		return m.save()
	}
	meta, err := m.r.source.RegisteredModelMeta(ctx, m.model)
	if err != nil {
		return nil, upstream(err)
	}
	if notice := ModelSourceNotice(m.r.store, meta, m.model); notice != nil {
		return nil, sourceRefusal(notice)
	}
	ApplyModelMeta(ctx, m.r.logos, m.model, meta)
	return m.save()
}

func (m *ModelRefresh) save() (*store.Model, error) {
	updated, err := m.r.store.UpsertModel(m.model)
	if err != nil {
		return nil, internal(err)
	}
	return updated, nil
}

// sourceRefusal is the refusal of what needed a model's source, for the
// reason notice gives. Its Kind is the site's own meaning, so a caller does
// not take "correct the repository" for "wait for the network".
func sourceRefusal(notice *dto.ProductMessage) error {
	err := productError(notice.Code, notice.Message, notice.Params)
	switch notice.Code {
	case messages.ErrorModelRepoNotFound, messages.ErrorModelRevisionNotFound:
		return notFound(err)
	case messages.ErrorModelRepoAccessDenied:
		return forbidden(err)
	}
	return upstream(err)
}
