package gpu

import "strings"

// amdDeviceNames names AMD GPUs by PCI device ID for hosts whose amdgpu
// driver exposes no product_name: virtual functions on cloud GPU droplets,
// and Radeon / Radeon PRO boards, whose driver never writes one. Names
// follow libdrm's amdgpu.ids, except 0x74b9, observed on MI325X cloud
// instances. Where one device ID covers several products told apart by the
// PCI revision, byRevision names each known revision and name covers the
// rest. A device not listed keeps the "AMD GPU 0x…" fallback name.
var amdDeviceNames = map[string]struct {
	name       string
	byRevision map[string]string
}{
	// Instinct.
	"0x738c": {name: "AMD Instinct MI100"},
	"0x738e": {name: "AMD Instinct MI100"},
	"0x7408": {name: "AMD Instinct MI250X"},
	"0x740c": {name: "AMD Instinct MI250X/MI250"},
	"0x740f": {name: "AMD Instinct MI210"},
	"0x74a0": {name: "AMD Instinct MI300A"},
	"0x74a1": {name: "AMD Instinct MI300X"},
	"0x74b5": {name: "AMD Instinct MI300X"},
	"0x74a5": {name: "AMD Instinct MI325X"},
	"0x74b9": {name: "AMD Instinct MI325X"},
	"0x75a0": {name: "AMD Instinct MI350X"},
	"0x75a3": {name: "AMD Instinct MI355X"},
	// Radeon PRO and Radeon, RDNA3 (gfx1100/gfx1101/gfx1102).
	"0x7448": {name: "AMD Radeon PRO W7900"},
	"0x7449": {name: "AMD Radeon PRO W7800 48GB"},
	"0x744a": {name: "AMD Radeon PRO W7900 Dual Slot"},
	"0x744b": {name: "AMD Radeon PRO W7900D"},
	"0x744c": {name: "AMD Radeon RX 7900 Series", byRevision: map[string]string{
		"0xc8": "AMD Radeon RX 7900 XTX", "0xcc": "AMD Radeon RX 7900 XT",
		"0xce": "AMD Radeon RX 7900 GRE", "0xcf": "AMD Radeon RX 7900M"}},
	"0x745e": {name: "AMD Radeon PRO W7800"},
	"0x7460": {name: "AMD Radeon PRO V710"},
	"0x7461": {name: "AMD Radeon PRO V710"},
	"0x7470": {name: "AMD Radeon PRO W7700"},
	"0x747e": {name: "AMD Radeon RX 7800/7700 Series", byRevision: map[string]string{
		"0xc8": "AMD Radeon RX 7800 XT", "0xff": "AMD Radeon RX 7700 XT", "0xdb": "AMD Radeon RX 7700"}},
	// Radeon AI PRO and Radeon, RDNA4 (gfx1200/gfx1201).
	"0x7550": {name: "AMD Radeon RX 9070 Series", byRevision: map[string]string{
		"0xc0": "AMD Radeon RX 9070 XT", "0xc2": "AMD Radeon RX 9070 GRE", "0xc3": "AMD Radeon RX 9070"}},
	"0x7551": {name: "AMD Radeon AI PRO R9000 Series", byRevision: map[string]string{
		"0xc0": "AMD Radeon AI PRO R9700", "0xc1": "AMD Radeon AI PRO R9700S", "0xc8": "AMD Radeon AI PRO R9600D"}},
	"0x7590": {name: "AMD Radeon RX 9060 Series", byRevision: map[string]string{
		"0xc0": "AMD Radeon RX 9060 XT", "0xc7": "AMD Radeon RX 9060"}},
}

// amdDeviceName names a card from its sysfs device and revision attributes,
// or returns "" for a device not in the table.
func amdDeviceName(device, revision string) string {
	entry, ok := amdDeviceNames[strings.ToLower(strings.TrimSpace(device))]
	if !ok {
		return ""
	}
	if name := entry.byRevision[strings.ToLower(strings.TrimSpace(revision))]; name != "" {
		return name
	}
	return entry.name
}
