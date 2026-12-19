package accelerator

import "strings"

// metaxVendor is MetaX MXC. The MXC550 PCI identity was observed as
// 9999:4000, class 0x0380, bound to the metax driver, in November 2026.
var metaxVendor = vendorSpec{
	id:         VendorMetaX,
	brand:      "MetaX",
	frameworks: []string{"maca", "cu-bridge"},
	named: func(v string) bool {
		return v == "cu-bridge" || v == "metax" || strings.HasPrefix(v, "metax ") || v == "maca" || strings.HasPrefix(v, "maca ") || strings.HasPrefix(v, "mxc")
	},
	precedence:   25,
	namePrefixes: []string{"metax"},
	domestic:     true,

	tool:           "mx-smi",
	detectCommand:  "mx-smi",
	controlDevices: []string{"/dev/mxcd"},
	pciID:          0x9999,
	pci:            &pciVendor{classes: []uint32{0x0380}, drivers: []string{"metax", "METAX"}},
	pciModels:      []PCIModel{{Device: 0x4000, Name: "MXC550", Provenance: "mx-smi 3.100.0 on a MetaX host, November 2026: eight MXC550 cards; lspci reports 9999:4000"}},
	arch:           func(archID, _ string) Arch { return Arch{ID: archID, Family: metaxFamily(archID)} },

	// Verified on an eight-card MXC550 host on 2026-12-12: a container given
	// /dev/mxcd and one card's DRM render node on Docker sees exactly that
	// card, allocates on it, and cannot open another card's node. No other
	// runtime driver was tried.
	runtimes:        []string{RuntimeDocker},
	hostOS:          "linux",
	hostArch:        "amd64",
	explicitDevices: true,
	// The MACA runtime reads this key to pick the cards a container gets, and
	// the image's cu-bridge reads CUDA_VISIBLE_DEVICES for the same cards.
	// Which cards a workload gets is the scheduler's alone: a deployment that
	// states the key is warned that it is ignored (ADR 0129 decision 8), and
	// the agent's grant writes the value the container must see.
	runtimeEnv: []RuntimeEnv{{Key: "MACA_VISIBLE_DEVICES", Class: RuntimeEnvCardSelection}},

	ownCatalogImage: true,

	cardChecks: true,
	healthGuide: func(card HealthCard, _ string, _ []HealthField) (HealthGuide, bool) {
		if card.Code != HealthCLIUnanswered && card.Code != HealthVendorFault {
			return HealthGuide{}, false
		}
		return HealthGuide{Recheck: "mx-smi -L"}, true
	},
}

func metaxFamily(archID string) string {
	id := strings.ToUpper(strings.NewReplacer("_", "", "-", "", " ", "").Replace(archID))
	if strings.HasPrefix(id, "MXC") {
		return strings.ToLower(id[2:])
	}
	return ""
}
