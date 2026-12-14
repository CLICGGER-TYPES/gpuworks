package gpu

import (
	"testing"

	"gpuworks.ai/gpuworks/internal/accelerator"
)

// MetaX is registered before NVIDIA and answers as soon as mx-smi lists a
// card, so a host that carries both a stale mx-smi and real NVIDIA cards
// would otherwise be reported as MetaX and lose the cards it runs workloads
// on. The automatic choice belongs to the workload vendor whose cards are
// physically on the bus, and to MetaX when no such card is there to be found.
func TestMetaXAutomaticSelectionYieldsToPhysicalWorkloadVendors(t *testing.T) {
	metax := &choiceTestProber{vendor: accelerator.VendorMetaX, available: true}
	nvidia := &choiceTestProber{vendor: accelerator.VendorNVIDIA, available: true}
	nvidiaFailed := &choiceTestProber{vendor: accelerator.VendorNVIDIA}
	unknown := &choiceTestProber{vendor: "no-such-vendor", available: true}

	name := func(p Prober) string {
		if p == nil {
			return "none"
		}
		return p.Vendor()
	}

	for _, tc := range []struct {
		name    string
		probers []Prober
		onBus   func(string) bool
		want    Prober
	}{
		{
			"MetaX answers beside a working NVIDIA card",
			[]Prober{metax, nvidia},
			func(v string) bool { return v == accelerator.VendorNVIDIA },
			nvidia,
		},
		{
			"MetaX answers beside an NVIDIA card whose driver failed",
			[]Prober{metax, nvidiaFailed},
			func(v string) bool { return v == accelerator.VendorNVIDIA },
			nvidiaFailed,
		},
		{
			"only MetaX cards on the bus",
			[]Prober{metax, nvidia},
			func(v string) bool { return v == accelerator.VendorMetaX },
			metax,
		},
		{
			"no PCI facts, as in a container",
			[]Prober{metax, nvidia},
			func(string) bool { return false },
			metax,
		},
		{
			"a vendor this build does not know keeps the registered order",
			[]Prober{unknown, nvidia},
			func(v string) bool { return v == accelerator.VendorNVIDIA },
			unknown,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := firstAvailableWithBus(tc.probers, tc.onBus); got != tc.want {
				t.Fatalf("automatic choice = %s, want %s", name(got), name(tc.want))
			}
		})
	}

	// An operator's choice is the operator's: it is never yielded.
	if got := chosenProber([]Prober{metax, nvidia}, accelerator.VendorMetaX); got != metax {
		t.Fatalf("explicit MetaX choice = %s, want %s", name(got), name(metax))
	}
}
