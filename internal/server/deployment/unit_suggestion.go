package deployment

import (
	"context"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/netplan"
	"gpuworks.ai/gpuworks/internal/server/nodelabel"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/scheduler"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// unitSuggestGroups and unitSuggestTrials bound a suggestion: the best few
// groups, and a few trial plans per rank in each. A thousand-node cluster
// costs the same handful of plans as a small one.
const (
	unitSuggestGroups = 3
	unitSuggestTrials = 3
)

// UnitSuggestionReader reads a deployment and its node requirements in the
// caller's tenant; *store.TenantStore is one.
type UnitSuggestionReader interface {
	Deployment(id uint) (*store.Deployment, error)
	DeploymentRequirements(id uint) (nodelabel.Requirements, error)
}

// UnitSuggestionStore reads in bulk what nodes are chosen from, and the
// model; *store.Store is one. It does not check the tenant: a deployment
// reaches it only after the UnitSuggestionReader found it.
type UnitSuggestionStore interface {
	planning.UnitSuggestListReader
	GetModel(id uint) (*store.Model, error)
}

// UnitNetworks resolves the networks of nodes and picks the one a group of
// them shares; *network.Service is one.
type UnitNetworks interface {
	Resolve(nodes []store.Node) (netplan.Resolution, error)
	ComputeGroup(nodes []store.Node) (netplan.Group, error)
}

// RankTrials plans one rank of a replica on a node without launching it and
// answers why it cannot be placed there now, nil when it can; LaunchTrials
// is one.
type RankTrials interface {
	TrialRank(ctx context.Context, dep *store.Deployment, reqs nodelabel.Requirements, node *store.Node, model *store.Model, topology planning.DistTopology) (*scheduler.Reason, error)
}

// UnitSuggestionDeps is what a suggestion is read and tried through.
type UnitSuggestionDeps struct {
	Read     UnitSuggestionReader
	Store    UnitSuggestionStore
	Networks UnitNetworks
	Trials   RankTrials
	// Online reports whether a node's agent is connected; nil reads the
	// nodes' stored state.
	Online func(uuid string) bool
	// UCXNetlinkHang is the live fact that a node's kernel hangs UCX; nil
	// leaves no node out for it.
	UCXNetlinkHang planning.UCXNetlinkHangOf
}

// UnitSuggestions is the use case of proposing the nodes of one more replica
// of a multi-node deployment, for the operator to confirm. It writes
// nothing.
type UnitSuggestions struct{ d UnitSuggestionDeps }

// NewUnitSuggestions is the unit suggestion use case over d.
func NewUnitSuggestions(d UnitSuggestionDeps) *UnitSuggestions { return &UnitSuggestions{d: d} }

// UnitSuggestion is the suggestion for one deployment that was found.
type UnitSuggestion struct {
	s   *UnitSuggestions
	dep *store.Deployment
}

// Of finds the deployment, so a caller can answer that it does not exist
// before it reads the replicas listed so far. Any failure to read it is
// KindNotFound.
func (s *UnitSuggestions) Of(deploymentID uint) (*UnitSuggestion, error) {
	dep, err := s.d.Read.Deployment(deploymentID)
	if err != nil {
		return nil, notFound(err)
	}
	return &UnitSuggestion{s: s, dep: dep}, nil
}

// UnitProposal is a proposed replica, or why there is none.
type UnitProposal struct {
	// Network and Arch are what the nodes share: a compute network and a GPU
	// architecture (vendor/family).
	Network netplan.Network
	Arch    string
	// Ranks are the nodes, the leader first.
	Ranks []planning.PoolCandidate
	// Reason is why nothing is proposed, nil when Ranks is: unit_no_fit with
	// the first refusal of a trial plan, or unit_none with how many nodes
	// each check left out.
	Reason *dto.ScheduleReason
}

// Propose picks nodes that share a compute network and a GPU architecture,
// each with a rank's cards free, led from a node that leads no other
// replica, each rank trial-planned with the deployment's stored
// configuration. listed are the replicas listed so far: their leaders cannot
// lead this one, and the cards of a listed rank no instance of the
// deployment holds yet are claimed.
//
// It is KindInvalid for a deployment whose replicas are not listed as units
// (single-node or PD); its other errors are KindInternal.
func (u *UnitSuggestion) Propose(ctx context.Context, listed []dto.UnitInput) (*UnitProposal, error) {
	d, dep := u.s.d, u.dep
	perRank, err := unitRankGPUs(dep)
	if err != nil {
		return nil, err
	}
	facts, err := u.facts(listed, perRank)
	if err != nil {
		return nil, internal(err)
	}
	groups, counts := planning.SuggestUnitGroups(facts)
	model, err := d.Store.GetModel(dep.ModelID)
	if err != nil {
		return nil, internal(err)
	}
	var firstRefusal map[string]any
	for _, group := range groups[:min(len(groups), unitSuggestGroups)] {
		skip := map[string]bool{}
		for trial := 0; trial < unitSuggestTrials*dep.NNodes; trial++ {
			nodes, ok := planning.UnitFromGroup(group, dep.NNodes, facts.Leaders, skip)
			if !ok {
				break
			}
			refused, reason, err := u.trial(ctx, facts.Requirements, model, nodes)
			if err != nil {
				return nil, internal(err)
			}
			if refused == nil {
				return &UnitProposal{Network: group.Network, Arch: group.Arch, Ranks: candidatesOn(group, nodes)}, nil
			}
			if firstRefusal == nil {
				firstRefusal = map[string]any{"node": refused.DisplayName(), "first_reason": reason}
			}
			skip[refused.UUID] = true
		}
	}
	if firstRefusal != nil {
		return &UnitProposal{Reason: &dto.ScheduleReason{Code: "unit_no_fit", Params: firstRefusal}}, nil
	}
	return &UnitProposal{Reason: &dto.ScheduleReason{Code: "unit_none", Params: map[string]any{
		"ranks": dep.NNodes, "per_rank": perRank, "nodes": counts.Nodes, "unmet": counts.Unmet, "cordoned": counts.Cordoned,
		"offline": counts.Offline, "busy": counts.Busy, "no_network": counts.NoNetwork, "largest": counts.Largest,
	}}}, nil
}

// unitRankGPUs is how many GPUs each rank of the multi-node deployment dep
// takes. A deployment whose replicas are not listed as units is KindInvalid,
// a stored shape that cannot be read KindInternal.
func unitRankGPUs(dep *store.Deployment) (int, error) {
	pd, err := planning.PDOf(dep.Placement)
	if err != nil {
		return 0, internal(err)
	}
	if pd != nil || dep.NNodes <= 1 {
		return 0, invalid(productError(messages.ErrorReplicasBodyShape, "only a multi-node deployment's replicas are listed as units", map[string]any{"want": "replicas"}))
	}
	placement, err := planning.ParsePlacement(dep.Placement)
	if err != nil {
		return 0, internal(err)
	}
	spec, err := planning.DeploymentParallelism(dep, placement)
	if err != nil {
		return 0, internal(err)
	}
	perRank, err := spec.GPUsPerNode()
	if err != nil {
		return 0, internal(err)
	}
	return perRank, nil
}

// facts reads what the suggestion is decided from in bulk
// (planning.LoadUnitSuggestFacts).
func (u *UnitSuggestion) facts(listed []dto.UnitInput, perRank int) (planning.UnitSuggestFacts, error) {
	d := u.s.d
	reqs, err := d.Read.DeploymentRequirements(u.dep.ID)
	if err != nil {
		return planning.UnitSuggestFacts{}, err
	}
	var ranks []planning.ListedRank
	for _, unit := range listed {
		ranks = append(ranks, planning.ListedRank{NodeUUID: unit.NodeUUID, GPUs: perRank, Leader: true})
		for _, follower := range unit.Followers {
			ranks = append(ranks, planning.ListedRank{NodeUUID: follower.NodeUUID, GPUs: perRank})
		}
	}
	return planning.LoadUnitSuggestFacts(d.Store, d.Networks.Resolve, u.dep, reqs, ranks, d.Online, d.UCXNetlinkHang, u.dep.NNodes, perRank)
}

// trial plans every rank of a proposed replica as the controller would
// launch it: the group's shared network, the stored configuration, the
// template's hardware contract. It returns the first node that refuses and
// the scheduler's reason, or nil when every rank fits.
func (u *UnitSuggestion) trial(ctx context.Context, reqs nodelabel.Requirements, model *store.Model, nodes []*store.Node) (*store.Node, *dto.ScheduleReason, error) {
	rows := make([]store.Node, len(nodes))
	for i, node := range nodes {
		rows[i] = *node
	}
	group, err := u.s.d.Networks.ComputeGroup(rows)
	if err != nil {
		return nodes[0], &dto.ScheduleReason{Code: "placement_rejected", Params: map[string]any{"detail": err.Error()}}, nil //nolint:nilerr // Network rejection is returned as a ScheduleReason, not a failure of the use case.
	}
	for rank, node := range nodes {
		refusal, err := u.s.d.Trials.TrialRank(ctx, u.dep, reqs, node, model, planning.PreviewRankTopology(u.dep.NNodes, rank, group.Ranks[node.ID]))
		if err != nil {
			return nil, nil, err
		}
		if refusal != nil {
			return node, &dto.ScheduleReason{Code: refusal.Code, Params: refusal.Params}, nil
		}
	}
	return nil, nil, nil
}

// candidatesOn is the group's candidate for each of nodes, in their order.
func candidatesOn(group planning.UnitGroup, nodes []*store.Node) []planning.PoolCandidate {
	byNode := make(map[uint]planning.PoolCandidate, len(group.Nodes))
	for _, candidate := range group.Nodes {
		byNode[candidate.Node.ID] = candidate
	}
	out := make([]planning.PoolCandidate, len(nodes))
	for i, node := range nodes {
		out[i] = byNode[node.ID]
	}
	return out
}

// LaunchTrials plans launches as the controller does, over the store and the
// networks alone: it reaches no agent.
type LaunchTrials struct {
	Store    planning.LaunchPlanReader
	Networks planning.Networks
}

// TrialRank plans the launch of dep's rank with topology on node. The plan
// is a preview: no port is reserved and no card assigned.
func (l LaunchTrials) TrialRank(ctx context.Context, dep *store.Deployment, reqs nodelabel.Requirements, node *store.Node, model *store.Model, topology planning.DistTopology) (*scheduler.Reason, error) {
	launch, layer, _, err := planning.DeploymentLaunch(dep, reqs, node, model, nil)
	if err != nil {
		return nil, err
	}
	launch.Preview, launch.Topology = true, topology
	_, refusal, err := planning.PlanTemplateLaunch(ctx, l.Store, l.Networks, node, launch, layer)
	return refusal, err
}
