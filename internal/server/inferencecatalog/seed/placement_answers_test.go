package seed

import (
	"slices"
	"strconv"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/placement"
)

// Whatever a built-in resolver answers for some cards is among what
// placement.Answers reads from its source, and no value is unknown: the risks
// of a deployment are judged from that reading.
func TestAnswersCoverTheBuiltinResolvers(t *testing.T) {
	catalog, err := Catalog()
	if err != nil {
		t.Fatal(err)
	}
	covers := func(values placement.Values, given any) bool {
		switch v := given.(type) {
		case int64:
			given = min(v, 1)
		case string:
			if number, err := strconv.ParseFloat(v, 64); err == nil {
				given = int64(1)
				if number == 0 {
					given = int64(0)
				}
			}
		}
		return slices.Contains(values.Known, given)
	}
	read := map[string]bool{}
	accepted := 0
	for _, model := range catalog.Models {
		for _, spec := range model.Specs {
			if spec.Placement == nil || read[spec.Placement.Resolver] {
				continue
			}
			resolver := spec.Placement.Resolver
			read[resolver] = true
			answers, known := placement.Answers(resolver)
			if !known {
				t.Errorf("%s %s: the answers are not known", model.ModelID, spec.Name)
				continue
			}
			for _, answer := range answers {
				for name, values := range answer {
					if values.Open {
						t.Errorf("%s %s: %s is not known", model.ModelID, spec.Name, name)
					}
				}
			}
			for _, count := range []int{1, 2, 4, 8, 16} {
				for _, memory := range []float64{16, 24, 48, 96, 141, 288} {
					gpu := placement.GPU{Count: count, Vendor: spec.GPUs.Vendor, MinMemoryGiB: memory, Automatic: true, TensorParallel: count}
					for i := range count {
						gpu.Names, gpu.MemoriesGiB, gpu.Indexes = append(gpu.Names, "card"), append(gpu.MemoriesGiB, memory), append(gpu.Indexes, i)
					}
					result, err := placement.Resolve(t.Context(), resolver, gpu)
					if err != nil || result.Reason != "" {
						continue
					}
					accepted++
					if !slices.ContainsFunc(answers, func(answer map[string]placement.Values) bool {
						for name, given := range result.Variables {
							if !covers(answer[name], given) {
								return false
							}
						}
						return true
					}) {
						t.Errorf("%s %s: %v is not among the answers %v", model.ModelID, spec.Name, result.Variables, answers)
					}
				}
			}
		}
	}
	if accepted == 0 {
		t.Fatal("no resolver accepted any cards")
	}
}
