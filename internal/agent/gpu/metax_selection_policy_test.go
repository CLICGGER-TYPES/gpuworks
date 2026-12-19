package gpu

import (
	"testing"

	"gpuworks.ai/gpuworks/internal/accelerator"
)

// MetaX declares a workload runtime (Docker), so it is no longer a
// discovery-only vendor: the automatic choice follows the registered order,
// where MetaX stands before NVIDIA's compatibility CLI like the other
// vendors whose hosts are commonly left with a stale nvidia-smi. A host that
// answers with a valid mx-smi listing is a MetaX host.
//
// A host carrying both real MetaX cards and real NVIDIA cards is therefore
// reported as MetaX. Which vendor such a host should report is a question
// for the shared selection policy, not for this vendor's definition.
func TestMetaXAutomaticSelectionFollowsTheRegisteredOrder(t *testing.T) {
	metax := &choiceTestProber{vendor: accelerator.VendorMetaX, available: true}
	metaxSilent := &choiceTestProber{vendor: accelerator.VendorMetaX}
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
			metax,
		},
		{
			"MetaX answers beside an NVIDIA card whose driver failed",
			[]Prober{metax, nvidiaFailed},
			func(v string) bool { return v == accelerator.VendorNVIDIA },
			metax,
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
			"MetaX does not answer",
			[]Prober{metaxSilent, nvidia},
			func(v string) bool { return v == accelerator.VendorNVIDIA },
			nvidia,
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
