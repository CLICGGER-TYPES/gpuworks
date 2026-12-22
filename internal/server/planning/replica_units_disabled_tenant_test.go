package planning

import (
	"encoding/json"
	"errors"
	"testing"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/placement"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestDisabledTenantCanReduceLegacyReplicaUnits(t *testing.T) {
	st := foreignStore(t)
	created, err := st.CreateTenant(t.Context(), store.NewTenant{
		Slug: "second", Name: "Second",
		Admin: &store.NewTenantAdmin{Username: "owner", Password: "second-owner-password-2026"},
	}, func() *store.TenantLimit { return nil })
	if err != nil {
		t.Fatal(err)
	}
	tenant := st.InTenant(created.Tenant.ID)
	nodes := make(map[string]*store.Node, 4)
	var nodeIDs []uint
	for _, uuid := range []string{"a", "b", "c", "d"} {
		if _, err := st.RegisterNode(uuid, store.HashToken(uuid), uuid); err != nil {
			t.Fatal(err)
		}
		var cards []proto.GPUInfo
		for index := range 3 {
			cards = append(cards, proto.GPUInfo{Index: index, Name: "NVIDIA A100", Vendor: "nvidia", Ownership: accelerator.CardOwnedByNode, Healthy: true})
		}
		if err := st.UpdateNodeStatus(uuid, proto.NodeStatus{GPUs: cards}); err != nil {
			t.Fatal(err)
		}
		node, err := st.NodeWithGPUs(uuid)
		if err != nil {
			t.Fatal(err)
		}
		nodes[uuid] = node
		nodeIDs = append(nodeIDs, node.ID)
	}
	encodedNodes, err := json.Marshal(nodeIDs)
	if err != nil {
		t.Fatal(err)
	}
	const defaultUnits = `"units":[{"node_uuid":"a","followers":[{"node_uuid":"b"}]},{"node_uuid":"c","followers":[{"node_uuid":"d"}]}]`
	cases := []struct {
		name, legacy string
		units        string
		automatic    bool
		wantA, wantB int
		dep          *store.Deployment
	}{
		{name: "chosen", legacy: `"gpus":[0]`},
		{name: "duplicate-top-level", legacy: `"gpus":[0,0]`},
		{name: "duplicate-echoed-top-level", legacy: `"gpu_indexes":[1,1]`, wantA: 1, wantB: 1},
		{name: "duplicate-rank-cards", legacy: `"gpus":[0]`, wantB: 1, automatic: true,
			units: `"units":[{"node_uuid":"a","followers":[{"node_uuid":"b","gpu_indexes":[1,1]}]},{"node_uuid":"c","followers":[{"node_uuid":"d"}]}]`},
		{name: "echoed", legacy: `"gpu_indexes":[1]`, wantA: 1, wantB: 1},
		{name: "empty chosen list", legacy: `"gpus":[],"gpu_indexes":[1]`, wantA: -1, wantB: -1},
		{name: "unusable chosen list", legacy: `"gpus":[-1],"gpu_indexes":[1]`, wantA: -1, wantB: -1},
	}
	for i := range cases {
		tc := &cases[i]
		if tc.units == "" {
			tc.units = defaultUnits
		}
		tc.dep, err = tenant.CreateDeploymentWithRequirements(&store.Deployment{
			OwnerAccountID: created.Admin.ID, ModelID: 1, Engine: "vllm", Name: tc.name, ServedName: tc.name,
			NodeID: nodes["a"].ID, NodeIDs: string(encodedNodes), NNodes: 2, Replicas: 2,
			Placement: `{"tp":2,` + tc.legacy + "," + tc.units + "}", UnitsAuto: tc.automatic,
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.DisableTenant(t.Context(), created.Tenant.ID, store.LockReasonAdmin); err != nil {
		t.Fatal(err)
	}
	kept := []PDUnit{{NodeUUID: "a", Followers: []PDRank{{NodeUUID: "b"}}}}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			patch, err := PlanReplicaUnits(tc.dep, nil, NodeFacts{}, kept, nodes)
			if err != nil {
				t.Fatal(err)
			}
			var moved placement.Document
			if err := json.Unmarshal([]byte(patch.Placement), &moved); err != nil {
				t.Fatal(err)
			}
			resolved := moved.Units[0].Ranks()
			for i, want := range []int{tc.wantA, tc.wantB} {
				rank := resolved[i]
				pins := rank.GPUIndexes
				if len(pins) == 0 {
					pins = rank.EchoedGPUIndexes
				}
				if want < 0 {
					if len(pins) != 0 {
						t.Fatalf("planned rank %d cards = %v, want no pins", i, pins)
					}
				} else if len(pins) != 1 || pins[0] != want {
					t.Fatalf("planned rank %d cards = %v, want [%d]", i, pins, want)
				}
			}
			moved.Units[0].Followers[0].GPUIndexes = []int{2}
			moved.Units[0].Followers[0].EchoedGPUIndexes = nil
			changed, err := json.Marshal(moved)
			if err != nil {
				t.Fatal(err)
			}
			for _, altered := range []string{
				string(changed),
				`{"tp":2,"units":"malformed"}`,
			} {
				bad := patch
				bad.Placement = altered
				if err := st.SetDeploymentReplicaUnits(tc.dep.ID, bad); !errors.Is(err, store.ErrTenantDisabled) {
					t.Fatalf("replacement %s = %v, want ErrTenantDisabled", bad.Placement, err)
				}
				after, err := tenant.Deployment(tc.dep.ID)
				if err != nil || after.Placement != tc.dep.Placement || after.Replicas != 2 {
					t.Fatalf("refused replacement changed stored deployment: %+v %v", after, err)
				}
			}

			if tc.automatic {
				scaling := Scaling{Store: st}
				units, err := scaling.AutoReplicaUnits(tc.dep, 1, nil, nil)
				if err != nil {
					t.Fatal(err)
				}
				external := (&placement.Document{Units: units}).Clone()
				leader := &external.Units[0]
				duplicate := []int{tc.wantA, tc.wantA}
				if len(leader.EchoedGPUIndexes) > 0 {
					leader.EchoedGPUIndexes = duplicate
				} else {
					leader.GPUIndexes = duplicate
				}
				var problem *messages.ProductError
				if err := scaling.ApplyReplicaUnits(tc.dep, external.Units); !errors.As(err, &problem) || problem.Code() != messages.ErrorReplicaUnitGPUs {
					t.Fatalf("explicit duplicate cards = %v, want %s", err, messages.ErrorReplicaUnitGPUs)
				}
				if err := scaling.ApplyReplicaUnits(tc.dep, units); err != nil {
					t.Fatalf("reduce the automatic deployment to one retained replica: %v", err)
				}
			} else if err := st.SetDeploymentReplicaUnits(tc.dep.ID, patch); err != nil {
				t.Fatalf("keep the running replica on its existing cards: %v", err)
			}
			after, err := tenant.Deployment(tc.dep.ID)
			if err != nil || after.Replicas != 1 || after.Placement != patch.Placement {
				t.Fatalf("stored reduced deployment = %+v %v, want the one planned replica", after, err)
			}
		})
	}
}
