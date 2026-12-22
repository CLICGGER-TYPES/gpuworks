package controller

import (
	"context"
	"fmt"
	"strconv"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/network"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/scheduler"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// The plan's alias cache fact must agree with delivery when an official row
// carries the same digest declaration. Delivery keys presence by the ordinary
// ResolveImageRef row; planning must use that same row instead of the official
// declaration row.
func TestPlanAndDeliveryAgreeOnTheAliasCacheIdentity(t *testing.T) {
	const (
		ref    = "gpuworks/gpuworks-runner:xre5.0.21.46-vllm0.25.1-r1"
		digest = "sha256:33d94768ff9a895bdc8874cae09940aede1b0e88218e52ed52231b8f86a91beb"
		pin    = "mirror.example/team/xre@" + digest
	)
	st, err := store.Open(memdb.DSN(t, "controller_alias_delivery"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	node, err := st.RegisterNode("alias-delivery-node", store.HashToken("token"), "alias-delivery-node")
	if err != nil {
		t.Fatal(err)
	}
	holder, err := st.RegisterNode("alias-delivery-holder", store.HashToken("holder"), "alias-delivery-holder")
	if err != nil {
		t.Fatal(err)
	}
	for i, n := range []*store.Node{node, holder} {
		if err := st.DB().Model(n).Update("network_inventory", managementInventoryJSON(t, "10.9.0."+strconv.Itoa(i+1))).Error; err != nil {
			t.Fatal(err)
		}
	}
	node, err = st.NodeWithGPUs(node.UUID)
	if err != nil {
		t.Fatal(err)
	}
	holder, err = st.NodeByUUID(holder.UUID)
	if err != nil {
		t.Fatal(err)
	}
	node.RuntimeDriver = "docker"
	node.PathUsage = `[{"kind":"models","path":"/models","available_bytes":5000000000,"total_bytes":10000000000},{"kind":"docker","path":"/var/lib/docker","available_bytes":4294967296,"total_bytes":10000000000}]`
	node.GPUs = []store.GPU{{Index: 0, MemoryTotal: 80 << 30, Vendor: "nvidia", ArchID: "sm_80", ComputeCapability: "8.0"}}
	official, err := st.UpsertImage(&store.Image{
		ImageRef: ref, Source: "official", Engine: "vllm", Enabled: true, RegistryDigest: digest,
		KVMemoryTier: "unsupported", KVDiskTier: "unsupported", SizeBytes: 12 << 30,
	})
	if err != nil {
		t.Fatal(err)
	}
	alias, err := st.UpsertImage(&store.Image{
		ImageRef: "mirror.example/team/xre:r1", Source: "custom", Engine: "vllm", Enabled: true, AutoSelect: "manual",
		RegistrySources: fmt.Sprintf(`[%q]`, pin), SizeBytes: 8 << 30,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertImageNode(&store.ImageNode{ImageID: alias.ID, ImageVersionID: alias.ID, NodeID: holder.ID, State: store.ImageStatePresent}); err != nil {
		t.Fatal(err)
	}
	model, err := st.UpsertModel(&store.Model{Source: "huggingface", SourceID: "org/fixture-0.6b", Name: "fixture", WeightBytes: 1 << 30, Arch: "qwen3"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertModelFile(&store.ModelFile{ModelID: model.ID, NodeID: node.ID, State: proto.MFPresent, Path: "/models/fixture"}); err != nil {
		t.Fatal(err)
	}
	selection, err := deploy.DecodeCatalogSelection([]byte(`{"engine":"vllm","spec_name":"plain","spec_source":"upstream"}`))
	if err != nil {
		t.Fatal(err)
	}
	dep, err := createTestDeployment(t, st, &store.Deployment{
		Name: "alias-delivery", ModelID: model.ID, NodeID: node.ID, ServedName: "fixture", Engine: "vllm", State: "active",
		Image: pin, Placement: `{"tp":1,"gpus":[0]}`, QuickParams: `{"max_model_len":2048}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	hub := &copyTestHub{distributedTestHub: &distributedTestHub{online: map[string]bool{node.UUID: true, holder.UUID: true}}, st: st}
	ctrl := New(st, hub, nil)
	networks := network.New(st, network.StoreCatalog{Store: st})
	request := planning.LaunchRequest{
		Engine: "vllm", Model: model, Node: node, Selection: selection,
		Placement: planning.Placement{GPUIndexes: []int{0}}, Topology: planning.DistTopology{NNodes: 1, Role: "leader"},
		APIPort:    31000,
		ModelMount: deploy.DefaultModelMount, ServedName: "fixture", Quick: deploy.LaunchConfig{MaxModelLen: 2048},
		Source: planning.LaunchSourceFromDeployment(dep),
	}
	setPresent := func(imageID uint, present bool) {
		t.Helper()
		state := store.ImageStateAbsent
		if present {
			state = store.ImageStatePresent
		}
		if _, err := st.UpsertImageNode(&store.ImageNode{ImageID: imageID, ImageVersionID: imageID, NodeID: node.ID, State: state}); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name            string
		aliasPresent    bool
		officialPresent bool
		wantDelivery    bool
	}{
		{"alias-present-official-absent", true, false, true},
		{"alias-absent-official-present", false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setPresent(alias.ID, tc.aliasPresent)
			setPresent(official.ID, tc.officialPresent)
			delivery := ctrl.deploymentImageDelivery(context.Background(), dep, node)
			plan, err := planning.PlanLaunch(context.Background(), st, networks, request)
			if err != nil {
				t.Fatal(err)
			}
			if delivery.present != tc.wantDelivery {
				t.Fatalf("delivery present=%t, want %t", delivery.present, tc.wantDelivery)
			}
			if plan.Input.RuntimeImageCached == nil || *plan.Input.RuntimeImageCached != delivery.present {
				t.Fatalf("plan cache=%v delivery present=%t, want agreement on the alias row", plan.Input.RuntimeImageCached, delivery.present)
			}
			if plan.Input.RuntimeImageBytes != alias.SizeBytes {
				t.Fatalf("plan image bytes=%d, want alias size %d", plan.Input.RuntimeImageBytes, alias.SizeBytes)
			}
			if plan.Output.Result.OK != delivery.present {
				t.Fatalf("plan result=%+v delivery present=%t", plan.Output.Result, delivery.present)
			}
			if !delivery.present && plan.Output.Result.Message.Code != scheduler.ReasonInsufficientRuntimeDisk {
				t.Fatalf("refusal=%+v, want %s", plan.Output.Result.Message, scheduler.ReasonInsufficientRuntimeDisk)
			}
		})
	}
}
