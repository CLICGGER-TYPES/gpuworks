package planning

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/placement"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// DistributedParallelism resolves a template's TP before committing the
// multi-node topology. When both degrees are unstated, preserve the common
// GPU budget and derive PP around the template TP instead of guessing TP
// and PP independently. An explicit PP keeps its existing meaning.
func DistributedParallelism(ctx context.Context, hint Placement, dp int, nodes []*store.Node, resolver string) (ParallelismSpec, []map[string]any, error) {
	pinned := len(hint.GPUIndexes)
	gpuCounts := make([]int, len(nodes))
	for i, node := range nodes {
		gpuCounts[i] = node.GPUCount
		if pinned > 0 {
			gpuCounts[i] = pinned
		}
	}
	fallback, fallbackErr := hint.ParallelismOnDP(gpuCounts, dp)
	if strings.TrimSpace(resolver) == "" || len(gpuCounts) == 0 {
		return fallback, nil, fallbackErr
	}
	pools := make([][]store.GPU, len(nodes))
	common := slices.Min(gpuCounts)
	var limitingNode string
	for i, node := range nodes {
		for _, card := range node.OwnedGPUs() {
			if len(hint.GPUIndexes) == 0 || slices.Contains(hint.GPUIndexes, card.Index) {
				pools[i] = append(pools[i], card)
			}
		}
		if pinned > len(pools[i]) {
			return fallback, nil, messages.DistributedGPUCount(node.UUID, len(pools[i]), pinned)
		}
		available := min(gpuCounts[i], len(pools[i]))
		if available <= common {
			common, limitingNode = available, node.UUID
		}
		// Prefer cards that can take work, and use the same stable index
		// order within each class. The inventory may include cards on
		// which the deployment must wait; it is not a live reservation.
		slices.SortFunc(pools[i], func(a, b store.GPU) int {
			if a.CanTakeWork() != b.CanTakeWork() {
				if a.CanTakeWork() {
					return -1
				}
				return 1
			}
			return cmp.Compare(a.Index, b.Index)
		})
	}
	if common == 0 {
		return fallback, nil, messages.DistributedGPUCount(limitingNode, 0, max(1, pinned))
	}
	if hint.TP > 0 {
		cards, err := fallback.GPUsPerNode()
		if err != nil {
			return fallback, nil, err
		}
		if cards > common {
			return fallback, nil, messages.DistributedGPUCount(limitingNode, common, cards)
		}
		tp, variables, err := distributedTemplateTP(ctx, resolver, nodes, pools, !hint.OperatorPinned(), cards, fallback)
		if err == nil && tp > 0 && hint.TP != tp {
			err = messages.TemplateTPMismatch(tp, hint.TP, "placement")
		}
		return fallback, variables, err
	}

	// Try the largest equal share first. A resolver may accept only a
	// subset of the available cards, or a supplied PP may imply a subset.
	var incompatible, rejected error
	minimum := max(1, pinned)
	for cards := common; cards >= minimum; cards-- {
		if err := ctx.Err(); err != nil {
			return fallback, nil, err
		}
		counts := make([]int, len(nodes))
		for i := range counts {
			counts[i] = cards
		}
		candidate, candErr := hint.ParallelismOnDP(counts, dp)
		if candErr != nil {
			candidate = ParallelismSpec{PP: hint.PP, DP: dp, NNodes: len(nodes)}.Normalized()
		}
		tp, variables, err := distributedTemplateTP(ctx, resolver, nodes, pools, !hint.OperatorPinned(), cards, candidate)
		var refusal *rankPlacementRejection
		if errors.As(err, &refusal) {
			if rejected == nil {
				rejected = err
			}
			continue
		}
		if err != nil {
			return fallback, nil, err
		}
		if tp == 0 {
			if width, err := fallback.GPUsPerNode(); fallbackErr == nil && err == nil && width == cards {
				return fallback, variables, nil
			}
			counts := make([]int, len(nodes))
			for i := range counts {
				counts[i] = cards
			}
			standard, err := hint.ParallelismOnDP(counts, dp)
			if err == nil {
				return standard, variables, nil
			}
			if incompatible == nil {
				incompatible = err
			}
			continue
		}
		solved := ParallelismSpec{TP: tp, PP: hint.PP, DP: dp, NNodes: len(nodes)}.Normalized()
		world := cards * solved.NNodes
		if hint.PP < 1 && world%solved.DP == 0 && world/solved.DP%tp == 0 {
			solved.PP = world / solved.DP / tp
		}
		if perNode, err := solved.GPUsPerNode(); err == nil && perNode == cards {
			return solved, variables, nil
		}
		if incompatible == nil {
			incompatible = messages.NewProductError(messages.ErrorDistributedTemplateLayout, fmt.Sprintf("template TP%d with PP%d and DP%d does not fit %d GPUs per node on %d nodes", tp, solved.PP, solved.DP, cards, len(nodes)), map[string]any{"tp": tp, "pp": solved.PP, "dp": solved.DP, "cards": cards, "nodes": len(nodes)})
		}
	}
	if incompatible != nil {
		return fallback, nil, incompatible
	}
	if rejected != nil {
		return fallback, nil, rejected
	}
	return fallback, nil, fallbackErr
}

type rankPlacementRejection struct{ *messages.ProductError }

func (e *rankPlacementRejection) Unwrap() error { return e.ProductError }

// DistributedTemplateOnAllCards checks a fixed layout whose width requires
// every owned card on this rank. No scheduler selection is needed for it.
func DistributedTemplateOnAllCards(ctx context.Context, resolver string, node *store.Node, cards []store.GPU, parallel ParallelismSpec) (map[string]any, error) {
	indexes := make([]int, len(cards))
	for i, card := range cards {
		indexes[i] = card.Index
	}
	tp, variables, err := distributedRankTemplate(ctx, resolver, node, indexes, true, parallel)
	if err == nil && tp > 0 && tp != parallel.TP {
		return nil, messages.TemplateTPMismatch(tp, parallel.TP, "placement")
	}
	return variables, err
}

// Use rank-local inventory to evaluate this topology before resource
// admission. Live scheduling can choose different cards, so launch assembly
// checks TP again using the resolver result for the actual allocation.
func distributedTemplateTP(ctx context.Context, resolver string, nodes []*store.Node, pools [][]store.GPU, automatic bool, cards int, parallel ParallelismSpec) (int, []map[string]any, error) {
	tp := 0
	variables := make([]map[string]any, len(nodes))
	for i, node := range nodes {
		indexes := make([]int, cards)
		for j, card := range pools[i][:cards] {
			indexes[j] = card.Index
		}
		rankTP, rankVariables, err := distributedRankTemplate(ctx, resolver, node, indexes, automatic, parallel)
		if err != nil {
			return 0, nil, err
		}
		variables[i] = rankVariables
		if rankTP == 0 {
			continue
		}
		if tp != 0 && tp != rankTP {
			return 0, nil, messages.TemplateTPMismatch(tp, rankTP, "resolver")
		}
		tp = rankTP
	}
	return tp, variables, nil
}

func distributedRankTemplate(ctx context.Context, resolver string, node *store.Node, indexes []int, automatic bool, parallel ParallelismSpec) (int, map[string]any, error) {
	slices.Sort(indexes)
	result, err := placement.Resolve(ctx, resolver, placementGPU(node, indexes, automatic, parallel))
	if err != nil {
		if ctx.Err() != nil {
			return 0, nil, ctx.Err()
		}
		return 0, nil, messages.TemplateResolverFailure(node.UUID, err)
	}
	if result.Reason != "" {
		return 0, nil, &rankPlacementRejection{messages.TemplateRankRejected(node.UUID, result.Reason)}
	}
	tp, err := placement.DistributedTensorParallel(result.Variables, len(indexes))
	if err != nil {
		return 0, nil, messages.TemplateResolverFailure(node.UUID, err)
	}
	if result.Variables == nil {
		result.Variables = make(map[string]any)
	}
	result.Variables[placement.VarGPUCount] = int64(len(indexes))
	return tp, result.Variables, nil
}
