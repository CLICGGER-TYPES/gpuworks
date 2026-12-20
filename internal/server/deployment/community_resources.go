package deployment

import (
	"cmp"
	"context"
	"errors"
	"slices"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/chipmatch"
	ic "gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/parallelism"
	"gpuworks.ai/gpuworks/internal/server/placement"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// CommunityInventory checks only locally reported resources. A registered
// catalog row alone does not prove presence on a compatible node.
type CommunityInventory struct{ Store *store.Store }

func (p CommunityInventory) Blockers(ctx context.Context, model ic.InferenceModel, matches func(chipmatch.GPU) bool, canDeploy bool) ([]string, error) {
	sp := model.Specs[0]
	nodes, err := p.Store.FleetNodes()
	if err != nil {
		return nil, err
	}
	images, err := p.imageNodes(sp.Image)
	if err != nil {
		return nil, err
	}
	weights, err := p.weightNodes(sp.Weights.Sources)
	if err != nil {
		return nil, err
	}
	want, perNode := 1, 0
	if shape := sp.MultiNode.Effective(); shape != nil {
		want = shape.Nodes
		perNode, err = (parallelism.Spec{TP: shape.TP, PP: shape.PP, NNodes: want}).GPUsPerNode()
		if err != nil {
			return nil, err
		}
	}

	compatible, withImage, withWeights, ready := 0, 0, 0, 0
	for i := range nodes {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		n := &nodes[i]
		if n.State != store.NodeStateOnline || !n.Scheduling.TakesReplicas() || !communityFits(ctx, n, matches, sp, want, perNode) {
			continue
		}
		compatible++
		if images[n.ID] {
			withImage++
		}
		if weights[0] || weights[n.ID] {
			withWeights++
			if images[n.ID] {
				ready++
			}
		}
		if ready >= want {
			break
		}
	}
	out := []string{}
	if compatible < want {
		out = append(out, messages.ErrorCommunityHardware)
	}
	// When no compatible host exists, still tell the user which dependencies
	// are entirely absent from the cluster.
	if len(images) == 0 || compatible >= want && withImage < want {
		out = append(out, messages.ErrorCommunityImage)
	}
	if len(weights) == 0 || compatible >= want && withWeights < want {
		out = append(out, messages.ErrorCommunityWeights)
	}
	if ready < want && len(out) == 0 {
		out = append(out, messages.ErrorCommunityPlacement)
	}
	if !canDeploy {
		out = append(out, messages.ErrorCommunityDeploy)
	}
	return out, ctx.Err()
}

func (p CommunityInventory) imageNodes(ref string) (map[uint]bool, error) {
	image, err := p.Store.ResolveImageRef(ref)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !image.Enabled {
		return nil, nil
	}
	states, err := p.Store.ImageNodesForImage(image.ID)
	if err != nil {
		return nil, err
	}
	present := map[uint]bool{}
	for _, state := range states {
		if state.State == store.ImageStatePresent {
			present[state.NodeID] = true
		}
	}
	return present, nil
}

func (p CommunityInventory) weightNodes(sources []ic.WeightSource) (map[uint]bool, error) {
	return p.weightLocations(sources, true)
}

func (p CommunityInventory) weightLocations(sources []ic.WeightSource, exact bool) (map[uint]bool, error) {
	candidates, err := p.Store.ModelArtifactsBySourceIDs(WeightSourceRepoIDs(sources)...)
	if err != nil {
		return nil, err
	}
	var ids []uint
	for i := range candidates {
		// A signed summary lacks a subfolder. Include every candidate
		// for the repository so a partial mirror cannot imply absence.
		if !exact {
			ids = append(ids, candidates[i].ID)
			continue
		}
		for _, source := range sources {
			if TemplateWeightOffersModel(source, &candidates[i]) {
				ids = append(ids, candidates[i].ID)
				break
			}
		}
	}
	files, err := p.Store.ModelFilesForModels(ids, 0)
	if err != nil {
		return nil, err
	}
	present := map[uint]bool{}
	for _, f := range files {
		if f.State == proto.MFPresent {
			present[f.NodeID] = true
		}
	}
	return present, nil
}

// Keep card models and nodes separate. For each count try the largest
// usable cards first and honor the native placement contract, including
// its per-device memory floor. No engine, script, or image is started.
func communityFits(ctx context.Context, n *store.Node, matches func(chipmatch.GPU) bool, sp ic.InferenceSpec, nnodes, perNode int) bool {
	groups := map[chipmatch.GPU][]store.GPU{}
	for _, g := range n.GPUs {
		if g.Index < 0 || g.MemoryTotal <= 0 || !g.CanTakeWork() {
			continue
		}
		gpu := chipmatch.ReportedGPU(g.Name, n.VendorOf(g), g.ArchID, g.ComputeCapability)
		if matches(gpu) {
			groups[gpu] = append(groups[gpu], g)
		}
	}
	for gpu, cards := range groups {
		slices.SortStableFunc(cards, func(a, b store.GPU) int {
			return cmp.Compare(b.MemoryTotal, a.MemoryTotal)
		})
		input := placement.GPU{Automatic: true, NNodes: nnodes, Vendor: gpu.Vendor}
		for _, card := range cards[:min(len(cards), placement.MaxGPUs)] {
			if ctx.Err() != nil {
				return false
			}
			input.Count++
			input.Indexes = append(input.Indexes, card.Index)
			input.Names = append(input.Names, card.Name)
			input.MinMemoryGiB = float64(card.MemoryTotal) / (1 << 30)
			input.MemoriesGiB = append(input.MemoriesGiB, input.MinMemoryGiB)
			if perNode > 0 && input.Count != perNode {
				continue
			}
			bytes := sp.RuntimeWeightBytes
			if bytes <= 0 {
				bytes = sp.WeightBytes
			}
			if bytes > 0 && (bytes-1)/int64(input.Count*nnodes) >= card.MemoryTotal {
				continue
			}
			if sp.Placement == nil {
				return true
			}
			resolved, err := placement.Resolve(ctx, sp.Placement.Resolver, input)
			if err == nil && resolved.Reason == "" && resolved.GPUMemoryMiBPerDevice <= card.MemoryTotal>>20 {
				return true
			}
		}
	}
	return false
}
