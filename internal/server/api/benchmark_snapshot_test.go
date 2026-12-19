package api

import (
	"encoding/json"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/benchexec"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

func TestManagedBenchmarkTargetSnapshotSurvivesDeploymentDeletion(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, "benchmark_snapshot_lifecycle"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	node, err := st.RegisterNode("snapshot-node", store.HashToken("token"), "snapshot-host")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.DB().Model(node).Update("name", "Snapshot Node").Error; err != nil {
		t.Fatal(err)
	}
	if err := st.DB().Create(&store.GPU{NodeID: node.ID, Index: 2, UUID: "GPU-snapshot", Name: "Quadro RTX 8000", ArchID: "sm75", Vendor: "nvidia"}).Error; err != nil {
		t.Fatal(err)
	}
	model, err := st.UpsertModel(&store.Model{Source: "huggingface", SourceID: "org/snapshot-model", Revision: "main", Name: "snapshot-model"})
	if err != nil {
		t.Fatal(err)
	}
	deployment, err := createDeployment(st, &store.Deployment{Name: "snapshot deployment", ModelID: model.ID, ServedName: "served-snapshot", Engine: "vllm", Image: "fallback:image", State: "active"})
	if err != nil {
		t.Fatal(err)
	}
	specRaw, err := json.Marshal(proto.InstanceDesiredState{
		Engine: "sglang", Image: "runtime:image",
		ResolvedLaunch: proto.ResolvedLaunch{
			CommandMode: "manual",
			Entrypoint:  []string{"python", "-m", "sglang.launch_server"},
			Argv:        []string{"--model-path", "/models/snapshot", "--tensor-parallel-size=4"},
			Env: map[string]string{
				"HF_TOKEN": "hf-secret", "HUGGING_FACE_HUB_TOKEN": "hub-secret", "LOG_LEVEL": "debug",
			},
			DockerArgs: []string{"--ipc=host"},
			Resources:  &proto.ContainerResources{MemoryBytes: 64 << 30, MemorySource: proto.ContainerResourceSourceDeployment},
		},
		GPUIndexes: []int{2}, ModelPath: "/models/snapshot", APIPort: 31000,
	})
	if err != nil {
		t.Fatal(err)
	}
	instance, err := st.CreateInstance(&store.Instance{
		UUID: "snapshot-instance", DeploymentID: deployment.ID, NodeID: node.ID,
		State: proto.InstRunning, APIPort: 31000, GPUIndexes: `[2]`, DesiredStateJSON: string(specRaw),
	})
	if err != nil {
		t.Fatal(err)
	}
	handlers := &apiHandlers{d: Deps{Store: st}}
	raw, err := benchmarkSnapshotOf(handlers, "instance", "instance", "http://127.0.0.1:31000", deployment.ServedName, node.UUID, 1, deployment, instance, []store.Instance{*instance})
	if err != nil {
		t.Fatal(err)
	}
	// The resolved limits are recorded as launched, an unlimited CPU as none.
	if want := `"container_limits":{"cpu_millis":0,"memory_bytes":68719476736,"cpu_source":"none","memory_source":"deployment"}`; !strings.Contains(raw, want) {
		t.Fatalf("snapshot lacks %s:\n%s", want, raw)
	}
	var snapshot benchexec.Snapshot
	if err := json.Unmarshal([]byte(raw), &snapshot); err != nil {
		t.Fatal(err)
	}
	if snapshot.DeploymentID != deployment.ID || snapshot.DeploymentName != deployment.Name || snapshot.InstanceUUID != instance.UUID || snapshot.ServedName != deployment.ServedName {
		t.Fatalf("snapshot references = %+v", snapshot)
	}
	if snapshot.ModelSourceID != model.SourceID || snapshot.Engine != "sglang" || snapshot.Image != "runtime:image" || snapshot.CommandMode != "manual" || snapshot.TensorParallel != 4 {
		t.Fatalf("snapshot runtime identity = %+v", snapshot)
	}
	if len(snapshot.Entrypoint) != 3 || len(snapshot.Argv) != 3 || len(snapshot.DockerArgs) != 1 || snapshot.Env["LOG_LEVEL"] != "debug" || snapshot.Env["HF_TOKEN"] != "<redacted>" || snapshot.Env["HUGGING_FACE_HUB_TOKEN"] != "<redacted>" {
		t.Fatalf("snapshot command/env = %+v", snapshot)
	}
	if snapshot.NodeID != node.ID || snapshot.NodeName != "Snapshot Node" || len(snapshot.GPUs) != 1 || snapshot.GPUs[0].Index != 2 || snapshot.GPUs[0].Name != "Quadro RTX 8000" || snapshot.GPUs[0].ArchID != "sm75" || snapshot.GPUs[0].Vendor != "nvidia" || snapshot.GPUs[0].UUID != "GPU-snapshot" {
		t.Fatalf("snapshot hardware = %+v", snapshot)
	}
	run, err := st.InTenant(store.DefaultTenantID).CreateBenchmarkRun(&store.BenchmarkRun{
		Name: "snapshot run", TargetKind: "instance", DeploymentID: deployment.ID,
		InstanceUUID: instance.UUID, Model: deployment.ServedName, LoadOrigin: node.UUID,
		TargetSnapshot: raw, State: "done",
	}, store.BenchmarkConflictStart)
	if err != nil {
		t.Fatal(err)
	}
	liveDTO, err := handlers.benchmarkDTOContext(t.Context(), run, false, store.BenchmarkQueueView{})
	if err != nil {
		t.Fatal(err)
	}
	if liveDTO.DeploymentDeleted || liveDTO.InstanceDeleted {
		t.Fatalf("live target marked deleted: %+v", liveDTO)
	}
	if err := st.DeleteDeployment(deployment.ID); err != nil {
		t.Fatal(err)
	}
	persisted, err := st.GetBenchmarkRun(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if persisted.TargetSnapshot != raw {
		t.Fatalf("snapshot changed after target deletion:\n got %s\nwant %s", persisted.TargetSnapshot, raw)
	}
	dto, err := handlers.benchmarkDTOContext(t.Context(), persisted, false, store.BenchmarkQueueView{})
	if err != nil {
		t.Fatal(err)
	}
	if !dto.DeploymentDeleted || !dto.InstanceDeleted || string(dto.TargetSnapshot) != raw {
		t.Fatalf("deleted target DTO = %+v", dto)
	}
}
