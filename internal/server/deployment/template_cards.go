package deployment

import (
	"fmt"
	"sort"
	"strings"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/chipmatch"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/hardwarecatalog"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// DetectedCards reads each distinct card any node ever reported, whether or
// not the node is connected; *store.Store is one.
type DetectedCards interface {
	ListDistinctDetectedGPUs() ([]store.DetectedGPU, error)
}

// DetectedTemplateSupport is what the detected cards make of model: the
// engine to offer first and the model's unsupported rules that hit one of
// them. Its errors are KindInternal.
func DetectedTemplateSupport(cards DetectedCards, model store.InferenceModel) (dto.InferenceDetectedSupport, error) {
	detected, err := cards.ListDistinctDetectedGPUs()
	if err != nil {
		return dto.InferenceDetectedSupport{}, internal(err)
	}
	gpus := make([]chipmatch.GPU, 0, len(detected))
	for _, gpu := range detected {
		gpus = append(gpus, chipmatch.ReportedGPU(gpu.Name, gpu.Vendor, gpu.ArchID, gpu.CC))
	}
	support, err := templateSupport(model, gpus)
	return support, internal(err)
}

func templateSupport(model store.InferenceModel, gpus []chipmatch.GPU) (dto.InferenceDetectedSupport, error) {
	result := dto.InferenceDetectedSupport{Warnings: []dto.InferenceDetectedWarning{}}
	rules, err := chipmatch.DecodeUnsupported(model.Unsupported)
	if err != nil {
		return result, err
	}
	selectedEngines := map[string]bool{}
	matching := make([][]store.InferenceSpecRow, len(gpus))
	for i, gpu := range gpus {
		rows, err := matchingTemplateSpecs(model, gpu)
		if err != nil {
			return result, err
		}
		matching[i] = rows
		if len(rows) > 0 {
			selectedEngines[rows[0].Engine] = true
		}
	}
	for _, rule := range rules {
		warning := dto.InferenceDetectedWarning{Reason: rule.Reason, Quantization: rule.Quantization}
		found := false
		for i, gpu := range gpus {
			if !chipmatch.Evaluate(gpu, rule.GPUs).Matched {
				continue
			}
			found = true
			for _, row := range matching[i] {
				if rule.Quantization != "" && !strings.EqualFold(rule.Quantization, row.Quantization) {
					warning.AlternativeAvailable = true
				}
			}
		}
		if found {
			result.Warnings = append(result.Warnings, warning)
		}
	}
	// With no detected compatible recipe, keep offline browsing usable. This
	// preference selects a tab; eligibility remains the evaluate API's decision.
	if len(selectedEngines) == 0 {
		for _, row := range model.Specs {
			selectedEngines[row.Engine] = true
		}
	}
	engines := make([]string, 0, len(selectedEngines))
	for engine := range selectedEngines {
		engines = append(engines, engine)
	}
	sort.Slice(engines, func(i, j int) bool {
		if (engines[i] == deploy.EngineVLLM) != (engines[j] == deploy.EngineVLLM) {
			return engines[i] == deploy.EngineVLLM
		}
		return engines[i] < engines[j]
	})
	if len(engines) > 0 {
		result.PreferredEngine = engines[0]
	}
	return result, nil
}

// OnlineCardReader reads the cards of one node or of the online pool;
// *store.Store is one.
type OnlineCardReader interface {
	NodeWithGPUs(uuid string) (*store.Node, error)
	FleetNodes() ([]store.Node, error)
	ListDistinctOnlineDetectedGPUs() ([]store.DetectedGPU, error)
}

// CardScope is which detected cards templates are judged against, as the
// caller wrote it: Compatibility is "detected", or empty to judge against
// none; Vendor is the vendor of the cards that count; NodeUUID is the one
// node to deploy on, empty for the online pool of automatic placement.
type CardScope struct {
	Compatibility, Vendor, NodeUUID string
}

// OnlineCards are the cards in a CardScope whose node is online.
type OnlineCards struct{ gpus []chipmatch.GPU }

// OnlineCardsIn scopes recommendation eligibility to the explicit node, or
// the online target-vendor pool for automatic placement. Specific GPU
// indexes, memory and other deployment constraints remain evaluate's decision.
// online says whether a node's agent is connected; when nil the state the
// store recorded decides.
//
// It is nil when scope asks for no compatibility, KindInvalid for a scope
// that names no known vendor, KindNotFound for a node that does not exist
// and KindInternal when the cards cannot be read.
func OnlineCardsIn(scope CardScope, read OnlineCardReader, online func(uuid string) bool) (*OnlineCards, error) {
	mode := strings.TrimSpace(scope.Compatibility)
	if mode == "" {
		return nil, nil
	}
	vendor := accelerator.NormalizeVendor(scope.Vendor)
	if mode != "detected" || vendor == "" {
		return nil, invalid(fmt.Errorf("compatibility=detected requires a known vendor"))
	}
	cards := &OnlineCards{gpus: []chipmatch.GPU{}}
	appendGPU := func(name, rawVendor, arch, cc string) {
		gpu := chipmatch.ReportedGPU(name, rawVendor, arch, cc)
		if gpu.Vendor == vendor {
			cards.gpus = append(cards.gpus, gpu)
		}
	}
	if uuid := strings.TrimSpace(scope.NodeUUID); uuid != "" {
		node, err := read.NodeWithGPUs(uuid)
		if err != nil {
			if err == store.ErrNotFound {
				return nil, notFound(err)
			}
			return nil, internal(err)
		}
		state := node.State
		if online != nil {
			state = node.ConnectionStateForSession(online(node.UUID))
		}
		if state == store.NodeStateOnline {
			for _, gpu := range node.GPUs {
				appendGPU(gpu.Name, gpu.Vendor, gpu.ArchID, gpu.ComputeCapability)
			}
		}
		return cards, nil
	}
	if online != nil {
		nodes, err := read.FleetNodes()
		if err != nil {
			return nil, internal(err)
		}
		seen := map[store.DetectedGPU]bool{}
		for _, node := range nodes {
			if !online(node.UUID) {
				continue
			}
			for _, gpu := range node.GPUs {
				key := store.DetectedGPU{Vendor: strings.ToLower(strings.TrimSpace(gpu.Vendor)), Name: strings.TrimSpace(gpu.Name), CC: strings.TrimSpace(gpu.ComputeCapability), ArchID: strings.TrimSpace(gpu.ArchID)}
				if key.Name == "" || seen[key] {
					continue
				}
				seen[key] = true
				appendGPU(key.Name, key.Vendor, key.ArchID, key.CC)
			}
		}
		return cards, nil
	}
	rows, err := read.ListDistinctOnlineDetectedGPUs()
	if err != nil {
		return nil, internal(err)
	}
	for _, gpu := range rows {
		appendGPU(gpu.Name, gpu.Vendor, gpu.ArchID, gpu.CC)
	}
	return cards, nil
}

// Chips describes the cards, one entry for each.
func (c *OnlineCards) Chips() []dto.DetectedTemplateChip {
	chips := make([]dto.DetectedTemplateChip, 0, len(c.gpus))
	for _, gpu := range c.gpus {
		chips = append(chips, detectedTemplateChip(gpu.Vendor, gpu.Name, hardwarecatalog.FormatCC(gpu.CC), gpu.ArchID))
	}
	return chips
}

// RunnableSpecs are the specs of one template that a set of cards runs, by
// source and name.
type RunnableSpecs map[string]bool

func runnableSpecKey(spec store.InferenceSpecRow) string { return spec.Source + "\x00" + spec.Name }

// Has reports whether one of the cards runs spec.
func (r RunnableSpecs) Has(spec store.InferenceSpecRow) bool { return r[runnableSpecKey(spec)] }

// Runs is which specs of model at least one of the cards runs. Its errors
// are KindInternal.
func (c *OnlineCards) Runs(model store.InferenceModel) (RunnableSpecs, error) {
	result := RunnableSpecs{}
	unsupported, err := chipmatch.DecodeUnsupported(model.Unsupported)
	if err != nil {
		return nil, internal(err)
	}
	for _, row := range model.Specs {
		predicate, err := DecodeSpecPredicate(row)
		if err != nil {
			return nil, internal(err)
		}
		spec := chipmatch.Spec{Name: row.Name, Quantization: row.Quantization, GPUs: predicate}
		for _, gpu := range c.gpus {
			if chipmatch.ValidateSpec(gpu, spec, unsupported) == nil {
				result[runnableSpecKey(row)] = true
				break
			}
		}
	}
	return result, nil
}
