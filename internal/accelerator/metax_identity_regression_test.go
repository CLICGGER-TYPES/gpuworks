package accelerator

import "testing"

func TestMetaXIdentityFromModelAndAliases(t *testing.T) {
	for _, name := range []string{"MXC550", "MetaX MXC550", "  mxc400  "} {
		if got := InferVendor("", name, "", ""); got != VendorMetaX {
			t.Errorf("InferVendor(%q) = %q", name, got)
		}
	}
	for _, alias := range []string{"MACA", "MACA 3.8", "MetaX", "MXC550"} {
		if got := NormalizeVendor(alias); got != VendorMetaX {
			t.Errorf("NormalizeVendor(%q) = %q", alias, got)
		}
	}
	for _, alias := range []string{"macaron", "unrelated-maca-label", "metaxylophone"} {
		if got := NormalizeVendor(alias); got == VendorMetaX {
			t.Errorf("unrelated %q classified MetaX", alias)
		}
	}
	if got := InferVendor("AMD", "MXC550", "", ""); got != VendorAMD {
		t.Errorf("explicit vendor lost: %s", got)
	}
}

// The bound kernel module is read from the sysfs driver symlink, whose name
// the host reports uppercase. Pin both spellings so neither is dropped as a
// duplicate, and pin the near misses that must stay unattributable.
func TestMetaXAcceleratorDriverNames(t *testing.T) {
	const vendorID = 0x9999
	for _, driver := range []string{"metax", "METAX"} {
		if !IsVendorAcceleratorDriver(vendorID, driver) {
			t.Errorf("IsVendorAcceleratorDriver(%#x, %q) = false, want true", vendorID, driver)
		}
	}
	for _, driver := range []string{"", "MetaX", "metax_drv", "mxc", "mxcd", " metax", "vfio-pci", "pci-stub"} {
		if IsVendorAcceleratorDriver(vendorID, driver) {
			t.Errorf("IsVendorAcceleratorDriver(%#x, %q) = true, want false", vendorID, driver)
		}
	}
}
