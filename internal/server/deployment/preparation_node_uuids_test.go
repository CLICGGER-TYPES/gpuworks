package deployment

import (
	"slices"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

type chosenNodes []uint

func (chosenNodes) ModelCopyObservation(*store.ModelFile) (proto.ModelFileStatus, bool) {
	return proto.ModelFileStatus{}, false
}

func (chosenNodes) ModelFetchRetry(*store.ModelFile) (proto.ModelFetchRetry, bool) {
	return proto.ModelFetchRetry{}, false
}
func (chosenNodes) CachePhase(store.FileRef) string             { return "" }
func (c chosenNodes) PreparationNodes(*store.Deployment) []uint { return c }
func (chosenNodes) PreparationGeneration() uint64               { return 0 }

// A deployment without an instance is prepared on the nodes the controller
// chose, else on the ones it is pinned to.
func TestPreparationNodeUUIDs(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, ""), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	nodes := []store.Node{{UUID: "pinned"}, {UUID: "chosen"}}
	if err := st.DB().Create(&nodes).Error; err != nil {
		t.Fatal(err)
	}
	dep := &store.Deployment{TenantID: store.DefaultTenantID, OwnerAccountID: 1, Name: "chat", ServedName: "chat", NodeID: nodes[0].ID}
	if err := st.DB().Create(dep).Error; err != nil {
		t.Fatal(err)
	}
	if got := NewStoreRows(st, chosenNodes{nodes[1].ID}).PreparationNodeUUIDs(dep.ID); !slices.Equal(got, []string{"chosen"}) {
		t.Fatalf("chosen = %v", got)
	}
	if got := NewStoreRows(st, nil).PreparationNodeUUIDs(dep.ID); !slices.Equal(got, []string{"pinned"}) {
		t.Fatalf("pinned = %v", got)
	}
	if got := NewStoreRows(st, nil).PreparationNodeUUIDs(dep.ID + 1); got != nil {
		t.Fatalf("a deployment that is gone = %v", got)
	}
}
