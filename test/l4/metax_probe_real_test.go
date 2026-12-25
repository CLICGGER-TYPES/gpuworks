//go:build l4

package l4

import (
	"context"
	"os"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/agent/gpu"
	"gpuworks.ai/gpuworks/internal/agent/gpu/pcicards"
	agentruntime "gpuworks.ai/gpuworks/internal/agent/runtime"
)

// GPUWORKS_REAL_METAX=1 go test -tags=l4 -run '^TestL4MetaXPoolInventoryProcesses$' -v ./test/l4
// Run on the hardware host to corroborate the CLI inventory with PCI. The
// queries do not create a runtime context or allocate memory on a card.
func TestL4MetaXPoolInventoryProcesses(t *testing.T) {
	if os.Getenv("GPUWORKS_REAL_METAX") != "1" {
		if os.Getenv("GPUWORKS_TEST_STRICT") == "1" {
			t.Fatal("set GPUWORKS_REAL_METAX=1 for read-only MetaX inventory")
		}
		t.Skip("set GPUWORKS_REAL_METAX=1 for read-only MetaX inventory")
	}
	pci, _ := (pcicards.Scanner{}).Scan()
	native := make(map[string]bool)
	for _, device := range pci {
		if device.Vendor == accelerator.VendorMetaX && accelerator.IsVendorAcceleratorDriver(device.VendorID, device.Driver) {
			native[device.BDF] = true
		}
	}
	if len(native) == 0 {
		t.Fatal("no native MetaX device on the local PCI bus")
	}
	p := &gpu.MetaXProber{}
	if !p.Available() {
		t.Fatal("mx-smi inventory unavailable")
	}
	cards, err := p.Probe(context.Background())
	if err != nil || len(cards) == 0 {
		t.Fatalf("probe cards=%d err=%v", len(cards), err)
	}
	for _, card := range cards {
		if !native[card.PCIeBDF] {
			t.Fatalf("card index %d has no matching native MetaX PCI device", card.Index)
		}
	}
	processes, err := p.ComputeProcesses(context.Background())
	if err != nil {
		t.Fatalf("process query: %v", err)
	}
	metrics, err := p.Metrics(context.Background())
	if err != nil || len(metrics) != len(cards) {
		t.Fatalf("metrics=%d cards=%d err=%v", len(metrics), len(cards), err)
	}
	for _, card := range cards {
		t.Logf("index=%d model=%s memory_gib=%d healthy=%v", card.Index, card.Name, card.MemoryTotalBytes>>30, card.Healthy)
	}
	framework, version := p.Framework(context.Background())
	driver := p.DriverVersion(context.Background())
	if driver == "" || framework == "" || version == "" {
		t.Fatalf("missing driver or framework version: driver=%q framework=%q/%q", driver, framework, version)
	}
	t.Logf("processes=%d driver=%s framework=%s/%s", len(processes), driver, framework, version)
	result := p.RuntimeInjection([]int{cards[0].Index})
	if result.UnsupportedReason == "" || !result.Grant.Empty() || len(result.Env) != 0 || len(result.ClearEnv) != 0 || len(result.Mounts) != 0 {
		t.Fatalf("MetaX injection did not refuse without side effects: %+v", result)
	}
	// The grant itself only reads mx-smi and sysfs: on Docker it hands over
	// the control node and the selected card's render node, and no mount.
	granted := p.RuntimeInjectionForDriver([]int{cards[0].Index}, agentruntime.Target{Name: "docker", View: agentruntime.ViewGranted})
	if granted.UnsupportedReason != "" || len(granted.Grant.Devices) != 2 || len(granted.Mounts) != 0 {
		t.Fatalf("MetaX grant on docker = %+v", granted)
	}
	if granted.Grant.Devices[0].Path != "/dev/mxcd" || !strings.HasPrefix(granted.Grant.Devices[1].Path, "/dev/dri/renderD") {
		t.Fatalf("MetaX grant devices = %+v", granted.Grant.Devices)
	}
}
