package app

import (
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/rollup"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Card time counts a card as capacity only where the node's runtime carries
// it: a node whose runtime does not carry the vendor's cards can take no
// deployment, so its card-hours are not schedulable ones.
func TestOpsStatsCountsACardItsRuntimeDoesNotCarryAsUnschedulable(t *testing.T) {
	now := time.Date(2026, 12, 13, 2, 0, 0, 0, time.UTC)
	ops, st, _ := newTestOpsStats(t, &now)
	for _, tc := range []struct{ uuid, runtime string }{{"n-docker", "docker"}, {"n-nerdctl", "nerdctl"}} {
		node, err := st.RegisterNode(tc.uuid, store.HashToken(tc.uuid), tc.uuid)
		if err != nil {
			t.Fatal(err)
		}
		if err := st.DB().Model(&store.Node{}).Where("id = ?", node.ID).Updates(map[string]any{
			"state": store.NodeStateOnline, "os": "linux", "arch": "amd64", "runtime_driver": tc.runtime,
		}).Error; err != nil {
			t.Fatal(err)
		}
		card := store.GPU{NodeID: node.ID, Ident: "GPU-mx", Index: 0, Name: "MXC550", Vendor: "metax", MemoryTotal: 64 << 30}
		if err := st.DB().Create(&card).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := ops.sampleGPUTime(t.Context(), now, time.Minute); err != nil {
		t.Fatal(err)
	}
	_, capacity := ops.gpuTimes.Take()
	c := capacity[rollup.CapacityKey{HourMS: rollup.HourMS(now), GPUModel: "MXC550"}]
	if c.TotalGPUSeconds != 120 || c.SchedulableGPUSeconds != 60 {
		t.Fatalf("capacity = %+v, want both cards counted and only the docker node's schedulable", c)
	}
}
