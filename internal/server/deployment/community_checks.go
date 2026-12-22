package deployment

import (
	"context"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/chipmatch"
	ic "gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/parallelism"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// CatalogGPUs exposes the same reported identities as native templates.
// Callers check nodes.read. Never add watched, hypothetical or offline GPUs.
func (p CommunityInventory) CatalogGPUs(ctx context.Context) ([]chipmatch.GPU, error) {
	nodes, err := p.Store.FleetNodes()
	if err != nil {
		return nil, err
	}
	var out []chipmatch.GPU
	seen := map[chipmatch.GPU]bool{}
	for i := range nodes {
		n := &nodes[i]
		if n.State != store.NodeStateOnline || !n.Scheduling.TakesReplicas() {
			continue
		}
		for _, card := range n.GPUs {
			if card.Index < 0 || !card.CanTakeWork() {
				continue
			}
			gpu := chipmatch.ReportedGPU(card.Name, n.VendorOf(card), card.ArchID, card.ComputeCapability)
			if !seen[gpu] {
				seen[gpu] = true
				out = append(out, gpu)
			}
		}
	}
	return out, ctx.Err()
}

// CatalogCards applies native template matching to the marketplace inventory.
// With no eligible cards, compatibility is unknown for related plans.
func (p CommunityInventory) CatalogCards(ctx context.Context) (*OnlineCards, error) {
	gpus, err := p.CatalogGPUs(ctx)
	if err != nil || len(gpus) == 0 {
		return nil, err
	}
	return &OnlineCards{gpus: gpus}, nil
}

// The signed summary deliberately abbreviates revisions and omits subfolders.
// It can establish that a repository is missing, never that the exact artifact
// is ready. Only a verified local spec supplies the full source declarations.
func summarizedSources(raw string) []ic.WeightSource {
	var out []ic.WeightSource
	for _, part := range strings.Split(raw, " | ") {
		provider, name, ok := strings.Cut(part, ":")
		repo, _, _ := strings.Cut(name, "@")
		if !ok || provider == "" || repo == "" {
			return nil
		}
		out = append(out, ic.WeightSource{Provider: provider, RepoID: repo})
	}
	return out
}

// CheckResources does not take display metadata. Without an exact local
// artifact there is no signed placement contract, so leave memory and counts
// unknown unless even one compatible card is absent.
func (p CommunityInventory) CheckResources(ctx context.Context, matches func(chipmatch.GPU) bool, spec *ic.InferenceSpec, image, weights string) (dto.CommunityChecks, error) {
	var out dto.CommunityChecks
	nodes, err := p.Store.FleetNodes()
	if err != nil {
		return out, err
	}
	var images, files map[uint]bool
	if image != "" {
		images, err = p.imageNodes(image)
		if err != nil {
			return out, err
		}
	}
	sources := summarizedSources(weights)
	if weights != "" && spec != nil {
		sources = spec.Weights.Sources
	}
	if len(sources) > 0 {
		files, err = p.weightLocations(sources, spec != nil)
		if err != nil {
			return out, err
		}
	}
	return assessResources(ctx, nodes, matches, spec, image != "", len(sources) > 0, images, files)
}

func assessResources(ctx context.Context, nodes []store.Node, matches func(chipmatch.GPU) bool, spec *ic.InferenceSpec, checkImage, checkWeights bool, images, files map[uint]bool) (dto.CommunityChecks, error) {
	unknown := dto.CommunityFit{State: "unknown", Code: "REQUIREMENT_UNKNOWN"}
	ok := dto.CommunityFit{State: "match", Code: "RESOURCE_PRESENT"}
	missing := func(code string) dto.CommunityFit { return dto.CommunityFit{State: "mismatch", Code: code} }
	out := dto.CommunityChecks{CardCount: unknown, VRAM: unknown, Placement: unknown, Image: unknown, Weights: unknown, DeploymentPermission: unknown}
	want, perNode := 1, 0
	if spec != nil {
		if shape := spec.MultiNode.Effective(); shape != nil {
			want = shape.Nodes
			count, err := (parallelism.Spec{TP: shape.TP, PP: shape.PP, NNodes: want}).GPUsPerNode()
			if err != nil {
				return out, err
			}
			perNode = count
		}
	}
	var enough, fit, withImage, withWeights, ready int
	uncertainMemory := false
	for i := range nodes {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		node := &nodes[i]
		if node.State != store.NodeStateOnline || !node.Scheduling.TakesReplicas() {
			continue
		}
		groups := map[chipmatch.GPU]int{}
		largest := 0
		for _, card := range node.GPUs {
			if card.Index < 0 || !card.CanTakeWork() {
				continue
			}
			gpu := chipmatch.ReportedGPU(card.Name, node.VendorOf(card), card.ArchID, card.ComputeCapability)
			if !matches(gpu) {
				continue
			}
			if card.MemoryTotal <= 0 {
				uncertainMemory = true
			}
			groups[gpu]++
			largest = max(largest, groups[gpu])
		}
		if largest < max(1, perNode) {
			continue
		}
		enough++
		if spec != nil && !communityFits(ctx, node, matches, *spec, want, perNode) {
			continue
		}
		fit++
		hasImage, hasWeights := images[node.ID], files[0] || files[node.ID]
		if hasImage {
			withImage++
		}
		if hasWeights {
			withWeights++
		}
		if hasImage && hasWeights {
			ready++
		}
	}
	if enough < want {
		out.CardCount = missing("GPU_COUNT_INSUFFICIENT")
	} else if spec != nil {
		if perNode > 0 || fit >= want {
			out.CardCount = ok
		}
		if fit >= want && (spec.Placement != nil || spec.WeightBytes > 0 || spec.RuntimeWeightBytes > 0) {
			out.VRAM = ok
		}
		if fit < want && !uncertainMemory {
			out.Placement = missing(messages.ErrorCommunityHardware)
			// A resolver may reject a topology for reasons other than memory.
			if spec.Placement == nil && (spec.WeightBytes > 0 || spec.RuntimeWeightBytes > 0) {
				out.VRAM = missing("GPU_MEMORY_INSUFFICIENT")
			}
		}
	}
	if checkImage {
		if withImage >= want {
			out.Image = ok
		} else if len(images) == 0 || fit >= want {
			out.Image = missing(messages.ErrorCommunityImage)
		}
	}
	if checkWeights {
		if withWeights >= want && spec != nil {
			out.Weights = ok
		} else if len(files) == 0 || fit >= want && withWeights < want {
			out.Weights = missing(messages.ErrorCommunityWeights)
		}
	}
	if ready >= want && spec != nil {
		out.Placement = ok
	} else if withImage >= want && withWeights >= want && ready < want {
		out.Placement = missing(messages.ErrorCommunityPlacement)
	}
	return out, ctx.Err()
}
