package gpu

import (
	"context"
	"testing"
)

// Cloud virtual functions and Radeon boards expose no product_name; known
// device IDs are named (by PCI revision where one ID covers several
// products), while the driver's product_name still wins when present.
func TestAMDNamesWithoutProductName(t *testing.T) {
	const p = "/sys/class/drm/card2/device/"
	for _, tc := range []struct{ device, revision, product, want string }{
		{"0x74b9", "", "", "AMD Instinct MI325X"},
		{"0x74A1\n", "0x00\n", "", "AMD Instinct MI300X"},
		{"0x74b9", "", "AMD Instinct MI325X OAM", "AMD Instinct MI325X OAM"},
		{"0x744b\n", "0x00\n", "", "AMD Radeon PRO W7900D"},
		{"0x744c", "0xCC\n", "", "AMD Radeon RX 7900 XT"},
		{"0x744c", "0x01", "", "AMD Radeon RX 7900 Series"}, // unlisted revision keeps the device's name
		{"0x7551", "0xc0", "", "AMD Radeon AI PRO R9700"},
		{"0x7399", "", "", "AMD GPU 0x7399"}, // KFD device_id no longer matches, so no arch suffix
	} {
		files := amdFiles()
		files[p+"device"] = tc.device
		if tc.revision != "" {
			files[p+"revision"] = tc.revision
		}
		if tc.product == "" {
			delete(files, p+"product_name")
		} else {
			files[p+"product_name"] = tc.product
		}
		gs, err := testAMD(files).Probe(context.Background())
		if err != nil || len(gs) != 1 {
			t.Fatalf("%s: inventory %v %v", tc.device, gs, err)
		}
		if gs[0].Name != tc.want {
			t.Fatalf("%q/%q: name = %q, want %q", tc.device, tc.product, gs[0].Name, tc.want)
		}
	}
}
