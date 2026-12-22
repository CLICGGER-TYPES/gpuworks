package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

func TestReconcileDeploymentPersistsAndPushesManualGPUPlacement(t *testing.T) {
	for _, weightGiB := range []int64{1, 128} {
		t.Run(fmt.Sprintf("%dGiB", weightGiB), func(t *testing.T) {
			checkManualAdmission(t, weightGiB)
		})
	}
}

func checkManualAdmission(t *testing.T, weightGiB int64) {
	st, err := store.Open(memdb.DSN(t, "controller_manual_gpu_placement"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	node, err := st.RegisterNode("manual-gpu-node", store.HashToken("token"), "manual-gpu-node")
	if err != nil {
		t.Fatal(err)
	}
	for index := 0; index < 2; index++ {
		if err := st.DB().Create(&store.GPU{
			NodeID: node.ID, Index: index, UUID: "manual-gpu-" + string(rune('0'+index)), Name: "NVIDIA H100",
			Vendor: "nvidia", ArchID: "sm_90", ComputeCapability: "9.0",
			MemoryTotal: 80 << 30,
		}).Error; err != nil {
			t.Fatal(err)
		}
	}
	model, err := st.UpsertModel(&store.Model{
		Source: "huggingface", SourceID: "fixture/manual-gpu", Revision: "main", Name: "manual-gpu",
		WeightBytes: weightGiB << 30, Meta: `{"model_type":"qwen3","num_hidden_layers":1,"hidden_size":256,"num_attention_heads":8,"num_key_value_heads":8,"max_position_embeddings":2048}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertModelFile(&store.ModelFile{ModelID: model.ID, NodeID: node.ID, State: proto.MFPresent, Path: "/models/manual-gpu"}); err != nil {
		t.Fatal(err)
	}
	dep, err := createTestDeployment(t, st, &store.Deployment{
		Name: "manual-gpu", ModelID: model.ID, NodeID: node.ID, ServedName: "manual-gpu", Engine: "vllm",
		Placement: `{"tp":1,"gpus":[1]}`, QuickParams: `{"max_model_len":512}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	hub := &distributedTestHub{online: map[string]bool{node.UUID: true}, updates: map[string][]proto.StateUpdate{}}
	c := New(st, hub, nil)
	if err := c.reconcileDeployment(context.Background(), dep.ID); err != nil {
		t.Fatal(err)
	}
	instances, err := st.InstancesForDeployment(dep.ID)
	if err != nil || len(instances) != 1 {
		t.Fatalf("instances=%+v err=%v", instances, err)
	}
	var indexes []int
	if err := json.Unmarshal([]byte(instances[0].GPUIndexes), &indexes); err != nil || len(indexes) != 1 || indexes[0] != 1 {
		t.Fatalf("persisted GPU indexes=%v raw=%q err=%v", indexes, instances[0].GPUIndexes, err)
	}
	var record struct {
		Breakdown map[string]json.RawMessage `json:"breakdown"`
	}
	if err := json.Unmarshal([]byte(instances[0].ScheduleExpl), &record); err != nil {
		t.Fatal(err)
	}
	if record.Breakdown["hide_fit_summary"] != nil || string(record.Breakdown["fits"]) != strconv.FormatBool(weightGiB == 1) {
		t.Fatalf("schedule must retain the estimate without evaluation display flags: %s", instances[0].ScheduleExpl)
	}
	updates := hub.updates[node.UUID]
	if len(updates) != 1 || len(updates[0].Instances) != 1 || len(updates[0].Instances[0].GPUIndexes) != 1 || updates[0].Instances[0].GPUIndexes[0] != 1 {
		t.Fatalf("pushed state update=%+v", updates)
	}
	if err := c.reconcileDeployment(context.Background(), dep.ID); err != nil {
		t.Fatal(err)
	}
	events, err := st.InstanceEvents(instances[0].ID, 20)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, ev := range events {
		if ev.Code != "PLANNING_MANUAL_GPU_STARTUP" {
			continue
		}
		params := eventParams(ev)
		if ev.Kind != store.EventKindSchedule || ev.InstanceUUID != instances[0].UUID || ev.NodeUUID != node.UUID || params["available_gib"] != "72.0" || params["required_gib"] == nil {
			t.Fatalf("unexpected admission event %+v", ev)
		}
		count++
	}
	if weightGiB == 128 && count != 1 || weightGiB == 1 && count != 0 {
		t.Fatalf("warning count %d after two reconciliations, events=%+v", count, events)
	}
}

// A placement hint that states an unusable tensor parallel - a fractional or a
// negative one - pins nothing: the controller reads it as unset and lets the
// scheduler choose from the GPUs that are allowed. The api's old reader
// truncated 2.5 to 2, which would have pinned a degree the single allowed GPU
// cannot carry; this is the behaviour the unified parser preserves.
func TestScheduleInstanceTreatsUnusableTPAsUnpinned(t *testing.T) {
	for _, tc := range []struct {
		name      string
		placement string
	}{
		{"fractional tp", `{"tp":2.5,"gpus":[0]}`},
		{"negative tp", `{"tp":-1,"gpus":[0]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, err := store.Open(memdb.DSN(t, "controller_"+strings.ReplaceAll(tc.name, " ", "_")), bus.New())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close() })
			node, err := st.RegisterNode(tc.name+"-node", store.HashToken("token"), tc.name+"-node")
			if err != nil {
				t.Fatal(err)
			}
			for index := 0; index < 2; index++ {
				if err := st.DB().Create(&store.GPU{
					NodeID: node.ID, Index: index, UUID: tc.name + fmt.Sprintf("-a100-%d", index), Name: "NVIDIA A100-SXM4-80GB",
					Vendor: "nvidia", ArchID: "sm_80", ComputeCapability: "8.0",
					MemoryTotal: 80 << 30,
				}).Error; err != nil {
					t.Fatal(err)
				}
			}
			model, err := st.UpsertModel(&store.Model{
				Source: "huggingface", SourceID: "fixture/" + tc.name, Revision: "main", Name: tc.name,
				WeightBytes: 1 << 30, Meta: `{"model_type":"qwen3","num_hidden_layers":1,"hidden_size":256,"num_attention_heads":8,"num_key_value_heads":8,"max_position_embeddings":2048}`,
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := st.UpsertModelFile(&store.ModelFile{ModelID: model.ID, NodeID: node.ID, State: proto.MFPresent, Path: "/models/" + tc.name}); err != nil {
				t.Fatal(err)
			}
			dep, err := createTestDeployment(t, st, &store.Deployment{
				Name: tc.name, ModelID: model.ID, NodeID: node.ID, ServedName: tc.name, Engine: "vllm",
				Placement: tc.placement, QuickParams: `{"max_model_len":512}`,
			})
			if err != nil {
				t.Fatal(err)
			}
			hub := &distributedTestHub{online: map[string]bool{node.UUID: true}, updates: map[string][]proto.StateUpdate{}}
			c := New(st, hub, nil)
			if err := c.reconcileDeployment(context.Background(), dep.ID); err != nil {
				t.Fatal(err)
			}
			instances, err := st.InstancesForDeployment(dep.ID)
			if err != nil || len(instances) != 1 {
				t.Fatalf("instances=%+v err=%v", instances, err)
			}
			var spec proto.InstanceDesiredState
			if err := json.Unmarshal([]byte(instances[0].DesiredStateJSON), &spec); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(spec.GPUIndexes, []int{0}) {
				t.Fatalf("gpu_indexes = %v, want exactly the allowed GPU", spec.GPUIndexes)
			}
			if argc := engineTensorParallel(t, spec); argc != 1 {
				t.Fatalf("the command carries tensor parallel %d, want the scheduler's 1: %v", argc, spec.Entrypoint)
			}
		})
	}
}

// engineTensorParallel reads the tensor-parallel degree out of a desired
// state's command, which is where the scheduler's choice reaches the engine.
func engineTensorParallel(t *testing.T, spec proto.InstanceDesiredState) int {
	t.Helper()
	command := append(append([]string{}, spec.Entrypoint...), spec.Argv...)
	for index, token := range command {
		if token == "--tensor-parallel-size" && index+1 < len(command) {
			value, err := strconv.Atoi(command[index+1])
			if err != nil {
				t.Fatalf("tensor parallel %q is not a number", command[index+1])
			}
			return value
		}
	}
	t.Fatalf("no --tensor-parallel-size in %v", command)
	return 0
}
