package inferencecatalog

import (
	"errors"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// DeleteTemplate removes a user's template with all its specs. It is
// KindInvalid without a model ID, KindNotFound when there is no such user
// template, and KindConflict while a deployment pins it (the
// *store.InUseError inside lists which), another template mounts it, or it
// also holds specs that are not the user's. A refusal deletes nothing.
func (l *Library) DeleteTemplate(modelID string) error {
	if strings.TrimSpace(modelID) == "" {
		return modelRequired()
	}
	err := l.Update(func(*Change) error {
		return l.store.DeleteUserInferenceTemplate(modelID)
	})
	return deleteRefused(err)
}

// DeleteSpec retires one user-authored spec, and with the last spec of a
// user's template the template itself, which modelDeleted reports. Imports
// are additive, so this is the removal path. It refuses as DeleteTemplate
// does.
func (l *Library) DeleteSpec(modelID, specName string) (modelDeleted bool, err error) {
	if strings.TrimSpace(modelID) == "" || strings.TrimSpace(specName) == "" {
		return false, invalid(productError(messages.ErrorInferenceSpecTargetRequired, "model_id and spec are required", nil))
	}
	err = l.Update(func(*Change) error {
		var err error
		modelDeleted, err = l.store.DeleteUserInferenceSpec(modelID, specName)
		return err
	})
	return modelDeleted, deleteRefused(err)
}

func modelRequired() error {
	return invalid(productError(messages.ErrorInferenceTemplateModelRequired, "model_id is required", nil))
}

// deleteRefused is a deletion the store did not make, nil when it did.
func deleteRefused(err error) error {
	var inUse *store.InUseError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &inUse):
		return conflict(err)
	case errors.Is(err, store.ErrCommunityReadOnly), errors.Is(err, store.ErrStateChanged):
		return conflict(err)
	case errors.Is(err, store.ErrNotFound), errors.Is(err, store.ErrInferenceSpecNotFound):
		return notFound(err)
	case errors.Is(err, store.ErrInferenceSpecInUse), errors.Is(err, store.ErrInferenceModelReferenced), errors.Is(err, store.ErrInferenceTemplateMixedSources):
		return conflict(err)
	default:
		return internal(err)
	}
}
