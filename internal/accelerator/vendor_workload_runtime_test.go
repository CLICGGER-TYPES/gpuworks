package accelerator

import "testing"

// A definition that lists no runtime carries no workload, which is what tells
// a discovery-only vendor from one whose cards can be given to a workload. A
// vendor this build does not know is neither.
func TestWorkloadRuntimeDeclared(t *testing.T) {
	for _, tc := range []struct {
		vendor          string
		declared, known bool
	}{
		{VendorMetaX, false, true},
		{VendorNVIDIA, true, true},
		{VendorKunlunxin, true, true},
		{"no-such-vendor", false, false},
	} {
		declared, known := WorkloadRuntimeDeclared(tc.vendor)
		if declared != tc.declared || known != tc.known {
			t.Errorf("WorkloadRuntimeDeclared(%q) = (%v, %v), want (%v, %v)", tc.vendor, declared, known, tc.declared, tc.known)
		}
	}
}
