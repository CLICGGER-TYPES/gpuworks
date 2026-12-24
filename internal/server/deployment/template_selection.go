package deployment

import (
	"encoding/json"
	"errors"
	"fmt"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/chipmatch"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

type templateSelection struct {
	previewWeights bool
	NodeID         uint
	StoragePins    []uint
	Model          *store.InferenceModel
	Spec           *store.InferenceSpecRow
	// CandidateSpecs, when set, are the candidate predicates an unnamed template
	// spec matches nodes against before a leader picks the final spec.
	CandidateSpecs   []chipmatch.Spec
	Weight           weightSource
	SuggestedWeight  weightSource
	ExplicitProvider bool
	ExtraArgs        []string
	// DockerArgs are the selected spec's own docker run options, decoded from
	// InferenceSpecRow.DockerArgs; nil when the spec states none.
	DockerArgs []string
	// Dirs are the selected spec's writable directories, decoded from
	// InferenceSpecRow.Dirs; nil when the spec declares none.
	Dirs           []deploy.ManagedDir
	Env            map[string]string
	PreStartArgv   []string
	PreStartScript string
	Assets         []proto.RuntimeAsset
	Entrypoint     []string
	ImageSources   []string
	Placement      json.RawMessage
	// ManualCommandDefault reports that the request runs the spec's own
	// manual command because it stated none (applySpecManualCommand).
	ManualCommandDefault bool
	APIContract          json.RawMessage
	Components           []deploy.ComponentBinding
	Match                string
	MatchedBy            string
	Warnings             []messages.Warning
	Deviated             bool
	Diff                 []string

	// ExplicitComponents names the non-primary components the request's
	// explicit provider moved, so resolving their model rows keeps that
	// provider instead of falling back to a registered mirror of the repository.
	ExplicitComponents map[string]bool

	// WeightRanks is how many ranks the request runs, which is how many
	// artifacts rank-scoped weights resolve to; RankWeights is what they
	// resolved to (resolveRankWeights).
	WeightRanks int
	RankWeights []deploy.RankWeight
}

func missingTemplate(id uint) error {
	return invalid(productError(messages.ErrorInferenceTemplateNotFound,
		fmt.Sprintf("inference template %d does not exist", id), map[string]any{"template_id": id}))
}

func (s *Service) loadTemplateModel(id uint) (*store.InferenceModel, error) {
	if s.targetErr != nil {
		return nil, s.targetErr
	}
	if s.target != nil {
		if s.target.Model.ID != id {
			return nil, store.ErrNotFound
		}
		return &s.target.Model, nil
	}
	model, err := s.d.Store.InferenceModelByID(id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, missingTemplate(id)
	}
	if err != nil {
		return nil, internal(fmt.Errorf("read inference template %d: %w", id, err))
	}
	return model, nil
}
