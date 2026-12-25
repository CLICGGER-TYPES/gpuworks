package deployment

import (
	"encoding/json"
	"fmt"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// ValidateRequestContainerOverrides checks the container_overrides a request
// states the way deploy.ContainerOverrides reads them (ADR 0114, 2026-12-04
// amendment). A mount key recognised as misplaced is answered with where it
// belongs; then a key the type does not declare, a value of the wrong type or
// a key stated twice is refused by its path. prefix is where the request
// holds the deployment ("deployment." in an edit). Evaluate, create and edit
// all read the overrides through readRequestContainerOverrides, so each
// answers the same request with the same code and path.
func ValidateRequestContainerOverrides(overrides map[string]any, prefix string) error {
	_, err := readRequestContainerOverrides(overrides, prefix)
	return err
}

// readRequestContainerOverrides is the one strict read of a request's
// container_overrides. A stored row is not read this way: what it holds is
// read as it is (deploy.DecodeContainerOverrides).
func readRequestContainerOverrides(raw map[string]any, prefix string) (deploy.ContainerOverrides, error) {
	if raw == nil {
		return deploy.ContainerOverrides{}, nil
	}
	if err := misplacedMountFieldError(raw, prefix); err != nil {
		return deploy.ContainerOverrides{}, err
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return deploy.ContainerOverrides{}, fmt.Errorf("invalid container overrides: %w", err)
	}
	var overrides deploy.ContainerOverrides
	field, refused, err := dto.DecodeRequestAt(encoded, &overrides, true, prefix+"container_overrides")
	if refused {
		return deploy.ContainerOverrides{}, productError(field.Code(), field.Message(), field.Params())
	}
	if err != nil {
		return deploy.ContainerOverrides{}, fmt.Errorf("invalid container overrides: %w", err)
	}
	return overrides, nil
}

// misplacedMountFieldError rejects misspelled mount fields before a launch
// can ignore them.
func misplacedMountFieldError(overrides map[string]any, prefix string) error {
	field, use := misplacedMountField(overrides)
	if field == "" {
		return nil
	}
	field, use = prefix+field, prefix+use
	return productError(messages.ErrorRequestFieldMisplaced,
		fmt.Sprintf("%s is not a supported mount field. Use %s and specify an absolute host path for node-mounted storage", field, use),
		map[string]any{"field": field, "use": use})
}

func misplacedMountField(overrides map[string]any) (field, use string) {
	const mounts = "container_overrides.extra_mounts"
	if _, stated := overrides["mounts"]; stated {
		return "container_overrides.mounts", mounts
	}
	raw := overrides["extra_mounts"]
	if raw == nil {
		return "", ""
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return "", ""
	}
	var rows []struct {
		Storage json.RawMessage `json:"storage"`
	}
	if err := json.Unmarshal(encoded, &rows); err != nil {
		return "", ""
	}
	for i, row := range rows {
		if len(row.Storage) > 0 {
			path := fmt.Sprintf("%s[%d]", mounts, i)
			return path + ".storage", path + ".host_path"
		}
	}
	return "", ""
}

// DraftContainerOverrides is a stored container_overrides object as a
// request states it, for draft responses and edit comparisons: the fields
// deploy.ContainerOverrides declares (deploy.RequestContainerOverrides). A
// key a row holds that the type does not declare (an earlier mounts, storage,
// readonly or envs) never took effect and is left out, as is the default
// read_only: false, so a draft written back unchanged is a request the strict
// read accepts and that changes nothing (ADR 0114, decision 6).
func DraftContainerOverrides(stored map[string]any) map[string]any {
	return deploy.RequestContainerOverrides(stored)
}
