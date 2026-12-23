package inferencecatalog

import (
	"fmt"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/deploy"
)

// validateDockerArgs checks a spec's docker_args: an empty or whitespace-only
// entry is a catalog authoring mistake (the same shape check pre_start_argv
// gets), and the options themselves are judged like a stored deployment's own
// container_overrides.docker_args (deploy.ValidateStoredDockerArgs), against
// this same spec's shm_bytes. Stored and fetched packages are read with it, so
// a template accepted before the checks read a whole row stays readable, also
// by a member that fetches its package. ValidateWrittenDockerArgs judges what
// an author writes.
func validateDockerArgs(modelID string, spec *InferenceSpec) error {
	for i, arg := range spec.DockerArgs {
		if strings.TrimSpace(arg) == "" {
			return fmt.Errorf("model %s spec %s docker_args[%d] is empty", modelID, spec.Name, i)
		}
	}
	if err := deploy.ValidateStoredDockerArgs(spec.DockerArgs, spec.ShmBytes); err != nil {
		return fmt.Errorf("model %s spec %s docker_args: %w", modelID, spec.Name, err)
	}
	return nil
}

// ValidateWrittenDockerArgs judges the docker_args of a document being
// imported or published exactly like a deployment's own on a write
// (deploy.ValidateDockerArgs): every option the launch would run, wherever in
// a row it is written, before a deployment ever selects the spec.
func ValidateWrittenDockerArgs(catalog FlatCatalog) error {
	for _, model := range catalog.Models {
		for _, spec := range model.Specs {
			if err := deploy.ValidateDockerArgs(spec.DockerArgs, spec.ShmBytes); err != nil {
				return fmt.Errorf("model %s spec %s docker_args: %w", model.ModelID, spec.Name, err)
			}
		}
	}
	return nil
}
