package deployment

import (
	"encoding/json"
	"fmt"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/chipmatch"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

type templateHardware struct {
	NodeID    uint
	GPU       chipmatch.GPU
	HBMBytes  int64
	CardCount int
}

// templateHardwareMismatch means the catalog was readable but offers no
// matching spec for this node. Automatic placement can try another leader.
type templateHardwareMismatch string

func (err templateHardwareMismatch) Error() string { return string(err) }

func nodeTemplateHardware(node *store.Node) templateHardware {
	if node == nil {
		return templateHardware{}
	}
	owned := node.OwnedGPUs()
	if len(owned) == 0 {
		return templateHardware{}
	}
	first := owned[0]
	hardware := templateHardware{NodeID: node.ID, GPU: chipmatch.ReportedGPU(first.Name, first.Vendor, first.ArchID, first.ComputeCapability), HBMBytes: first.MemoryTotal}
	for _, gpu := range owned {
		if !node.CardTakesWork(gpu) || !strings.EqualFold(gpu.Name, first.Name) {
			continue
		}
		hardware.CardCount++
		if hardware.HBMBytes == 0 || (gpu.MemoryTotal > 0 && gpu.MemoryTotal < hardware.HBMBytes) {
			hardware.HBMBytes = gpu.MemoryTotal
		}
	}
	return hardware
}

func DecodeSpecPredicate(spec store.InferenceSpecRow) (chipmatch.Predicate, error) {
	predicate, err := chipmatch.DecodePredicate(spec.GPUs)
	if err != nil {
		return predicate, fmt.Errorf("spec %s has invalid gpus predicate: %w", spec.Name, err)
	}
	return predicate, nil
}

func decodeUnsupported(model store.InferenceModel) ([]chipmatch.Unsupported, error) {
	result, err := chipmatch.DecodeUnsupported(model.Unsupported)
	if err != nil {
		return nil, internal(fmt.Errorf("model %s has invalid unsupported rules: %w", model.ModelID, err))
	}
	return result, nil
}

func selectInferenceSpec(model store.InferenceModel, requestedSource, requestedName string, gpu chipmatch.GPU, engine, scenario string) (*store.InferenceSpecRow, chipmatch.Selection, error) {
	return selectAuthorizedSpec(model, requestedSource, requestedName, gpu, engine, scenario, 0)
}

// A managed selection is scoped to the single verified row from the local copy.
func selectAuthorizedSpec(model store.InferenceModel, requestedSource, requestedName string, gpu chipmatch.GPU, engine, scenario string, verifiedID uint) (*store.InferenceSpecRow, chipmatch.Selection, error) {
	unsupported, err := decodeUnsupported(model)
	if err != nil {
		return nil, chipmatch.Selection{}, err
	}
	candidates, rows, namedOnly, err := matchingSpecCandidates(model, requestedSource, requestedName, engine, scenario, verifiedID)
	if err != nil {
		return nil, chipmatch.Selection{}, err
	}
	requestedName = strings.TrimSpace(requestedName)
	if requestedName != "" && len(candidates) > 1 {
		return nil, chipmatch.Selection{Ambiguous: true}, fmt.Errorf("inference spec %q exists in multiple catalog sources; request template_spec_source explicitly", requestedName)
	}
	// An explicitly named flat spec is a complete execution contract. Preview
	// may therefore resolve it without pretending that an online GPU exists;
	// actual deployment still evaluates the predicate against its target node.
	if requestedName != "" && gpu.Vendor == "" && gpu.Name == "" && gpu.CC == 0 {
		selected := &model.Specs[candidates[0]]
		return selected, chipmatch.Selection{Matched: true, SpecIndex: 0, Reason: "explicit spec name", MatchedBy: "spec-name"}, nil
	}
	selection := chipmatch.Select(gpu, rows, unsupported)
	if !selection.Matched {
		if len(namedOnly) > 0 && chipmatch.Select(gpu, namedOnly, unsupported).Matched {
			return nil, selection, productError(messages.ErrorTemplateSpecNameRequired,
				fmt.Sprintf("%s matches a spec that requires an explicit name; request template_spec_name explicitly", gpu.Name),
				map[string]any{"gpu": gpu.Name, "field": "template_spec_name"})
		}
		if selection.Reason == "" {
			selection.Reason = "no matching inference spec"
		}
		return nil, selection, templateHardwareMismatch(fmt.Sprintf("%s: %s", gpu.Name, selection.Reason))
	}
	if selection.Ambiguous && requestedName == "" {
		return nil, selection, fmt.Errorf("%s matches multiple equally specific inference specs; request template_spec_name explicitly", gpu.Name)
	}
	selected := &model.Specs[candidates[selection.SpecIndex]]
	return selected, selection, nil
}

// matchingSpecCandidates applies the request's catalog filters before any GPU is
// selected. It returns the selected indexes into model.Specs, the candidate
// predicates the evaluate preview can match nodes against, and any specs
// excluded from implicit selection because they require template_spec_name.
func matchingSpecCandidates(model store.InferenceModel, source, name, engine, scenario string, verifiedID uint) ([]int, []chipmatch.Spec, []chipmatch.Spec, error) {
	source = strings.ToLower(strings.TrimSpace(source))
	name, engine, scenario = strings.TrimSpace(name), strings.TrimSpace(engine), strings.TrimSpace(scenario)
	indexes := make([]int, 0, len(model.Specs))
	rows := make([]chipmatch.Spec, 0, len(model.Specs))
	var namedOnly []chipmatch.Spec
	for index := range model.Specs {
		spec := &model.Specs[index]
		if verifiedID != 0 && (spec.ID != verifiedID || name == "" || source == "") {
			continue
		}
		if spec.Source == store.CommunitySpecSource && verifiedID == 0 {
			continue
		}
		if (source != "" && spec.Source != source) || (name != "" && spec.Name != name) ||
			(engine != "" && !strings.EqualFold(spec.Engine, engine)) || (scenario != "" && !strings.EqualFold(spec.Scenario, scenario)) {
			continue
		}
		predicate, err := DecodeSpecPredicate(*spec)
		if err != nil {
			return nil, nil, nil, internal(err)
		}
		row := chipmatch.Spec{Name: spec.Name, GPUs: predicate, Quantization: spec.Quantization}
		if name == "" && requiresSpecName(spec.Placement) {
			namedOnly = append(namedOnly, row)
			continue
		}
		indexes = append(indexes, index)
		rows = append(rows, row)
	}
	if name != "" && len(rows) == 0 {
		return nil, nil, nil, invalid(productError(messages.ErrorInferenceSpecNotFound,
			fmt.Sprintf("inference spec %s/%q does not exist for the selected engine and scenario", source, name),
			map[string]any{"source": source, "name": name}))
	}
	if len(rows) == 0 && len(namedOnly) == 0 {
		return nil, nil, nil, invalid(productError(messages.ErrorInferenceSpecsNoMatch,
			"no inference specs match the selected source, engine and scenario",
			map[string]any{"source": source, "engine": engine, "scenario": scenario}))
	}
	return indexes, rows, namedOnly, nil
}

func requiresSpecName(raw string) bool {
	if raw == "" || raw == "null" {
		return false
	}
	var placement inferencecatalog.Placement
	return json.Unmarshal([]byte(raw), &placement) == nil && placement.RequiresSpecName()
}
