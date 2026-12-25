// kv_image.go holds what a launch's image declares about the engine's native
// KV offload (ADR 0098): which tiers its engine build runs, whether it runs
// them only with the hybrid KV cache manager off, and the lowest kernel its
// disk tier runs on. The declaration is the image version's, read from the
// image catalog by the caller; the zero value declares nothing and leaves
// every launch as it was.

package deploy

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"

	enginenames "gpuworks.ai/gpuworks/internal/engines"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// ImageKVOffload is one image's declaration. Image is its reference, which
// the refusals name.
type ImageKVOffload struct {
	Image      string
	Engine     string
	Vendor     string
	MemoryTier enginenames.KVTierSupport
	DiskTier   enginenames.KVTierSupport
	// NeedsHMAOff: the engine build runs a native tier only with
	// --disable-hybrid-kv-cache-manager.
	NeedsHMAOff bool
	// DiskMinKernel is the lowest "major.minor" kernel the disk tier runs on.
	DiskMinKernel string
}

const (
	vllmHMAOffFlag = "--disable-hybrid-kv-cache-manager"
	vllmHMAOnFlag  = "--no-disable-hybrid-kv-cache-manager"
	// The native connector specs understood by the vLLM adapter.
	vllmCPUSpec     = "CPUOffloadingSpec"
	vllmTieringSpec = "TieringOffloadingSpec"
)

type nativeKVRequest struct {
	memory, disk bool
	// A separate connector, a custom spec or an unreadable config is
	// outside a declaration for the engine's standalone CPU tier.
	other bool
}

// nativeKVTiers reports which of vLLM's native tiers a command has in
// effect: the memory tier through --kv-offloading-size (the native backend)
// or an OffloadingConnector that keeps KV in CPU memory, the disk tier
// through an OffloadingConnector with the tiering spec. Every spelling the
// parser accepts counts, and the last statement of a flag wins.
func nativeKVTiers(command []string) (tiers nativeKVRequest) {
	args := normalizedFlags(command)
	backend, _ := lastFlagValue(args, "--kv-offloading-backend")
	if backend == "" || unquoteArgument(backend) == "native" {
		if raw, ok := lastFlagValue(args, "--kv-offloading-size"); ok {
			if size, err := strconv.ParseFloat(unquoteArgument(raw), 64); err == nil && size > 0 {
				tiers.memory = true
			}
		}
	} else {
		tiers.other = true
	}
	raw, ok := lastFlagValue(args, "--kv-transfer-config")
	if !ok {
		return tiers
	}
	var config map[string]any
	if json.Unmarshal([]byte(unquoteArgument(raw)), &config) != nil {
		tiers.other = true
		return tiers
	}
	if config["kv_connector"] != "OffloadingConnector" || config["kv_connector_module_path"] != nil || config["kv_role"] != "kv_both" {
		tiers.other = true
	}
	walkOffloadingConnectors(config, func(extra map[string]any) {
		spec := extra["spec_name"]
		cpuBytes, _ := extra["cpu_bytes_to_use"].(float64)
		if spec == vllmTieringSpec {
			tiers.disk = true
			tiers.memory = tiers.memory || cpuBytes > 0
			return
		}
		tiers.memory = true
		if cpuBytes <= 0 || (spec != nil && spec != vllmCPUSpec) || extra["spec_module_path"] != nil {
			tiers.other = true
		}
	})
	return tiers
}

// nativeKVDiskTierInArgs reports whether a command has vLLM's disk tier in
// effect, however it states it: the quick parameter or a raw
// --kv-transfer-config. The requested features read it, so the kernel floor
// an image declares for the tier applies to every spelling of it.
func nativeKVDiskTierInArgs(command []string) bool {
	return nativeKVTiers(command).disk
}

// walkOffloadingConnectors calls visit with the extra config of every
// OffloadingConnector in a --kv-transfer-config value, a MultiConnector's
// children included.
func walkOffloadingConnectors(value any, visit func(extra map[string]any)) {
	config, ok := value.(map[string]any)
	if !ok {
		return
	}
	extra, _ := config["kv_connector_extra_config"].(map[string]any)
	switch config["kv_connector"] {
	case "OffloadingConnector":
		if extra == nil {
			extra = map[string]any{}
		}
		visit(extra)
	case "MultiConnector":
		children, _ := extra["connectors"].([]any)
		for _, child := range children {
			walkOffloadingConnectors(child, visit)
		}
	}
}

// normalizedFlags copies a command with every --flag spelled with hyphens.
func normalizedFlags(command []string) []string {
	args := make([]string, len(command))
	for i, arg := range command {
		args[i] = arg
		name, value, equal := cutArgument(arg)
		if len(name) > 2 && name[:2] == "--" {
			args[i] = normalizeFlagSpelling(name)
			if equal {
				args[i] += "=" + value
			}
		}
	}
	return args
}

func cutArgument(arg string) (name, value string, equal bool) {
	unquoted := unquoteArgument(arg)
	for i := 0; i < len(unquoted); i++ {
		if unquoted[i] == '=' {
			return unquoted[:i], unquoted[i+1:], true
		}
	}
	return unquoted, "", false
}

// hmaOn reports whether a command leaves vLLM's hybrid KV cache manager on
// by stating so: the last of the two polarities it states is the one vLLM
// takes. A command that states neither leaves the choice to the engine.
func hmaOn(command []string) bool {
	on := false
	for _, arg := range normalizedFlags(command) {
		switch arg {
		case vllmHMAOnFlag:
			on = true
		case vllmHMAOffFlag:
			on = false
		}
	}
	return on
}

// validateImageKVOffload holds the final command to what its image declares.
// ValidateTargetFeatures calls it, so evaluation, creation and every launch
// of a stored deployment reach it.
func validateImageKVOffload(command []string, tiers nativeKVRequest, p Params) error {
	image := p.ImageKV
	memory, disk := tiers.memory, tiers.disk
	if !memory && !disk {
		return nil
	}
	if memory && image.MemoryTier == enginenames.KVTierUnsupported {
		return imageTierUnsupported(image.Image, "memory", paramKVOffloadingSize)
	}
	if disk && image.DiskTier == enginenames.KVTierUnsupported {
		return imageTierUnsupported(image.Image, "disk", "kv_disk_offload")
	}
	if image.NeedsHMAOff && hmaOn(command) {
		key := paramKVOffloadingSize
		if !memory {
			key = "kv_disk_offload"
		}
		source := hmaOnSource(p)
		return messages.NewProductError(messages.ErrorKVOffloadNeedsHMAOff,
			fmt.Sprintf("%s runs KV offload only with the hybrid KV cache manager off, and the %s keeps it on (%s)", image.Image, source, vllmHMAOnFlag),
			map[string]any{"image": image.Image, "key": key, "source": source})
	}
	return nil
}

// hmaOnSource names what put --no-disable-hybrid-kv-cache-manager in the
// command: the user's arguments, the template's, the platform itself for a
// PD instance of a model with recurrent layers (vllmHybridKVCacheManager),
// or else a command the deployment or template states whole (a complete
// command override, a template entrypoint). The user's layer is read first:
// it is the one that wins.
func hmaOnSource(p Params) string {
	for _, layer := range []struct {
		args   []string
		source string
	}{{p.ExtraArgs, "user"}, {p.TemplateArgs, "template"}} {
		if slices.Contains(normalizedFlags(layer.args), vllmHMAOnFlag) {
			return layer.source
		}
	}
	if p.PD != nil && p.PD.RecurrentLayers {
		return "pd"
	}
	return "command"
}

func imageTierUnsupported(image, tier, key string) error {
	return messages.NewProductError(messages.ErrorKVOffloadTierUnsupportedByImage,
		fmt.Sprintf("the engine in %s has no KV %s tier", image, tier),
		map[string]any{"image": image, "tier": tier, "key": key})
}

// vllmImageHMAOff states --disable-hybrid-kv-cache-manager for an image that
// runs native KV offload only with the manager off, when the command has a
// native tier in effect. It is the builder's injection, so the flag shows in
// every preview of the command. A command that keeps the manager on is left
// as it is; validateImageKVOffload refuses it.
func vllmImageHMAOff(b *builder, p Params, templateArgs []string) {
	if !p.ImageKV.NeedsHMAOff || b.blocked[vllmHMAOnFlag] {
		return
	}
	command := append(append(append([]string{}, b.args()...), templateArgs...), p.ExtraArgs...)
	if !nativeKVOffloadInArgs(command) {
		return
	}
	b.injectFlag(vllmHMAOffFlag)
}
