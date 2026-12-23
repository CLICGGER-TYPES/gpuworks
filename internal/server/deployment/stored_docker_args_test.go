package deployment

import (
	"slices"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// hiddenNetworkOverrides is a row stored before the checks read the second
// option of a docker args row.
const hiddenNetworkOverrides = `{"docker_args":["--init --network=host"],"env":{"NCCL_SOCKET_IFNAME":"eth0"}}`

// Exporting a deployment as a template only reads its stored row (ADR 0129
// decision 6), so an option a write now refuses does not stop it.
func TestTemplateExportReadsAStoredRowWithAHiddenManagedOption(t *testing.T) {
	dep := &store.Deployment{ID: 1, Engine: "vllm", ContainerOverrides: hiddenNetworkOverrides}
	in, _, err := templateLaunchInput(dep, "runner:x", nil)
	if err != nil || !in.HasContainerOverrides || in.UserEnv["NCCL_SOCKET_IFNAME"] != "eth0" {
		t.Fatalf("input = %+v (%v), want the stored row read", in, err)
	}
}

// An edit that clears a transport variable the stored row carries is still
// told so when the row also has an option a write now refuses.
func TestKeepMissingTransportEnvReadsAStoredRowWithAHiddenManagedOption(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, t.Name()), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	node := &store.Node{UUID: "n1", Name: "n1"}
	mustCreateRow(t, st.DB().Create(node).Error)
	dep := &store.Deployment{Name: "d", ServedName: "d", Engine: "vllm", NodeID: node.ID, TenantID: store.DefaultTenantID, ContainerOverrides: hiddenNetworkOverrides}
	mustCreateRow(t, st.DB().Create(dep).Error)
	if !slices.Equal(dep.NodeIDList(), []uint{node.ID}) {
		t.Fatalf("nodes = %v", dep.NodeIDList())
	}
	missing := New(Deps{Store: st}).keepMissingTransportEnv(dep, []string{"n1"})
	if missing == nil || missing("NCCL_SOCKET_IFNAME") || !missing("GLOO_SOCKET_IFNAME") {
		t.Fatal("the stored NCCL_SOCKET_IFNAME is not seen, or GLOO_SOCKET_IFNAME is")
	}
}
