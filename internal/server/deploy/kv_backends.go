// kv_backends.go binds the KV offload backend catalog (package kvbackend,
// ADR 0069) to this package: which rows a deployment can select per engine,
// the dictionary row that selects one, the profile list the deploy form
// renders, and which renderer gives a row its engine configuration.

package deploy

import (
	"slices"
	"strings"

	"gpuworks.ai/gpuworks/internal/accelerator"
	enginenames "gpuworks.ai/gpuworks/internal/engines"
	"gpuworks.ai/gpuworks/internal/server/kvbackend"
	"gpuworks.ai/gpuworks/pkg/localization"
)

// paramKVOffloadBackend is the dictionary key that selects a backend.
const paramKVOffloadBackend = "kv_offload_backend"

// kvBackendSet is the catalog this package works from, and the vLLM halves of
// rows the shipped ones do not cover (only a test catalog has any).
type kvBackendSet struct {
	registry    kvbackend.Registry
	vllmOffload map[string]vllmOffloadBackend
}

// kvBackends is assigned once from the shipped catalog, like the parameter
// dictionary beside it; tests that need a backend the product does not ship
// swap it whole (withKVBackends), never a row.
var kvBackends = kvBackendSet{registry: kvbackend.Builtin()}

// vllmBackend answers the vLLM half of a row: its renderer and reader. The
// shipped ones are looked up at call time rather than held in kvBackends:
// they read the dictionary, which itself reads kvBackends.
func (s kvBackendSet) vllmBackend(id string) (vllmOffloadBackend, bool) {
	if backend, ok := s.vllmOffload[id]; ok {
		return backend, true
	}
	backend, ok := vllmOffloadBackends()[id]
	return backend, ok
}

// selectedKVBackend is the row q selects on engine: its stated id, or the
// engine's default row when it states none. ok is false for an id the engine
// does not have and for an engine with no rows (SGLang today).
func selectedKVBackend(engine string, q LaunchConfig) (kvbackend.Backend, bool) {
	if engine == "" {
		engine = DefaultEngine
	}
	return kvBackends.registry.Resolve(engine, q.KVOffloadBackend)
}

// selectableKVBackends are the rows a deployment selects by id; the
// dictionary publishes kv_offload_backend only for an engine that has one.
func selectableKVBackends(engine string) []kvbackend.Backend {
	return kvBackends.registry.Selectable(engine)
}

// kvBackendSelector resolves the dictionary's selector row for one engine:
// a closed enum of the engine's selectable rows, labelled with each row's
// product name. It has no flag: the engine adapter renders the selected row
// (ADR 0069), so it never joins a composite flag group, argv or ReverseArgs.
func kvBackendSelector(definition paramDefinition, engine string) (engineParam, bool) {
	rows := selectableKVBackends(engine)
	if len(rows) == 0 {
		return engineParam{}, false
	}
	spec := definition.ParamDefinition
	spec.Flag, spec.FlagOff = "", ""
	spec.Options = make([]ParamOption, 0, len(rows))
	for _, row := range rows {
		label := make(localization.Text, len(requiredParameterLocales))
		for _, language := range requiredParameterLocales {
			label[language] = row.Label
		}
		spec.Options = append(spec.Options, ParamOption{Value: row.ID, Label: label})
	}
	spec.Enum = optionValues(spec.Options)
	return engineParam{ParamDefinition: spec, Selector: true}, true
}

// KVBackendProfile is one selectable KV offload backend as the deploy form
// sees it: the form renders one card per entry and, when it is chosen, stops
// stating the native keys it replaces. Nothing about a backend is known to
// the form beyond this.
type KVBackendProfile struct {
	ID       string   `json:"id"`
	Label    string   `json:"label"`
	Replaces []string `json:"replaces"`
	PDRoles  []string `json:"pd_roles"`
}

// kvBackendRunsOn reports support independent of the launch image.
// A blank vendor is a target not known yet (evaluate with no node, automatic
// placement): like accelerator.Supports it is allowed, and the assigned
// target is checked after placement. Any other vendor is asked of the row,
// so one the platform does not recognise runs nothing with a vendor list.
func kvBackendRunsOn(row kvbackend.Backend, vendor string) bool {
	return strings.TrimSpace(vendor) == "" || row.Supports(vendor)
}

// A target's native memory tier can depend on the image only for a
// standalone launch on a vendor opted in by the default row.
func memoryDependsOnImage(row kvbackend.Backend, vendor string, pd bool) bool {
	return !pd && slices.Contains(row.ImageMemoryVendors, accelerator.NormalizeVendor(vendor))
}

// ProfilesDependOnImage lets the dictionary endpoint skip catalog access
// when none of the engine profiles can change with the image.
func ProfilesDependOnImage(vendor string, pd bool) bool {
	for _, engine := range EngineNames() {
		if row, ok := kvBackends.registry.Resolve(engine, ""); ok && memoryDependsOnImage(row, vendor, pd) {
			return true
		}
	}
	return false
}

// A declaration belongs to one engine and accelerator family. An explicit
// refusal must reach the image validator, which names the tier (ADR 0098).
func nativeMemoryTier(row kvbackend.Backend, vendor string, pd bool, image ImageKVOffload) enginenames.KVTierSupport {
	if !memoryDependsOnImage(row, vendor, pd) || image.Engine != row.Engine ||
		image.Vendor != accelerator.NormalizeVendor(vendor) || !image.MemoryTier.Valid() {
		return enginenames.KVTierUndeclared
	}
	return image.MemoryTier
}

// kvBackendProfiles lists the engine's selectable rows that run on vendor
// (kvBackendRunsOn); no target yet lists them all.
func kvBackendProfiles(engine, vendor string) []KVBackendProfile {
	var out []KVBackendProfile
	for _, row := range selectableKVBackends(engine) {
		if !kvBackendRunsOn(row, vendor) {
			continue
		}
		out = append(out, KVBackendProfile{ID: row.ID, Label: row.Label, Replaces: nonNil(row.Replaces), PDRoles: nonNil(row.PDRoles)})
	}
	return out
}

// kvParamsForTarget narrows a target's profile to the KV offload parameters
// a launch there may state, by the predicate the launch gate applies
// (Backend.Supports, validateKVBackendTarget; ADR 0069 decision 7):
//   - the default row governs the engine's own tiers. Drop the first
//     unavailable tier and all its dependants from param_specs,
//     quick_form_keys and param_dict (GWKS-546);
//   - the selector lists the backends kv_backends lists, and is not
//     published when there is none.
//
// A target not known yet (a blank vendor) and an engine with no backend rows
// keep the whole dictionary. The profile's slices and map are replaced, never
// written through: they are the engine's.
func kvParamsForTarget(p Profile, vendor string, image ImageKVOffload, pd bool) Profile {
	if strings.TrimSpace(vendor) == "" {
		return p
	}
	drop := map[string]struct{}{}
	if native, ok := kvBackends.registry.Resolve(p.Name, ""); ok && !kvBackendRunsOn(native, vendor) {
		root := paramKVOffloadingSize
		p.ImageDependent = memoryDependsOnImage(native, vendor, pd)
		if nativeMemoryTier(native, vendor, pd, image) == enginenames.KVTierSupported {
			root = "kv_disk_offload"
		}
		drop[root] = struct{}{}
		for grew := true; grew; {
			grew = false
			for _, spec := range p.ParamDefinitions {
				if _, dropped := drop[spec.Key]; dropped || spec.DependsOn == "" {
					continue
				}
				if _, on := drop[spec.DependsOn]; on {
					drop[spec.Key] = struct{}{}
					grew = true
				}
			}
		}
	}
	offered := make([]string, 0, len(p.KVBackends))
	for _, backend := range p.KVBackends {
		offered = append(offered, backend.ID)
	}
	specs := make([]ParamDefinition, 0, len(p.ParamDefinitions))
	for _, spec := range p.ParamDefinitions {
		if _, dropped := drop[spec.Key]; dropped {
			continue
		}
		if spec.Key == paramKVOffloadBackend {
			if len(offered) == 0 {
				drop[spec.Key] = struct{}{}
				continue
			}
			options := make([]ParamOption, 0, len(offered))
			for _, option := range spec.Options {
				if slices.Contains(offered, option.Value) {
					options = append(options, option)
				}
			}
			spec.Options, spec.Enum = options, optionValues(options)
		}
		specs = append(specs, spec)
	}
	p.ParamDefinitions = specs
	if len(drop) == 0 {
		return p
	}
	p.QuickFormKeys = slices.DeleteFunc(slices.Clone(p.QuickFormKeys), func(key string) bool {
		_, dropped := drop[key]
		return dropped
	})
	dict := make(map[string]string, len(p.ParamDict))
	for key, flag := range p.ParamDict {
		if _, dropped := drop[key]; !dropped {
			dict[key] = flag
		}
	}
	p.ParamDict = dict
	return p
}
