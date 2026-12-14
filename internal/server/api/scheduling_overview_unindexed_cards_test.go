package api

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Owned GPUs with Index < 0 (not listed by the vendor tool, e.g. faulty or
// fallen off the bus) cannot appear as heatmap cells in nodes[].cards because
// they have no device index, and the scheduler refuses them regardless of
// CanTakeWork(). They must still be counted in OverviewSummary (and thus in
// GET /api/v1/dashboard/summary) so both pages agree with each other and with
// Nodes.GPUs, never inflating free with unschedulable cards.
func TestOverviewAndDashboardCountUnindexedOwnedGPUsConsistently(t *testing.T) {
	rig := newOverviewRig(t)
	now := time.Now()

	// Align base fixture nodes' GPUCount with their owned GPUs (as agent heartbeats do)
	// so Nodes.GPUs reflects total owned fleet cards.
	for name, count := range map[string]int{"gpu-a": 2, "gpu-b": 1, "gpu-c": 3} {
		if err := rig.st.DB().Model(&store.Node{}).Where("uuid = ?", name).Update("gpu_count", count).Error; err != nil {
			t.Fatal(err)
		}
	}

	// Online node with:
	// - 2 listed healthy cards (Index 0, 1) -> free
	// - 2 unindexed faulty owned cards (Index -1) -> unhealthy
	// - 1 unindexed operator-allowed owned card (Index -1, SchedulingAllowedAt != nil)
	//   -> still unhealthy because the scheduler refuses Index < 0
	// - 1 unindexed foreign/passed-through card (Index -1, vfio) -> excluded (not owned)
	onlineNode, err := rig.st.RegisterNode("gpu-faulty", store.HashToken("gpu-faulty"), "gpu-faulty")
	if err != nil {
		t.Fatal(err)
	}
	for _, gpu := range []store.GPU{
		{NodeID: onlineNode.ID, Index: 0, Ident: "pci:0000:10:00.0", Name: "RTX 3090", Vendor: "nvidia", MemoryTotal: 24 << 30},
		{NodeID: onlineNode.ID, Index: 1, Ident: "pci:0000:11:00.0", Name: "RTX 3090", Vendor: "nvidia", MemoryTotal: 24 << 30},
		{NodeID: onlineNode.ID, Index: -1, Ident: "pci:0000:12:00.0", Name: "RTX 3090", Vendor: "nvidia", MemoryTotal: 0, HealthStatus: "Error"},
		{NodeID: onlineNode.ID, Index: -1, Ident: "pci:0000:13:00.0", Name: "RTX 3090", Vendor: "nvidia", MemoryTotal: 0, HealthStatus: "Error"},
		{NodeID: onlineNode.ID, Index: -1, Ident: "pci:0000:14:00.0", Name: "RTX 3090", Vendor: "nvidia", MemoryTotal: 0, HealthStatus: "Error", SchedulingAllowedAt: &now},
		{NodeID: onlineNode.ID, Index: -1, Ident: "pci:0000:15:00.0", Name: "RTX 3090", Vendor: "nvidia", MemoryTotal: 0, Ownership: accelerator.CardPassedThrough},
	} {
		if err := rig.st.DB().Create(&gpu).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := rig.st.DB().Model(onlineNode).Update("gpu_count", 5).Error; err != nil {
		t.Fatal(err)
	}

	// Offline node with 1 owned unindexed card: must count as offline, not unhealthy.
	offlineNode, err := rig.st.RegisterNode("gpu-off-unindexed", store.HashToken("gpu-off-unindexed"), "gpu-off-unindexed")
	if err != nil {
		t.Fatal(err)
	}
	rig.offline["gpu-off-unindexed"] = true
	if err := rig.st.DB().Create(&store.GPU{
		NodeID: offlineNode.ID, Index: -1, Ident: "pci:0000:20:00.0", Name: "RTX 3090", Vendor: "nvidia", HealthStatus: "Error",
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := rig.st.DB().Model(offlineNode).Update("gpu_count", 1).Error; err != nil {
		t.Fatal(err)
	}

	// 1. Check GET /api/v1/scheduling/overview
	ovRec := rig.do(rig.session, http.MethodGet, "/api/v1/scheduling/overview", "")
	if ovRec.Code != http.StatusOK {
		t.Fatalf("GET /scheduling/overview = %d %s", ovRec.Code, ovRec.Body.String())
	}
	var ov dto.SchedulingOverview
	if err := json.Unmarshal(ovRec.Body.Bytes(), &ov); err != nil {
		t.Fatal(err)
	}
	// Heatmap cards must not contain any Index < 0 entries.
	cellCount := 0
	for _, n := range ov.Nodes {
		for _, c := range n.Cards {
			if c.Index < 0 {
				t.Fatalf("node %s emitted unindexed heatmap card %+v", n.Name, c)
			}
			cellCount++
		}
	}
	if cellCount != 8 {
		t.Fatalf("heatmap cell count = %d, want 8 (only listed owned cards)", cellCount)
	}
	// Base overviewRig: 6 listed cards (gpu-a:2, gpu-b:1 offline, gpu-c:3 with 1 free).
	// Plus gpu-faulty: 5 owned (2 listed free, 3 unindexed unhealthy including operator-allowed; vfio excluded).
	// Plus gpu-off-unindexed: 1 owned offline unindexed.
	// Total = 12 cards, Unhealthy = 3, Offline = 2, Free = 1 (base) + 2 = 3.
	if ov.Summary.Cards != 12 || ov.Summary.Unhealthy != 3 || ov.Summary.Offline != 2 || ov.Summary.Free != 3 {
		t.Fatalf("overview summary = %+v, want cards=12 unhealthy=3 offline=2 free=3", ov.Summary)
	}
	if sum := ov.Summary.Awake + ov.Summary.Asleep + ov.Summary.Free + ov.Summary.HeldOutside + ov.Summary.Unhealthy + ov.Summary.Offline; sum != ov.Summary.Cards {
		t.Fatalf("overview summary buckets sum to %d, want %d (%+v)", sum, ov.Summary.Cards, ov.Summary)
	}

	// 2. Check GET /api/v1/dashboard/summary matches overview summary and Nodes.GPUs
	dashRec := rig.do(rig.session, http.MethodGet, "/api/v1/dashboard/summary", "")
	if dashRec.Code != http.StatusOK {
		t.Fatalf("GET /dashboard/summary = %d %s", dashRec.Code, dashRec.Body.String())
	}
	var dash dto.DashboardSummary
	if err := json.Unmarshal(dashRec.Body.Bytes(), &dash); err != nil {
		t.Fatal(err)
	}
	if dash.Cards == nil {
		t.Fatal("dash.Cards is nil")
	}
	if dash.Cards.OverviewSummary != ov.Summary {
		t.Fatalf("dashboard cards summary = %+v, want overview summary %+v", dash.Cards.OverviewSummary, ov.Summary)
	}
	if dash.Cards.Cards != dash.Nodes.GPUs {
		t.Fatalf("dashboard cards total = %d, want Nodes.GPUs = %d", dash.Cards.Cards, dash.Nodes.GPUs)
	}
}
