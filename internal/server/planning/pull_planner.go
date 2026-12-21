package planning

import (
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/netplan"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// PullPlannerStore is the narrow store read surface PullPlanner needs.
type PullPlannerStore interface {
	PullSettingsReader
	NodeByID(id uint) (*store.Node, error)
	ImageCopies(canonical string, extra []string) []string
}

// NetworkResolver resolves node networks (satisfied by *network.Service).
type NetworkResolver interface {
	Resolve(nodes []store.Node) (netplan.Resolution, error)
}

// PullPlanner evaluates pull candidates and the control-plane proxy using
// narrow store and network resolver interfaces.
type PullPlanner struct {
	st      PullPlannerStore
	resolve NodeResolver
}

// NewPullPlanner constructs a PullPlanner over st and an optional networks resolver.
func NewPullPlanner(st PullPlannerStore, networks NetworkResolver) PullPlanner {
	var resolve NodeResolver
	if !isNilReader(networks) {
		resolve = networks.Resolve
	}
	return PullPlanner{st: st, resolve: resolve}
}

// PullCandidatesForNode plans pull candidates for nodeID and canonical,
// falling back to stored image copies when copies is empty.
func (p PullPlanner) PullCandidatesForNode(nodeID uint, canonical string, copies []string) ([]proto.ImagePullCandidate, error) {
	node, err := p.st.NodeByID(nodeID)
	if err != nil {
		return nil, err
	}
	if len(copies) == 0 {
		copies = p.st.ImageCopies(canonical, nil)
	}
	return PullCandidatesFor(p.st, p.resolve, node, canonical, copies)
}

// ControlPlaneNetwork returns the management node's outbound proxy configuration.
func (p PullPlanner) ControlPlaneNetwork() (proto.NetworkConfig, error) {
	return ControlPlaneNetwork(p.st)
}
