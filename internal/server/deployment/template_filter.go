package deployment

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/server/chipmatch"
	"gpuworks.ai/gpuworks/internal/server/hardwarecatalog"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// TemplateCatalog reads every inference template; *store.Store is one.
type TemplateCatalog interface {
	ListInferenceModels() ([]store.InferenceModel, error)
}

// TemplateFilter is what a list of inference templates is narrowed to, each
// part as the caller wrote it; an empty part narrows nothing.
type TemplateFilter struct {
	Query, Engine, Source string
	// GPU names a card, detected or not; Vendor, CC (its compute capability)
	// and ArchID say more about it. A template keeps the specs the card runs,
	// the most specific first.
	GPU, Vendor, CC, ArchID string
	Weight                  TemplateWeight
}

// TemplateWeight keeps the specs that load their weights from the root of
// one revision of a repository. Without a repository it keeps every spec;
// with one but no revision, none.
type TemplateWeight struct {
	Provider, Repo, Revision string
}

// FilterTemplates reads the templates filter keeps, each with only the specs
// it keeps. A filter that cannot be read, or a spec it cannot be matched
// against, is KindInvalid; a catalog that cannot be read is KindInternal and
// comes first.
func FilterTemplates(catalog TemplateCatalog, filter TemplateFilter) ([]store.InferenceModel, error) {
	models, err := catalog.ListInferenceModels()
	if err != nil {
		return nil, internal(err)
	}
	return filter.Apply(models)
}

// Apply filters an already scoped catalog, including related plans that
// share a model key. Its errors are KindInvalid.
func (filter TemplateFilter) Apply(models []store.InferenceModel) ([]store.InferenceModel, error) {
	kept, err := filter.keep(templatesWithWeight(models, filter.Weight))
	return kept, invalid(err)
}

func templatesWithWeight(models []store.InferenceModel, weight TemplateWeight) []store.InferenceModel {
	if weight.Repo == "" {
		return models
	}
	if weight.Revision == "" {
		return nil
	}
	var found []store.InferenceModel
	for _, model := range models {
		specs := model.Specs
		model.Specs = nil
		for _, spec := range specs {
			weights, _ := inferencecatalog.DecodeWeightSources(spec.WeightSources)
			for _, w := range weights {
				if w.Provider == weight.Provider && w.RepoID == weight.Repo && w.Revision == weight.Revision && w.Subfolder == "" {
					model.Specs = append(model.Specs, spec)
					break
				}
			}
		}
		if len(model.Specs) > 0 {
			found = append(found, model)
		}
	}
	return found
}

func (f TemplateFilter) keep(models []store.InferenceModel) ([]store.InferenceModel, error) {
	query := strings.ToLower(strings.TrimSpace(f.Query))
	engine := strings.ToLower(strings.TrimSpace(f.Engine))
	source := strings.ToLower(strings.TrimSpace(f.Source))
	gpuName := strings.TrimSpace(f.GPU)
	vendor := accelerator.VendorKey(f.Vendor)
	ccRaw := strings.TrimSpace(f.CC)
	archID := strings.TrimSpace(f.ArchID)
	cc := 0.0
	if archID != "" && gpuName == "" {
		return nil, fmt.Errorf("arch_id requires gpu")
	}
	if ccRaw != "" {
		var err error
		cc, err = strconv.ParseFloat(ccRaw, 64)
		if err != nil || math.IsNaN(cc) || math.IsInf(cc, 0) || cc <= 0 || gpuName == "" {
			return nil, fmt.Errorf("cc must be positive and requires gpu")
		}
	}
	normalizedGPUName := accelerator.NormalizeGPUName(gpuName)
	if vendor == "" && gpuName != "" {
		vendor = hardwarecatalog.SuggestVendorHint(gpuName)
	}
	var result []store.InferenceModel
	for _, model := range models {
		if query != "" && !strings.Contains(strings.ToLower(model.ModelID+" "+model.DisplayTitle), query) {
			continue
		}
		copy := model
		copy.Specs = nil
		for _, spec := range model.Specs {
			if engine != "" && spec.Engine != engine {
				continue
			}
			if source != "" && spec.Source != source {
				continue
			}
			copy.Specs = append(copy.Specs, spec)
		}
		if normalizedGPUName != "" {
			var err error
			copy.Specs, err = matchingTemplateSpecs(copy, chipmatch.GPU{Name: normalizedGPUName, Vendor: vendor, CC: cc, ArchID: archID})
			if err != nil {
				return nil, err
			}
		}
		if len(copy.Specs) > 0 {
			result = append(result, copy)
		}
	}
	return result, nil
}

// matchingTemplateSpecs uses the same unsupported veto and specificity order
// as deployment selection. Repeated selection retains every compatible recipe
// for browsing while placing the most specific recipe first.
func matchingTemplateSpecs(model store.InferenceModel, gpu chipmatch.GPU) ([]store.InferenceSpecRow, error) {
	unsupported, err := chipmatch.DecodeUnsupported(model.Unsupported)
	if err != nil {
		return nil, err
	}
	candidates := make([]chipmatch.Spec, 0, len(model.Specs))
	rows := make([]store.InferenceSpecRow, 0, len(model.Specs))
	vendors := []string{gpu.Vendor}
	if gpu.Vendor == "" {
		// The existing API permits a GPU name without a vendor. Keep that query
		// compatible by testing each declared vendor, never by guessing in the UI.
		seen := map[string]bool{}
		vendors = nil
		for _, row := range model.Specs {
			predicate, err := DecodeSpecPredicate(row)
			if err != nil {
				return nil, err
			}
			if !seen[predicate.Vendor] {
				vendors = append(vendors, predicate.Vendor)
				seen[predicate.Vendor] = true
			}
		}
	}
	result := []store.InferenceSpecRow{}
	for _, vendor := range vendors {
		candidates = candidates[:0]
		rows = rows[:0]
		for _, row := range model.Specs {
			predicate, err := DecodeSpecPredicate(row)
			if err != nil {
				return nil, err
			}
			if !strings.EqualFold(predicate.Vendor, vendor) {
				continue
			}
			if gpu.Vendor == "" && !predicate.ConstrainsSuppliedFacts(gpu) {
				continue
			}
			candidates = append(candidates, chipmatch.Spec{Name: row.Name, Quantization: row.Quantization, GPUs: predicate})
			rows = append(rows, row)
		}
		actual := gpu
		actual.Vendor = vendor
		for len(candidates) > 0 {
			selection := chipmatch.Select(actual, candidates, unsupported)
			if !selection.Matched {
				break
			}
			index := selection.SpecIndex
			result = append(result, rows[index])
			candidates = append(candidates[:index], candidates[index+1:]...)
			rows = append(rows[:index], rows[index+1:]...)
		}
	}
	return result, nil
}
