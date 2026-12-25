package slurmcluster

import (
	"time"

	"gpuworks.ai/gpuworks/internal/server/provider"
	"gpuworks.ai/gpuworks/internal/server/slurmcluster/slurmmodel"
)

// Cluster is a type alias for slurmmodel.Cluster so callers of slurmcluster
// do not need to import the leaf projection package directly.
type Cluster = slurmmodel.Cluster

// MissingNodesLimit bounds the missing nodes a view lists; the count is of
// all of them.
const MissingNodesLimit = 100

// The reasons a listed node has no agent online.
const (
	MissingNotEnrolled = "not_enrolled"
	MissingOffline     = "offline"
)

// The blockers of deleting an entry with its nodes.
const (
	BlockerOnline    = "online"
	BlockerInstances = "instances"
	// BlockerDeployments: a deployment names one of the entry's nodes.
	BlockerDeployments = "deployments"
)

// View is what the server derives of an entry for its list and detail.
type View struct {
	// Nodes enrolled, of them Online; GPUNodes is how many GPU nodes the
	// entry has as far as the server knows, Missing how many of the listed
	// ones have no agent online (MissingNodes names at most
	// MissingNodesLimit of them).
	Nodes, Online, GPUNodes, Missing int
	MissingNodes                     []MissingNode
	// ListAsOf is how old the list can be when no agent is online to report
	// it; nil otherwise.
	ListAsOf *time.Time
	// Stalled and State: the entry's provider.Enrollment at the view's time.
	Stalled bool
	State   string
	// Waiting is why an entry with no node, not revoked, has none.
	Waiting Waiting
	// DeleteAllowed: the entry can be deleted with its nodes; else
	// DeleteBlocker is a Blocker* value.
	DeleteAllowed bool
	DeleteBlocker string
	// HasSharedStorage: a storage of the entry's nodes is a shared one.
	HasSharedStorage bool
}

// MissingNode is a listed GPU node with no agent online.
type MissingNode struct {
	Name string
	// Reason is MissingNotEnrolled or MissingOffline (NodeUUID is the node's).
	Reason                  string
	NodeUUID                string
	SlurmState, SlurmReason string
}

// ViewStore is the store as views use it: grouped reads, each one query for
// all the entries asked about.
type ViewStore interface {
	SlurmClusterNodeCounts() (map[uint]slurmmodel.NodeCounts, error)
	SlurmGPUNodeCounts() (map[uint]int, error)
	SlurmUnlistedNodeCounts(since time.Time) (map[uint]int, error)
	SlurmMissingNodes(clusterIDs ...uint) ([]slurmmodel.MissingNode, error)
	SlurmClusterDeleteBlockers(clusterIDs ...uint) (map[uint]slurmmodel.DeleteBlockers, error)
	SlurmClustersWithSharedStorage() (map[uint]bool, error)
	SlurmClustersLastSeen(clusterIDs ...uint) (map[uint]time.Time, error)
}

// Enrollment is the entry c's enrollment as every cluster kind states it: the
// first node binds Slurm's ClusterName, and an entry whose setup just ran
// (joining) is not stalled.
func Enrollment(c slurmmodel.Cluster, joining bool) provider.Enrollment {
	return provider.Enrollment{CreatedAt: c.CreatedAt, Enrolled: c.SlurmClusterName != "", Revoked: c.RevokedAt != nil, Joining: joining}
}

// waitingOf is why the entry c, with enrolled nodes, has none: the zero
// Waiting for an entry that is revoked or has a node. computeNodes is asked
// only of an entry with none.
func (m *Memory) waitingOf(c slurmmodel.Cluster, enrolled int, computeNodes func(slurmmodel.Cluster) *int) Waiting {
	if c.RevokedAt != nil || enrolled > 0 {
		return Waiting{}
	}
	var cloud *int
	if computeNodes != nil {
		cloud = computeNodes(c)
	}
	return m.Waiting(c, cloud)
}

// StateStore is the store as States uses it.
type StateStore interface {
	SlurmClusterNodeCounts() (map[uint]slurmmodel.NodeCounts, error)
}

// States is where each entry of rows stands, as its view says (Views): the
// same enrollment, read without the views' other queries. The node counts are
// read only when an entry could be stalled, which is the one state they can
// change, so a fleet whose entries all enrolled reads nothing.
func (m *Memory) States(st StateStore, rows []slurmmodel.Cluster) (map[uint]provider.EnrollmentState, error) {
	out := make(map[uint]provider.EnrollmentState, len(rows))
	now := m.clock()
	var nodes map[uint]slurmmodel.NodeCounts
	for _, c := range rows {
		// An entry that is not stalled while not joining is not stalled at all.
		if nodes == nil && Enrollment(c, false).Stalled(now) {
			var err error
			if nodes, err = st.SlurmClusterNodeCounts(); err != nil {
				return nil, err
			}
		}
	}
	for _, c := range rows {
		out[c.ID] = Enrollment(c, m.waitingOf(c, nodes[c.ID].Enrolled, nil).Joining).State(now)
	}
	return out, nil
}

// InStates are the entries of rows that stand in one of states (States), all
// of them when states names none: then nothing is read.
func (m *Memory) InStates(st StateStore, rows []slurmmodel.Cluster, states map[string]bool) ([]slurmmodel.Cluster, error) {
	if len(states) == 0 {
		return rows, nil
	}
	standing, err := m.States(st, rows)
	if err != nil {
		return nil, err
	}
	out := make([]slurmmodel.Cluster, 0, len(rows))
	for _, c := range rows {
		if states[string(standing[c.ID])] {
			out = append(out, c)
		}
	}
	return out, nil
}

// Views derives the view of each entry of rows, in a fixed number of grouped
// queries however many entries and nodes there are. computeNodes says how
// many compute nodes the cloud lists for an entry's cluster (nil when it does
// not say); it is asked only of entries with no node.
func (m *Memory) Views(st ViewStore, rows []slurmmodel.Cluster, computeNodes func(slurmmodel.Cluster) *int) (map[uint]View, error) {
	out := make(map[uint]View, len(rows))
	if len(rows) == 0 {
		return out, nil
	}
	ids := make([]uint, len(rows))
	for i, c := range rows {
		ids[i] = c.ID
	}
	now := m.clock()
	nodes, err := st.SlurmClusterNodeCounts()
	if err != nil {
		return nil, err
	}
	listed, err := st.SlurmGPUNodeCounts()
	if err != nil {
		return nil, err
	}
	unlisted, err := st.SlurmUnlistedNodeCounts(now.Add(-ListLag))
	if err != nil {
		return nil, err
	}
	missing, err := st.SlurmMissingNodes(ids...)
	if err != nil {
		return nil, err
	}
	blockers, err := st.SlurmClusterDeleteBlockers(ids...)
	if err != nil {
		return nil, err
	}
	withShared, err := st.SlurmClustersWithSharedStorage()
	if err != nil {
		return nil, err
	}
	// With no agent online the list is the one from before they went: say
	// how old it can be. Only such entries are read for it.
	var silent []uint
	for _, c := range rows {
		if n := nodes[c.ID]; n.Enrolled > 0 && n.Online == 0 && listed[c.ID] > 0 {
			silent = append(silent, c.ID)
		}
	}
	lastSeen, err := st.SlurmClustersLastSeen(silent...)
	if err != nil {
		return nil, err
	}
	for _, c := range rows {
		// An agent is only installed on a node that has a GPU, so a node that
		// enrolled is a GPU node of the entry even before the list shows it:
		// the list is stored at most once per StateWriteInterval and each
		// agent reports every ReportInterval. Nodes that enrolled within that
		// lag and are not on the list yet count with it; an older node the
		// list leaves out has left the cluster (or has no gpu GRES) and does
		// not.
		v := View{Nodes: nodes[c.ID].Enrolled, Online: nodes[c.ID].Online, GPUNodes: listed[c.ID] + unlisted[c.ID],
			MissingNodes: []MissingNode{}, HasSharedStorage: withShared[c.ID]}
		if seen, ok := lastSeen[c.ID]; ok {
			v.ListAsOf = &seen
		}
		v.Waiting = m.waitingOf(c, v.Nodes, computeNodes)
		enrollment := Enrollment(c, v.Waiting.Joining)
		v.Stalled = enrollment.Stalled(now)
		v.State = string(enrollment.State(now))
		b := blockers[c.ID]
		v.DeleteAllowed = b == (slurmmodel.DeleteBlockers{})
		switch {
		case b.Online > 0:
			v.DeleteBlocker = BlockerOnline
		case b.Instances > 0:
			v.DeleteBlocker = BlockerInstances
		case b.Deployments > 0:
			v.DeleteBlocker = BlockerDeployments
		}
		out[c.ID] = v
	}
	for _, n := range missing {
		v := out[n.ClusterID]
		v.Missing++
		if len(v.MissingNodes) < MissingNodesLimit {
			mn := MissingNode{Name: n.Name, Reason: MissingNotEnrolled, SlurmState: n.State, SlurmReason: n.Reason}
			if n.Enrolled {
				mn.Reason, mn.NodeUUID = MissingOffline, n.NodeUUID
			}
			v.MissingNodes = append(v.MissingNodes, mn)
		}
		out[n.ClusterID] = v
	}
	return out, nil
}
