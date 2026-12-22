package controller

import (
	"context"
	"errors"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/provider"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// fencePauseDriver is a provider driver that manages one node's inference
// lifecycle through handler. Only the lifecycle lookup and its name are
// reachable: any other provider call panics on the nil Driver it embeds.
type fencePauseDriver struct {
	provider.Driver
	node    string
	handler provider.InferenceNodeLifecycleHandler
}

func (d *fencePauseDriver) Name() string { return "placement-fence-pause" }

func (d *fencePauseDriver) InferenceNodeLifecycleFor(node string) (provider.InferenceNodeLifecycleHandler, error) {
	if node != d.node {
		return nil, nil
	}
	return d.handler, nil
}

// fencePause is the one point between a controller's placement decision and
// its write where the test can hold the controller: the inference-node
// lifecycle hook persistGeneration calls before it writes the instance rows.
// It stands for the controller's process being held there (a frozen process,
// a scheduler stall), not for a platform that leases cards: it keeps no card
// ledger, so the node behaves as one without a platform, where nothing but
// the database stands between two placements. As the platform handler does
// (resourceclaim.ReserveCloudResources, releaseCloudResourceLeaseFor), it
// refuses a cancelled context on entry, and it records what it was asked.
type fencePause struct {
	during   func()
	asked    int
	reserved []provider.InferenceNodeCreateRequest
	released []provider.InferenceNodeCreateRequest
}

func (p *fencePause) BeforeCreate(ctx context.Context, req provider.InferenceNodeCreateRequest) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p.asked++
	if p.asked == 1 {
		p.during()
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	p.reserved = append(p.reserved, req)
	return nil
}

func (p *fencePause) OnCreateFailed(ctx context.Context, req provider.InferenceNodeCreateRequest) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p.released = append(p.released, req)
	return nil
}

func (p *fencePause) RequiresStopConfirmation(context.Context, string) (bool, error) {
	return false, nil
}

func (p *fencePause) AfterInstanceTerminal(context.Context, provider.InferenceNodeStopRequest) error {
	return nil
}

// A member that has not yet noticed it stopped leading must not commit a
// placement once another member's term has begun: the other member places
// the replica on its own, and a second write is a second replica on the same
// card. ADR 0109 decision 2: until the old controller stops, the scheduling
// transaction is checked against the leader and cannot commit
// (「旧控制器停下之前，调度事务按 leader 校验、提交不了」); the placement is
// that transaction (commitSchedulingDecision).
//
// The two members are two stores on one database, each with its own
// scheduling state, as two processes have. The old member's term stays live
// throughout, as a member's does while its server process or its database
// process is frozen long enough for another member to be elected: its
// controller is held between its decision and its write (fencePause) while
// the new member begins its term, which advances the scheduling generation,
// and places the replica.
//
// The replica's instance rows are written in the scheduling transaction
// (store.CreateInstances through commitSchedulingDecision), which checks the
// generation this member's term began with: the old member's pass is refused
// as a stale generation, writes nothing, and releases only its own hold, on a
// context its refusal did not cancel (GWKS-785).
//
//	go test ./internal/server/controller -count=1 -run '^TestAPlacementFromAStaleTermDoesNotCommit$'
func TestAPlacementFromAStaleTermDoesNotCommit(t *testing.T) {
	const name = "placement_term_fence"
	oldStore, hub, nodes, model := poolFixture(t, name, 1, 1)
	newStore, err := store.Open(memdb.DSN(t, name), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = newStore.Close() })
	dep := poolDeployment(t, oldStore, model, nodes[0].ID, 1, store.PlacementSpread, nil)
	ctx := t.Context()
	if err := oldStore.BeginSchedulingLeadership(ctx); err != nil {
		t.Fatal(err)
	}
	var newTerm error
	pause := &fencePause{}
	pause.during = func() {
		// Another member's term begins and places the replica while the old
		// member's controller is held.
		if err := newStore.BeginSchedulingLeadership(ctx); err != nil {
			newTerm = err
			return
		}
		fresh := New(newStore, hub, nil)
		fresh.Configure(WithLaunchGates(LaunchGates{InferenceNode: fencePauseService(nodes[0].UUID, pause)}))
		newTerm = fresh.reconcileDeployment(ctx, dep.ID)
	}
	old := New(oldStore, hub, nil)
	old.Configure(WithLaunchGates(LaunchGates{InferenceNode: fencePauseService(nodes[0].UUID, pause)}))
	oldPass := old.reconcileDeployment(ctx, dep.ID)
	if newTerm != nil {
		t.Fatalf("the new term's placement: %v", newTerm)
	}
	if pause.asked != 2 || len(pause.reserved) != 2 {
		t.Fatalf("placements held = %d, recorded %d: want one per member", pause.asked, len(pause.reserved))
	}
	// The new member's placement ran inside the old one's hold, so it is
	// recorded first.
	newPlacement, oldPlacement := pause.reserved[0], pause.reserved[1]
	instances, err := newStore.InstancesForDeployment(dep.ID)
	if err != nil {
		t.Fatal(err)
	}
	var live []store.Instance
	for _, inst := range instances {
		if planning.InstanceActive(inst.State) {
			live = append(live, inst)
		}
	}
	if len(live) != 1 || live[0].UUID != newPlacement.InstanceUUID {
		var uuids []string
		for _, inst := range live {
			uuids = append(uuids, inst.UUID+" gpus "+inst.GPUIndexes)
		}
		t.Fatalf("live instances = %v for one replica, want only the new term's %s", uuids, newPlacement.InstanceUUID)
	}
	// The stale pass must surface the refusal rather than return quietly:
	// the worker logs it, and a pass that reported success for a write it
	// did not make would hide the lost term.
	if !errors.Is(oldPass, store.ErrStaleSchedulingGeneration) {
		t.Fatalf("the stale term's pass = %v, want it refused as a stale scheduling generation", oldPass)
	}
	if len(pause.released) != 1 || pause.released[0].InstanceUUID != oldPlacement.InstanceUUID {
		t.Fatalf("released = %+v, want only the stale term's %s", pause.released, oldPlacement.InstanceUUID)
	}
}

// fencePauseService is the provider service the server installs as the
// controller's inference-node lifecycle handler, with one driver that
// manages node through handler.
func fencePauseService(node string, handler provider.InferenceNodeLifecycleHandler) *provider.Service {
	svc := provider.NewService(nil, nil)
	svc.SetDriver(&fencePauseDriver{node: node, handler: handler})
	return svc
}
