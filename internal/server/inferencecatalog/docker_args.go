package inferencecatalog

import (
	"fmt"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/store"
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
			if err := validateWrittenSpecDockerArgs(model.ModelID, spec.Name, spec.DockerArgs, spec.ShmBytes); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateWrittenSpecDockerArgs(modelID, specName string, args []string, shmBytes int64) error {
	if err := deploy.ValidateDockerArgs(args, shmBytes); err != nil {
		return fmt.Errorf("model %s spec %s docker_args: %w", modelID, specName, err)
	}
	return nil
}

// validateWrittenRows is ValidateWrittenDockerArgs for specs about to be
// written as a user's own from what was only read as stored: a template being
// cloned, or a spec chosen from an online channel. It answers a coded refusal
// as KindInvalid.
func validateWrittenRows(models []store.InferenceModel) error {
	for _, model := range models {
		for _, spec := range model.Specs {
			var args []string
			if err := decodeProjectionJSON(model.ModelID+" "+spec.Name, "docker_args", spec.DockerArgs, &args); err != nil {
				return internal(err)
			}
			if err := validateWrittenSpecDockerArgs(model.ModelID, spec.Name, args, spec.ShmBytes); err != nil {
				return invalid(err)
			}
		}
	}
	return nil
}
