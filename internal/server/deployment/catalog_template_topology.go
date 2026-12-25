package deployment

import (
	"slices"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/parallelism"
	"gpuworks.ai/gpuworks/internal/server/pdmode"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/templateexport"
)

// templateRank retains the allocation for replay only. The catalog receives the
// dimensions of the unit, while a new deployment chooses its nodes and ports.
type templateRank struct {
	instance store.Instance
	leader   store.Instance
	unit     planning.Unit
}

// Keep the original reason for clients that distinguish PD and multi-node
// exports. A separate issue distinguishes a partial deployment from a server
// that does not support exporting the topology at all.
func incompleteTemplateTopology(pd *planning.PDPlacement) error {
	reason := templateexport.ReasonDistributed
	if pd != nil {
		reason = templateexport.ReasonPD
	}
	return templateexport.Unavailable(reason, map[string]any{"topology_issue": templateexport.ReasonTopologyIncomplete})
}

func templateRanks(st *store.Store, dep *store.Deployment, pd *planning.PDPlacement) ([]templateRank, error) {
	instances, err := st.InstancesForDeployment(dep.ID)
	if err != nil {
		return nil, err
	}
	if pd == nil && dep.NNodes <= 1 {
		for _, inst := range instances {
			if inst.State == proto.InstRunning {
				return []templateRank{{instance: inst}}, nil
			}
		}
		return nil, templateexport.Unavailable(templateexport.ReasonNotRunning, nil)
	}
	if pd != nil {
		if _, err := planning.ValidatePD(pd, dep.Engine); err != nil {
			return nil, incompleteTemplateTopology(pd)
		}
	}
	ids := map[uint]string{}
	for _, id := range dep.NodeIDList() {
		node, err := st.NodeByID(id)
		if err != nil {
			return nil, incompleteTemplateTopology(pd)
		}
		ids[id] = node.UUID
	}
	units := planning.UnitsOfDeployment(dep, pd, ids)
	if len(units) == 0 || (pd == nil && len(units) != max(dep.Replicas, 1)) {
		return nil, incompleteTemplateTopology(pd)
	}
	slots := planning.MatchUnits(units, instances, ids, dep.PlacementStrategy).Slots
	var ranks []templateRank
	for _, slot := range slots {
		n := len(slot.Unit.Ranks)
		if slot.Inst == nil || n < 1 || (pd == nil && n != dep.NNodes) || len(slot.Followers) != n-1 {
			return nil, incompleteTemplateTopology(pd)
		}
		members := append([]*store.Instance{slot.Inst}, slot.Followers...)
		for i, inst := range members {
			if inst == nil || inst.State != proto.InstRunning || inst.NodeRank != i || max(inst.NNodes, 1) != n || inst.Role != slot.Role() || inst.Headless != (i > 0) {
				return nil, incompleteTemplateTopology(pd)
			}
			ranks = append(ranks, templateRank{instance: *inst, leader: *slot.Inst, unit: slot.Unit})
		}
	}
	// The decoding leader owns the client-facing contract of a PD deployment.
	if pd != nil {
		decode := slices.IndexFunc(ranks, func(rank templateRank) bool {
			return rank.instance.Role == pdmode.RoleDecode && !rank.instance.Headless
		})
		if decode < 0 {
			return nil, incompleteTemplateTopology(pd)
		}
		ranks[0], ranks[decode] = ranks[decode], ranks[0]
	}
	return ranks, nil
}

func templateLayout(dep *store.Deployment, placement planning.Placement, ranks []templateRank, in *templateexport.Input) error {
	if pd := placement.PD; pd != nil {
		return applyTemplatePDLayout(pd, in)
	}
	if dep.NNodes <= 1 {
		return nil
	}
	p, err := planning.DeploymentParallelism(dep, placement)
	if err != nil {
		return err
	}
	// Older placements omit TP or PP. Only recover the missing degrees
	// from the executable that actually ran on the leader.
	if p.TP == 0 || placement.PP == 0 {
		desired, err := ranks[0].instance.DesiredState()
		if err != nil {
			return err
		}
		actual, err := deploy.LaunchParallelism(dep.Engine, desired.ResolvedLaunch)
		if err != nil && p.TP == 0 {
			return templateexport.Unavailable(templateexport.ReasonLaunchMissing, nil)
		}
		if p.TP == 0 {
			p.TP = actual.TP
		}
		if err == nil && placement.PP == 0 {
			p.PP = actual.PP
		}
	}
	in.MultiNode = &parallelism.MultiNodeShape{
		Nodes: dep.NNodes, Replicas: max(dep.Replicas, 1), TP: p.TP, PP: p.Normalized().PP,
	}
	return nil
}

func applyTemplatePDLayout(pd *planning.PDPlacement, in *templateexport.Input) error {
	in.PDMode = pd.Mode
	in.PDPolicy = &pdmode.Policies{Fallback: pd.EffectiveFallback(), KVLoadFailure: pd.EffectiveKVLoadFailure()}
	in.PDRoles = inferencecatalog.PDRoleShapes{}
	for role, r := range pd.Roles {
		nodes := len(r.Units[0].Ranks())
		for _, unit := range r.Units[1:] {
			if len(unit.Ranks()) != nodes {
				return templateexport.Unavailable(templateexport.ReasonRoleShape, nil)
			}
		}
		in.PDRoles[role] = inferencecatalog.PDRoleShape{
			TP: pd.TP(role), PP: pd.PP(role), Nodes: nodes, Units: len(r.Units),
		}
	}
	return nil
}

func (rank templateRank) apply(request *planning.LaunchRequest, desired *proto.InstanceDesiredState) error {
	inst := rank.instance
	if len(rank.unit.Ranks) == 0 {
		request.Topology.NNodes = 1
		return nil
	}
	record := planning.ReadScheduleRecord(inst.ScheduleExpl)
	top, err := rank.replayTopology(request.Node, desired, record.Network)
	if err != nil {
		return err
	}
	leader := planning.ReadScheduleRecord(rank.leader.ScheduleExpl)
	request.Topology = top
	pd := request.Placement.PD
	if pd == nil {
		if desired.Peers != nil {
			request.MasterAddr = desired.Peers.MasterAddr
		} else if request.MasterAddr == "" && leader.Network != nil && leader.Network.Compute != nil {
			request.MasterAddr = leader.Network.Compute.IP
		}
		return nil
	}
	if record.PD == nil || leader.PD == nil || record.PD.Role != inst.Role {
		return incompleteTemplateTopology(pd)
	}
	top.NodeAddress = record.PD.Address
	mode, _ := pdmode.Lookup(pd.Mode)
	unit := pd.Units(inst.Role)[rank.unit.Index]
	ports := planning.PDRankPorts{
		API: desired.APIPort, Metrics: desired.MetricsPort, SideChannel: record.PD.Port,
		Master: leader.PD.MasterPort, LeaderAddress: leader.PD.Address, LeaderSideChannel: leader.PD.Port,
	}
	pd.RankLaunch(mode, inst.Role, unit, inst.NodeRank, top, ports).Apply(request)
	return nil
}

// Validate the stored generation before replaying its network. Older records
// carry the interface names only in the per-rank peers file.
func (rank templateRank) replayTopology(node *store.Node, desired *proto.InstanceDesiredState, network *planning.ScheduleNetwork) (planning.DistTopology, error) {
	inst := rank.instance
	if desired.NodeRank != inst.NodeRank || max(desired.NNodes, 1) != max(inst.NNodes, 1) ||
		desired.DistGroup != inst.DistGroup || desired.DistAttempt != inst.DistAttempt ||
		desired.Headless != inst.Headless || desired.DistRole != inst.DistRole {
		return planning.DistTopology{}, templateexport.Unavailable(templateexport.ReasonLaunchChanged, nil)
	}
	top := planning.DistTopology{
		NNodes: max(inst.NNodes, 1), NodeRank: inst.NodeRank, Headless: inst.Headless,
		Role: inst.DistRole, Group: inst.DistGroup, Attempt: inst.DistAttempt, NodeAddress: planning.RoutableHost(node),
	}
	if network != nil && network.Compute != nil {
		n := network.Compute
		top.NodeAddress, top.NetworkName = n.IP, n.Name
		top.Network = deploy.ComputeNetwork{Type: n.Type, Interface: n.Interface, LinkLayer: n.LinkLayer, HCAs: n.HCAs}
	}
	peers := desired.Peers
	if peers == nil {
		return top, nil
	}
	if peers.NNodes != top.NNodes || peers.NodeRank != top.NodeRank ||
		len(peers.Ranks) != top.NNodes || peers.Ranks[inst.NodeRank].NodeUUID != node.UUID {
		return planning.DistTopology{}, templateexport.Unavailable(templateexport.ReasonLaunchChanged, nil)
	}
	top.Peers = slices.Clone(peers.Ranks)
	if len(top.Network.HCAs) == 0 {
		for _, rail := range peers.Ranks[inst.NodeRank].HCAs {
			top.Network.HCAs = append(top.Network.HCAs, rail.Name)
		}
	}
	return top, nil
}
