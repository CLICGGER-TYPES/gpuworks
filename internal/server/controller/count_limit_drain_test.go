package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/countlimit"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// drainAtLimit is a one-replica deployment on a pool of n one-card
// nodes, its tenant held to exactly the one card it runs on, and the
// running replica's node set draining (drainUnder).
func drainAtLimit(t *testing.T, name string, n int) (c *Controller, st *store.Store, dep *store.Deployment, original store.Instance, counter *countlimit.Counter) {
	t.Helper()
	return drainUnder(t, name, n, 1)
}

// drainUnder is a one-replica deployment on a pool of n one-card nodes,
// its tenant's cards limited to limit, and the running replica's node set
// draining.
func drainUnder(t *testing.T, name string, n int, limit int64) (c *Controller, st *store.Store, dep *store.Deployment, original store.Instance, counter *countlimit.Counter) {
	t.Helper()
	st, hub, nodes, model := poolFixture(t, name, n, 1)
	dep = poolDeployment(t, st, model, nodes[0].ID, 1, store.PlacementSpread, map[string][]string{"gpuworks.ai/vendor": {"nvidia"}})
	var in atomic.Pointer[countlimit.Limits]
	in.Store(countlimit.NewLimits([]countlimit.Limit{{Tenant: 1, Dimension: countlimit.Cards, Max: limit}}))
	counter = countlimit.New(countlimit.Config{Limits: in.Load, Read: func(context.Context) (map[uint]countlimit.Usage, error) { return planning.CountLimitUsage(st) }})
	c = New(st, hub, nil)
	c.Configure(WithLaunchGates(LaunchGates{Counts: counter}))
	if err := counter.Rebuild(context.Background()); err != nil {
		t.Fatal(err)
	}
	reconcileTimes(t, c, dep, 1)
	insts := activeInstances(t, st, dep.ID)
	if len(insts) != 1 {
		t.Fatalf("placed %d replicas", len(insts))
	}
	original = insts[0]
	setRunning(t, st, original.UUID)
	if err := counter.Rebuild(context.Background()); err != nil {
		t.Fatal(err)
	}
	if view, _ := counter.View(1); len(view) != 1 || view[0].Used != 1 {
		t.Fatalf("view = %+v, want the one card", view)
	}
	host, err := st.NodeByID(original.NodeID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetNodeScheduling(host.UUID, store.NodeDraining); err != nil {
		t.Fatal(err)
	}
	return c, st, dep, original, counter
}

// A tenant exactly at its cards limit can still drain a node: the
// replacement takes over from the replica leaving the node, so the launch
// holds nothing beyond it and starts; once it runs the original drains
// and is retired. Moving work is not growth (ADR 0102 decision 3).
//
//	go test -tags tenantguard -run 'TestADrainAtTheLimit|TestAScaleUpAtTheLimit' ./internal/server/controller/
func TestADrainAtTheLimitMovesTheReplica(t *testing.T) {
	c, st, dep, original, counter := drainAtLimit(t, "count_limit_drain", 2)
	reconcileTimes(t, c, dep, 1)
	insts := activeInstances(t, st, dep.ID)
	var replacement *store.Instance
	for i := range insts {
		if insts[i].UUID != original.UUID {
			replacement = &insts[i]
		}
	}
	if replacement == nil || replacement.NodeID == original.NodeID || len(insts) != 2 {
		t.Fatalf("after the drain began: %+v, want the original plus a replacement on the other node (refusal %s)", insts, lastSchedule(t, st, dep))
	}
	if got := lastSchedule(t, st, dep); got != "" {
		t.Fatalf("the replacement was refused on the way: %s", got)
	}
	setRunning(t, st, replacement.UUID)
	if err := counter.Rebuild(context.Background()); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	c.now = func() time.Time { return start }
	reconcileTimes(t, c, dep, 1)
	if moved, _ := st.InstanceByUUID(original.UUID); moved.State != proto.InstDraining {
		t.Fatalf("original = %s, want draining once its replacement runs", moved.State)
	}
	c.now = func() time.Time { return start.Add(drainMin) }
	reconcileTimes(t, c, dep, 2)
	if moved, _ := st.InstanceByUUID(original.UUID); planning.InstanceActive(moved.State) || moved.State == proto.InstDraining {
		t.Fatalf("original = %s, want it retired once drained", moved.State)
	}
	if again, _ := st.InstanceByUUID(replacement.UUID); again.State != proto.InstRunning {
		t.Fatalf("replacement = %s", again.State)
	}
	if err := counter.Rebuild(context.Background()); err != nil {
		t.Fatal(err)
	}
	if view, _ := counter.View(1); view[0].Used != 1 || view[0].OverBy != 0 {
		t.Fatalf("after the move = %+v, want the one card the replacement holds", view)
	}
}

// The credit goes to the one replacement: a replica added while the
// replacement is still starting (here by raising the replicas as a
// schedule does, judged only at launch) fills the slot the replacement
// leaves empty, and is judged in full and waits, even though the replica
// being replaced still counts. A third node has room for it, so only the
// limit holds it.
//
//	go test -tags tenantguard -run 'TestADrainAtTheLimit|TestAScaleUpAtTheLimit|TestAReplicaAddedDuringADrain' ./internal/server/controller/
func TestAReplicaAddedDuringADrainIsNotCredited(t *testing.T) {
	c, st, dep, original, _ := drainAtLimit(t, "count_limit_scale_during_drain", 3)
	reconcileTimes(t, c, dep, 1)
	if insts := activeInstances(t, st, dep.ID); len(insts) != 2 {
		t.Fatalf("the premise: the replacement started, got %+v (refusal %s)", insts, lastSchedule(t, st, dep))
	}
	if err := st.ScaleDeploymentReplicas(dep.ID, 1, 2, nil); err != nil {
		t.Fatal(err)
	}
	reconcileTimes(t, c, dep, 2)
	insts := activeInstances(t, st, dep.ID)
	if len(insts) != 2 {
		t.Fatalf("after adding a replica during the drain: %+v, want only the original and its replacement", insts)
	}
	if moved, _ := st.InstanceByUUID(original.UUID); moved.State != proto.InstRunning {
		t.Fatalf("original = %s, want it serving until its replacement runs", moved.State)
	}
	if got := lastSchedule(t, st, dep); !strings.Contains(got, `"code":"count_limit_reached"`) {
		t.Fatalf("refusal = %s, want count_limit_reached", got)
	}
}

// The credit goes to one replacement per replica, however far it got: a
// replica added once the replacement already runs, before the replica it
// replaces is released, is judged in full and waits, though the counts
// alone (every unit filled, every replica serving or on the draining node)
// look like a drain that needs a surge; and the replica on the draining
// node is released, its replacement running, rather than kept for a
// surge that never comes.
func TestAReplicaAddedAfterTheReplacementRunsIsNotCredited(t *testing.T) {
	c, st, dep, original, counter := drainAtLimit(t, "count_limit_scale_after_replacement", 3)
	reconcileTimes(t, c, dep, 1)
	insts := activeInstances(t, st, dep.ID)
	if len(insts) != 2 {
		t.Fatalf("the premise: the replacement started, got %d active (refusal %s)", len(insts), lastSchedule(t, st, dep))
	}
	for _, inst := range insts {
		if inst.UUID != original.UUID {
			setRunning(t, st, inst.UUID)
		}
	}
	if err := st.ScaleDeploymentReplicas(dep.ID, 1, 2, nil); err != nil {
		t.Fatal(err)
	}
	reconcileTimes(t, c, dep, 2)
	if err := counter.Rebuild(context.Background()); err != nil {
		t.Fatal(err)
	}
	reconcileTimes(t, c, dep, 1)
	if got := activeInstances(t, st, dep.ID); len(got) != 2 {
		t.Fatalf("after adding a replica once the replacement runs: %d active, want only the original and its replacement", len(got))
	}
	if moved, _ := st.InstanceByUUID(original.UUID); moved.State != proto.InstDraining {
		t.Fatalf("original = %s, want released (draining) once its replacement runs", moved.State)
	}
	if got := lastSchedule(t, st, dep); !strings.Contains(got, `"code":"count_limit_reached"`) {
		t.Fatalf("refusal = %s, want count_limit_reached", got)
	}
}

// A replica added while a replacement runs is judged on what the drain
// frees: the original is released once its replacement runs, and the
// added replica, judged in full, starts once the original no longer
// counts. The tenant ends exactly at its limit (2).
func TestAReplicaAddedDuringADrainIsJudgedOnWhatTheDrainFrees(t *testing.T) {
	c, st, dep, original, counter := drainUnder(t, "count_limit_scale_at_limit_during_drain", 3, 2)
	reconcileTimes(t, c, dep, 1)
	for _, inst := range activeInstances(t, st, dep.ID) {
		if inst.UUID != original.UUID {
			setRunning(t, st, inst.UUID)
		}
	}
	if err := counter.Rebuild(context.Background()); err != nil {
		t.Fatal(err)
	}
	if view, _ := counter.View(1); view[0].Used != 2 || view[0].OverBy != 0 {
		t.Fatalf("the premise: the tenant exactly at its limit, got %+v", view)
	}
	if err := st.ScaleDeploymentReplicas(dep.ID, 1, 2, nil); err != nil {
		t.Fatal(err)
	}
	reconcileTimes(t, c, dep, 1)
	if moved, _ := st.InstanceByUUID(original.UUID); moved.State != proto.InstDraining {
		t.Fatalf("original = %s, want released once its replacement runs", moved.State)
	}
	if err := counter.Rebuild(context.Background()); err != nil {
		t.Fatal(err)
	}
	reconcileTimes(t, c, dep, 1)
	added := 0
	for _, inst := range activeInstances(t, st, dep.ID) {
		if inst.UUID != original.UUID && inst.State != proto.InstRunning {
			added++
		}
	}
	if added != 1 {
		t.Fatalf("the added replica did not start once the drain freed a card (refusal %s)", lastSchedule(t, st, dep))
	}
	if err := counter.Rebuild(context.Background()); err != nil {
		t.Fatal(err)
	}
	if view, _ := counter.View(1); view[0].Used != 2 || view[0].OverBy != 0 {
		t.Fatalf("after the drain = %+v, want the tenant exactly at its limit", view)
	}
}

// A replacement that was credited but never written (no node had room)
// leaves no record: a replica added meanwhile starts in full and is not
// taken for the replacement, so the original is not released before its
// own replacement runs, and the drain then completes, that replacement
// credited once every replica runs.
func TestAnUnwrittenReplacementDoesNotHoldTheDrain(t *testing.T) {
	c, st, dep, original, counter := drainUnder(t, "count_limit_unwritten_replacement", 3, 2)
	var others []string
	for _, n := range []uint{1, 2, 3} {
		if n != original.NodeID {
			uuid := nodeUUIDOf(t, st, n)
			others = append(others, uuid)
			if _, err := st.SetNodeScheduling(uuid, store.NodeCordoned); err != nil {
				t.Fatal(err)
			}
		}
	}
	reconcileTimes(t, c, dep, 1)
	if got := activeInstances(t, st, dep.ID); len(got) != 1 {
		t.Fatalf("the premise: nowhere to go, got %d active", len(got))
	}
	if err := st.ScaleDeploymentReplicas(dep.ID, 1, 2, nil); err != nil {
		t.Fatal(err)
	}
	for _, uuid := range others {
		if _, err := st.SetNodeScheduling(uuid, store.NodeSchedulable); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	c.now = func() time.Time { return now }
	for range 12 {
		if err := counter.Rebuild(context.Background()); err != nil {
			t.Fatal(err)
		}
		reconcileTimes(t, c, dep, 1)
		all, err := st.InstancesForDeployment(dep.ID)
		if err != nil {
			t.Fatal(err)
		}
		released, serving := false, 0
		for _, inst := range all {
			switch {
			case inst.UUID == original.UUID:
				released = inst.State == proto.InstDraining
			case inst.State == proto.InstRunning:
				serving++
			}
		}
		if released && serving < 2 {
			t.Fatalf("the original was released with %d other replicas serving, fewer than the 2 asked", serving)
		}
		for _, inst := range all {
			switch {
			case inst.State == proto.InstRemoving:
				if err := st.DeleteInstance(inst.UUID); err != nil {
					t.Fatal(err)
				}
			case planning.InstanceActive(inst.State) && inst.State != proto.InstRunning:
				setRunning(t, st, inst.UUID)
			}
		}
		now = now.Add(drainMin)
		if moved, err := st.InstanceByUUID(original.UUID); errors.Is(err, store.ErrNotFound) || (err == nil && !planning.InstanceActive(moved.State) && moved.State != proto.InstDraining) {
			if got := activeInstances(t, st, dep.ID); len(got) != 2 {
				t.Fatalf("after the drain: %d active, want 2", len(got))
			}
			return
		}
	}
	t.Fatalf("the drain did not complete (last refusal %s)", lastSchedule(t, st, dep))
}

// A new term (a restart, a new leader) reads which replica a replacement
// takes over from in its rows: with the replicas raised past the limit
// after the replacement runs, the original is released and the added
// replica is judged in full and waits, rather than the drain stalling.
//
//	go test -tags tenantguard -run 'TestANewTermReadsTheReplacement|TestAReplicaAddedOutsideTheLimits|TestALimitLoweredBelowTheUse' ./internal/server/controller/
func TestANewTermReadsTheReplacementFromItsRows(t *testing.T) {
	c, st, dep, original, counter := drainAtLimit(t, "count_limit_credit_new_term", 3)
	reconcileTimes(t, c, dep, 1)
	for _, inst := range activeInstances(t, st, dep.ID) {
		if inst.UUID != original.UUID {
			if inst.ReplacesInstance != original.UUID {
				t.Fatalf("replacement names %q, want the original %s", inst.ReplacesInstance, original.UUID)
			}
			setRunning(t, st, inst.UUID)
		}
	}
	if err := counter.Rebuild(context.Background()); err != nil {
		t.Fatal(err)
	}
	c.failover.reset()
	if err := st.ScaleDeploymentReplicas(dep.ID, 1, 2, nil); err != nil {
		t.Fatal(err)
	}
	reconcileTimes(t, c, dep, 2)
	if got := activeInstances(t, st, dep.ID); len(got) != 2 {
		t.Fatalf("after a new term: %+v, want only the original and its replacement", got)
	}
	if moved, _ := st.InstanceByUUID(original.UUID); moved.State != proto.InstDraining {
		t.Fatalf("original = %s, want released (draining): its replacement runs", moved.State)
	}
	if got := lastSchedule(t, st, dep); !strings.Contains(got, `"code":"count_limit_reached"`) {
		t.Fatalf("refusal = %s, want count_limit_reached", got)
	}
}

// When the count limits do not hold the shortfall, the replica on the
// draining node is kept until the shortfall is filled, as for a tenant
// without limits: with the replicas raised once the replacement runs,
// the added replica starts while the original still serves, and the
// original is released once both run.
func TestAReplicaAddedOutsideTheLimitsStartsBeforeTheRelease(t *testing.T) {
	c, st, dep, original, counter := drainUnder(t, "count_limit_drain_not_held", 3, 10)
	reconcileTimes(t, c, dep, 1)
	for _, inst := range activeInstances(t, st, dep.ID) {
		if inst.UUID != original.UUID {
			setRunning(t, st, inst.UUID)
		}
	}
	if err := counter.Rebuild(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := st.ScaleDeploymentReplicas(dep.ID, 1, 2, nil); err != nil {
		t.Fatal(err)
	}
	reconcileTimes(t, c, dep, 1)
	if moved, _ := st.InstanceByUUID(original.UUID); moved.State != proto.InstRunning {
		t.Fatalf("original = %s, want it serving while the deployment is short and no limit holds the shortfall", moved.State)
	}
	insts := activeInstances(t, st, dep.ID)
	if len(insts) != 3 {
		t.Fatalf("active = %d, want the original, its replacement and the added replica (refusal %s)", len(insts), lastSchedule(t, st, dep))
	}
	for _, inst := range insts {
		if inst.State != proto.InstRunning {
			setRunning(t, st, inst.UUID)
		}
	}
	if err := counter.Rebuild(context.Background()); err != nil {
		t.Fatal(err)
	}
	reconcileTimes(t, c, dep, 1)
	if moved, _ := st.InstanceByUUID(original.UUID); moved.State != proto.InstDraining {
		t.Fatalf("original = %s, want released once two others run", moved.State)
	}
}

// A tenant already past a limit (here lowered below what runs) gets no
// credit: the drain's replacement waits with count_limit_reached and the
// replica on the draining node keeps serving; nothing is evicted.
func TestALimitLoweredBelowTheUseHoldsTheDrain(t *testing.T) {
	c, st, dep, original, _ := drainAtLimit(t, "count_limit_drain_past", 3)
	var in atomic.Pointer[countlimit.Limits]
	in.Store(countlimit.NewLimits([]countlimit.Limit{{Tenant: 1, Dimension: countlimit.Cards, Max: 0}}))
	lowered := countlimit.New(countlimit.Config{Limits: in.Load, Read: func(context.Context) (map[uint]countlimit.Usage, error) { return planning.CountLimitUsage(st) }})
	c.Configure(WithLaunchGates(LaunchGates{Counts: lowered}))
	if err := lowered.Rebuild(context.Background()); err != nil {
		t.Fatal(err)
	}
	reconcileTimes(t, c, dep, 2)
	if got := activeInstances(t, st, dep.ID); len(got) != 1 {
		t.Fatalf("active = %d, want only the original: no credit past a limit", len(got))
	}
	if moved, _ := st.InstanceByUUID(original.UUID); moved.State != proto.InstRunning {
		t.Fatalf("original = %s, want it serving", moved.State)
	}
	if got := lastSchedule(t, st, dep); !strings.Contains(got, `"code":"count_limit_reached"`) {
		t.Fatalf("refusal = %s, want count_limit_reached", got)
	}
}

// Draining a node that runs two replicas of a tenant at exactly its limit
// completes: each replica is replaced in turn and retired, and the
// tenant ends at its limit again.
func TestADrainOfTwoReplicasAtTheLimitCompletes(t *testing.T) {
	st, hub, nodes, model := poolFixture(t, "count_limit_drain_two", 3, 2)
	dep := poolDeployment(t, st, model, nodes[0].ID, 2, store.PlacementBinpack, map[string][]string{"gpuworks.ai/vendor": {"nvidia"}})
	var in atomic.Pointer[countlimit.Limits]
	in.Store(countlimit.NewLimits([]countlimit.Limit{{Tenant: 1, Dimension: countlimit.Cards, Max: 2}}))
	counter := countlimit.New(countlimit.Config{Limits: in.Load, Read: func(context.Context) (map[uint]countlimit.Usage, error) { return planning.CountLimitUsage(st) }})
	c := New(st, hub, nil)
	c.Configure(WithLaunchGates(LaunchGates{Counts: counter}))
	now := time.Now()
	c.now = func() time.Time { return now }
	step := func() {
		t.Helper()
		if err := counter.Rebuild(context.Background()); err != nil {
			t.Fatal(err)
		}
		reconcileTimes(t, c, dep, 1)
		all, err := st.InstancesForDeployment(dep.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, inst := range all {
			switch {
			case inst.State == proto.InstRemoving:
				// The agent confirms the removal.
				if err := st.DeleteInstance(inst.UUID); err != nil {
					t.Fatal(err)
				}
			case planning.InstanceActive(inst.State) && inst.State != proto.InstRunning:
				setRunning(t, st, inst.UUID)
			}
		}
		now = now.Add(drainMin)
	}
	states := func() string {
		var out []string
		for _, inst := range activeInstances(t, st, dep.ID) {
			out = append(out, fmt.Sprintf("node %d %s", inst.NodeID, inst.State))
		}
		return strings.Join(out, ", ")
	}
	step()
	first := activeInstances(t, st, dep.ID)
	if len(first) != 2 || first[0].NodeID != first[1].NodeID {
		t.Fatalf("the premise: two replicas on one node, got %s", states())
	}
	host := first[0].NodeID
	if _, err := st.SetNodeScheduling(nodeUUIDOf(t, st, host), store.NodeDraining); err != nil {
		t.Fatal(err)
	}
	for range 16 {
		step()
		left := activeInstances(t, st, dep.ID)
		off := 0
		for _, inst := range left {
			if inst.NodeID != host && inst.State == proto.InstRunning {
				off++
			}
		}
		if off == 2 && len(left) == 2 {
			if err := counter.Rebuild(context.Background()); err != nil {
				t.Fatal(err)
			}
			if view, _ := counter.View(1); view[0].Used != 2 || view[0].OverBy != 0 {
				t.Fatalf("after the drain = %+v, want the tenant at its limit", view)
			}
			return
		}
	}
	t.Fatalf("the drain did not complete: %s (last refusal %s)", states(), lastSchedule(t, st, dep))
}

// The credit is only for a replacement: at the limit, a replica the
// deployment adds (the node no longer draining) waits with
// count_limit_reached, and the running replica is left alone.
func TestAScaleUpAtTheLimitStillWaits(t *testing.T) {
	c, st, dep, original, _ := drainAtLimit(t, "count_limit_scale_while_draining", 2)
	if _, err := st.SetNodeScheduling(nodeUUIDOf(t, st, original.NodeID), store.NodeSchedulable); err != nil {
		t.Fatal(err)
	}
	if err := st.ScaleDeploymentReplicas(dep.ID, 1, 2, nil); err != nil {
		t.Fatal(err)
	}
	reconcileTimes(t, c, dep, 2)
	insts := activeInstances(t, st, dep.ID)
	if len(insts) != 1 || insts[0].UUID != original.UUID || insts[0].State != proto.InstRunning {
		t.Fatalf("after scaling up at the limit: %+v, want the original alone and running", insts)
	}
	want := `{"scheduler":{"code":"count_limit_reached","params":{"asked":1,"dimension":"cards","level":"tenant","limit":1,"used":1}}}`
	if got := lastSchedule(t, st, dep); got != want {
		t.Fatalf("refusal = %s, want %s", got, want)
	}
}

func nodeUUIDOf(t *testing.T, st *store.Store, id uint) string {
	t.Helper()
	n, err := st.NodeByID(id)
	if err != nil {
		t.Fatal(err)
	}
	return n.UUID
}
