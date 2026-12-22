package controller

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/provider"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// takeOver begins another member's term on the database st's store is open
// on, as a second process would: a store of its own, whose acquisition
// advances the scheduling generation st's term began with.
func takeOver(t *testing.T, name string) {
	t.Helper()
	other, err := store.Open(memdb.DSN(t, name), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = other.Close() })
	if err := other.BeginSchedulingLeadership(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// Moving a lost node's rank to a spare node is a placement too: a member whose
// term another member's has superseded must not rewrite the replica list. The
// member that leads now decides where the rank goes, and an old term's move
// committed after it would send the unit back to wherever the old term
// thought best (ADR 0109 decision 2, GWKS-785). The pass ends with the
// refusal; no NODE_REPLACED is recorded and the list stays as it was.
//
//	go test ./internal/server/controller -count=1 -run '^TestAStaleTermDoesNotMoveALostRank$'
func TestAStaleTermDoesNotMoveALostRank(t *testing.T) {
	const name = "fence-failover-rank"
	f := newFailoverFixture(t, name, 3)
	if err := f.st.BeginSchedulingLeadership(t.Context()); err != nil {
		t.Fatal(err)
	}
	dep := f.multiNode(t, name)
	f.reconcile(t, dep.ID)
	f.reconcile(t, dep.ID)
	f.lose(t, f.nodes[1], 11*time.Minute)

	takeOver(t, name)
	err := f.c.reconcileDeployment(t.Context(), dep.ID)
	if !errors.Is(err, store.ErrStaleSchedulingGeneration) {
		t.Fatalf("the stale term's pass = %v, want it refused as a stale scheduling generation", err)
	}
	if got := failoverUnits(t, f.st, dep.ID); len(got) != 1 || got[0][0] != f.nodes[0].UUID || got[0][1] != f.nodes[1].UUID {
		t.Fatalf("replica list after the stale pass = %v, want it unchanged on %s and %s", got, f.nodes[0].UUID, f.nodes[1].UUID)
	}
	if events := eventCodes(t, f.st, dep.ID, EventNodeReplaced); len(events) != 0 {
		t.Fatalf("NODE_REPLACED recorded by a stale term: %v", events)
	}
	if moves := f.c.failover.get(dep.ID); len(moves) != 0 {
		t.Fatalf("the stale term remembers a move it did not write: %+v", moves)
	}
}

// The same for a PD deployment's unit, which goes through the placement
// column instead of the replica list (store.ScheduleDeploymentPlacement).
//
//	go test ./internal/server/controller -count=1 -run '^TestAStaleTermDoesNotMoveALostPDUnit$'
func TestAStaleTermDoesNotMoveALostPDUnit(t *testing.T) {
	const name = "fence-failover-pd"
	f := newPDFixture(t, name, twoPrefillOneDecode)
	if err := f.st.BeginSchedulingLeadership(t.Context()); err != nil {
		t.Fatal(err)
	}
	spare := addPDSpare(t, f, name+"-n3")
	f.reconcile(t)
	f.reconcile(t)
	before, err := f.st.GetDeployment(f.dep.ID)
	if err != nil {
		t.Fatal(err)
	}
	decode := f.nodes["n2"]
	f.hub.online[decode.UUID] = false
	if err := f.st.DB().Model(&store.Node{}).Where("id = ?", decode.ID).Updates(map[string]any{"state": store.NodeStateOffline, "last_seen_at": time.Now().Add(-11 * time.Minute)}).Error; err != nil {
		t.Fatal(err)
	}

	takeOver(t, name)
	var refused error
	for range 2 {
		if refused = f.ctrl.reconcileDeployment(t.Context(), f.dep.ID); refused != nil {
			break
		}
	}
	if !errors.Is(refused, store.ErrStaleSchedulingGeneration) {
		t.Fatalf("the stale term's pass = %v, want it refused as a stale scheduling generation", refused)
	}
	after, err := f.st.GetDeployment(f.dep.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Placement != before.Placement || after.NodeIDs != before.NodeIDs {
		t.Fatalf("placement after the stale pass = %s %s, want it unchanged (%s %s)", after.Placement, after.NodeIDs, before.Placement, before.NodeIDs)
	}
	pd, err := planning.PDOf(after.Placement)
	if err != nil || pd == nil {
		t.Fatalf("placement = %s err=%v", after.Placement, err)
	}
	if got := pd.Units("decode"); len(got) != 1 || got[0].NodeUUID == spare.UUID {
		t.Fatalf("decode units after the stale pass = %+v, want them still on %s", got, decode.UUID)
	}
	if events := eventCodes(t, f.st, f.dep.ID, EventNodeReplaced); len(events) != 0 {
		t.Fatalf("NODE_REPLACED recorded by a stale term: %v", events)
	}
}

// A drain move a stale term could not write records no NODE_DRAIN_MOVED:
// the event says the unit moved, and the member that leads now decides
// whether it does.
//
//	go test ./internal/server/controller -count=1 -run '^TestAStaleTermRecordsNoDrainMove$'
func TestAStaleTermRecordsNoDrainMove(t *testing.T) {
	const name = "fence-drain-move"
	f := newFailoverFixture(t, name, 4)
	if err := f.st.BeginSchedulingLeadership(t.Context()); err != nil {
		t.Fatal(err)
	}
	dep := f.multiNode(t, name)
	f.settle(t, dep.ID, 2)
	running := func() {
		insts, _ := f.st.InstancesForDeployment(dep.ID)
		for _, inst := range insts {
			if err := f.st.UpdateInstanceStatus(proto.InstanceStatus{UUID: inst.UUID, State: proto.InstRunning}); err != nil {
				t.Fatal(err)
			}
		}
	}
	running()
	if err := f.st.DB().Model(&store.Node{}).Where("id = ?", f.nodes[1].ID).Update("scheduling", store.NodeDraining).Error; err != nil {
		t.Fatal(err)
	}
	f.settle(t, dep.ID, 2)
	if surges := f.c.failover.surges(dep.ID); len(surges) != 1 {
		t.Fatalf("drain surges = %+v, want the replacement under way", surges)
	}
	// The replacement runs: the next pass would rewrite the unit onto it.
	running()

	takeOver(t, name)
	err := f.c.reconcileDeployment(t.Context(), dep.ID)
	if !errors.Is(err, store.ErrStaleSchedulingGeneration) {
		t.Fatalf("the stale term's pass = %v, want it refused as a stale scheduling generation", err)
	}
	if got := failoverUnits(t, f.st, dep.ID); got[0][0] != f.nodes[0].UUID || got[0][1] != f.nodes[1].UUID {
		t.Fatalf("replica list after the stale pass = %v, want it unchanged", got)
	}
	if events := eventCodes(t, f.st, dep.ID, EventNodeDrainMoved); len(events) != 0 {
		t.Fatalf("NODE_DRAIN_MOVED recorded for a move a stale term did not write: %v", events)
	}
}

// lossDuringHold is a platform that grants the controller's reservation
// while the member loses its role in the same moment: the supervisor cancels
// the term and records the loss (NoteSchedulingLeadership(false)) after the
// platform said yes and before the rows are written. Like the platform
// handler, it refuses a cancelled context, in OnCreateFailed as well.
type lossDuringHold struct {
	st       *store.Store
	cancel   context.CancelFunc
	reserved []provider.InferenceNodeCreateRequest
	released []provider.InferenceNodeCreateRequest
}

func (p *lossDuringHold) BeforeCreate(ctx context.Context, req provider.InferenceNodeCreateRequest) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p.reserved = append(p.reserved, req)
	if p.cancel != nil {
		p.cancel()
	}
	return p.st.NoteSchedulingLeadership(context.Background(), false)
}

func (p *lossDuringHold) OnCreateFailed(ctx context.Context, req provider.InferenceNodeCreateRequest) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p.released = append(p.released, req)
	return nil
}

func (p *lossDuringHold) RequiresStopConfirmation(context.Context, string) (bool, error) {
	return false, nil
}

func (p *lossDuringHold) AfterInstanceTerminal(context.Context, provider.InferenceNodeStopRequest) error {
	return nil
}

// A member that records its own loss while its placement is between the
// platform's yes and the write commits nothing, and the platform's hold is
// released although the term's context is cancelled by then: the release
// must not leak a lease because the pass that took it was stopped (ADR 0109
// decision 2, 「未完成的放置回滚」; GWKS-785).
//
//	go test ./internal/server/controller -count=1 -run '^TestALostTermReleasesItsHoldAndWritesNothing$'
func TestALostTermReleasesItsHoldAndWritesNothing(t *testing.T) {
	const name = "placement_term_loss"
	st, hub, nodes, model := poolFixture(t, name, 1, 1)
	dep := poolDeployment(t, st, model, nodes[0].ID, 1, store.PlacementSpread, nil)
	if err := st.BeginSchedulingLeadership(t.Context()); err != nil {
		t.Fatal(err)
	}
	term, cancel := context.WithCancel(t.Context())
	defer cancel()
	hold := &lossDuringHold{st: st, cancel: cancel}
	c := New(st, hub, nil)
	c.Configure(WithLaunchGates(LaunchGates{InferenceNode: fencePauseService(nodes[0].UUID, hold)}))
	pass := c.reconcileDeployment(term, dep.ID)
	if pass == nil {
		t.Fatal("the lost term's pass succeeded")
	}
	if !errors.Is(pass, store.ErrStaleSchedulingGeneration) && !errors.Is(pass, context.Canceled) {
		t.Fatalf("the lost term's pass = %v, want a stale generation or its cancellation", pass)
	}
	if got := replicaNodes(t, st, dep.ID); len(got) != 0 {
		t.Fatalf("live instances after a lost term's placement = %v, want none", got)
	}
	if len(hold.reserved) != 1 || len(hold.released) != 1 || hold.released[0].InstanceUUID != hold.reserved[0].InstanceUUID {
		t.Fatalf("reserved %+v released %+v, want the one hold released", hold.reserved, hold.released)
	}
}

// The loss recorded while the term's context is still live (a controller
// that outlived the supervisor's drain limit): the write itself is refused
// as a stale generation, not by a cancelled context, and the hold is
// released.
//
//	go test ./internal/server/controller -count=1 -run '^TestALostTermStillRunningIsRefusedAsStale$'
func TestALostTermStillRunningIsRefusedAsStale(t *testing.T) {
	const name = "placement_term_loss_live"
	st, hub, nodes, model := poolFixture(t, name, 1, 1)
	dep := poolDeployment(t, st, model, nodes[0].ID, 1, store.PlacementSpread, nil)
	if err := st.BeginSchedulingLeadership(t.Context()); err != nil {
		t.Fatal(err)
	}
	hold := &lossDuringHold{st: st}
	c := New(st, hub, nil)
	c.Configure(WithLaunchGates(LaunchGates{InferenceNode: fencePauseService(nodes[0].UUID, hold)}))
	pass := c.reconcileDeployment(t.Context(), dep.ID)
	if !errors.Is(pass, store.ErrStaleSchedulingGeneration) {
		t.Fatalf("the lost term's pass = %v, want it refused as a stale scheduling generation", pass)
	}
	if got := replicaNodes(t, st, dep.ID); len(got) != 0 {
		t.Fatalf("live instances after a lost term's placement = %v, want none", got)
	}
	if len(hold.reserved) != 1 || len(hold.released) != 1 || hold.released[0].InstanceUUID != hold.reserved[0].InstanceUUID {
		t.Fatalf("reserved %+v released %+v, want the one hold released", hold.reserved, hold.released)
	}
}

// A placement whose commit's outcome is unknown keeps its reservations: the
// rows may stand, and releasing their cards would let the platform lease them
// again under a live instance. A stale refusal or any other failure wrote
// nothing and releases them (GWKS-785).
//
//	go test ./internal/server/controller -count=1 -run '^TestOnlyAnUnknownCommitKeepsAPlacementsHold$'
func TestOnlyAnUnknownCommitKeepsAPlacementsHold(t *testing.T) {
	for _, c := range []struct {
		err  error
		keep bool
	}{
		{fmt.Errorf("deployment 1 placement: %w", fmt.Errorf("%w: bad connection", store.ErrPlacementOutcomeUnknown)), true},
		{fmt.Errorf("%w: bad connection", store.ErrStopWriteOutcomeUnknown), true},
		{fmt.Errorf("deployment 1 placement: %w", store.ErrStaleSchedulingGeneration), false},
		{context.Canceled, false},
		{errors.New("UNIQUE constraint failed: instances.uuid"), false},
	} {
		if got := placementMayBeWritten(c.err); got != c.keep {
			t.Errorf("placementMayBeWritten(%v) = %v, want %v", c.err, got, c.keep)
		}
	}
}
