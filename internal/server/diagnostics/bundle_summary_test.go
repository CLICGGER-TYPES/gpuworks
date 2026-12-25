package diagnostics

import (
	"context"
	"fmt"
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
	if !b.From.Equal(now.Add(-24*time.Hour)) || !b.To.Equal(now) {
		t.Fatalf("default window = %s to %s, want the last 24 hours", b.From, b.To)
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

// The timeline keeps the latest events of all the deployments, whichever
// order their records come in, and names the ones that ended a retry.
func TestSummaryTimelineKeepsTheLatestAcrossDeployments(t *testing.T) {
	base := time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)
	var events []map[string]any
	for dep, day := range []int{1, 0} { // the first deployment's are the newer
		for i := range maxSummaryEvents {
			events = append(events, map[string]any{"DeploymentID": dep + 1, "Code": "REPLICA_REBUILT",
				"CreatedAt": base.AddDate(0, 0, day).Add(time.Duration(i) * time.Minute).Format(time.RFC3339Nano)})
		}
	}
	events = append(events, map[string]any{"DeploymentID": 2, "Code": "UNIT_RETRY_EXHAUSTED", "CreatedAt": base.AddDate(0, 0, 2).Format(time.RFC3339Nano)})
	text := renderBundleSummary(Bundle{}, map[string]any{
		"events":      events,
		"deployments": []map[string]any{{"ID": 1, "Name": "a|b", "State": "running", "Engine": "vllm", "Image": "img:v1"}},
	}, "")
	if newer, older := strings.Count(text, "`2026-12-25T"), strings.Count(text, "`2026-12-24T"); newer != maxSummaryEvents-1 || older != 0 {
		t.Fatalf("timeline keeps %d newer and %d older events:\n%s", newer, older, text)
	}
	if !strings.Contains(text, "`UNIT_RETRY_EXHAUSTED`") || !strings.Contains(text, fmt.Sprintf("latest %d of %d", maxSummaryEvents, len(events))) {
		t.Fatalf("timeline = %s", text)
	}
	if !strings.Contains(text, "| 1 | `a\\|b` | `running` | `vllm` | `img:v1` | false |") {
		t.Fatalf("deployments table = %s", text)
	}
}
