package deploy

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"gpuworks.ai/gpuworks/internal/proto"
)

// ContainerOverrides is the container fields one deployment sets or clears
// itself (CONTEXT.md, 容器覆盖). It is an input to ResolveLaunch, not a
// complete run definition: every field left empty keeps what the engine, the
// selected template and placement produced. The image catalog contributes
// nothing here (ADR 0031); an image is only the artifact the container runs.
//
// The wire keys are what the deploy form and API clients send in
// container_overrides.
type ContainerOverrides struct {
	// ModelMountPath is where the weights are mounted and what the command's
	// model path is rewritten to. Empty keeps DefaultModelMount, or the
	// template component's primary mount, which this may not contradict.
	ModelMountPath string            `json:"model_mount_path,omitempty"`
	ExtraMounts    []ContainerMount  `json:"extra_mounts,omitempty"`
	Env            map[string]string `json:"env,omitempty"`
	// EnvUnset removes keys every lower layer set (engine, compute network,
	// template) before Env applies. Accelerator and dGPU variables the agent
	// injects on the node are not launch env and are not affected.
	EnvUnset   []string `json:"env_unset,omitempty"`
	DockerArgs []string `json:"docker_args,omitempty"`
	// EntrypointDisplay replaces the executable: a JSON array, or text read
	// with the extra_args rules (ParseCommandDisplay).
	EntrypointDisplay string `json:"entrypoint_display,omitempty"`
	// CmdDisplay is the complete command: a JSON argv or text read like
	// EntrypointDisplay, or in manual mode a shell script.
	CmdDisplay  string `json:"cmd_display,omitempty"`
	CommandMode string `json:"command_mode,omitempty"`
	// ShmBytes is the container's /dev/shm size. Zero takes the derived size
	// (the engine profile's default plus the CPU KV tier, see launchShmBytes);
	// a size below the CPU KV tier is refused. Docker args may not state it.
	ShmBytes int64 `json:"shm_bytes,omitempty"`
	// CommandIncludesPreparation says a complete manual script owns the
	// template's preparation as well as the engine command. It cannot be
	// inferred from arbitrary shell text, so it is stated.
	CommandIncludesPreparation bool `json:"command_includes_preparation,omitempty"`
}

// ContainerMount is one extra mount row: a host directory, a named volume or a
// registered model at a container path.
type ContainerMount struct {
	HostPath string `json:"host_path,omitempty"`
	Volume   string `json:"volume,omitempty"`
	// ModelID names a registered model (store.Model) the row mounts read-only,
	// such as a speculative draft. The deployment then depends on the model
	// like on a template component: the controller makes it readable on the
	// node from wherever its storage serves it, and the launch mounts the
	// directory it found there (ModelPaths), not a path the row states.
	ModelID       uint   `json:"model_id,omitempty"`
	ContainerPath string `json:"container_path"`
	SizeHint      string `json:"size_hint,omitempty"`
	ReadOnly      bool   `json:"read_only,omitempty"`
	Purpose       string `json:"purpose,omitempty"`
}

// RequestContainerOverrides projects a stored container_overrides object onto
// what a request may state, for draft responses and edit comparisons: the
// fields ContainerOverrides declares, as it encodes them (ADR 0114, decision
// 6 and the 2026-12-04 amendment). A key a row holds but the type does not
// declare (an earlier mounts, storage, readonly or volumes) never took effect
// and is left out, so a draft written back unchanged is a valid request that
// changes nothing. An object the type cannot read is given back as it is.
func RequestContainerOverrides(stored map[string]any) map[string]any {
	if stored == nil {
		return nil
	}
	encoded, err := json.Marshal(stored)
	if err != nil {
		return maps.Clone(stored)
	}
	var overrides ContainerOverrides
	if err := json.Unmarshal(encoded, &overrides); err != nil {
		return maps.Clone(stored)
	}
	encoded, err = json.Marshal(overrides)
	if err != nil {
		return maps.Clone(stored)
	}
	var request map[string]any
	if err := json.Unmarshal(encoded, &request); err != nil {
		return maps.Clone(stored)
	}
	return request
}

// DecodeContainerOverrides reads the container_overrides object of a request,
// or of a stored deployment row about to be written, and validates it. An
// absent object is the empty override.
func DecodeContainerOverrides(raw []byte) (ContainerOverrides, error) {
	overrides, err := parseContainerOverrides(raw)
	if err != nil {
		return ContainerOverrides{}, err
	}
	return overrides, overrides.Validate()
}

// DecodeStoredContainerOverrides reads the container_overrides of a stored
// deployment row where nothing is written: it judges the docker args as a
// launch of the row does (ValidateStoredDockerArgs).
func DecodeStoredContainerOverrides(raw string) (ContainerOverrides, error) {
	overrides, err := parseContainerOverrides([]byte(raw))
	if err != nil {
		return ContainerOverrides{}, err
	}
	return overrides, overrides.validate(ValidateStoredDockerArgs)
}

func parseContainerOverrides(raw []byte) (ContainerOverrides, error) {
	var overrides ContainerOverrides
	if trimmed := strings.TrimSpace(string(raw)); trimmed != "" && trimmed != "null" {
		if err := json.Unmarshal(raw, &overrides); err != nil {
			return ContainerOverrides{}, fmt.Errorf("invalid container overrides: %w", err)
		}
	}
	return overrides, nil
}

// Validate applies the rules a deployment's own container fields are held to.
// Rules that need the rest of the launch (mount collisions with platform
// mounts, the component primary mount) are ResolveLaunch's.
func (o ContainerOverrides) Validate() error { return o.validate(ValidateDockerArgs) }

func (o ContainerOverrides) validate(dockerArgs func(args []string, shmBytes int64) error) error {
	switch CommandMode(o.CommandMode) {
	case "", CommandEngine, CommandImageEntry, CommandManual:
	default:
		return fmt.Errorf("container overrides command_mode %q is invalid", o.CommandMode)
	}
	if o.CommandIncludesPreparation && (strings.TrimSpace(o.CmdDisplay) == "" || (o.CommandMode != "" && CommandMode(o.CommandMode) != CommandManual)) {
		return errors.New("command_includes_preparation requires a manual command override")
	}
	if o.ShmBytes < 0 {
		return fmt.Errorf("container overrides shm_bytes %d is negative", o.ShmBytes)
	}
	if modelPath := strings.TrimSpace(o.ModelMountPath); modelPath != "" && (!strings.HasPrefix(modelPath, "/") || strings.Contains(modelPath, "..")) {
		return fmt.Errorf("container overrides model_mount_path %q is not an absolute safe path", o.ModelMountPath)
	}
	for key := range o.Env {
		if strings.TrimSpace(key) == "" {
			return errors.New("container overrides env key is empty")
		}
	}
	for _, key := range o.EnvUnset {
		if strings.TrimSpace(key) == "" {
			return errors.New("container overrides env_unset key is empty")
		}
	}
	if err := dockerArgs(o.DockerArgs, o.ShmBytes); err != nil {
		return err
	}
	for _, mount := range o.ExtraMounts {
		containerPath := strings.TrimSpace(mount.ContainerPath)
		if containerPath == "" || !strings.HasPrefix(containerPath, "/") || strings.Contains(containerPath, "..") {
			return errors.New("container overrides mount container_path must be absolute")
		}
		hostPath := strings.TrimSpace(mount.HostPath)
		if mount.ModelID != 0 {
			if hostPath != "" || strings.TrimSpace(mount.Volume) != "" {
				return fmt.Errorf("container overrides mount %q states a model and a host_path or volume", mount.ContainerPath)
			}
			continue
		}
		if hostPath == "" && strings.TrimSpace(mount.Volume) == "" {
			return fmt.Errorf("container overrides mount %q needs host_path, volume or model_id", mount.ContainerPath)
		}
		if mount.Volume != "" && (hostPath != "" || !proto.ValidVolumeName(mount.Volume)) {
			return fmt.Errorf("container overrides mount %q volume %q is not a volume name of its own", mount.ContainerPath, mount.Volume)
		}
		if hostPath == "/" || strings.Contains(mount.HostPath, "..") {
			return fmt.Errorf("container overrides mount host_path %q is not allowed", mount.HostPath)
		}
	}
	return nil
}

// convertMounts turns the rows into mount specs. A model row mounts the
// directory modelPaths gives for its model, read-only; without one (a preview
// before the model is on the node) its source is ModelMountPlaceholder.
func convertMounts(values []ContainerMount, modelPaths map[uint]string) []proto.MountSpec {
	result := make([]proto.MountSpec, 0, len(values))
	for _, mount := range values {
		spec := proto.MountSpec{
			Source: mount.HostPath, Volume: mount.Volume, Target: mount.ContainerPath,
			ReadOnly: mount.ReadOnly, SizeHint: mount.SizeHint, Purpose: mount.Purpose,
		}
		if mount.ModelID != 0 {
			spec.Source, spec.Volume, spec.ReadOnly = modelPaths[mount.ModelID], "", true
			if spec.Source == "" {
				spec.Source = ModelMountPlaceholder(mount.ModelID)
			}
			if spec.Purpose == "" {
				spec.Purpose = "models"
			}
		}
		result = append(result, spec)
	}
	return result
}

// ModelMountPlaceholder is a model row's source in a preview that has no node
// path for the model yet, the way a template component previews as
// $MODEL_COMPONENT_<NAME>_PATH.
func ModelMountPlaceholder(modelID uint) string {
	return fmt.Sprintf("$MODEL_%d_PATH", modelID)
}

// ModelMountIDs lists the models the rows mount, each once, in row order.
func (o ContainerOverrides) ModelMountIDs() []uint {
	var ids []uint
	for _, mount := range o.ExtraMounts {
		if mount.ModelID != 0 && !slices.Contains(ids, mount.ModelID) {
			ids = append(ids, mount.ModelID)
		}
	}
	return ids
}
