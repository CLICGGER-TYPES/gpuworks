package deployment

import (
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// maxModelSourceIDLen is the models.source_id column size.
const maxModelSourceIDLen = 255

// ModelSourceIDs writes the source id of a model; *store.Store is one.
type ModelSourceIDs interface {
	SetModelSourceID(id uint, sourceID string) (model *store.Model, changed bool, err error)
}

// ChangeModelSourceID changes the source id of a local or URL model and
// returns the model as it is afterwards. Such a model's source id is a label
// chosen at registration; correcting it to the repository id lets an
// inference template recognize the model. Files already copied keep their
// paths; later copies derive theirs from the new id.
//
// It is KindInvalid for an id that is missing (nil) or cannot be stored and
// for a model of a public repository, KindNotFound for no such model, and
// KindConflict when another model has the id or a transfer of the model is in
// progress.
func ChangeModelSourceID(st ModelSourceIDs, modelID uint, requested *string) (*store.Model, error) {
	if requested == nil {
		return nil, sourceIDInvalid("source_id is required")
	}
	sourceID := strings.Trim(strings.TrimSpace(*requested), "/")
	if detail := sourceIDProblem(sourceID); detail != "" {
		return nil, sourceIDInvalid(detail)
	}
	model, _, err := st.SetModelSourceID(modelID, sourceID)
	var taken *store.ModelSourceIDTakenError
	switch {
	case err == nil:
		return model, nil
	case errors.Is(err, store.ErrNotFound):
		return nil, notFound(err)
	case errors.Is(err, store.ErrModelSourceIDFixed):
		return nil, invalid(productError(messages.ErrorModelSourceIDFixed, err.Error(), nil))
	case errors.As(err, &taken):
		return nil, conflict(productError(messages.ErrorModelSourceIDTaken, err.Error(), map[string]any{"model_id": taken.ModelID}))
	case errors.Is(err, store.ErrModelTransferActive):
		return nil, conflict(productError(messages.ErrorModelTransferActive, err.Error(), nil))
	}
	return nil, internal(err)
}

func sourceIDInvalid(detail string) error {
	return invalid(productError(messages.ErrorModelSourceIDInvalid, detail, map[string]any{"detail": detail}))
}

// sourceIDProblem explains why a source id cannot be stored, or returns ""
// when it can.
func sourceIDProblem(sourceID string) string {
	switch {
	case sourceID == "":
		return "source_id must not be empty"
	case len(sourceID) > maxModelSourceIDLen:
		return "source_id must be at most 255 bytes"
	case !utf8.ValidString(sourceID):
		return "source_id must be valid UTF-8"
	case strings.IndexFunc(sourceID, unicode.IsControl) >= 0:
		return "source_id must not contain control characters"
	}
	return ""
}
