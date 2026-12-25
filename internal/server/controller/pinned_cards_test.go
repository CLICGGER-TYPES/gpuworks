package controller

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/scheduler"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// A PD unit an operator pinned to a card another deployment holds waits for
// it, and its refusal says which card and who holds it, not only how many
// free cards there are; the unit that pinned nothing takes the free card.
func TestAPinnedPDCardTakenNamesItsHolder(t *testing.T) {
	f := newPDFixture(t, "pinned-holder", twoPrefillOneDecode)
	n1 := f.nodes["n1"]
	other, err := createTestDeployment(t, f.st, &store.Deployment{Name: "chat-bot", ModelID: f.dep.ModelID, NodeID: n1.ID, ServedName: "chat-bot", Engine: "vllm", State: "active", Replicas: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.CreateInstance(&store.Instance{UUID: "chat-bot-1", DeploymentID: other.ID, NodeID: n1.ID, State: proto.InstRunning, GPUIndexes: "[0]"}); err != nil {
		t.Fatal(err)
	}
	insts := f.reconcile(t)
	for _, inst := range insts {
		if inst.Role == "prefill" && strings.Contains(inst.GPUIndexes, "0") {
			t.Fatalf("the pinned prefill started on the taken card: %+v", inst)
		}
	}
	events := eventCodes(t, f.st, f.dep.ID, store.EventDeploymentUnschedulable)
	var found bool
	for _, event := range events {
		reason, _ := event["scheduler"].(map[string]any)
		if reason["code"] != scheduler.ReasonPinnedGPUsUnavailable {
			continue
		}
		if event["role"] != "prefill" || event["unit"] != float64(0) || event["node"] != n1.UUID {
			t.Errorf("event = %v, want prefill unit 0 on %s", event, n1.UUID)
		}
		params, _ := reason["params"].(map[string]any)
		want := map[string]any{"node": n1.DisplayName(), "gpus": []any{float64(0)}, "holders": []any{map[string]any{"deployment": "chat-bot", "state": "running"}}}
		if !reflect.DeepEqual(params, want) {
			t.Fatalf("params = %v, want %v", params, want)
		}
		found = true
	}
	if !found {
		t.Fatalf("events = %v, want pinned_gpus_unavailable", events)
	}
}

// pinnedSingleNode is a one-node pool with two cards, a deployment pinned by
// its operator to card 0 of it, and another deployment whose instance holds
// card 0 in state.
func pinnedSingleNode(t *testing.T, name, state string, sleepLevel int) (*Controller, *store.Store, *store.Deployment, *store.Node) {
	t.Helper()
	st, hub, nodes, model := poolFixture(t, name, 1, 2)
	node := nodes[0]
	holder, err := createTestDeployment(t, st, &store.Deployment{Name: "qa-holder", ModelID: model.ID, NodeID: node.ID, ServedName: "qa-holder", Engine: "vllm", State: "active", Replicas: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateInstance(&store.Instance{UUID: "qa-holder-1", DeploymentID: holder.ID, NodeID: node.ID, State: state, SleepLevel: sleepLevel, GPUIndexes: "[0]"}); err != nil {
		t.Fatal(err)
	}
	dep, err := createTestDeploymentWithRequirements(t, st, &store.Deployment{
		Name: "qa-pinned", ModelID: model.ID, NodeID: node.ID, ServedName: "qa-pinned", Engine: "vllm",
		Placement: `{"gpus":[0],"tp":1}`, QuickParams: `{"max_model_len":512}`, Replicas: 1,
	}, map[string][]string{"gpuworks.ai/node": {node.UUID}})
	if err != nil {
		t.Fatal(err)
	}
	return New(st, hub, nil), st, dep, node
}

// A single-node deployment pinned to a card another deployment holds says
// so: the node, the card, and the holder with the state of its instance
// there - not the pool's count of free cards, which reads as if the node
// were full while its other card is idle (GWKS-507). The record is written
// once per window: the next pass, refused the same way, writes nothing.
func TestAPinnedReplicaNamesTheDeploymentHoldingItsCard(t *testing.T) {
	c, st, dep, node := pinnedSingleNode(t, "pinned_single_starting", proto.InstStarting, 0)
	if err := c.reconcileDeployment(context.Background(), dep.ID); err != nil {
		t.Fatal(err)
	}
	if insts, _ := st.InstancesForDeployment(dep.ID); len(insts) != 0 {
		t.Fatalf("the pinned replica started on its taken card: %+v", insts)
	}
	events := eventCodes(t, st, dep.ID, store.EventDeploymentUnschedulable)
	want := []map[string]any{{"scheduler": map[string]any{"code": "pinned_gpus_unavailable", "params": map[string]any{
		"node": node.DisplayName(), "gpus": []any{float64(0)}, "holders": []any{map[string]any{"deployment": "qa-holder", "state": "starting"}},
	}}}}
	if !reflect.DeepEqual(events, want) {
		got, _ := json.Marshal(events)
		t.Fatalf("events = %s", got)
	}
	if err := c.reconcileDeployment(context.Background(), dep.ID); err != nil {
		t.Fatal(err)
	}
	if again := eventCodes(t, st, dep.ID, store.EventDeploymentUnschedulable); len(again) != 1 {
		t.Fatalf("a repeat of the same refusal was written again: %v", again)
	}
}

// Cards are shared by every tenant, but a pinned deployment's refusal names
// only its own tenant's holders (ADR 0099 decision 7): another tenant's are
// counted in other_tenants by deployment - two of its instances on the card
// count once - and its name is not in the record. When every holder is
// another tenant's the reason stands, with no holder named.
//
//	CGO_ENABLED=0 go test -tags tenantguard -run 'TestAPinnedReplicaNamesOnlyItsTenantsHolders' ./internal/server/controller/
func TestAPinnedReplicaNamesOnlyItsTenantsHolders(t *testing.T) {
	for _, tc := range []struct {
		name        string
		ownHolder   bool
		wantHolders []any
	}{
		{"with a holder of its own tenant", true, []any{map[string]any{"deployment": "qa-holder", "state": "starting"}}},
		{"held only by another tenant", false, []any{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, hub, nodes, model := poolFixture(t, "pinned_tenant", 1, 2)
			node := nodes[0]
			if tc.ownHolder {
				holder, err := createTestDeployment(t, st, &store.Deployment{Name: "qa-holder", ModelID: model.ID, NodeID: node.ID, ServedName: "qa-holder", Engine: "vllm", State: "active", Replicas: 1})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := st.CreateInstance(&store.Instance{UUID: "qa-holder-1", DeploymentID: holder.ID, NodeID: node.ID, State: proto.InstStarting, GPUIndexes: "[0]"}); err != nil {
					t.Fatal(err)
				}
			}
			dep, err := createTestDeploymentWithRequirements(t, st, &store.Deployment{
				Name: "qa-pinned", ModelID: model.ID, NodeID: node.ID, ServedName: "qa-pinned", Engine: "vllm",
				Placement: `{"gpus":[0],"tp":1}`, QuickParams: `{"max_model_len":512}`, Replicas: 1,
			}, map[string][]string{"gpuworks.ai/node": {node.UUID}})
			if err != nil {
				t.Fatal(err)
			}
			if err := st.DB().Create(&store.Tenant{ID: 2, Slug: "second", Name: "Second"}).Error; err != nil {
				t.Fatal(err)
			}
			carol, _, err := st.InTenant(2).CreateExternalUser("carol", "acme", "corp:9")
			if err != nil {
				t.Fatal(err)
			}
			theirs, err := createTestDeployment(t, st, &store.Deployment{TenantID: 2, OwnerAccountID: carol.ID, Name: "their-secret", ModelID: model.ID, NodeID: node.ID, ServedName: "their-secret", Engine: "vllm", State: "active", Replicas: 2})
			if err != nil {
				t.Fatal(err)
			}
			for _, uuid := range []string{"their-secret-1", "their-secret-2"} {
				if _, err := st.CreateInstance(&store.Instance{UUID: uuid, DeploymentID: theirs.ID, NodeID: node.ID, State: proto.InstRunning, GPUIndexes: "[0]"}); err != nil {
					t.Fatal(err)
				}
			}
			c := New(st, hub, nil)
			if err := c.reconcileDeployment(context.Background(), dep.ID); err != nil {
				t.Fatal(err)
			}
			events := eventCodes(t, st, dep.ID, store.EventDeploymentUnschedulable)
			want := []map[string]any{{"scheduler": map[string]any{"code": "pinned_gpus_unavailable", "params": map[string]any{
				"node": node.DisplayName(), "gpus": []any{float64(0)}, "holders": tc.wantHolders, "other_tenants": float64(1),
			}}}}
			if got, _ := json.Marshal(events); !reflect.DeepEqual(events, want) || strings.Contains(string(got), "their-secret") {
				t.Fatalf("events = %s", got)
			}
		})
	}
}

// A holder asleep on the pinned card is named as asleep, so the operator
// knows the card is waiting on a sleeper rather than on a starting engine.
func TestAPinnedReplicaNamesASleepingHolder(t *testing.T) {
	c, st, dep, _ := pinnedSingleNode(t, "pinned_single_sleeping", proto.InstRunning, 1)
	if err := c.reconcileDeployment(context.Background(), dep.ID); err != nil {
		t.Fatal(err)
	}
	event, found, err := st.LatestScheduleEvent(dep.ID)
	if err != nil || !found {
		t.Fatalf("event found=%v err=%v", found, err)
	}
	if !strings.Contains(event.Data, `"code":"pinned_gpus_unavailable"`) || !strings.Contains(event.Data, `"holders":[{"deployment":"qa-holder","state":"sleeping"}]`) {
		t.Fatalf("event = %s", event.Data)
	}
}

// countHolderReads counts the reads pinnedGPUsRefusal makes to name the
// holders of pinned cards: the node's instances, then the holders' names.
func countHolderReads(t *testing.T, st *store.Store) *holderReads {
	t.Helper()
	reads := &holderReads{}
	const name = "test:count_holder_reads"
	err := st.DB().Callback().Query().Before("gorm:query").Register(name, func(tx *gorm.DB) {
		switch tx.Statement.Table {
		case "instances":
			reads.instances++
		case "deployments":
			reads.deployments++
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.DB().Callback().Query().Remove(name) })
	return reads
}

type holderReads struct{ instances, deployments int }

// The holders of pinned cards are read only when the refusal is written:
// two refusals inside one window read them once, through the production
// recordPinnedRefusal; once the window has passed the refusal is written
// again and they are read again. A pinned card nobody else holds keeps the
// scheduler's reason.
func TestPinnedRefusalReadsTheHoldersOnlyWhenItWrites(t *testing.T) {
	c, st, dep, registered := pinnedSingleNode(t, "pinned_rewrite_lazily", proto.InstStarting, 0)
	node, err := st.NodeWithGPUs(registered.UUID)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	c.now = func() time.Time { return now }
	noFit := scheduler.Reason{Code: scheduler.ReasonPoolNoFit, Params: map[string]any{"first": scheduler.ReasonNoFreeGPU}}
	pin := pinnedCards{node: node, gpus: []int{0}, refusal: scheduler.Reason{Code: scheduler.ReasonNoFreeGPU}}

	reads := countHolderReads(t, st)
	c.recordPinnedRefusal(dep, noFit, nil, pin)
	now = now.Add(time.Second)
	c.recordPinnedRefusal(dep, noFit, nil, pin)
	if *reads != (holderReads{instances: 1, deployments: 1}) {
		t.Fatalf("holder reads = %+v, want one of each for two refusals in one window", *reads)
	}
	got := eventCodes(t, st, dep.ID, store.EventDeploymentUnschedulable)
	if len(got) != 1 || got[0]["scheduler"].(map[string]any)["code"] != scheduler.ReasonPinnedGPUsUnavailable {
		t.Fatalf("events = %v", got)
	}

	now = now.Add(st.DeploymentPolicy().PendingTimeout())
	c.recordPinnedRefusal(dep, noFit, nil, pin)
	if reads.instances != 2 {
		t.Fatalf("holder reads = %+v, want a second read once the window passed", *reads)
	}
	if got := eventCodes(t, st, dep.ID, store.EventDeploymentUnschedulable); len(got) != 2 {
		t.Fatalf("events after the window = %v", got)
	}

	// Card 1 is held by nobody: naming its holders finds none and the
	// scheduler's reason stands.
	if named := c.pinnedGPUsRefusal(dep, pinnedCards{node: node, gpus: []int{1}, refusal: scheduler.Reason{Code: scheduler.ReasonNoFreeGPU}}); named != nil {
		t.Fatalf("a free pinned card was named held: %+v", named)
	}
}

// Only a refusal for want of free cards, of cards healthy and inside the
// platform, can be the pin being held; any other keeps its own reason
// without a read.
func TestPinnedCardsMayBeHeldOnlyForWantOfFreeCards(t *testing.T) {
	st, _, nodes, _ := poolFixture(t, "pinned_may_be_held", 1, 2)
	node, err := st.NodeWithGPUs(nodes[0].UUID)
	if err != nil {
		t.Fatal(err)
	}
	foreign := *node
	foreign.GPUs = append([]store.GPU(nil), node.GPUs...)
	foreign.GPUs[0].ForeignProcesses = `[{"pid":7}]`
	cases := []struct {
		name string
		pin  pinnedCards
		want bool
	}{
		{"no free gpu", pinnedCards{node: node, gpus: []int{0}, refusal: scheduler.Reason{Code: scheduler.ReasonNoFreeGPU}}, true},
		{"insufficient empty", pinnedCards{node: node, gpus: []int{0}, refusal: scheduler.Reason{Code: scheduler.ReasonInsufficientEmptyGPUs}}, true},
		{"memory", pinnedCards{node: node, gpus: []int{0}, refusal: scheduler.Reason{Code: scheduler.ReasonNoFit}}, false},
		{"nothing pinned", pinnedCards{node: node, refusal: scheduler.Reason{Code: scheduler.ReasonNoFreeGPU}}, false},
		{"card held outside the platform", pinnedCards{node: &foreign, gpus: []int{0}, refusal: scheduler.Reason{Code: scheduler.ReasonNoFreeGPU}}, false},
		{"other card held outside the platform", pinnedCards{node: &foreign, gpus: []int{1}, refusal: scheduler.Reason{Code: scheduler.ReasonNoFreeGPU}}, true},
		{"no node", pinnedCards{gpus: []int{0}, refusal: scheduler.Reason{Code: scheduler.ReasonNoFreeGPU}}, false},
	}
	for _, tc := range cases {
		if got := tc.pin.mayBeHeld(); got != tc.want {
			t.Errorf("%s: mayBeHeld = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// GWKS-572: a deployment pinned to one whole card with two replicas starts
// the one the card holds, and the other says why it never will - the cards,
// how many replicas they hold and how many were asked for - instead of a
// pool_no_fit that reads as if the node were busy.
func TestReplicasPastThePinnedCardsSayTheyNeverFit(t *testing.T) {
	st, hub, nodes, model := poolFixture(t, "pinned_too_few", 1, 2)
	node := nodes[0]
	dep, err := createTestDeploymentWithRequirements(t, st, &store.Deployment{
		Name: "qa-scaled", ModelID: model.ID, NodeID: node.ID, ServedName: "qa-scaled", Engine: "vllm",
		Placement: `{"gpus":[0],"tp":1}`, QuickParams: `{"max_model_len":512}`, Replicas: 2,
	}, map[string][]string{"gpuworks.ai/node": {node.UUID}})
	if err != nil {
		t.Fatal(err)
	}
	c := New(st, hub, nil)
	for range 2 {
		if err := c.reconcileDeployment(context.Background(), dep.ID); err != nil {
			t.Fatal(err)
		}
	}
	if got := replicaNodes(t, st, dep.ID); got[node.ID] != 1 {
		t.Fatalf("replicas on the node = %v, want the one its pinned card holds", got)
	}
	events := eventCodes(t, st, dep.ID, store.EventDeploymentUnschedulable)
	want := []map[string]any{{"scheduler": map[string]any{"code": "pinned_gpus_too_few", "params": map[string]any{
		"node": node.DisplayName(), "gpus": []any{float64(0)}, "per_replica": float64(1), "replicas": float64(2), "maximum": float64(1),
	}}}}
	if !reflect.DeepEqual(events, want) {
		got, _ := json.Marshal(events)
		t.Fatalf("events = %s", got)
	}
}

// TestTwoWaitingPDUnitsDoNotAlternateRefusals verifies that when two PD units
// wait across repeated reconcile passes (either both waiting on pinned cards
// on the same node, or an earlier waiting unit followed by a pinned unit),
// the controller does not alternate schedule events every refusalChangeFloor.
func TestTwoWaitingPDUnitsDoNotAlternateRefusals(t *testing.T) {
	t.Run("two pinned units on same node", func(t *testing.T) {
		bothPinned := func(n1, n2 string) string {
			return `{"pd":{"mode":"vllm-nixl","roles":{"prefill":{"tp":1,"units":[{"node_uuid":"` + n1 + `","gpus":[0]},{"node_uuid":"` + n1 + `","gpus":[1]}]},"decode":{"tp":1,"units":[{"node_uuid":"` + n2 + `"}]}}}}`
		}
		f := newPDFixture(t, "pinned-two-same-node", bothPinned)
		n1 := f.nodes["n1"]
		other, err := createTestDeployment(t, f.st, &store.Deployment{Name: "holder-all", ModelID: f.dep.ModelID, NodeID: n1.ID, ServedName: "holder-all", Engine: "vllm", State: "active", Replicas: 1})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.st.CreateInstance(&store.Instance{UUID: "holder-0", DeploymentID: other.ID, NodeID: n1.ID, State: proto.InstRunning, GPUIndexes: "[0]"}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.st.CreateInstance(&store.Instance{UUID: "holder-1", DeploymentID: other.ID, NodeID: n1.ID, State: proto.InstRunning, GPUIndexes: "[1]"}); err != nil {
			t.Fatal(err)
		}
		now := time.Now()
		f.ctrl.now = func() time.Time { return now }
		for range 4 {
			f.reconcile(t)
			now = now.Add(refusalChangeFloor + 5*time.Second)
		}
		events := eventCodes(t, f.st, f.dep.ID, store.EventDeploymentUnschedulable)
		if len(events) != 1 {
			t.Fatalf("events = %d (%v), want 1 within the window", len(events), events)
		}
	})

	t.Run("earlier waiting unit and later pinned unit", func(t *testing.T) {
		f := newPDFixture(t, "waiting-and-pinned", twoPrefillOneDecode)
		n1, n2 := f.nodes["n1"], f.nodes["n2"]
		other, err := createTestDeployment(t, f.st, &store.Deployment{Name: "holder-p0", ModelID: f.dep.ModelID, NodeID: n1.ID, ServedName: "holder-p0", Engine: "vllm", State: "active", Replicas: 1})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.st.CreateInstance(&store.Instance{UUID: "holder-p0-1", DeploymentID: other.ID, NodeID: n1.ID, State: proto.InstRunning, GPUIndexes: "[0]"}); err != nil {
			t.Fatal(err)
		}
		f.hub.online[n2.UUID] = false
		now := time.Now()
		f.ctrl.now = func() time.Time { return now }
		for range 4 {
			f.reconcile(t)
			now = now.Add(refusalChangeFloor + 5*time.Second)
		}
		events := eventCodes(t, f.st, f.dep.ID, store.EventDeploymentUnschedulable)
		if len(events) != 1 {
			t.Fatalf("events = %d (%v), want 1 without 10s alternation", len(events), events)
		}
	})
}
