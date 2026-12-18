package controller

import (
	"context"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/scheduler"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

type materialPreparerTestHub struct {
	distributedTestHub
	prepareErr error
	prepareN   int
}

func (h *materialPreparerTestHub) PrepareRuntimeAssets([]proto.RuntimeAsset) error {
	h.prepareN++
	return h.prepareErr
}

// When a runtime-asset package is not yet on this member, persistGeneration
// records MATERIAL_NOT_ON_THIS_MEMBER on the deployment and schedules a retry
// without creating any failed instance; once the package arrives, the next
// pass launches normally (ADR 0148 decision 5).
func TestPersistGenerationRetriesMissingRuntimeAssetWithoutFailingInstance(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, "controller_material_missing_retry"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	node, err := st.RegisterNode("asset-node", store.HashToken("token"), "asset-node")
	if err != nil {
		t.Fatal(err)
	}
	model, err := st.UpsertModel(&store.Model{
		Source: "huggingface", SourceID: "acme/asset-model", Revision: "main", Name: "asset-model", WeightBytes: 1 << 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	dep, err := createTestDeployment(t, st, &store.Deployment{
		ModelID: model.ID, NodeID: node.ID, ServedName: "asset-model", Engine: "vllm", State: "active", Image: "vllm/vllm-openai:v0.10.0",
	})
	if err != nil {
		t.Fatal(err)
	}

	digest := strings.Repeat("d", 64)
	hub := &materialPreparerTestHub{
		distributedTestHub: distributedTestHub{
			online:  map[string]bool{node.UUID: true},
			updates: map[string][]proto.StateUpdate{},
		},
		prepareErr: messages.MaterialNotOnThisMember("runtime-asset", digest),
	}
	c := New(st, hub, nil)

	launch := rankLaunch{
		node: node,
		plan: planning.LaunchPlan{
			Output: planning.Output{
				Result: scheduler.Result{Plan: &scheduler.Plan{GPUIndexes: []int{0}}},
			},
			Resolved: deploy.ResolvedLaunch{
				RuntimeAssets: []proto.RuntimeAsset{{
					File: "assets/patch.py", SHA256: strings.Repeat("1", 64), SizeBytes: 5,
					UnpackTo: "/tmp/patch.py", PackageDigest: digest, ModelID: "acme/asset-model",
				}},
			},
		},
		port:          8000,
		modelHostPath: "/models/asset-model",
	}

	launched, err := c.persistGeneration(context.Background(), dep, []rankLaunch{launch}, nil)
	if err != nil {
		t.Fatalf("persistGeneration returned error %v, want nil (retryable wait)", err)
	}
	if launched {
		t.Fatal("persistGeneration launched while runtime asset was unavailable")
	}
	if hub.prepareN != 1 {
		t.Fatalf("PrepareRuntimeAssets calls = %d, want 1", hub.prepareN)
	}
	insts, err := st.InstancesForDeployment(dep.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(insts) != 0 {
		t.Fatalf("expected 0 instances created while asset missing, got %d", len(insts))
	}
	events, err := st.DeploymentEvents(dep.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) == 0 || !strings.Contains(events[0].Data, messages.ErrorMaterialNotOnThisMember) || !strings.Contains(events[0].Data, digest) {
		t.Fatalf("events = %+v, want event carrying %s and %s", events, messages.ErrorMaterialNotOnThisMember, digest)
	}

	// Once the runtime asset is available on this member, the next pass creates and launches the instance.
	hub.prepareErr = nil
	launched, err = c.persistGeneration(context.Background(), dep, []rankLaunch{launch}, nil)
	if err != nil || !launched {
		t.Fatalf("second persistGeneration = %v, %v; want launched", launched, err)
	}
	insts, err = st.InstancesForDeployment(dep.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(insts) != 1 || insts[0].State == proto.InstFailed {
		t.Fatalf("after asset arrived: insts = %+v, want 1 non-failed instance", insts)
	}
}
