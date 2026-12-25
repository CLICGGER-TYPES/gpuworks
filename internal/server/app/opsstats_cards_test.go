package app

import (
	"reflect"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/opsstats"
	"gpuworks.ai/gpuworks/internal/server/rollup"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Run as make test does:
//
//	CGO_ENABLED=0 go test -tags tenantguard -run 'TestReadHeldCards|TestOpsStatsSamplesCardTime' ./internal/server/app/

// One reading of the snapshot measures every held card once, for both the
// card time of stats.db and the metered one: the instance's cards on an
// online node, a dGPU slice by its memory share (at most the whole card),
// its deployment's tenant and owner; a card owned elsewhere still counts as
// held, but is no capacity; a card of an offline or missing node is not held.
func TestReadHeldCardsMeasuresEachCardOnce(t *testing.T) {
	snap := store.GPUTimeSnapshot{
		NodeUUIDs: map[uint]string{1: "node-1"},
		Cards: []store.GPU{
			{NodeID: 1, Ident: "GPU-a", Index: 0, UUID: "GPU-a", Name: "H20", MemoryTotal: 96 << 30},
			{NodeID: 1, Ident: "GPU-b", Index: 1, UUID: "GPU-b", Name: "H20", MemoryTotal: 96 << 30, Ownership: "passthrough"},
		},
		Holdings: []store.GPUHolding{
			{DeploymentID: 17, NodeID: 1, Idents: []string{"GPU-a"}, TenantID: 1, OwnerAccountID: 4},
			{DeploymentID: 21, NodeID: 1, Idents: []string{"GPU-a", "GPU-gone"}, VRAMLimitBytes: 24 << 30, TenantID: 2, OwnerAccountID: 9},
			{DeploymentID: 22, NodeID: 1, Idents: []string{"GPU-b"}, VRAMLimitBytes: 200 << 30, TenantID: 2},
			{DeploymentID: 23, NodeID: 2, Idents: []string{"GPU-a"}, TenantID: 2},
		},
	}
	got := opsstats.ReadHeldCards(store.GPUTimeSnapshotToOpsStats(snap))
	wantModels := map[rollup.GPUKey]string{
		{NodeUUID: "node-1", GPUIndex: 0, GPUUUID: "GPU-a"}: "H20",
		{NodeUUID: "node-1", GPUIndex: 1, GPUUUID: "GPU-b"}: "H20",
	}
	if !reflect.DeepEqual(got.Models, wantModels) {
		t.Fatalf("models = %v, want %v", got.Models, wantModels)
	}
	if want := []rollup.Card{{Model: "H20", Schedulable: true}}; !reflect.DeepEqual(got.Cards, want) {
		t.Fatalf("capacity = %+v, want the card owned here only", got.Cards)
	}
	want := []rollup.CardHolding{
		{TenantID: 1, OwnerAccountID: 4, DeploymentID: 17, Cards: []rollup.HeldCard{{Model: "H20", Share: 1}}},
		{TenantID: 2, OwnerAccountID: 9, DeploymentID: 21, Cards: []rollup.HeldCard{{Model: "H20", Share: 0.25}}},
		{TenantID: 2, DeploymentID: 22, Cards: []rollup.HeldCard{{Model: "H20", Share: 1}}},
		{TenantID: 2, DeploymentID: 23},
	}
	if !reflect.DeepEqual(got.Instances, want) {
		t.Fatalf("instances = %+v\nwant %+v", got.Instances, want)
	}
}
