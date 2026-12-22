package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/parallelism"
	"gpuworks.ai/gpuworks/internal/server/pdmode"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/proxy"
	"gpuworks.ai/gpuworks/internal/server/proxy/storeplane"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/templateexport"
)

// Persist two actual launch plans, as the controller's ordinary and PD paths
// assemble them. This exercises matching, replay and catalog import as a whole.
func TestCatalogTemplateDistributedRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		name             string
		pd, fromTemplate bool
		rdma, omitHCAs   bool
	}{
		{name: "multi-node"},
		{name: "pd", pd: true},
		{name: "pd-rdma", pd: true, rdma: true},
		{name: "pd-rdma-missing-hcas", pd: true, rdma: true, omitHCAs: true},
		{name: "multi-node-different-follower-api", fromTemplate: true},
		{name: "pd-different-prefill-api", pd: true, fromTemplate: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pd := tc.pd
			f := newTemplateFixture(t)
			if tc.fromTemplate {
				f.installSnapshot(t, deploy.CatalogSelection{})
			}
			db := f.st.DB()
			first, err := f.st.NodeByID(f.instance.NodeID)
			mustCreateRow(t, err)
			second := store.Node{UUID: "node-2", Name: "second-node", State: "online", NvidiaDriver: first.NvidiaDriver, GPUs: []store.GPU{{Ident: "GPU-second", UUID: "GPU-second", Index: 0, Name: "NVIDIA H20", Vendor: "nvidia", ComputeCapability: "9.0", MemoryTotal: 96 << 30}}}
			mustCreateRow(t, db.Create(&second).Error)
			f.update(t, "node_ids", fmt.Sprintf("[%d,%d]", first.ID, second.ID))
			f.update(t, "replicas", 1)
			if pd {
				f.update(t, "placement", `{"pd":{"mode":"vllm-nixl","fallback":"fail","roles":{"prefill":{"tp":1,"units":[{"node_uuid":"node-1"}]},"decode":{"tp":1,"units":[{"node_uuid":"node-2"}]}}}}`)
			} else {
				f.update(t, "n_nodes", 2)
				f.update(t, "placement", `{"tp":2,"pp":1}`)
				f.update(t, "master_port", 29500)
			}
			dep, err := f.st.GetDeployment(f.deployment.ID)
			mustCreateRow(t, err)
			for i, n := range []*store.Node{first, &second} {
				inst := f.instance
				if i == 1 {
					inst.ID = 0
					inst.UUID = "inst-2"
					inst.NodeID = n.ID
					mustCreateRow(t, db.Create(&inst).Error)
					file := store.ModelFile{ModelID: f.model.ID, NodeID: n.ID, State: "ready", Revision: templateCommit}
					mustCreateRow(t, db.Create(&file).Error)
					mustCreateRow(t, db.Create(&store.InstanceModelFile{InstanceID: inst.ID, ModelFileID: file.ID, ModelID: f.model.ID}).Error)
				}
				// Only the non-serving member sees a different model API at
				// launch. Neither a follower nor Prefill owns the exported API.
				model := f.model
				if tc.fromTemplate && ((pd && i == 0) || (!pd && i == 1)) {
					model.Operations = `[{"type":"openai.completions","endpoint":"/v1/completions","mode":"stream"}]`
				}
				request, _, _, err := planning.DeploymentLaunch(dep, nil, n, &model, nil)
				mustCreateRow(t, err)
				port := 30000
				net := deploy.ComputeNetwork{Type: "host_ethernet", Interface: "eth0"}
				if tc.rdma {
					net = deploy.ComputeNetwork{Type: "host_rdma", Interface: "ib0", HCAs: []string{"mlx5_0:1"}}
				}
				addr := fmt.Sprintf("192.0.2.%d", i+1)
				record := planning.ScheduleRecord{Network: &planning.ScheduleNetwork{Compute: &planning.ComputeNetworkRecord{Name: "management", IP: addr, Interface: net.Interface, Type: net.Type}}}
				ranks := parallelism.Spec{TP: 2, PP: 1, NNodes: 2}
				if pd {
					inst.Role = []string{pdmode.RolePrefill, pdmode.RoleDecode}[i]
					inst.NNodes = 1
					inst.DistRole = "leader"
					placement := request.Placement.PD
					mode, _ := pdmode.Lookup(placement.Mode)
					unit := placement.Units(inst.Role)[0]
					record.PD = &planning.PDRecord{Role: inst.Role, Address: addr, Port: port + 1}
					top := planning.DistTopology{NNodes: 1, Role: "leader", NodeAddress: addr, Network: net}
					placement.RankLaunch(mode, inst.Role, unit, 0, top, planning.PDRankPorts{API: port, SideChannel: port + 1}).Apply(&request)
					ranks = placement.Parallelism(inst.Role, unit)
				} else {
					inst.NNodes, inst.NodeRank, inst.Headless = 2, i, i > 0
					inst.DistGroup = "live-generation"
					inst.DistAttempt = 1
					inst.DistRole = []string{"leader", "follower"}[i]
					request.Topology = planning.DistTopology{NNodes: 2, NodeRank: i, Headless: i > 0, Role: inst.DistRole, Group: inst.DistGroup, Attempt: 1, NodeAddress: addr, Network: net}
					request.MasterAddr = "192.0.2.1"
					if i > 0 {
						port = 0
					}
				}
				plan, err := planning.ResolveAllocatedLaunch(request, []int{0}, 1, ranks, port, nil, f.model.WeightBytes, false)
				mustCreateRow(t, err)
				desired := proto.InstanceDesiredState{ResolvedLaunch: plan.Resolved, UUID: inst.UUID, DeploymentID: dep.ID, Engine: dep.Engine, Image: inst.Image, GPUIdents: []string{n.GPUs[0].Ident}, GPUIndexes: []int{0}, APIPort: port, NNodes: inst.NNodes, NodeRank: inst.NodeRank, Headless: inst.Headless, DistRole: inst.DistRole, DistGroup: inst.DistGroup, DistAttempt: inst.DistAttempt}
				raw, err := json.Marshal(desired)
				mustCreateRow(t, err)
				inst.DesiredStateJSON = string(raw)
				inst.GPUIndexes = "[0]"
				inst.GPUIdents = fmt.Sprintf("[%q]", n.GPUs[0].Ident)
				// Each PD role spans one node, so there is no peers file to
				// recover UCX_NET_DEVICES from when replaying the launch.
				if tc.rdma && (desired.Peers != nil || desired.Env["UCX_NET_DEVICES"] != net.HCAs[0]) {
					t.Fatal("expected a single-node role with RDMA and no peers file")
				}
				if !tc.omitHCAs {
					record.Network.Compute.HCAs = net.HCAs
				}
				inst.ScheduleExpl = record.Encode()
				inst.APIPort = port
				mustCreateRow(t, db.Save(&inst).Error)
			}
			reply := templateexport.ProbeReply{HTTPStatus: 200, InstanceUUID: "inst-1"}
			if pd {
				reply.InstanceUUID = "inst-2"
				reply.PrefillUUID = "inst-1"
			}
			exporter := catalogTemplates{store: f.st, probe: func(_ context.Context, _ uint, id, path string, _ map[string]any) templateexport.ProbeReply {
				if path != "/v1/chat/completions" {
					t.Fatalf("probed %s instead of the serving API", path)
				}
				if pd && id != "" || !pd && id != "inst-1" {
					t.Fatalf("probe target %q", id)
				}
				return reply
			}}
			out, err := exporter.Export(context.Background(), dep.ID, nil, false, true)
			if tc.omitHCAs {
				assertTemplateReason(t, err, templateexport.ReasonLaunchChanged)
				return
			}
			mustCreateRow(t, err)
			if !out.Saveable || !out.Verified || strings.Contains(out.YAML, "192.0.2.") || strings.Contains(out.YAML, "mlx5_0") || strings.Contains(out.YAML, "live-generation") || strings.Contains(out.YAML, "node-1") {
				t.Fatalf("export: saveable %v, checks %+v, yaml %s", out.Saveable, out.Checks, out.YAML)
			}
			catalog, err := inferencecatalog.ParseYAML([]byte(out.YAML))
			mustCreateRow(t, err)
			rows, err := inferencecatalog.ToFlatStoreModels(catalog)
			mustCreateRow(t, err)
			mustCreateRow(t, f.st.ReconcileInferenceCatalog(rows))
			row, err := f.st.InferenceModelByModelID(out.ModelID)
			mustCreateRow(t, err)
			model, err := inferencecatalog.FromFlatStoreModel(*row)
			mustCreateRow(t, err)
			spec := model.Specs[0]
			if len(out.Checks) != 1 || spec.API == nil || len(spec.API.Operations) != 1 || spec.API.Operations[0].Endpoint != out.Checks[0].Params.Endpoint {
				t.Fatalf("verified %+v, reimported API %+v", out.Checks, spec.API)
			}
			if pd {
				if spec.PDMode != "vllm-nixl-ucx" || spec.PDPolicy == nil || spec.PDPolicy.Fallback != "fail" || len(spec.PDRoles) != 2 || spec.PDRoles["decode"].TP != 1 {
					t.Fatalf("PD mode %q, policy %+v, roles %+v", spec.PDMode, spec.PDPolicy, spec.PDRoles)
				}
				reply.PrefillUUID = ""
				out, err := exporter.Export(context.Background(), dep.ID, nil, false, true)
				mustCreateRow(t, err)
				if out.Saveable {
					t.Fatal("decode-only fallback verified a PD layout")
				}
			} else if spec.MultiNode == nil || *spec.MultiNode != (parallelism.MultiNodeShape{Nodes: 2, TP: 2, PP: 1, Replicas: 1}) {
				t.Fatalf("multi-node layout %+v", spec.MultiNode)
			}
			mustCreateRow(t, db.Model(&store.Instance{}).Where("uuid = ?", "inst-2").Update("state", proto.InstStarting).Error)
			if _, err := exporter.Export(context.Background(), dep.ID, nil, false, true); err == nil {
				t.Fatal("saved an incomplete layout")
			}
		})
	}
}

func TestTemplateProbeRoutesByDeploymentOrPinsAnOrdinaryReplica(t *testing.T) {
	f := newTemplateFixture(t)
	mustCreateRow(t, f.st.DB().Model(&f.instance).Updates(map[string]any{"api_port": 30000, "ports": "[30000]"}).Error)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("path %s", r.URL.Path)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"choices":[]}`))
	}))
	t.Cleanup(upstream.Close)
	px := proxy.New(storeplane.New(f.st), noServingNetworks{}, tunnelTo{addr: strings.TrimPrefix(upstream.URL, "http://")}, nil, 0)
	t.Cleanup(px.Close)
	probe := templateProbe(px)
	for _, uuid := range []string{"", f.instance.UUID, "missing"} {
		r := probe(t.Context(), f.deployment.ID, uuid, "/v1/chat/completions", map[string]any{"max_tokens": 1})
		if uuid == "missing" {
			if !r.NoReplica || r.InstanceUUID != "" {
				t.Fatalf("pinned probe was rerouted: %+v", r)
			}
		} else if r.HTTPStatus != http.StatusOK || r.InstanceUUID != f.instance.UUID || r.Message != "" {
			t.Fatalf("target %q: %+v", uuid, r)
		}
	}
}

func TestTemplateRanksRequireRealNodesAndAllReplicas(t *testing.T) {
	f := newTemplateFixture(t)
	f.update(t, "n_nodes", 2)
	f.update(t, "node_ids", "[789234]")
	_, err := f.deployments().TemplateSource(f.deployment.ID, nil)
	assertTemplateReason(t, err, templateexport.ReasonDistributed)
	f.update(t, "node_ids", "[]")
	f.update(t, "replicas", 2)
	_, err = f.deployments().TemplateSource(f.deployment.ID, nil)
	assertTemplateReason(t, err, templateexport.ReasonDistributed)
}
