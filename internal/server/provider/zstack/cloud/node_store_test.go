package cloud

import (
	"testing"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

func TestNewNodeStoreNilReturnsNil(t *testing.T) {
	if got := NewNodeStore(nil); got != nil {
		t.Fatalf("NewNodeStore(nil) = %#v, want nil", got)
	}
}

func TestNodeStoreNodeWithGPUsExcludesUnownedCards(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, "node_store_owned_gpus"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	node := store.Node{UUID: "cloud-owned-gpus", State: store.NodeStateOnline, GPUCount: 1, MemTotalKB: 64 << 20}
	if err := st.DB().Create(&node).Error; err != nil {
		t.Fatal(err)
	}
	cards := []store.GPU{
		{NodeID: node.ID, Index: 0, PCIeBDF: "0000:01:00.0", Ownership: accelerator.CardOwnedByNode},
		{NodeID: node.ID, Index: 1, PCIeBDF: "0000:02:00.0", Ownership: accelerator.CardPassedThrough},
		{NodeID: node.ID, Index: 2, PCIeBDF: "0000:03:00.0", Ownership: accelerator.CardWithoutDriver},
		{NodeID: node.ID, Index: 3, PCIeBDF: "0000:04:00.0", Ownership: accelerator.CardHeldElsewhere},
	}
	for i := range cards {
		if err := st.DB().Create(&cards[i]).Error; err != nil {
			t.Fatal(err)
		}
	}

	got, err := NewNodeStore(st.CloudDriverRepo()).NodeWithGPUs(node.UUID)
	if err != nil {
		t.Fatalf("NodeWithGPUs: %v", err)
	}
	if len(got.GPUs) != 1 || got.GPUs[0].Index != 0 || got.GPUs[0].PCIeBDF != "0000:01:00.0" {
		t.Fatalf("NodeWithGPUs returned %+v, want only owned card index 0", got.GPUs)
	}
	if _, ok := got.GPUByIndex(1); ok {
		t.Fatal("passed-through card must not be visible through GPUByIndex")
	}
}
