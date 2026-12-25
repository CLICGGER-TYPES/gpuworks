package nerdctl

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/agent/runtime"
)

// Recorded by this driver immediately before run, using the original image
// reference. This survives later retags, but cannot detect a concurrent retag
// between inspection and creation by nerdctl.
const imageTargetLabel = "gpuworks.image-target"

// InspectContainerPIDs reads only the running tasks' host PIDs. Match full
// IDs: nerdctl also accepts names and prefixes and may return rows out of order.
func (d *Driver) InspectContainerPIDs(ctx context.Context, ids []string) (map[string]int, error) {
	if len(ids) == 0 {
		return nil, fmt.Errorf("no container IDs to inspect")
	}
	args := []string{"container", "inspect", "--format", "{{.ID}} {{.State.Running}} {{.State.Pid}}", "--"}
	// A successful inspect can also warn on stderr about unrelated fields.
	out, err := d.commandOutput(ctx, 10*time.Second, append(args, ids...), (*exec.Cmd).Output)
	if err != nil {
		return nil, err
	}
	pids := make(map[string]int, len(ids))
	for line := range strings.Lines(out) {
		fields := strings.Fields(line)
		if len(fields) != 3 || fields[1] != "true" || pids[fields[0]] != 0 {
			return nil, fmt.Errorf("unexpected container state from nerdctl inspect")
		}
		pid, err := strconv.Atoi(fields[2])
		if err != nil || pid <= 1 {
			return nil, fmt.Errorf("invalid host PID from nerdctl inspect")
		}
		pids[fields[0]] = pid
	}
	if len(pids) != len(ids) {
		return nil, fmt.Errorf("nerdctl inspected %d containers, expected %d", len(pids), len(ids))
	}
	for _, id := range ids {
		if pids[id] == 0 {
			return nil, fmt.Errorf("no PID for container %s", id)
		}
	}
	return pids, nil
}

func (d *Driver) InspectWorkload(ctx context.Context, id string) (runtime.WorkloadInspection, error) {
	out, err := d.output(ctx, 10*time.Second, "container", "inspect", "--format", "{{json .}}", id)
	if cliAnswered(err) && cliNoSuchContainer(out) {
		return runtime.WorkloadInspection{}, fmt.Errorf("nerdctl container inspect: %w: %s", runtime.ErrContainerNotFound, strings.TrimSpace(out))
	}
	if cliAnswered(err) && cliPermissionDenied(out) {
		return runtime.WorkloadInspection{}, fmt.Errorf("nerdctl container inspect: %w: %s", runtime.ErrPermissionDenied, strings.TrimSpace(out))
	}
	if err != nil {
		return runtime.WorkloadInspection{}, err
	}
	line := strings.TrimSpace(out)
	if i := strings.IndexByte(line, '\n'); i >= 0 {
		line = line[:i]
	}
	return parseWorkloadInspection([]byte(line))
}

func parseWorkloadInspection(data []byte) (runtime.WorkloadInspection, error) {
	var raw struct {
		ID     string   `json:"Id"`
		Image  string   `json:"Image"`
		Path   string   `json:"Path"`
		Args   []string `json:"Args"`
		Config struct {
			Entrypoint []string `json:"Entrypoint"`
			Cmd        []string `json:"Cmd"`
			Env        []string `json:"Env"`

			Labels map[string]string `json:"Labels"`
		} `json:"Config"`
		HostConfig struct {
			Runtime     string `json:"Runtime"`
			NetworkMode string `json:"NetworkMode"`
			Devices     []struct {
				PathOnHost        string `json:"PathOnHost"`
				PathInContainer   string `json:"PathInContainer"`
				CgroupPermissions string `json:"CgroupPermissions"`
			} `json:"Devices"`
			DeviceRequests []json.RawMessage `json:"DeviceRequests"`
		} `json:"HostConfig"`
		Mounts []struct {
			Type        string `json:"Type"`
			Source      string `json:"Source"`
			Destination string `json:"Destination"`
			RW          bool   `json:"RW"`
		} `json:"Mounts"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return runtime.WorkloadInspection{}, fmt.Errorf("decode nerdctl container inspect: %w", err)
	}
	if strings.TrimSpace(raw.ID) == "" || strings.TrimSpace(raw.Image) == "" {
		return runtime.WorkloadInspection{}, fmt.Errorf("nerdctl container inspect missing container id or image")
	}
	result := runtime.WorkloadInspection{
		ImageLookupRef: recordedImageTarget(raw.Image, raw.Config.Labels[imageTargetLabel]),

		ContainerID: raw.ID, Entrypoint: nonNilStrings(raw.Config.Entrypoint),
		Cmd: nonNilStrings(raw.Config.Cmd), Path: raw.Path, Args: nonNilStrings(raw.Args),
		Env: parseEnv(raw.Config.Env), Mounts: make([]runtime.InspectedMount, 0, len(raw.Mounts)),
		Devices:     make([]string, 0, len(raw.HostConfig.Devices)+len(raw.HostConfig.DeviceRequests)),
		RuntimeName: raw.HostConfig.Runtime, NetworkMode: raw.HostConfig.NetworkMode,
	}
	for _, mount := range raw.Mounts {
		result.Mounts = append(result.Mounts, runtime.InspectedMount{
			Type: mount.Type, Source: mount.Source, Destination: mount.Destination, ReadOnly: !mount.RW,
		})
	}
	for _, device := range raw.HostConfig.Devices {
		result.Devices = append(result.Devices, device.PathOnHost+":"+device.PathInContainer+":"+device.CgroupPermissions)
	}
	for _, request := range raw.HostConfig.DeviceRequests {
		result.Devices = append(result.Devices, string(request))
	}
	return result, nil
}

// recordedImageTarget returns the image target recorded at launch, or "" when
// the container cannot prove one: created before the label existed, or with a
// label that is not a digest or disagrees with an immutable raw.Image. The
// container itself is still observed; only its image identity stays unknown.
// Even an immutable raw.Image is a lookup reference, not necessarily a config
// digest, so it is never reported as ImageID directly.
func recordedImageTarget(image, target string) string {
	if !runtime.ValidImageDigest(target) {
		return ""
	}
	if runtime.ValidImageDigest(image) && image != target {
		return ""
	}
	return target
}

func parseEnv(entries []string) map[string]string {
	env := make(map[string]string, len(entries))
	for _, kv := range entries {
		if i := strings.IndexByte(kv, '='); i > 0 {
			env[kv[:i]] = kv[i+1:]
		}
	}
	return env
}

func nonNilStrings(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}

// Fields from nerdctl image inspect --mode=native for the node platform.
type nativeImageInspection struct {
	Image struct {
		Name   string `json:"name"`
		Target struct {
			Digest string `json:"digest"`
		} `json:"target"`
	} `json:"Image"`
	ImageConfigDesc struct {
		Digest string `json:"digest"`
	} `json:"ImageConfigDesc"`
	ImageConfig *struct {
		Architecture string

		Config struct {
			Labels map[string]string

			Entrypoint []string       `json:"Entrypoint"`
			Cmd        []string       `json:"Cmd"`
			Env        []string       `json:"Env"`
			Volumes    map[string]any `json:"Volumes"`
		} `json:"config"`
	} `json:"ImageConfig"`
}

func (i *nativeImageInspection) identity() imageIdentity {
	return imageIdentity{i.Image.Name, i.Image.Target.Digest, i.ImageConfigDesc.Digest}
}

// Ascend partitioning reads the image environment before Run. Resolve the
// same pin here, but leave a delegated store's original metadata query intact.
func (d *Driver) nativeImageConfig(ctx context.Context, image string) (*nativeImageInspection, error) {
	lookup := image
	if d.runsContainers {
		lookup = nativeLookupKey(image)
	}
	rows, err := d.nativeImageRows(ctx, lookup, "{{json .}}")
	if err != nil {
		return nil, err
	}
	var raw nativeImageInspection
	if err := json.Unmarshal([]byte(rows[0]), &raw); err != nil {
		return nil, err
	}
	// Every alias of one target has the same platform config. For a named
	// pin we must also establish that one of those aliases belongs to it.
	if imagePin(image) != "" {
		ids := []imageIdentity{raw.identity()}
		for _, row := range rows[1:] {
			var alias nativeImageInspection
			if err := json.Unmarshal([]byte(row), &alias); err != nil {
				return nil, err
			}
			ids = append(ids, alias.identity())
		}
		if _, err := matchLocalImage(image, ids); err != nil {
			return nil, err
		}
	}
	return &raw, nil
}
