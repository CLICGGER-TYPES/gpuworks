package deployment

import (
	"context"
	"errors"
	"fmt"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/netplan"
	"gpuworks.ai/gpuworks/internal/server/placement"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// PrepareDistributedDeployRequest checks a multi-node request's nodes - one
// per rank, distinct, online - and its parallelism and master port, and
// points the request's leader fields at its first node.
func (s *Service) PrepareDistributedDeployRequest(req *dto.DeployRequest, dp int) ([]*store.Node, error) {
	nodes, placement, err := s.distributedNodes(req, 0)
	if err != nil {
		return nil, err
	}
	if err := setNodeParallelism(req, nodes, placement, dp); err != nil {
		return nil, err
	}
	if _, err := s.prepareRankNetwork(req, nodes); err != nil {
		return nil, err
	}
	return nodes, nil
}

type distributedLaunch struct {
	engine    deploy.Engine
	launch    deploy.Materialized
	selection templateSelection
	model     *store.Model
	editing   uint
}

// prepareDistributedTemplateRequest also checks a fixed layout against the
// template's TP declaration. Fixed layouts can wait for cards.
func (s *Service) prepareDistributedTemplateRequest(ctx context.Context, req *dto.DeployRequest, dp int, draft distributedLaunch) ([]*store.Node, []map[string]any, error) {
	nodes, placement, err := s.distributedNodes(req, draft.editing)
	if err != nil {
		return nil, nil, err
	}
	overrides, err := RequestContainerOverrides(req.ContainerOverrides)
	if err != nil {
		return nil, nil, err
	}
	resolver := templatePlacementResolver(draft.selection.Placement)
	if placement.PD != nil || !deploy.UsesDistributedTemplateTP(draft.engine.Name(), deploy.CommandMode(overrides.CommandMode)) {
		resolver = ""
	}
	if resolver != "" {
		for i, node := range nodes {
			withGPUs, err := s.d.Store.NodeWithGPUs(node.UUID)
			if err != nil {
				return nil, nil, err
			}
			if len(placement.GPUIndexes) > 0 {
				if err := planning.CardsOnNode(placement, withGPUs); err != nil {
					return nil, nil, err
				}
			}
			nodes[i] = withGPUs
		}
	}
	if resolver != "" && placement.TP > 0 && len(placement.GPUIndexes) == 0 {
		// The degree is already fixed; run the resolver on the actual group
		// the scheduler chooses for it, including topology and memory fallback.
		parallel, err := nodeParallelism(nodes, placement, dp)
		if err != nil {
			return nil, nil, err
		}
		perNode, err := parallelGPUsPerNode(parallel)
		if err != nil {
			return nil, nil, err
		}
		for _, node := range nodes {
			if owned := len(node.OwnedGPUs()); owned < perNode {
				return nil, nil, messages.DistributedGPUCount(node.UUID, owned, perNode)
			}
		}
		setDistributedDegrees(req, parallel.TP, parallel.PP)
		group, err := s.prepareRankNetwork(req, nodes)
		if err != nil {
			return nil, nil, err
		}
		variables, err := s.fixedDistributedRankVariables(ctx, req, draft, overrides, nodes, group, parallel, perNode)
		return nodes, variables, err
	}
	variables, err := setTemplateParallelism(ctx, req, nodes, placement, dp, resolver)
	if err != nil {
		return nil, nil, err
	}
	if _, err := s.prepareRankNetwork(req, nodes); err != nil {
		return nil, nil, err
	}
	return nodes, variables, nil
}

func setTemplateParallelism(ctx context.Context, req *dto.DeployRequest, nodes []*store.Node, placement planning.Placement, dp int, resolver string) ([]map[string]any, error) {
	parallel, variables, err := planning.DistributedParallelism(ctx, placement, dp, nodes, resolver)
	if err != nil {
		return nil, distributedParallelismError(parallel, err)
	}
	if err := checkNodeParallelism(nodes, parallel); err != nil {
		return nil, err
	}
	setDistributedDegrees(req, parallel.TP, parallel.PP)
	return variables, nil
}

// setNodeParallelism writes the node-derived default of an unstated TP or PP.
func setNodeParallelism(req *dto.DeployRequest, nodes []*store.Node, placement planning.Placement, dp int) error {
	parallel, err := nodeParallelism(nodes, placement, dp)
	if err != nil {
		return err
	}
	setDistributedDegrees(req, parallel.TP, parallel.PP)
	return nil
}

// setDistributedDegrees writes back the parallelism that takes effect, so the
// stored deployment always states it.
func setDistributedDegrees(req *dto.DeployRequest, tp, pp int) {
	doc := req.Placement.Clone()
	if doc == nil {
		doc = &placement.Document{}
	}
	doc.TP, doc.PP = &tp, &pp
	req.Placement = doc
}

func nodeParallelism(nodes []*store.Node, placement planning.Placement, dp int) (planning.ParallelismSpec, error) {
	// Cards the placement pins are what each node gives (every rank runs on
	// its node's pins), so an unstated degree is derived from them, not from
	// every card the node has.
	gpuCounts := make([]int, len(nodes))
	for i, n := range nodes {
		gpuCounts[i] = n.GPUCount
		if pinned := len(placement.GPUIndexes); pinned > 0 {
			gpuCounts[i] = pinned
		}
	}
	// An unstated TP and PP default from the nodes; what takes effect is
	// written back, so the stored deployment always states its parallelism.
	// The caller has already materialized the launch. Do not re-read raw
	// template flags here: they may have been overridden or unset.
	parallel, err := placement.ParallelismOnDP(gpuCounts, dp)
	if err != nil {
		return planning.ParallelismSpec{}, distributedParallelismError(parallel, err)
	}
	return parallel, checkNodeParallelism(nodes, parallel)
}

func checkNodeParallelism(nodes []*store.Node, parallel planning.ParallelismSpec) error {
	perNode, err := parallelGPUsPerNode(parallel)
	if err != nil {
		return err
	}
	for _, n := range nodes {
		if n.GPUCount < perNode {
			return distributedNodeCapacityError(n, perNode)
		}
	}
	return nil
}

// distributedNodes checks a multi-node request's node count, placement,
// master port and nodes, in that order, and returns the nodes and the parsed
// placement.
//
// The nodes of one replica must share a GPU vendor, unless the request is
// an edit (editing names the stored deployment) that keeps the node list it
// has: what was stored before that rule is left alone.
func (s *Service) distributedNodes(req *dto.DeployRequest, editing uint) ([]*store.Node, planning.Placement, error) {
	if len(req.NodeUUIDs) != req.NNodes {
		return nil, planning.Placement{}, productError(messages.ErrorDistributedNodeCount, "node_uuids count must equal nnodes", map[string]any{"actual": len(req.NodeUUIDs), "required": req.NNodes})
	}
	placement, err := planning.ParsePlacement(req.Placement)
	if err != nil {
		return nil, placement, err
	}
	if req.MasterPort == 0 {
		req.MasterPort = deploy.DefaultMasterPort
	}
	if req.MasterPort < 1024 || req.MasterPort > 65535 {
		return nil, placement, productError(messages.ErrorMasterPortInvalid, "master_port must be between 1024 and 65535", map[string]any{"minimum": 1024, "maximum": 65535})
	}
	seen := map[string]bool{}
	nodes := make([]*store.Node, 0, len(req.NodeUUIDs))
	for _, uuid := range req.NodeUUIDs {
		if seen[uuid] {
			return nil, placement, productError(messages.ErrorDistributedDuplicateNode, "distributed node list contains duplicates", map[string]any{"node": uuid})
		}
		seen[uuid] = true
		n, err := s.d.Store.NodeByUUID(uuid)
		if err != nil {
			return nil, placement, fmt.Errorf("node %s: %w", uuid, err)
		}
		if n.State != store.NodeStateOnline {
			return nil, placement, productError(messages.ErrorDistributedNodeOffline, fmt.Sprintf("node %s is not online", uuid), map[string]any{"node": uuid})
		}
		nodes = append(nodes, n)
	}
	if !s.keepsStoredNodes(editing, req.NodeUUIDs) {
		if err := vendorMismatchError(nodes); err != nil {
			return nil, placement, err
		}
	}
	return nodes, placement, nil
}

// vendorMismatchError refuses a replica whose ranks span GPU vendors: they
// cannot form one collective group (ADR 0057, 2026-12-02 revision).
func vendorMismatchError(nodes []*store.Node) error {
	mismatch := planning.ReplicaVendorMismatch(nodes)
	if mismatch == nil {
		return nil
	}
	return productError(messages.ErrorDistributedVendorMismatch,
		fmt.Sprintf("node %s (rank %d) has %s GPUs, rank 0 has %s: one replica cannot span GPU vendors", mismatch.Node.DisplayName(), mismatch.Rank, mismatch.Got, mismatch.Want),
		map[string]any{"rank": mismatch.Rank, "node": mismatch.Node.DisplayName(), "vendor": mismatch.Got, "expected_vendor": mismatch.Want})
}

// keepsStoredNodes says the request names the stored deployment's nodes, in
// the same rank order; false for a create (editing is zero) or a deployment
// that cannot be read.
func (s *Service) keepsStoredNodes(editing uint, nodeUUIDs []string) bool {
	if editing == 0 {
		return false
	}
	dep, err := s.d.Store.GetDeployment(editing)
	if err != nil {
		return false
	}
	ids := dep.NodeIDList()
	if len(ids) != len(nodeUUIDs) {
		return false
	}
	for i, id := range ids {
		node, err := s.d.Store.NodeByID(id)
		if err != nil || node.UUID != nodeUUIDs[i] {
			return false
		}
	}
	return true
}

// distributedArchWarnings warns when a multi-node replica's ranks are of one
// vendor but not one GPU architecture. It is not refused (ADR 0057,
// 2026-12-02 revision): tensor parallelism across architectures hangs at
// initialization, pipeline parallelism may work.
func distributedArchWarnings(nodes []*store.Node) []messages.Warning {
	mismatch := planning.ReplicaArchMismatch(nodes)
	if mismatch == nil {
		return nil
	}
	return []messages.Warning{messages.NewWarning(messages.WarningDistributedArchMixed, map[string]any{
		"rank": mismatch.Rank, "node": mismatch.Node.DisplayName(), "arch": mismatch.Got, "expected_arch": mismatch.Want,
	})}
}

func (s *Service) prepareRankNetwork(req *dto.DeployRequest, nodes []*store.Node) (netplan.Group, error) {
	group, err := s.ComputeGroup(nodes)
	if err != nil {
		return group, err
	}
	if req.MasterAddr == "" {
		req.MasterAddr = group.Ranks[nodes[0].ID].IP
	} else {
		host, err := MasterHost(req.MasterAddr)
		if err != nil {
			return group, err
		}
		req.MasterAddr = host
	}
	// The ordered node list defines ranks; the deployment row itself represents
	// the group and always points at rank zero.
	req.NodeUUID = req.NodeUUIDs[0]
	req.NodeRank = 0
	req.DistRole = "leader"
	return group, nil
}

// parallelGPUsPerNode is how many GPUs each node runs for a deployment's
// parallelism, with the failures as the product errors the form shows on the
// TP and PP fields.
func parallelGPUsPerNode(parallel planning.ParallelismSpec) (int, error) {
	perNode, err := parallel.GPUsPerNode()
	return perNode, distributedParallelismError(parallel, err)
}

func distributedParallelismError(parallel planning.ParallelismSpec, err error) error {
	switch {
	case errors.Is(err, planning.ErrParallelismTPRequired):
		return productError(messages.ErrorDistributedTPRequired, "distributed deployments require placement.tp", nil)
	case errors.Is(err, planning.ErrParallelismIndivisible):
		return productError(messages.ErrorDistributedParallelIndivisible, err.Error(),
			map[string]any{"tp": parallel.TP, "pp": parallel.PP, "nodes": parallel.NNodes})
	}
	return err
}

func MasterHost(addr string) (string, error) {
	host, err := planning.PeerHost(addr)
	if err != nil {
		return "", fmt.Errorf("invalid master_addr: %w", err)
	}
	return host, nil
}

func distributedNodeCapacityError(n *store.Node, perNode int) error {
	return messages.DistributedGPUCount(n.UUID, n.GPUCount, perNode)
}
