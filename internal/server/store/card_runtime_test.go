package store

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// A card takes work only where the node's runtime carries its vendor: the
// rule planning refuses a target with, asked of a projection.
func TestACardTakesWorkOnlyOnARuntimeItsVendorCarries(t *testing.T) {
	metax := GPU{Index: 0, Vendor: "metax", Name: "MXC550"}
	nvidia := GPU{Index: 0, Vendor: "nvidia", Name: "H100"}
	amd := GPU{Index: 0, Vendor: "amd", Name: "MI325X"}
	for _, tc := range []struct {
		name    string
		node    Node
		card    GPU
		want    bool
		missing bool
	}{
		{"MetaX on docker", Node{OS: "linux", Arch: "amd64", RuntimeDriver: "docker"}, metax, true, false},
		{"MetaX on nerdctl", Node{OS: "linux", Arch: "amd64", RuntimeDriver: "nerdctl"}, metax, false, false},
		{"MetaX with no runtime reported", Node{OS: "linux", Arch: "amd64"}, metax, false, true},
		{"NVIDIA on docker", Node{OS: "linux", Arch: "amd64", RuntimeDriver: "docker"}, nvidia, true, false},
		{"NVIDIA with no runtime reported", Node{}, nvidia, true, false},
		{"AMD with no runtime reported", Node{}, amd, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node := tc.node
			if got := node.CardTakesWork(tc.card); got != tc.want {
				t.Fatalf("CardTakesWork = %v, want %v", got, tc.want)
			}
			refusal := node.CardRuntimeRefusal(tc.card)
			if tc.want {
				if refusal != nil {
					t.Fatalf("refusal = %+v, want none", refusal)
				}
				return
			}
			if refusal == nil {
				t.Fatal("no refusal for a card the runtime does not carry")
			}
			if refusal.MissingFacts != tc.missing {
				t.Fatalf("missing facts = %v, want %v", refusal.MissingFacts, tc.missing)
			}
			if !slices.Contains(refusal.RequiredDrivers, "docker") {
				t.Fatalf("required drivers = %v, want docker among them", refusal.RequiredDrivers)
			}
		})
	}
}

// A card this node does not own is not the runtime's refusal to explain:
// ownership already keeps it out of capacity, so no runtime_refusal is
// emitted for it.
func TestCardRuntimeRefusalSkipsCardsThisNodeDoesNotOwn(t *testing.T) {
	node := Node{OS: "linux", Arch: "amd64", RuntimeDriver: "nerdctl"}
	for _, ownership := range []string{
		accelerator.CardPassedThrough,
		accelerator.CardWithoutDriver,
		accelerator.CardHeldElsewhere,
	} {
		card := GPU{Index: 0, Vendor: "metax", Name: "MXC550", Ownership: ownership, HealthStatus: "OK"}
		if refusal := node.CardRuntimeRefusal(card); refusal != nil {
			t.Fatalf("ownership %q refusal = %+v, want none", ownership, refusal)
		}
		if node.CardTakesWork(card) {
			t.Fatalf("ownership %q takes work, want no", ownership)
		}
	}
	owned := GPU{Index: 0, Vendor: "metax", Name: "MXC550", HealthStatus: "OK"}
	if refusal := node.CardRuntimeRefusal(owned); refusal == nil {
		t.Fatal("owned card on a runtime that does not carry its vendor has no refusal")
	}
}

// An operator's allow reaches the card's own facts, not the host's runtime
// contract: planning refuses such a node whatever the card's state, so the
// projection offers no work there and no action that could not place any.
func TestAnOperatorsAllowDoesNotReachTheHostsRuntime(t *testing.T) {
	now := time.Now()
	allowed := GPU{Index: 0, Vendor: "metax", Name: "MXC550", HealthStatus: "Error", SchedulingAllowedAt: &now}
	nerdctl := Node{OS: "linux", Arch: "amd64", RuntimeDriver: "nerdctl"}
	if !allowed.CanTakeWork() {
		t.Fatal("an allowed card takes work by its own facts")
	}
	if nerdctl.CardTakesWork(allowed) {
		t.Fatal("an allowed card takes work on a runtime its vendor does not list")
	}
	stopped := GPU{Index: 0, Vendor: "metax", Name: "MXC550", SchedulingStopped: true}
	if got := fmt.Sprint(stopped.SchedulingActions()); got != "[schedulable]" {
		t.Fatalf("a stopped card's actions = %s, want the offer to make it schedulable", got)
	}
	if got := fmt.Sprint(nerdctl.CardSchedulingActions(stopped)); got != "[]" {
		t.Fatalf("actions on a runtime that does not carry the card = %s, want none", got)
	}
	healthy := GPU{Index: 0, Vendor: "metax", Name: "MXC550"}
	if got := fmt.Sprint(healthy.SchedulingActions()); got != "[stopped]" {
		t.Fatalf("a healthy card's own actions = %s, want the offer to stop it", got)
	}
	if got := fmt.Sprint(nerdctl.CardSchedulingActions(healthy)); got != "[]" {
		t.Fatalf("actions on a runtime that does not carry a healthy card = %s, want none", got)
	}
	docker := Node{OS: "linux", Arch: "amd64", RuntimeDriver: "docker"}
	if got := fmt.Sprint(docker.CardSchedulingActions(stopped)); got != "[schedulable]" {
		t.Fatalf("actions on docker = %s, want the offer", got)
	}
}

// Enabling a card the node's runtime does not carry is refused at the write
// boundary with the runtime refusal's product code, and leaves no operator
// scheduling decision on the row.
func TestEnablingACardItsRuntimeDoesNotCarryIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name    string
		runtime string
		code    string
	}{
		{"unsupported runtime", "nerdctl", proto.ErrorAcceleratorRuntimeUnsupported},
		{"unreported runtime", "", proto.ErrorAcceleratorRuntimeUnreported},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			uuid := "n-rt-" + tc.runtime
			if _, err := s.RegisterNode(uuid, HashToken(uuid), uuid); err != nil {
				t.Fatal(err)
			}
			ok := true
			cards := []proto.GPUInfo{{Index: 0, UUID: "GPU-mx", Name: "MXC550", Vendor: "metax", PCIeBDF: "0000:0f:00.0", MemoryTotalBytes: 64 << 30, Healthy: true}}
			if err := s.UpdateNodeStatus(uuid, proto.NodeStatus{GPUProbeOK: &ok, GPUs: cards, Sys: proto.SysInfo{OS: "linux", Arch: "amd64", RuntimeDriver: tc.runtime}}); err != nil {
				t.Fatal(err)
			}
			ident := accelerator.CardIdent("GPU-mx", "0000:0f:00.0")
			_, err := s.SetCardScheduling(uuid, ident, CardSchedulingSchedulable)
			if !errors.Is(err, ErrCardRuntimeRefused) {
				t.Fatalf("enable = %v, want ErrCardRuntimeRefused", err)
			}
			var product *messages.ProductError
			if !errors.As(err, &product) || product.Code() != tc.code || product.Params()["vendor"] != "MetaX" {
				t.Fatalf("refusal = %v (%+v), want code %s", err, product, tc.code)
			}
			card := cardOf(t, s, uuid, "0000:0f:00.0")
			if card.SchedulingAllowedAt != nil || card.SchedulingStopped {
				t.Fatalf("a refused enable wrote scheduling state: %+v", card)
			}
			node, err := s.NodeWithGPUs(uuid)
			if err != nil {
				t.Fatal(err)
			}
			if actions := node.CardSchedulingActions(card); len(actions) != 0 {
				t.Fatalf("actions on a runtime-refused card = %v, want none", actions)
			}
		})
	}
}

// The SQL grouping counts a card as capacity only where the node's runtime
// carries it, the same rule the in-memory projection asks.
func TestOnlineGPUGroupsCountsACardItsRuntimeDoesNotCarry(t *testing.T) {
	for _, tc := range []struct {
		runtime  string
		cards    int
		unusable int
	}{
		{"docker", 1, 0},
		{"nerdctl", 0, 1},
	} {
		t.Run(tc.runtime, func(t *testing.T) {
			s := newTestStore(t)
			uuid := "n-" + tc.runtime
			if _, err := s.RegisterNode(uuid, HashToken(uuid), uuid); err != nil {
				t.Fatal(err)
			}
			ok := true
			cards := []proto.GPUInfo{{Index: 0, UUID: "GPU-mx", Vendor: "metax", Name: "MXC550", PCIeBDF: "0000:0f:00.0", MemoryTotalBytes: 64 << 30, Healthy: true}}
			if err := s.UpdateNodeStatus(uuid, proto.NodeStatus{GPUProbeOK: &ok, GPUs: cards, Sys: proto.SysInfo{OS: "linux", Arch: "amd64", RuntimeDriver: tc.runtime}}); err != nil {
				t.Fatal(err)
			}
			if err := s.SetNodeState(uuid, NodeStateOnline); err != nil {
				t.Fatal(err)
			}
			groups, err := s.OnlineGPUGroups()
			if err != nil {
				t.Fatal(err)
			}
			if len(groups) != 1 {
				t.Fatalf("groups = %+v, want one", groups)
			}
			if groups[0].Cards != tc.cards || groups[0].Unusable != tc.unusable {
				t.Fatalf("cards = %d, unusable = %d, want %d and %d", groups[0].Cards, groups[0].Unusable, tc.cards, tc.unusable)
			}
		})
	}
}
