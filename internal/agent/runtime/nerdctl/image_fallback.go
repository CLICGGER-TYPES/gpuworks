package nerdctl

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"slices"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/agent/runtime"
	"gpuworks.ai/gpuworks/internal/commandlog"
)

// Keep diagnostics apart from the image data, which can contain environment
// values. Only stderr can describe a CLI crash.
func (d *Driver) imageInspectOutput(ctx context.Context, options ...string) ([]byte, string, error) {
	args := append([]string{"-n", d.ns, "image", "inspect"}, options...)
	slog.Debug("runtime command", "runtime", "nerdctl", "args", commandlog.Argv(args))
	var stderr strings.Builder
	cmd := exec.CommandContext(ctx, "nerdctl", args...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	return out, strings.TrimSpace(stderr.String()), err
}

// Docker-compatible inspect can panic converting a missing history date.
// It can also report a named pin missing when only a tag holds that target.
// Do not turn permission, connection or cancellation failures into misses.
func (d *Driver) checkImageFailure(ctx context.Context, image, stdout, stderr string, err error) (bool, error) {
	if !cliRuntimePanic(stderr) {
		if !cliNoSuchImage(stderr) && !cliNoSuchImage(stdout) {
			return false, fmt.Errorf("nerdctl image inspect: %w: %s", err, tailOutput(stderr, 400))
		}
		if imagePin(image) == "" {
			return false, nil
		}
	}
	local, retryErr := d.nativeImage(ctx, image)
	if errors.Is(retryErr, runtime.ErrImageNotFound) {
		return false, nil
	}
	if retryErr != nil {
		return false, retryErr
	}
	return local.exact || d.runsContainers, nil
}

func imagePin(ref string) string {
	name, digest, ok := strings.Cut(ref, "@")
	if !ok || name == "" || !runtime.IsImageID(digest) {
		return ""
	}
	return digest
}

type localImage struct {
	target string
	exact  bool
}

// A named pin can be available only by target on nerdctl 1.x.
func nativeLookupKey(image string) string {
	if pin := imagePin(image); pin != "" {
		return pin
	}
	return image
}

func (d *Driver) nativeImageRows(ctx context.Context, lookup, format string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, stderr, err := d.imageInspectOutput(ctx, "--mode=native", "--format", format, lookup)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		if cliAnswered(err) && cliPermissionDenied(stderr) {
			return nil, fmt.Errorf("nerdctl native image inspect: %w: %s", runtime.ErrPermissionDenied, tailOutput(stderr, 400))
		}
		if cliAnswered(err) && cliNoSuchImage(stderr) {
			return nil, runtime.ErrImageNotFound
		}
		return nil, fmt.Errorf("nerdctl native image inspect: %w: %s", err, tailOutput(stderr, 400))
	}
	rows := splitOutputLines(string(out))
	if len(rows) == 0 {
		if cliImageInspectionFailed(stderr) {
			return nil, fmt.Errorf("nerdctl native image inspect: %s", tailOutput(stderr, 400))
		}
		return nil, runtime.ErrImageNotFound
	}
	return rows, nil
}

type imageIdentity struct {
	name, target, config string
}

func (d *Driver) nativeImage(ctx context.Context, image string) (localImage, error) {
	rows, err := d.nativeImageRows(ctx, nativeLookupKey(image), "{{.Image.Name}} {{.Image.Target.Digest}} {{.ImageConfigDesc.Digest}}")
	if err != nil {
		return localImage{}, err
	}
	ids := make([]imageIdentity, 0, len(rows))
	for _, row := range rows {
		fields := strings.Fields(row)
		if len(fields) != 3 {
			return localImage{}, fmt.Errorf("nerdctl native image inspect: expected name, target and config digests, got %d fields", len(fields))
		}
		ids = append(ids, imageIdentity{fields[0], fields[1], fields[2]})
	}
	return matchLocalImage(image, ids)
}

// Native inspect may list every alias of a target, including other registries.
// Check the whole answer before trusting the selected platform's config.
func matchLocalImage(image string, ids []imageIdentity) (localImage, error) {
	var found localImage
	want := runtime.CanonicalImageRef(image)
	base, _, _ := strings.Cut(want, "@")
	pin := imagePin(image)
	for _, id := range ids {
		if !runtime.ValidImageDigest(id.target) || !runtime.ValidImageDigest(id.config) {
			return localImage{}, fmt.Errorf("nerdctl native image inspect: invalid digest (target %d bytes, config %d bytes)", len(id.target), len(id.config))
		}
		name, target := runtime.CanonicalImageRef(id.name), id.target
		if (pin != "" && target != pin) || target != ids[0].target {
			return localImage{}, fmt.Errorf("nerdctl returned a different target digest for %s", image)
		}
		if id.config != ids[0].config {
			return localImage{}, fmt.Errorf("nerdctl returned conflicting config digests for %s", image)
		}
		_, encoded, _ := strings.Cut(target, ":")
		if name == want || image == target || (image != "" && strings.HasPrefix(encoded, image)) {
			found = localImage{target: target, exact: true}
		} else if pin != "" && (name == base || strings.HasPrefix(name, base+":")) {
			found.target = target
		}
	}
	if found.target == "" {
		return localImage{}, runtime.ErrImageNotFound
	}
	return found, nil
}

// Resolve before starting a container. Retrying run after a CLI error could
// start a second workload. Leave the original pull policy intact on a miss.
func (d *Driver) prepareRunImage(ctx context.Context, spec runtime.WorkloadSpec) runtime.WorkloadSpec {
	var local localImage
	var err error
	if imagePin(spec.Image) != "" {
		local, err = d.nativeImage(ctx, spec.Image)
	} else {
		_, local.target, err = d.inspectImage(ctx, spec.Image)
		local.exact = true
	}
	if err != nil {
		slog.Warn("cannot record container image identity", "runtime", "nerdctl", "image", spec.Image, "err", err)
		return spec
	}
	spec.DockerArgs = append(slices.Clone(spec.DockerArgs), "--label", imageTargetLabel+"="+local.target)
	if !local.exact {
		useLocalTarget(&spec, local.target)
	}
	return spec
}

// The inspection only verifies the host platform. Keep explicit platform
// and pull overrides. Never let a removed target turn into a registry pull
// of a bare digest.
func useLocalTarget(spec *runtime.WorkloadSpec, target string) {
	localOnly := false
	for i, arg := range spec.DockerArgs {
		key, value, inline := strings.Cut(arg, "=")
		switch key {
		case "--platform":
			return
		case "--pull":
			if !inline && i+1 < len(spec.DockerArgs) {
				value = spec.DockerArgs[i+1]
			}
			if value != "never" {
				return
			}
			localOnly = true
		}
	}
	spec.Image = target
	if !localOnly {
		spec.DockerArgs = append(spec.DockerArgs, "--pull=never")
	}
}
