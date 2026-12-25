package diagnostics

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
)

func TestRegularBundleIncludesRemovedEventInstancesAndTheirNodes(t *testing.T) {
	m, nodes, _ := newManager(t)
	termForCollections(t, m, time.Second)
	nodes.online["n-run"] = true
	nodes.online["n-old-fail"] = true
	now := time.Date(2026, 12, 25, 11, 0, 0, 0, time.UTC)
	m.now = func() time.Time { return now }
	src := &fakeSources{
		named: []StartupInstance{
			{UUID: "inst-1", NodeUUID: "n-run"},
			{UUID: "inst-failed-gone", NodeUUID: "n-old-fail"},
		},
		nodeTar: map[string][]byte{
			"n-run": tarOf(t, map[string]string{
				"agent.log":             "time=" + now.Add(-10*time.Minute).Format(time.RFC3339Nano) + " level=INFO msg=ok\n",
				"dmesg-hardware.log":    "[100.0] devmm_shm_send_info_to_dev ret=-12\n",
				"accelerator-links.txt": "npu0: link status: UP\n",
			}),
			"n-old-fail": tarOf(t, map[string]string{
				"agent.log": "time=" + now.Add(-10*time.Minute).Format(time.RFC3339Nano) + " level=INFO msg=old\n",
			}),
		},
	}
	m.SetSources(src)

	b, err := m.StartBundle(context.Background(), BundleRequest{
		DeploymentIDs: []uint{7},
		RequestedBy:   "admin",
	})
	if err != nil {
		t.Fatal(err)
	}
	done := waitBundle(t, m, b.ID)
	if done.State != "ready" {
		t.Fatalf("bundle failed: %+v", done)
	}
	if !slices.Contains(done.Instances, "inst-1") || !slices.Contains(done.Instances, "inst-failed-gone") {
		t.Fatalf("instances = %v, want both present and removed historical instance", done.Instances)
	}
	if !slices.Contains(done.Nodes, "n-run") || !slices.Contains(done.Nodes, "n-old-fail") {
		t.Fatalf("nodes = %v, want both current and historical nodes", done.Nodes)
	}
	files := readArchive(t, m.bundleArchive(b.ID))
	if !strings.Contains(files["instances/inst-failed-gone.log"], "inst-failed-gone") {
		t.Fatalf("missing removed instance log: %q", files["instances/inst-failed-gone.log"])
	}
	if !strings.Contains(files["nodes/n-run/dmesg-hardware.log"], "devmm_shm_send_info_to_dev") {
		t.Fatalf("missing dmesg-hardware.log: %q", files["nodes/n-run/dmesg-hardware.log"])
	}
	if !strings.Contains(files["nodes/n-run/accelerator-links.txt"], "npu0: link status: UP") {
		t.Fatalf("missing accelerator-links.txt: %q", files["nodes/n-run/accelerator-links.txt"])
	}
	summary := files["summary.md"]
	if !strings.Contains(summary, "# GPUWorks Diagnostics Summary") || !strings.Contains(summary, "1 deployment(s), 2 instance(s), 2 node(s)") {
		t.Fatalf("summary.md = %s", summary)
	}
	items := map[string]BundleItem{}
	for _, it := range done.Items {
		items[it.Path] = it
	}
	if items["summary.md"].ID() != BundleItemSummary || items["summary.md"].Status != proto.CheckPass {
		t.Fatalf("summary item = %+v", items["summary.md"])
	}
	if items["nodes/n-run/dmesg-hardware.log"].ID() != BundleItemNodeDmesg {
		t.Fatalf("dmesg item = %+v", items["nodes/n-run/dmesg-hardware.log"])
	}
	if items["nodes/n-run/accelerator-links.txt"].ID() != BundleItemNodeAcceleratorLinks {
		t.Fatalf("links item = %+v", items["nodes/n-run/accelerator-links.txt"])
	}
}

func TestEmptyScopeSummaryWarnsExplicitly(t *testing.T) {
	m, _, _ := newManager(t)
	termForCollections(t, m, time.Second)
	now := time.Date(2026, 12, 25, 11, 0, 0, 0, time.UTC)
	m.now = func() time.Time { return now }
	m.SetSources(&fakeSources{})

	b, err := m.StartBundle(context.Background(), BundleRequest{RequestedBy: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	done := waitBundle(t, m, b.ID)
	if done.State != "ready" {
		t.Fatalf("bundle failed: %+v", done)
	}
	files := readArchive(t, m.bundleArchive(b.ID))
	if !strings.Contains(files["summary.md"], "WARNING") || !strings.Contains(files["summary.md"], "server logs and cluster metadata only") {
		t.Fatalf("empty scope summary should warn: %s", files["summary.md"])
	}
}
