//go:build linux && dqlite

package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/controller"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// offlineNodesHub is the hub of a member none of the fleet's agents is
// connected to.
type offlineNodesHub struct{}

var errNotConnected = errors.New("node not connected to this member")

func (offlineNodesHub) Online(string) bool                                          { return false }
func (offlineNodesHub) UCXNetlinkHang(string) *proto.UCXNetlinkHang                 { return nil }
func (offlineNodesHub) PushToNode(string, proto.StateUpdate) error                  { return errNotConnected }
func (offlineNodesHub) RequestImageRefs(string, []string)                           {}
func (offlineNodesHub) SyncNode(string) error                                       { return errNotConnected }
func (offlineNodesHub) StopModelSync(context.Context, string, string, string) error { return nil }
func (offlineNodesHub) CopyModelPath(context.Context, proto.ModelSyncCopyRequest) (proto.ModelSyncCopyResult, error) {
	return proto.ModelSyncCopyResult{}, errNotConnected
}

// Node replacement's moves are the memory of the member that leads
// scheduling, on three real voters (GWKS-651). The leader's controller reads
// a rank's move off a lost node back from the events and the server counts
// the node's work by it (store.RecoveryRule.Returned). Once another member
// leads, the former leader answers no moves: what it kept is stale, since
// the new leader may move, undo or forget ranks. Here the new leader undoes
// the move, and when the first member leads again it reads the undoing back
// from the events, instead of keeping the move it had, which no longer
// matches the placement and would leave the node with no work while the
// rank goes back to it.
func TestNodeReplacementMovesAreTheSchedulingLeadersOnRealVoters(t *testing.T) {
	f := newCandidateGrantFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 180*time.Second)
	defer cancel()
	leader := -1
	for i, db := range f.databases {
		l, err := db.Leader(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if l.ID == db.ID {
			leader = i
		}
	}
	if leader < 0 {
		t.Fatal("no member leads the database")
	}
	other := (leader + 1) % len(f.databases)
	st := f.stores[leader]

	register := func(name string, i int) *store.Node {
		t.Helper()
		node, err := st.RegisterNode(name, store.HashToken(name), name+"-host")
		if err != nil {
			t.Fatal(err)
		}
		inventory, err := json.Marshal(proto.NetInventory{
			Interfaces: []proto.NetInterface{{Name: "eth0", Addrs: []string{fmt.Sprintf("10.0.3.%d/24", i)}}},
			Management: &proto.ManagementAddress{Interface: "eth0", IP: fmt.Sprintf("10.0.3.%d", i)},
		})
		if err != nil {
			t.Fatal(err)
		}
		seen := time.Now()
		node.NetworkInventory, node.LastSeenAt, node.State, node.GPUCount = string(inventory), &seen, store.NodeStateOffline, 1
		if err := st.DB().Save(node).Error; err != nil {
			t.Fatal(err)
		}
		if err := st.DB().Create(&store.GPU{NodeID: node.ID, Index: 0, UUID: name + "-gpu", Name: "GPU", Vendor: "nvidia", ComputeCapability: "8.6", MemoryTotal: 24 << 30}).Error; err != nil {
			t.Fatal(err)
		}
		return node
	}
	lead, lost, spare := register("term-lead", 1), register("term-lost", 2), register("term-spare", 3)
	model, err := st.UpsertModel(&store.Model{Source: "huggingface", SourceID: "org/term", Revision: "main", Name: "term", WeightBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []*store.Node{lead, lost, spare} {
		if _, err := st.UpsertModelFile(&store.ModelFile{ModelID: model.ID, NodeID: n.ID, State: proto.MFPresent, Path: "/models/term"}); err != nil {
			t.Fatal(err)
		}
	}
	profile, err := deploy.ProfileForEngine("vllm")
	if err != nil {
		t.Fatal(err)
	}
	nodeIDs := func(ids ...uint) string {
		b, _ := json.Marshal(ids)
		return string(b)
	}
	// The move the events record: the follower rank of the replica went
	// from the lost node to the spare, where it has not run.
	dep, err := st.CreateDeployment(&store.Deployment{
		Name: "term", ModelID: model.ID, NodeID: lead.ID, NodeIDs: nodeIDs(lead.ID, spare.ID), ServedName: "term", Engine: "vllm", Image: profile.DefaultImage,
		State: store.DeployActive, NNodes: 2, DistGroup: "term-group", MasterAddr: "10.0.3.1", MasterPort: 29500, Placement: `{"tp":2}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetDeploymentNodeReplaceAfter(dep.ID, 600); err != nil {
		t.Fatal(err)
	}
	st.AddDeploymentEventCode(dep.ID, store.EventKindAutomation, controller.EventNodeReplaced, map[string]any{
		"unit": 1, "rank": 1, store.EventParamNodeUUIDs: []string{lost.UUID, spare.UUID},
	})

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	c := controller.New(st, offlineNodesHub{}, log)
	recovery := store.NewRecoveryCounts(store.RecoveryRule{Count: planning.RecoverableByNode, Attempts: c.Retries().MaxAttempts, Returned: c.Retries().ReturnedRanks}, store.NodeWorkMaxAge)
	lostWork := func() int {
		t.Helper()
		fleet, err := st.NodeFleetWork(ctx, recovery)
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range fleet {
			if w.ID == lost.ID {
				return w.RecoverableInstances
			}
		}
		t.Fatalf("node %d not in the fleet", lost.ID)
		return 0
	}
	returned := func() string { return fmt.Sprint(c.Retries().ReturnedRanks()) }
	want := fmt.Sprint([]store.ReturnedRank{{DeploymentID: dep.ID, NodeUUID: lost.UUID}})

	supervised, stop := context.WithCancel(ctx)
	defer stop()
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		// onRole is runLeaderController's: begin on gaining, record on losing.
		superviseController(supervised, st.LocalSchedulingLeader, c.Run, log, 100*time.Millisecond, 2*time.Second, func(lead bool) error {
			if lead {
				return st.BeginSchedulingLeadership(supervised)
			}
			return st.NoteSchedulingLeadership(supervised, false)
		}, nil)
	}()
	defer func() { stop(); <-stopped }()

	handTo := func(to int) {
		t.Helper()
		removalWait(t, ctx, "the handover", func() bool {
			return store.TakeDatabaseLeadership(ctx, f.databases[to]) == nil
		})
		removalWait(t, ctx, "every member naming the new leader", func() bool {
			for _, db := range f.databases {
				l, err := db.Leader(ctx)
				if err != nil || l.ID != f.databases[to].ID {
					return false
				}
			}
			return true
		})
	}

	removalWait(t, ctx, "the leader reading the move back", func() bool { return returned() == want })
	if n := lostWork(); n != 1 {
		t.Fatalf("the lost node's recoverable work on the leader = %d, want 1", n)
	}

	handTo(other)
	removalWait(t, ctx, "the former leader dropping its moves", func() bool { return returned() == "[]" })
	if n := lostWork(); n != 0 {
		t.Fatalf("the lost node's recoverable work read on a member that does not lead = %d, want 0", n)
	}

	// The new leader undoes the move: the rank goes back to the lost node,
	// the row written before its event, as revertFailovers writes them.
	if err := f.stores[other].DB().Model(&store.Deployment{}).Where("id = ?", dep.ID).Update("node_ids", nodeIDs(lead.ID, lost.ID)).Error; err != nil {
		t.Fatal(err)
	}
	f.stores[other].AddDeploymentEventCode(dep.ID, store.EventKindAutomation, controller.EventNodeReplaceReverted, map[string]any{
		"unit": 1, "rank": 1, store.EventParamNodeUUIDs: []string{spare.UUID, lost.UUID},
	})
	time.Sleep(300 * time.Millisecond)
	if got := returned(); got != "[]" {
		t.Fatalf("a member that does not lead answers moves %s", got)
	}

	handTo(leader)
	removalWait(t, ctx, "the leader again reading the undoing back", func() bool { return returned() == want })
	// A move kept from the earlier term would match at first too, until the
	// term's first pass drops it as history: the placement no longer has
	// the rank where it moved it. So it is read again over several passes.
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if got := returned(); got != want {
			t.Fatalf("the leader again answers moves %s, want %s: it kept the earlier term's move instead of reading the undoing back", got, want)
		}
	}
	if n := lostWork(); n != 1 {
		t.Fatalf("the lost node's recoverable work on the leader again = %d, want 1", n)
	}
}
