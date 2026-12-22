package deployment

import (
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/pdmode"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func previewPDLaunch(pd *planning.PDPlacement, mode pdmode.Mode, role string, unit planning.PDUnit, rank int, topology planning.DistTopology, leaderAddress string) planning.PDRankLaunch {
	ports := planning.PDRankPorts{SideChannel: planning.PreviewAPIPort + 1, LeaderAddress: leaderAddress, LeaderSideChannel: planning.PreviewAPIPort + 1}
	if mode.MasterPorts(role, pd.TP(role), unit.MultiNode()) > 0 {
		ports.Master = deploy.DefaultMasterPort
	}
	return pd.RankLaunch(mode, role, unit, rank, topology, ports)
}

// Two units of one role can use different cards on the same node. Their
// local rank numbers both start at zero, so preserve the unit as well.
func identifyPDUnit(out *planning.Output, index, count int) {
	if count > 1 {
		if w := out.ManualStartupWarning(); w != nil {
			w.Params["unit"] = index
		}
	}
}

// pinnedRankWarnings uses the validated rank list. It never searches the
// fleet or chooses GPUs on behalf of an unpinned rank. As for a single node,
// temporary holders do not change the estimate reported at creation.
func (c *createState) pinnedRankWarnings(overrides deploy.ContainerOverrides) ([]messages.Warning, error) {
	if c.pdReq == nil && !c.placement.OperatorPinned() {
		return nil, nil
	}
	build := c.s.poolLaunch(c.req, c.eng, c.model, c.selection, c.placement, c.quick, c.launch.UserResidual, c.served, c.modelMount, c.componentMounts, overrides)
	var warnings []messages.Warning
	check := func(node *store.Node, topology planning.DistTopology, pd *planning.PDRankLaunch, unit, units int) error {
		launch, _, err := build(node)
		if err != nil {
			return err
		}
		launch.Topology = topology
		launch.MasterAddr, launch.MasterPort = c.req.MasterAddr, c.req.MasterPort
		if pd != nil {
			pd.Apply(&launch)
		}
		plan, err := c.s.planLaunch(c.ctx, launch.UnloadedPreview())
		if err != nil {
			return err
		}
		identifyPDUnit(&plan.Output, unit, units)
		if w := plan.Output.ManualStartupWarning(); w != nil {
			warnings = append(warnings, *w)
		}
		return nil
	}
	if p := c.pdReq; p != nil {
		nodes := make(map[string]*store.Node, len(p.nodes))
		for _, node := range p.nodes {
			nodes[node.UUID] = node
		}
		for _, role := range p.mode.Roles {
			units := p.pd.Units(role)
			for index, unit := range units {
				ranks := unit.Ranks()
				leader := p.group.Ranks[nodes[unit.NodeUUID].ID].IP
				for rank, target := range ranks {
					if len(target.GPUIndexes) == 0 {
						continue
					}
					node := nodes[target.NodeUUID]
					compute := p.group.Ranks[node.ID]
					topology, err := planning.RankTopology(node, &compute, planning.GroupRank{Ranks: len(ranks), Rank: rank})
					if err != nil {
						return nil, err
					}
					launch := previewPDLaunch(p.pd, p.mode, role, unit, rank, topology, leader)
					if err := check(node, topology, &launch, index, len(units)); err != nil {
						return nil, err
					}
				}
			}
		}
		return warnings, nil
	}
	group, err := c.s.ComputeGroup(c.distNodes)
	if err != nil {
		return nil, err
	}
	peers := planning.GroupPeers(c.distNodes, group)
	for rank, target := range c.distNodes {
		node := c.node
		if rank > 0 {
			node, err = c.s.d.Store.NodeWithGPUs(target.UUID)
			if err != nil {
				return nil, err
			}
		}
		topology := planning.PreviewRankTopology(c.req.NNodes, rank, group.Ranks[node.ID])
		topology.Peers = peers
		if err := check(node, topology, nil, 0, 0); err != nil {
			return nil, err
		}
	}
	return warnings, nil
}
