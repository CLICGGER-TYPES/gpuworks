package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/placement"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// A two-card subset of the 2026-12-22 direct mesh. Model names deliberately
// differ from the capture: only the inventory determines network support.
func directNode(uuid string, i int) proto.NodeStatus {
	st := nodeStatusTwoGPUs(uuid, i)
	st.Sys = proto.SysInfo{Hostname: uuid, Arch: "arm64", GPUVendor: "ascend", Framework: "cann", FrameworkVersion: "9.1", RuntimeDriver: "docker"}
	ip := fmt.Sprintf("192.0.2.%d", i+1)
	st.Network = &proto.NetInventory{Interfaces: []proto.NetInterface{{Name: "eth0", Addrs: []string{ip + "/24"}}}, Management: &proto.ManagementAddress{Interface: "eth0", IP: ip}}
	for j := range st.GPUs {
		st.GPUs[j] = proto.GPUInfo{Index: j, Name: "Ascend 910B4", Vendor: "ascend", ArchID: "910B4", MemoryTotalBytes: 32 << 30, Healthy: true}
		card := &proto.UBCard{Domain: "superpod", LocalID: i*8 + j}
		for k := range st.GPUs {
			port := fmt.Sprintf("0/%d", 1+(j^k))
			card.Ports = append(card.Ports, proto.UBPort{Port: port, State: "UP", SpeedGbps: 400, PeerPort: port, PeerID: (1-i)*8 + k, EID: fmt.Sprintf("%032x", 100*i+10*j+k+1)})
		}
		st.Network.AcceleratorPorts = append(st.Network.AcceleratorPorts, proto.AcceleratorPort{Name: fmt.Sprintf("npu%d", j), Index: j, UB: card})
	}
	return st
}

func TestUBNetworkAttachmentAndTP(t *testing.T) {
	n := newNetworkAPI(t)
	ids := []string{"asc-a", "asc-b"}
	for i, id := range ids {
		if _, err := n.store.RegisterNode(id, store.HashToken(id), id); err != nil {
			t.Fatal(err)
		}
		if err := n.store.UpdateNodeStatus(id, directNode(id, i)); err != nil {
			t.Fatal(err)
		}
	}
	h := apiHandlers{d: Deps{Store: n.store}}
	prepare := func(want string) {
		t.Helper()
		req := dto.DeployRequest{NodeUUIDs: ids, NNodes: 2, Placement: &placement.Document{TP: intp(4)}}
		_, err := h.deployments().PrepareDistributedDeployRequest(&req, 1)
		var product *messages.ProductError
		if want != "" {
			if !errors.As(err, &product) || product.Code() != want {
				t.Fatalf("want %s; got %v", want, err)
			}
		} else if err != nil || req.MasterAddr != "192.0.2.1" {
			t.Fatalf("master=%q, error %v", req.MasterAddr, err)
		}
	}
	prepare("COMPUTE_NETWORK_ACCELERATOR_REQUIRED")
	n.expect(n.admin, http.MethodPost, "/api/v1/networks", `{"name":"ub","roles":["compute"],"type":"accelerator_ub"}`, http.StatusCreated)
	res := n.expect(n.admin, http.MethodPost, "/api/v1/networks/1/attachments/batch", `{"node_uuids":["asc-a","asc-b"]}`, http.StatusOK)
	a := nodeOf(t, res["network"].(map[string]any), "asc-a")
	if a["link_layer"] != "ub" || len(railNamesOf(a)) != 2 {
		t.Fatal(a)
	}
	prepare("")
	inv := n.expect(n.admin, http.MethodGet, "/api/v1/nodes/asc-a/networks", "", http.StatusOK)
	port := inv["accelerator_ports"].([]any)[0].(map[string]any)
	if port["ub_domain"] != "superpod" || port["ub_state"] != "UP" || port["ip"] != "" {
		t.Errorf("unexpected UB port %v", port)
	}
	old := directNode(ids[1], 1)
	old.Network.AcceleratorPorts = nil
	if err := n.store.UpdateNodeStatus(ids[1], old); err != nil {
		t.Fatal(err)
	}
	prepare("COMPUTE_NETWORK_NO_CARDS")
}

func TestUBPDEvaluationAndCreate(t *testing.T) {
	h, modelID, st, _ := pdBootstrapFixture(t, "accelerator_ub", "", func(st *store.Store, id uint, nodes map[string]*store.Node) {
		for i, name := range []string{"pd-a", "pd-b"} {
			if err := st.UpdateNodeStatus(name, directNode(name, i)); err != nil {
				t.Fatal(err)
			}
			if _, err := st.CreateNetworkAttachment(&store.NetworkAttachment{NetworkID: id, NodeID: nodes[name].ID}); err != nil {
				t.Fatal(err)
			}
		}
	})
	// Only A0 and B1 are selected. A broken A1-B0 link must not
	// prevent this placement or get silently used in its place.
	unused := directNode("pd-b", 1)
	unused.Network.AcceleratorPorts[0].UB.Ports[1].State = "DOWN"
	if err := st.UpdateNodeStatus("pd-b", unused); err != nil {
		t.Fatal(err)
	}
	body := ascendPDBody(modelID)
	status, raw := evaluateForFieldErrors(t, h, body)
	var ok bool
	if err := json.Unmarshal(raw["ok"], &ok); err != nil || status != http.StatusOK || !ok {
		t.Fatalf("evaluation: %d %v %v", status, err, fieldErrorsOf(t, raw))
	}
	rec := httptest.NewRecorder()
	h.createDeployment(rec, asDeploymentCaller(httptest.NewRequest(http.MethodPost, "/api/v1/deployments", strings.NewReader(body))))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	second := directNode("pd-b", 1)
	second.Network.AcceleratorPorts[1].UB.Ports[0].State = "DOWN"
	if err := st.UpdateNodeStatus("pd-b", second); err != nil {
		t.Fatal(err)
	}
	_, raw = evaluateForFieldErrors(t, h, strings.Replace(body, "ascend-pd", "another-pd", 1))
	errs := fieldErrorsOf(t, raw)
	if len(errs) != 1 || errs[0].Code != "COMPUTE_NETWORK_CARD_PAIR" {
		t.Fatalf("link down: %v", errs)
	}
}

func TestUBNetworkProbeCounts(t *testing.T) {
	const skipped = `{"rail":"npu0","target_rail":"npu0","code":"no_direct_link"}`
	const measured = `{"rail":"npu0","target_rail":"npu1","reachable":true}`
	for _, tc := range []struct {
		rails, shape, status string
		count                int
	}{
		{skipped, "untested", "failed", 0},
		{skipped + "," + measured, "incomplete", "partial", 1},
		{measured, "full", "passed", 1},
	} {
		run := &store.NetworkTestRun{Kind: "card_matrix", Status: store.NetworkTestDone,
			Pairs: `[{"source_uuid":"a","target_uuid":"b","reachable":true,"rails":[` + tc.rails + `]}]`}
		got := networkTestDTO(run, nil)
		if got.CardShape != tc.shape || got.RailCount != tc.count || got.RailPassedCount != tc.count || len(got.Pairs) != 1 {
			t.Fatalf("wrong run summary: %+v", got)
		}
		pair := got.Pairs[0]
		if pair.Status != tc.status || pair.CardShape != tc.shape || pair.RailCount != tc.count || pair.RailPassedCount != tc.count {
			t.Fatalf("wrong pair summary: %+v", pair)
		}
		if tc.shape != "full" && (pair.Rails[0].Code != "no_direct_link" || pair.Rails[0].Side != "" || pair.Rails[0].Passed) {
			t.Fatalf("lost skipped card pair: %+v", pair.Rails)
		}
	}
}

// Each unit is one rank. Only placement of the two roles determines whether
// this request needs a cross-host link. Exercise create as well as preview:
// create plans pinned cards but leaves automatic allocation to the controller.
func TestUBPDLocality(t *testing.T) {
	for _, tc := range []struct {
		name             string
		local, automatic bool
		wantCode         string
	}{
		{"one host pinned", true, false, ""},
		{"one host automatic", true, true, ""},
		{"two hosts pinned", false, false, "COMPUTE_NETWORK_NO_CARDS"},
		{"two hosts automatic", false, true, "COMPUTE_NETWORK_NO_CARDS"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, modelID, _, _ := pdBootstrapFixture(t, "accelerator_ub", "", func(st *store.Store, id uint, nodes map[string]*store.Node) {
				for i, name := range []string{"pd-a", "pd-b"} {
					status := directNode(name, i)
					for _, card := range status.Network.AcceleratorPorts {
						for j := range card.UB.Ports {
							card.UB.Ports[j].State = "DOWN"
						}
					}
					if err := st.UpdateNodeStatus(name, status); err != nil {
						t.Fatal(err)
					}
					if _, err := st.CreateNetworkAttachment(&store.NetworkAttachment{NetworkID: id, NodeID: nodes[name].ID}); err != nil {
						t.Fatal(err)
					}
				}
			})
			body := ascendPDBody(modelID)
			if tc.local {
				body = strings.Replace(body, "pd-b", "pd-a", 1)
			}
			if tc.automatic {
				body = strings.NewReplacer(`,"gpus":[0]`, "", `,"gpus":[1]`, "").Replace(body)
			}
			status, raw := evaluateForFieldErrors(t, h, body)
			fields := fieldErrorsOf(t, raw)
			if status != http.StatusOK || string(raw["ok"]) != fmt.Sprint(tc.wantCode == "") ||
				tc.wantCode != "" && (len(fields) != 1 || fields[0].Code != tc.wantCode) {
				t.Errorf("evaluate: %d ok=%s fields=%v", status, raw["ok"], fields)
			}
			rec := httptest.NewRecorder()
			h.createDeployment(rec, asDeploymentCaller(httptest.NewRequest(http.MethodPost, "/api/v1/deployments", strings.NewReader(body))))
			want := http.StatusCreated
			if tc.wantCode != "" {
				want = http.StatusBadRequest
			}
			if rec.Code != want || (tc.wantCode != "" && !strings.Contains(rec.Body.String(), tc.wantCode)) {
				t.Errorf("create: %d, want %d %s", rec.Code, want, tc.wantCode)
			}
		})
	}
}

func TestUBNetworkInventoryState(t *testing.T) {
	n := newNetworkAPI(t)
	const id = "asc-a"
	if _, err := n.store.RegisterNode(id, store.HashToken(id), id); err != nil {
		t.Fatal(err)
	}
	st := directNode(id, 0)
	down := st.Network.AcceleratorPorts[0].UB
	for i := range down.Ports {
		down.Ports[i].State = "DOWN"
	}
	st.Network.AcceleratorPorts[1].UB = &proto.UBCard{Ports: []proto.UBPort{{State: "UP", Port: "0/1", SpeedGbps: 400}}}
	st.Network.AcceleratorPorts = append(st.Network.AcceleratorPorts, proto.AcceleratorPort{Name: "npu2", Index: 2, IP: "192.0.2.10", State: "UP"})
	if err := n.store.UpdateNodeStatus(id, st); err != nil {
		t.Fatal(err)
	}
	inv := n.expect(n.admin, http.MethodGet, "/api/v1/nodes/asc-a/networks", "", http.StatusOK)
	ports := inv["accelerator_ports"].([]any)
	if len(ports) != 3 {
		t.Fatalf("ports: %v", ports)
	}
	first, second, third := ports[0].(map[string]any), ports[1].(map[string]any), ports[2].(map[string]any)
	if first["ub_state"] != "DOWN" || first["ub_gap"] != "inactive" || second["ub_state"] != "UP" || second["ub_gap"] != "unknown" || second["ub_domain"] != nil || third["ub_gap"] != nil || third["ub_state"] != nil {
		t.Fatalf("unexpected fabric state: %v", ports)
	}
}

// Both inventories can contain live ports but no matching direct pair.
// Scope validation must follow the protocol's actual plan, not count cards.
func TestUBNetworkEmptyTestPlan(t *testing.T) {
	n := newNetworkAPI(t)
	for i, uuid := range []string{"asc-a", "asc-b"} {
		if _, err := n.store.RegisterNode(uuid, store.HashToken(uuid), uuid); err != nil {
			t.Fatal(err)
		}
		if err := n.store.UpdateNodeStatus(uuid, directNode(uuid, i)); err != nil {
			t.Fatal(err)
		}
	}
	n.expect(n.admin, http.MethodPost, "/api/v1/networks", `{"name":"ub","roles":["compute"],"type":"accelerator_ub"}`, http.StatusCreated)
	n.expect(n.admin, http.MethodPost, "/api/v1/networks/1/attachments/batch", `{"node_uuids":["asc-a","asc-b"]}`, http.StatusOK)
	const path = "/api/v1/networks/1/tests"
	const matrix = `{"kind":"card_matrix","scope":"all"}`
	peer := directNode("asc-b", 1)
	for _, card := range peer.Network.AcceleratorPorts {
		card.UB.Domain = "other"
	}
	if err := n.store.UpdateNodeStatus("asc-b", peer); err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{matrix, `{"kind":"card_ping","scope":"all"}`} {
		n.expectCode(http.MethodPost, path+"/estimate", body, http.StatusBadRequest, "NETWORK_TEST_NO_PROBES")
		n.expectCode(http.MethodPost, path, body, http.StatusBadRequest, "NETWORK_TEST_NO_PROBES")
	}
	// Restore one of the two cards. Partial coverage is still useful.
	peer.Network.AcceleratorPorts[0].UB.Domain = "superpod"
	if err := n.store.UpdateNodeStatus("asc-b", peer); err != nil {
		t.Fatal(err)
	}
	got := n.expect(n.admin, http.MethodPost, path+"/estimate", matrix, http.StatusOK)
	if probes := got["card"].(map[string]any)["probes"]; probes != float64(2) {
		t.Fatalf("partial matrix probes = %v, want 2", probes)
	}
	n.expect(n.admin, http.MethodPost, path, matrix, http.StatusAccepted)
}
