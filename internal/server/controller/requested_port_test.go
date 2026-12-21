package controller

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// The API port a single-node deployment's own command states is the
// instance's port, even outside the engine port range (here the range's one
// port is taken), and the engine command keeps it as written. Where another
// deployment's instance holds it the replica does not start: the schedule
// says engine_port_taken and names the port, instead of moving it elsewhere.
func TestReconcileLaunchesOnTheRequestedAPIPort(t *testing.T) {
	for _, tc := range []struct {
		name       string
		extraArgs  string
		overrides  string
		snapshot   string
		heldByPeer bool
		wantPort   int
	}{
		{name: "extra arguments", extraArgs: "--port 8000", wantPort: 8000},
		{name: "manual command", overrides: `{"command_mode":"manual","cmd_display":"exec vllm serve /model --served-model-name ports --port 8000"}`, wantPort: 8000},
		{name: "taken by another deployment", extraArgs: "--port 8000", heldByPeer: true},
		{name: "a failed attempt of another deployment holds nothing", extraArgs: "--port 8000", wantPort: 8000},
		{name: "template argument", snapshot: `{"extra_args":["--port","8000"]}`, wantPort: 8000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, err := store.Open(memdb.DSN(t, "controller_requested_port_"+strings.ReplaceAll(tc.name, " ", "_")), bus.New())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close() })
			node, err := st.RegisterNode("ports-node", store.HashToken("token"), "ports-node")
			if err != nil {
				t.Fatal(err)
			}
			if err := st.DB().Model(&store.Node{}).Where("id = ?", node.ID).
				Update("network_inventory", `{"interfaces":[],"rdma_ports":[],"engine_port_listeners":[30000]}`).Error; err != nil {
				t.Fatal(err)
			}
			if err := st.DB().Create(&store.GPU{
				NodeID: node.ID, Index: 0, UUID: "ports-a100", Name: "NVIDIA A100-SXM4-80GB",
				Vendor: "nvidia", ArchID: "sm_80", ComputeCapability: "8.0", MemoryTotal: 80 << 30,
			}).Error; err != nil {
				t.Fatal(err)
			}
			model, err := st.UpsertModel(&store.Model{
				Source: "huggingface", SourceID: "fixture/ports", Revision: "main", Name: "ports",
				WeightBytes: 1 << 30, Meta: `{"model_type":"qwen3","num_hidden_layers":1,"hidden_size":256,"num_attention_heads":8,"num_key_value_heads":8,"max_position_embeddings":2048}`,
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := st.UpsertModelFile(&store.ModelFile{ModelID: model.ID, NodeID: node.ID, State: proto.MFPresent, Path: "/models/ports"}); err != nil {
				t.Fatal(err)
			}
			peer, err := createTestDeployment(t, st, &store.Deployment{Name: "peer", ModelID: model.ID, NodeID: node.ID, ServedName: "peer", Engine: "vllm"})
			if err != nil {
				t.Fatal(err)
			}
			peerState := proto.InstFailed
			if tc.heldByPeer {
				peerState = proto.InstRunning
			}
			if _, err := st.CreateInstance(&store.Instance{UUID: "peer-0", DeploymentID: peer.ID, NodeID: node.ID, State: peerState, APIPort: 8000, Ports: "[8000]", Image: "example/engine:1", GPUIndexes: "[1]"}); err != nil {
				t.Fatal(err)
			}
			dep, err := createTestDeployment(t, st, &store.Deployment{
				Name: "ports", ModelID: model.ID, NodeID: node.ID, ServedName: "ports", Engine: "vllm",
				Placement: `{"tp":1,"gpus":[0]}`, QuickParams: `{"max_model_len":512}`,
				ExtraArgs: tc.extraArgs, ContainerOverrides: tc.overrides, CatalogSelectionSnapshot: tc.snapshot,
			})
			if err != nil {
				t.Fatal(err)
			}
			hub := &distributedTestHub{online: map[string]bool{node.UUID: true}, updates: map[string][]proto.StateUpdate{}}
			c := New(st, hub, nil)
			c.SetEnginePorts(30000, 30000)
			if err := c.reconcileDeployment(context.Background(), dep.ID); err != nil {
				t.Fatal(err)
			}
			instances, err := st.InstancesForDeployment(dep.ID)
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantPort == 0 {
				if len(instances) != 0 {
					t.Fatalf("launched %+v on a taken port", instances)
				}
				event, found, err := st.LatestScheduleEvent(dep.ID)
				if err != nil || !found {
					t.Fatalf("schedule event found=%v err=%v", found, err)
				}
				for _, want := range []string{`"code":"engine_port_taken"`, `"node":"ports-node"`, `"port":8000`} {
					if !strings.Contains(event.Data, want) {
						t.Fatalf("schedule event %s lacks %s", event.Data, want)
					}
				}
				return
			}
			if len(instances) != 1 || instances[0].APIPort != tc.wantPort || instances[0].Ports != "[8000]" {
				t.Fatalf("instances = %+v, want one on port %d", instances, tc.wantPort)
			}
			var desired proto.InstanceDesiredState
			if err := json.Unmarshal([]byte(instances[0].DesiredStateJSON), &desired); err != nil {
				t.Fatal(err)
			}
			command := strings.Join(append(append([]string{}, desired.Entrypoint...), desired.Argv...), " ")
			if desired.APIPort != tc.wantPort || strings.Count(command, "--port") != 1 || !strings.Contains(command, "--port 8000") {
				t.Fatalf("desired port %d, command %q; want the engine on 8000 once", desired.APIPort, command)
			}
		})
	}
}

// A pool replica with a requested API port is placed only where the port is
// free: the node where another deployment holds it is passed over, a second
// replica cannot share the port on the node the first took, and with no node
// left the replica waits with engine_port_taken among the refusals.
func TestPoolPlacesARequestedPortWhereItIsFree(t *testing.T) {
	st, hub, nodes, model := poolFixture(t, "pool_requested_port", 3, 2)
	holder, err := createTestDeployment(t, st, &store.Deployment{Name: "holder", ModelID: model.ID, NodeID: nodes[0].ID, ServedName: "holder", Engine: "vllm"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateInstance(&store.Instance{UUID: "holder-0", DeploymentID: holder.ID, NodeID: nodes[0].ID, State: proto.InstRunning,
		APIPort: 8000, Ports: "[8000]", Image: "example/engine:1", GPUIndexes: "[1]"}); err != nil {
		t.Fatal(err)
	}
	dep := poolDeployment(t, st, model, nodes[0].ID, 3, store.PlacementBinpack, nil)
	if err := st.DB().Model(&store.Deployment{}).Where("id = ?", dep.ID).Update("extra_args", "--port 8000").Error; err != nil {
		t.Fatal(err)
	}
	c := New(st, hub, nil)
	if err := c.reconcileDeployment(context.Background(), dep.ID); err != nil {
		t.Fatal(err)
	}
	got := replicaNodes(t, st, dep.ID)
	if len(got) != 2 || got[nodes[0].ID] != 0 || got[nodes[1].ID] != 1 || got[nodes[2].ID] != 1 {
		t.Fatalf("replicas run on %v, want one each on the two nodes where 8000 is free (binpack would have stacked them)", got)
	}
	instances, err := st.InstancesForDeployment(dep.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, inst := range instances {
		if planning.InstanceActive(inst.State) && inst.APIPort != 8000 {
			t.Fatalf("replica %s on port %d, want 8000", inst.UUID, inst.APIPort)
		}
	}
	event, found, err := st.LatestScheduleEvent(dep.ID)
	if err != nil || !found {
		t.Fatalf("no schedule event: found=%v err=%v", found, err)
	}
	if !strings.Contains(event.Data, `engine_port_taken`) {
		t.Fatalf("event %s does not say the port is taken", event.Data)
	}
}
