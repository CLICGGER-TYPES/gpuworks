package agentupgrade

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// confirm makes the node's agent come back on the target, on a new formal
// session.
func (f *fixture) confirm(uuid string) {
	f.tr.set(uuid, Connection{SessionID: "new-" + uuid, Version: "target", Ready: true, Caps: []string{proto.CapUpgradePush}})
}

// phases is each node's stage in the batch.
func (f *fixture) phases(t *testing.T, runID uint) map[string]string {
	t.Helper()
	items, err := f.st.AgentUpgradeItems(runID)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, i := range items {
		out[i.NodeUUID] = i.Phase
	}
	return out
}

// inFlight is the nodes of the batch in an in-flight stage, in item order.
func (f *fixture) inFlight(t *testing.T, runID uint) string {
	t.Helper()
	items, err := f.st.AgentUpgradeItems(runID)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, i := range items {
		if activePhase(i.Phase) {
			out = append(out, i.NodeUUID)
		}
	}
	return strings.Join(out, ",")
}

// waitOf is why the batch's queued node waits, as the view says.
func (f *fixture) waitOf(t *testing.T, runID uint, uuid string) *Wait {
	t.Helper()
	items, err := f.st.AgentUpgradeRepo().AgentUpgradePendingItems()
	if err != nil {
		t.Fatal(err)
	}
	runs, err := f.st.AgentUpgradeRepo().AgentUpgradeRuns()
	if err != nil {
		t.Fatal(err)
	}
	waits, err := f.s.waits(items, runs)
	if err != nil {
		t.Fatal(err)
	}
	return waits[f.item(t, runID, uuid).ID]
}

// instanceOn gives a node an instance of the fixture's deployment numbered
// dep, shaped by shape (a rank of a multi-node group, a PD role unit).
func (f *fixture) instanceOn(t *testing.T, uuid, instance string, dep uint, shape func(*store.Instance)) {
	t.Helper()
	f.servesOn(t, uuid, instance, dep)
	i, err := f.st.InstanceByUUID(instance)
	if err != nil {
		t.Fatal(err)
	}
	shape(i)
	if err := f.st.DB().Save(i).Error; err != nil {
		t.Fatal(err)
	}
}

// firstNodeConfirmed upgrades the batch's first node alone and makes it
// come back on the target; the next pass opens the batch.
func (f *fixture) firstNodeConfirmed(t *testing.T, runID uint, first string) {
	t.Helper()
	f.tick(t)
	if got := f.inFlight(t, runID); got != first {
		t.Fatalf("in flight = %q; want %s alone, the batch's first node", got, first)
	}
	f.confirm(first)
}

// pastFirstNode is firstNodeConfirmed and the pass that opens the batch.
func (f *fixture) pastFirstNode(t *testing.T, runID uint, first string) {
	t.Helper()
	f.firstNodeConfirmed(t, runID, first)
	f.tick(t)
}

// A batch upgrades its first node alone and takes the slots once that node
// is on the target: five nodes, three slots — one in flight, then three; the
// others wait and say why; a confirmed node's slot goes to the next one in
// the queue's order (ADR 0090 decisions 1, 3, 9).
func TestABatchGoesWideOnlyAfterItsFirstNodeSucceeded(t *testing.T) {
	f := newSlotsFixture(t, 5, true, 3)
	r := f.create(t, "five", nil, 0)
	f.tick(t)
	if got := f.inFlight(t, r.Record.ID); got != "n1" || f.tr.count() != 1 {
		t.Fatalf("in flight = %q calls = %v; want the first node alone", got, f.tr.callList())
	}
	if w := f.waitOf(t, r.Record.ID, "n2"); w == nil || *w != (Wait{Code: WaitFirstNode, RunID: r.Record.ID, NodeUUID: "n1", Name: "n1"}) {
		t.Fatalf("n2 waits for %+v; want the batch's first node", w)
	}
	f.tick(t)
	if f.tr.count() != 1 {
		t.Fatalf("calls = %v; a second node started before the first succeeded", f.tr.callList())
	}
	f.confirm("n1")
	f.tick(t)
	if got := f.inFlight(t, r.Record.ID); got != "n2,n3,n4" {
		t.Fatalf("in flight = %q; want three once the first node succeeded", got)
	}
	if w := f.waitOf(t, r.Record.ID, "n5"); w == nil || w.Code != WaitSlotsFull {
		t.Fatalf("n5 waits for %+v; want a free slot", w)
	}
	f.tick(t)
	if f.tr.count() != 4 {
		t.Fatalf("a pass with every slot held dispatched: %v", f.tr.callList())
	}
	f.confirm("n3")
	f.tick(t)
	if got := f.inFlight(t, r.Record.ID); got != "n2,n4,n5" {
		t.Fatalf("in flight = %q; want n3's slot given to n5", got)
	}
	for _, n := range []string{"n2", "n4", "n5"} {
		f.confirm(n)
	}
	f.tick(t)
	for n, phase := range f.phases(t, r.Record.ID) {
		if phase != "succeeded" {
			t.Fatalf("%s = %s; want every node upgraded", n, phase)
		}
	}
}

// A first node that does not end on the target leaves the batch on one node
// at a time. One unknown at its deadline stops counting as the batch's node
// in flight, and the next node goes first in the same pass, without waiting
// out the hold; the unknown one still counts toward the platform's slots and
// holds its node, so the nodes it serves a deployment with still wait. Two
// such first nodes pause the batch. One that failed hands over at once. A
// later sighting on the target opens the batch (decision 9).
func TestABatchWhoseFirstNodeDidNotSucceedStaysOnOneNode(t *testing.T) {
	unknownFirst := func(t *testing.T, f *fixture) uint {
		r := f.create(t, "five", nil, 0)
		f.tick(t)
		f.now = f.now.Add(f.cfg.TransferTimeout + f.cfg.ConfirmTimeout + time.Second)
		f.tick(t)
		if i := f.item(t, r.Record.ID, "n1"); i.Phase != "unconfirmed" || i.VerifiedAt != nil {
			t.Fatalf("n1 = %+v; want it unknown and still held", i)
		}
		return r.Record.ID
	}
	t.Run("unknown at its deadline", func(t *testing.T) {
		f := newSlotsFixture(t, 5, true, 3)
		run := unknownFirst(t, f)
		if got := f.inFlight(t, run); got != "n2" {
			t.Fatalf("in flight = %q; want n2 going first at n1's deadline", got)
		}
		if w := f.waitOf(t, run, "n3"); w == nil || w.Code != WaitFirstNode || w.NodeUUID != "n2" {
			t.Fatalf("n3 waits for %+v; want the new first node n2", w)
		}
		if holders, err := f.st.AgentUpgradeSlotHolders(f.s.heldSince()); err != nil || len(holders) != 2 || holders[0].NodeUUID != "n1" {
			t.Fatalf("holders = %+v, %v; want the unknown n1 still counted beside n2", holders, err)
		}
		if r, err := f.st.AgentUpgradeRun(run); err != nil || r.PauseReason != "" {
			t.Fatalf("run = %+v, %v; one unknown first node must not pause the batch", r, err)
		}
	})
	t.Run("its node and its conflicts still wait", func(t *testing.T) {
		f := newSlotsFixture(t, 5, true, 3)
		f.servesOn(t, "n1", "a1", 1)
		f.servesOn(t, "n2", "a2", 1)
		run := unknownFirst(t, f)
		if got := f.inFlight(t, run); got != "n3" {
			t.Fatalf("in flight = %q; want n3 first, n2 held back by the unknown n1", got)
		}
		if w := f.waitOf(t, run, "n2"); w == nil || w.Code != WaitFirstNode || w.NodeUUID != "n3" {
			t.Fatalf("n2 waits for %+v; want the first node n3, which precedes its conflict", w)
		}
	})
	t.Run("two unknown first nodes pause the batch", func(t *testing.T) {
		f := newSlotsFixture(t, 5, true, 3)
		run := unknownFirst(t, f)
		f.now = f.now.Add(f.cfg.TransferTimeout + f.cfg.ConfirmTimeout + time.Second)
		f.tick(t)
		r, err := f.st.AgentUpgradeRun(run)
		if err != nil || r.PauseReason != PauseRepeatedUnknownOutcome {
			t.Fatalf("run = %+v, %v; want it paused after two unknown first nodes", r, err)
		}
		if p := f.phases(t, run); p["n2"] != "unconfirmed" || p["n3"] != "queued" || f.tr.count() != 2 {
			t.Fatalf("phases = %v calls = %v; want nothing dispatched after the pause", p, f.tr.callList())
		}
	})
	t.Run("seen on the target later", func(t *testing.T) {
		f := newSlotsFixture(t, 5, true, 3)
		run := unknownFirst(t, f)
		f.tr.set("n1", Connection{SessionID: "late-n1", Version: "target", Ready: true, Caps: []string{proto.CapUpgradePush}})
		f.tick(t)
		if got := f.inFlight(t, run); got != "n2,n3,n4" {
			t.Fatalf("in flight = %q; want the batch open once n1 was seen on the target", got)
		}
	})
	t.Run("failed", func(t *testing.T) {
		f := newSlotsFixture(t, 5, true, 3)
		r := f.create(t, "five", nil, 0)
		f.tr.failFor = map[string]error{"n1": &RejectedError{Detail: "the agent refused the binary"}}
		f.tick(t)
		if i := f.item(t, r.Record.ID, "n1"); i.Phase != "failed" {
			t.Fatalf("n1 = %+v; want it failed", i)
		}
		f.tick(t)
		if got := f.inFlight(t, r.Record.ID); got != "n2" || f.tr.count() != 2 {
			t.Fatalf("in flight = %q calls = %v; want the next node alone after a failed first node", got, f.tr.callList())
		}
	})
}

// A node no longer eligible at its turn is skipped, as serially: it takes no
// slot and is not the first node, so the next node becomes the first node in
// the same pass. A continued batch is a new batch, which starts again from a
// first node (decision 9).
func TestSkippedNodesAreNotTheFirstNodeAndAContinuedBatchStartsOver(t *testing.T) {
	f := newSlotsFixture(t, 4, true, 3)
	f.tr.mu.Lock()
	delete(f.tr.connections, "n1")
	f.tr.mu.Unlock()
	r := f.create(t, "four", []string{"n2", "n3", "n4"}, 0)
	f.tr.mu.Lock()
	delete(f.tr.connections, "n2")
	f.tr.mu.Unlock()
	f.tick(t)
	if p := f.phases(t, r.Record.ID); p["n2"] != "skipped" || p["n3"] != "waiting_registration" || p["n4"] != "queued" {
		t.Fatalf("phases = %v; want n2 skipped and n3 the first node", p)
	}
	if err := f.st.PauseAgentUpgrade(r.Record.ID, "artifact_unavailable"); err != nil {
		t.Fatal(err)
	}
	f.confirm("n3")
	f.tick(t)
	continued := f.create(t, "continued", []string{"n4"}, r.Record.ID)
	if continued.Record.SourceRunID != r.Record.ID {
		t.Fatalf("continued = %+v", continued.Record)
	}
	opened, err := f.st.AgentUpgradeRunsWithSuccess([]uint{r.Record.ID, continued.Record.ID})
	if err != nil || !opened[r.Record.ID] || opened[continued.Record.ID] {
		t.Fatalf("opened = %v, %v; want the continued batch to start over", opened, err)
	}
}

// Nodes a deployment sits on — replicas spread over nodes, the ranks of a
// multi-node group, PD role units, or the nodes a stopped multi-node
// deployment is stored on without an instance — are never in slots
// together; an unrelated node goes meanwhile, and the waiting node goes once
// its sibling is confirmed (decision 2).
func TestNodesOfOneDeploymentAreNeverInSlotsTogether(t *testing.T) {
	shapes := map[string]func(*store.Instance){
		"replicas": func(*store.Instance) {},
		"ranks": func(i *store.Instance) {
			i.DistGroup, i.NNodes = "group-7", 2
			if i.UUID == "b" {
				i.DistRole, i.NodeRank, i.Headless, i.APIPort = "follower", 1, true, 0
			} else {
				i.DistRole = "leader"
			}
		},
		"pd": func(i *store.Instance) {
			i.Role = "prefill"
			if i.UUID == "b" {
				i.Role = "decode"
			}
		},
	}
	setups := map[string]func(t *testing.T, f *fixture){
		"stored nodes without instances": func(t *testing.T, f *fixture) {
			n2, _ := f.st.NodeByUUID("n2")
			n3, _ := f.st.NodeByUUID("n3")
			model, err := f.st.UpsertModel(&store.Model{Source: "huggingface", SourceID: "org/stopped", Revision: "main", Name: "stopped"})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := createDeployment(f.st, &store.Deployment{ModelID: model.ID, NodeID: n2.ID, NodeIDs: fmt.Sprintf("[%d,%d]", n2.ID, n3.ID), NNodes: 2, ServedName: "stopped", Engine: "vllm", State: "stopped"}); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, shape := range shapes {
		setups[name] = func(t *testing.T, f *fixture) {
			f.instanceOn(t, "n2", "a", 7, shape)
			f.instanceOn(t, "n3", "b", 7, shape)
		}
	}
	for name, setup := range setups {
		t.Run(name, func(t *testing.T) {
			f := newSlotsFixture(t, 4, true, 3)
			setup(t, f)
			r := f.create(t, "shared", nil, 0)
			f.pastFirstNode(t, r.Record.ID, "n1")
			if got := f.inFlight(t, r.Record.ID); got != "n2,n4" {
				t.Fatalf("in flight = %q; want n2 and the unrelated n4, not n3", got)
			}
			if w := f.waitOf(t, r.Record.ID, "n3"); w == nil || *w != (Wait{Code: WaitConflictsWith, RunID: r.Record.ID, NodeUUID: "n2", Name: "n2"}) {
				t.Fatalf("n3 waits for %+v; want n2, which serves its deployment", w)
			}
			f.confirm("n4")
			f.tick(t)
			if p := f.phases(t, r.Record.ID); p["n3"] != "queued" {
				t.Fatalf("n3 = %s with n2 still in flight; want it queued", p["n3"])
			}
			f.confirm("n2")
			f.tick(t)
			if got := f.inFlight(t, r.Record.ID); got != "n3" {
				t.Fatalf("in flight = %q; want n3 once n2 was confirmed", got)
			}
		})
	}
}

// The circuit breaker goes by the order nodes settle, not the order they
// started (decision 9). n2, n3 and n4 start in that order; n4 settles
// unknown, then n2 succeeds, then n3 settles unknown. By start order the two
// last of the settled nodes are n3 and n4, both unknown, which would pause
// the batch; by settlement order they are n2 (succeeded) and n3, so the
// batch goes on.
func TestTheCircuitBreakerGoesBySettlementOrder(t *testing.T) {
	f := newSlotsFixture(t, 4, true, 3)
	r := f.create(t, "four", nil, 0)
	f.pastFirstNode(t, r.Record.ID, "n1")
	if got := f.inFlight(t, r.Record.ID); got != "n2,n3,n4" {
		t.Fatalf("in flight = %q", got)
	}
	deadline := func(uuid string, at time.Time) {
		t.Helper()
		if _, err := f.st.UpdateAgentUpgradeItem(f.item(t, r.Record.ID, uuid).ID, []string{"waiting_registration"}, map[string]any{"deadline_at": at}); err != nil {
			t.Fatal(err)
		}
	}
	base := f.now
	deadline("n4", base.Add(time.Hour))
	deadline("n3", base.Add(2*time.Hour))
	deadline("n2", base.Add(3*time.Hour))
	f.now = base.Add(time.Hour + time.Second)
	f.tick(t) // n4 unknown
	f.now = f.now.Add(time.Minute)
	f.confirm("n2")
	f.tick(t) // n2 succeeds
	f.now = base.Add(2*time.Hour + time.Second)
	f.tick(t) // n3 unknown
	if p := f.phases(t, r.Record.ID); p["n2"] != "succeeded" || p["n3"] != "unconfirmed" || p["n4"] != "unconfirmed" {
		t.Fatalf("phases = %v", p)
	}
	if run, err := f.st.AgentUpgradeRun(r.Record.ID); err != nil || run.PauseReason != "" {
		t.Fatalf("run = %+v, %v; the last two settled were a success and an unknown", run, err)
	}
}

// A batch can be created while upgrades hold slots: only another batch's
// queue refuses it, and its nodes wait in the queue (decision 7). A
// single-node upgrade is refused by the queue the same way, and once
// created shares the slots.
func TestABatchIsRefusedOnlyByAnotherQueue(t *testing.T) {
	f := newSlotsFixture(t, 5, true, 2)
	batch := f.create(t, "batch", []string{"n1", "n2", "n3", "n4"}, 0)
	f.pastFirstNode(t, batch.Record.ID, "n1")
	if got := f.inFlight(t, batch.Record.ID); got != "n2,n3" {
		t.Fatalf("in flight = %q", got)
	}
	if _, err := f.s.UpgradeNode(context.Background(), "n5", "admin"); err == nil {
		t.Fatal("a single-node upgrade was created beside another batch's queue")
	}
	f.confirm("n2")
	f.tick(t)
	if got := f.inFlight(t, batch.Record.ID); got != "n3,n4" {
		t.Fatalf("in flight = %q; want the batch's last node dispatched", got)
	}
	single, err := f.s.UpgradeNode(context.Background(), "n5", "admin")
	if err != nil {
		t.Fatalf("single-node upgrade beside upgrades in flight and no queue = %v", err)
	}
	f.tick(t)
	if w := f.waitOf(t, single.Record.ID, "n5"); w == nil || w.Code != WaitSlotsFull {
		t.Fatalf("n5 waits for %+v; want a slot of the shared pool", w)
	}
	f.confirm("n3")
	f.tick(t)
	if i := f.item(t, single.Record.ID, "n5"); !activePhase(i.Phase) {
		t.Fatalf("n5 = %+v; want it dispatched into n3's slot", i)
	}
}
