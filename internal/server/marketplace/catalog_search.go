package marketplace

import (
	"strings"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/server/chipmatch"
	"gpuworks.ai/gpuworks/internal/server/hardwarecatalog"
)

// Build once from the planning catalog. No cluster inventory is used for search.
var searchDevices, maxDeviceWords = indexSearchDevices()

func indexSearchDevices() (map[string]chipmatch.GPU, int) {
	devices := make(map[string]chipmatch.GPU)
	longest := 0
	for _, device := range hardwarecatalog.List() {
		names := []string{device.Name, device.DisplayName, accelerator.NormalizeGPUName(device.Name)}
		if model, ok := strings.CutPrefix(device.Name, "GeForce RTX "); ok {
			names = append(names, "RTX "+model, model)
		}
		for _, name := range append(names, device.Aliases...) {
			words := strings.Fields(strings.ToLower(name))
			key := strings.Join(words, " ")
			if _, found := devices[key]; !found {
				devices[key] = chipmatch.GPU{Name: device.Name, Vendor: device.Vendor, CC: device.CC, ArchID: device.ArchID}
				longest = max(longest, len(words))
			}
		}
	}
	return devices, longest
}

// A manual model query supplies no vendor by itself. Only probe a plan's
// vendor when the predicate actually constrains a fact the user supplied.
func (p Plan) matchesPlanningGPU(input string, gpu chipmatch.GPU, known bool) bool {
	if !known {
		gpu = chipmatch.GPU{Name: input}
		if !p.GPUs.ConstrainsSuppliedFacts(gpu) {
			return false
		}
		gpu.Vendor = p.GPUs.Vendor
	}
	return p.matches(gpu)
}

func catalogDevice(name string) (chipmatch.GPU, bool) {
	if gpu, ok := searchDevices[strings.Join(strings.Fields(strings.ToLower(name)), " ")]; ok {
		return gpu, true
	}
	device, known := hardwarecatalog.LookupByNameOrAlias(name)
	return chipmatch.GPU{Name: device.Name, Vendor: device.Vendor, CC: device.CC, ArchID: device.ArchID}, known
}

type catalogSearch struct {
	terms []string
	gpus  []chipmatch.GPU
}

func parseCatalogSearch(query string) catalogSearch {
	var search catalogSearch
	words := strings.Fields(strings.ToLower(query))
	// Prefer the full model (e.g. "RTX 5070 Ti") over shorter prefixes.
	for len(words) > 0 {
		n := min(maxDeviceWords, len(words))
		for ; n > 0; n-- {
			if gpu, ok := searchDevices[strings.Join(words[:n], " ")]; ok {
				search.gpus = append(search.gpus, gpu)
				break
			}
		}
		if n == 0 {
			search.terms = append(search.terms, words[0])
			n = 1
		}
		words = words[n:]
	}
	return search
}

func (s catalogSearch) matches(p Plan) bool {
	if len(s.terms) > 0 {
		text := strings.ToLower(strings.Join([]string{
			p.TitleZH, p.TitleEN, p.ModelKey, p.SpecName, p.PlanID, p.PublisherID,
			p.Engine, p.Quantization, p.GPUs.Vendor, p.GPUs.ArchID,
		}, " "))
		for _, term := range s.terms {
			if !strings.Contains(text, term) {
				return false
			}
		}
	}
	for _, gpu := range s.gpus {
		if !p.matches(gpu) {
			return false
		}
	}
	return true
}
