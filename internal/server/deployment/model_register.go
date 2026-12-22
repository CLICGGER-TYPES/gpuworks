package deployment

import (
	"context"
	"errors"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/modelmeta"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// ModelRegisterStore finds and writes the models a registration is of, and
// reads the site rules that say where a source is; *store.Store is one.
type ModelRegisterStore interface {
	planning.PullSourceRulesReader
	FindModelArtifact(sourceID, source, revision, subfolder string) (*store.Model, error)
	RegisterModel(m *store.Model) (*store.Model, error)
	FindOrCreateModel(m *store.Model) (*store.Model, error)
	SetModelSourceURL(id uint, sourceURL string) error
	GetModel(id uint) (*store.Model, error)
	UpsertModel(m *store.Model) (*store.Model, error)
}

// ModelRegistrar is the use case of registering a model from a public
// repository (Repository, and Quick for a template's weight source) or from
// an HTTP directory (Directory).
type ModelRegistrar struct {
	store  ModelRegisterStore
	source ModelMetaSource
	logos  ModelLogos
}

// NewModelRegistrar is the registration over the store, the read of a model's
// source and the logo files.
func NewModelRegistrar(st ModelRegisterStore, source ModelMetaSource, logos ModelLogos) *ModelRegistrar {
	return &ModelRegistrar{store: st, source: source, logos: logos}
}

// RegisteredModel is a model that was registered, with why its source gave no
// metadata; Notice is nil when it did or could not be asked.
type RegisteredModel struct {
	Model  *store.Model
	Notice *dto.ProductMessage
}

// RepositoryModel is what a registration of a public repository asks for.
type RepositoryModel struct {
	// Source is Hugging Face when empty.
	Source, SourceID, Revision string
	// Name is the source id when empty.
	Name, Arch string
	// Browser is the metadata as a browser read it, for a hub the server may
	// not reach; it counts for Hugging Face alone.
	Browser *BrowserMeta
	// Force registers a repository its site says it does not have.
	Force bool
}

// Repository registers a model of a public repository that is not registered
// yet, with the facts its source or the browser gives.
//
// It is KindInvalid for a name that cannot be stored, a missing source id or
// an HTTP directory, KindConflict for an identity a model already has, and,
// unless forced, KindUnprocessable when the site says it has no such
// repository or revision. A refused registration writes no model.
func (r *ModelRegistrar) Repository(ctx context.Context, req RepositoryModel) (*RegisteredModel, error) {
	if err := modelNameRefusal(req.Name); err != nil {
		return nil, err
	}
	if req.Source == "" {
		req.Source = "huggingface"
	}
	req.Source = strings.ToLower(strings.TrimSpace(req.Source))
	req.SourceID = strings.TrimSpace(req.SourceID)
	req.Revision = sourceRevision(req.Source, strings.TrimSpace(req.Revision))
	if req.SourceID == "" {
		return nil, invalid(productError(messages.ErrorModelSourceIDRequired, "source_id is required", nil))
	}
	// A repository id names nothing on a plain file server: an HTTP directory
	// model is only well formed with the directory it is served from, and
	// Directory is the one place that directory is read and stored.
	if req.Source == modelmeta.SourceURL {
		return nil, invalid(productError(messages.ErrorModelSourceURLRequired,
			"register a model served from an HTTP directory through the directory URL", map[string]any{"source": req.Source}))
	}
	if req.Name == "" {
		req.Name = req.SourceID
	}
	if err := modelNameRefusal(req.Name); err != nil {
		return nil, err
	}
	// Registering is creating: a model already registered under the same
	// identity is named back, not written over (GWKS-559). With a revision
	// asked for, the identity is known before any remote metadata read, so
	// the refusal does not wait for one; without, the revision the site pins
	// decides it, and RegisterModel below is the authoritative check.
	if req.Revision != "" {
		if existing, err := r.store.FindModelArtifact(req.SourceID, req.Source, req.Revision, ""); err == nil {
			return nil, ModelAlreadyRegistered(existing)
		} else if !errors.Is(err, store.ErrNotFound) {
			return nil, internal(err)
		}
	}
	entity := &store.Model{
		Source: req.Source, SourceID: req.SourceID, Revision: req.Revision,
		Name: req.Name, Arch: req.Arch,
	}
	// A browser can reach Hugging Face through the operator's local proxy even
	// when the control-plane server cannot. Keep that metadata and avoid
	// repeating the remote fetch, which otherwise blocks registration until the
	// server-side network timeout expires.
	var notice *dto.ProductMessage
	if req.Browser != nil && strings.EqualFold(req.Source, "huggingface") {
		ApplyBrowserMeta(ctx, r.logos, entity, *req.Browser)
	} else {
		// Best-effort metadata fetch (config.json + weight size) so the estimator
		// works before download. Network failures leave fields unknown, and the
		// answer says why.
		if meta, err := r.source.RegisteredModelMeta(ctx, entity); err == nil {
			notice = ModelSourceNotice(r.store, meta, entity)
			// A site that says it has no such repository or revision has
			// nothing to register: the model would stay without metadata and
			// without files to download. A site that gave no answer does not
			// refuse anything, since an offline one still registers models
			// whose files are copied in by hand.
			if notice != nil && meta != nil && meta.Answer.Definite() && !req.Force {
				return nil, unprocessable(productError(notice.Code, notice.Message, notice.Params))
			}
			ApplyModelMeta(ctx, r.logos, entity, meta)
			// A registration without a chosen ref would otherwise follow a moving
			// default branch: every node could download different bytes under the
			// same identity. Pin the commit the branch points at now when the
			// upstream told us; an unreachable repository stays unpinned and the
			// registration still succeeds.
			if req.Revision == "" && meta != nil && strings.TrimSpace(meta.ResolvedRevision) != "" {
				entity.Revision = strings.TrimSpace(meta.ResolvedRevision)
			}
		}
	}
	SeedModelContract(entity)
	model, err := r.store.RegisterModel(entity)
	var registered *store.ModelRegisteredError
	if errors.As(err, &registered) {
		return nil, ModelAlreadyRegistered(registered.Model)
	}
	if err != nil {
		return nil, internal(err)
	}
	return &RegisteredModel{Model: model, Notice: notice}, nil
}

// QuickModel is a template's weight source to register without waiting for
// its repository: the facts are what the template says.
type QuickModel struct {
	Source, SourceID, Revision, ArtifactSubfolder string
	// Name is the source id when empty.
	Name               string
	WeightBytes        *int64
	Quantization, Arch string
	ContextLength      int
}

// Quick registers a template's weight source from what the request says, and
// answers the model as it is stored when one has the identity already.
// created says that it was not found, and the caller has FillFacts to run
// beside its answer: a repository can be slow or unreachable, and the deploy
// form does not wait for it.
//
// It is KindInvalid for a name that cannot be stored, a missing source or
// source id, and any source but the two public hubs.
func (r *ModelRegistrar) Quick(req QuickModel) (model *store.Model, created bool, err error) {
	if err := modelNameRefusal(req.Name); err != nil {
		return nil, false, err
	}
	req.Source = strings.ToLower(strings.TrimSpace(req.Source))
	req.SourceID = strings.TrimSpace(req.SourceID)
	req.Revision = strings.TrimSpace(req.Revision)
	req.Name = strings.TrimSpace(req.Name)
	req.ArtifactSubfolder = strings.TrimSpace(req.ArtifactSubfolder)
	if req.Source == "" || req.SourceID == "" {
		return nil, false, invalid(productError(messages.ErrorQuickRegisterFieldsRequired, "source and source_id are required", nil))
	}
	if req.Source != "huggingface" && req.Source != "modelscope" {
		return nil, false, invalid(productError(messages.ErrorQuickRegisterSourceUnsupported, "unsupported model source", map[string]any{"source": req.Source}))
	}
	req.Revision = sourceRevision(req.Source, req.Revision)
	if req.Name == "" {
		req.Name = req.SourceID
	}
	if err := modelNameRefusal(req.Name); err != nil {
		return nil, false, err
	}
	if existing, err := r.store.FindModelArtifact(req.SourceID, req.Source, req.Revision, req.ArtifactSubfolder); err == nil {
		return existing, false, nil
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, false, internal(err)
	}
	weightBytes := int64(0)
	if req.WeightBytes != nil && *req.WeightBytes > 0 {
		weightBytes = *req.WeightBytes
	}
	model, err = r.store.FindOrCreateModel(&store.Model{
		Source: req.Source, SourceID: req.SourceID, Revision: req.Revision,
		ArtifactSubfolder: req.ArtifactSubfolder, Name: req.Name,
		WeightBytes: weightBytes, QuantLabel: strings.TrimSpace(req.Quantization),
		Arch: strings.TrimSpace(req.Arch), ContextLength: int64(req.ContextLength),
	})
	if err != nil {
		return nil, false, internal(err)
	}
	return model, true, nil
}

// FillFacts gives a model Quick created the facts its source has. It is best
// effort: a source that gives nothing leaves the model as it is. step names
// the step err failed at.
func (r *ModelRegistrar) FillFacts(ctx context.Context, modelID uint) (step string, err error) {
	entity, err := r.store.GetModel(modelID)
	if err != nil {
		return "get model", err
	}
	meta, err := r.source.RegisteredModelMeta(ctx, entity)
	if err != nil {
		return "refresh metadata", err
	}
	if !HasModelFacts(meta) {
		return "refresh metadata", errors.New("metadata source returned no usable metadata")
	}
	ApplyModelMeta(ctx, r.logos, entity, meta)
	if _, err := r.store.UpsertModel(entity); err != nil {
		return "save metadata", err
	}
	return "", nil
}

// sourceRevision is the revision to ask source for. ModelScope uses master as
// its default branch; accepting Hugging Face's main silently produces an
// empty file listing and a zero-byte download.
func sourceRevision(source, revision string) string {
	if source == "modelscope" && strings.EqualFold(revision, "main") {
		return "master"
	}
	return revision
}

// modelNameRefusal refuses a model name that cannot be stored; nil takes it.
func modelNameRefusal(name string) error {
	return invalid(TextFieldError("name", name, MaxNameRunes))
}

// ModelAlreadyRegistered refuses a registration of an identity a model
// already holds, naming that model so the caller can open it. Registering a
// directory of a node, which is still in api, refuses with it too.
func ModelAlreadyRegistered(existing *store.Model) error {
	return conflict(productError(messages.ErrorModelAlreadyRegistered,
		"this model is already registered; open the existing model instead",
		map[string]any{"id": existing.ID, "name": existing.Name}))
}
