package planning

import (
	"fmt"

	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/parallelism"
	"gpuworks.ai/gpuworks/internal/server/placement"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// previewPlacement is what one rank launches with: its GPUs, how many GPUs
// that is, and the deployment's parallelism. A schedule that resolved gives
// the GPUs; a preview without one keeps the GPUs the request pinned and the
// per-node count the stated parallelism implies, or, unstated, every pinned
// GPU (one when none is pinned). A replica pinned to more cards than its
// stated degree takes only that many of them, so a refused one previews with
// its own count rather than a mismatch that would hide the refusal; pinned
// to fewer, the pinned count stands and the mismatch is the error reported.
func previewPlacement(req LaunchRequest, out Output, spec parallelism.Spec) ([]int, int, parallelism.Spec) {
	if out.Result.OK && out.Result.Plan != nil {
		return out.Result.Plan.GPUIndexes, len(out.Result.Plan.GPUIndexes), spec.Assigned(out.Result.Plan.TP)
	}
	perNode, err := spec.GPUsPerNode()
	if err != nil {
		perNode = 0
	}
	if pinned := len(req.Placement.GPUIndexes); pinned > 0 && (perNode < 1 || pinned < perNode) {
		perNode = pinned
	}
	return req.Placement.GPUIndexes, max(perNode, 1), spec.Assigned(max(perNode, 1))
}

// launchGPU resolves the card a launch was assigned. The scheduler names GPUs
// by hardware index - the card's own identity, not its position in the node's
// report - so a card that has since disappeared is an error, never a wrong
// card. A preview with no assigned index takes the first card the node reports,
// which is the best fact an unresolved placement has.
func launchGPU(node *store.Node, indexes []int) (store.GPU, error) {
	if node == nil {
		return store.GPU{}, fmt.Errorf("launch requires a node")
	}
	if len(indexes) == 0 {
		owned := node.OwnedGPUs()
		if len(owned) == 0 {
			return store.GPU{}, nil
		}
		return owned[0], nil
	}
	gpu, ok := node.GPUByIndex(indexes[0])
	if !ok {
		return store.GPU{}, fmt.Errorf("node %s has no GPU with index %d", node.UUID, indexes[0])
	}
	return gpu, nil
}

// componentSum is what rank's launch holds of the non-primary components: the
// weights the whole group holds (a rank-scoped component's part counted once
// per rank, as the primary's is, ADR 0076), and the artifact rank reads of
// each, which disk admission counts at one rank's size.
func componentSum(components []deploy.ComponentBinding, rank int) (int64, []Artifact) {
	var weightBytes int64
	var artifacts []Artifact
	for _, component := range components {
		if component.Role == "primary" || component.WeightBytes <= 0 {
			continue
		}
		weightBytes += component.GroupWeightBytes()
		id, _ := component.RankModelID(rank)
		artifacts = append(artifacts, Artifact{ModelID: id, StorageBytes: component.WeightBytes})
	}
	return weightBytes, artifacts
}

func placementVariables(out Output, gpuCount, tp int, modelMount string) map[string]any {
	variables := placement.RuntimeVariables(out.Placement, gpuCount, tp, modelMount)
	// Launch supplies the inferred TP itself. Keep it distinct from a
	// resolver declaration, which can also constrain the engine's command.
	if _, declared := out.Placement.Variables[placement.VarTPSize]; !declared {
		delete(variables, placement.VarTPSize)
	}
	return variables
}

// componentModelMount is the template component's primary mount a launch's
// weights go to, or "" when the selection has no components and the default
// mount applies.
func componentModelMount(req LaunchRequest) string {
	if len(req.Selection.Components) == 0 {
		return ""
	}
	return req.ModelMount
}
