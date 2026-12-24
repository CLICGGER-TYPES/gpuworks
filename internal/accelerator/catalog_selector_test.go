package accelerator

import "testing"

func TestCatalogSelectorLabel(t *testing.T) {
	for _, tc := range []struct{ vendor, cc, arch, want string }{
		{VendorNVIDIA, ">=8.0", "sm_80", "NVIDIA (CC >=8.0)"}, {VendorNVIDIA, "", "sm_90", "NVIDIA (sm_90)"},
		{VendorAscend, "", "910B", "Ascend 910B"}, {VendorAscend, "", "", "Ascend"},
		{VendorAMD, "", "gfx942", "AMD"}, {"t-head", "", "", "PPU"}, {"alibaba", "", "", "PPU"}, {"custom", "", "", "CUSTOM"}, {"", "", "", ""},
	} {
		if got := CatalogSelectorLabel(tc.vendor, tc.cc, tc.arch); got != tc.want {
			t.Errorf("%#v: got %q", tc, got)
		}
	}
}
