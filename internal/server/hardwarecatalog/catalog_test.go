package hardwarecatalog

import (
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/accelerator"
)

func TestCatalogUsesTwoLevelNVIDIAClassification(t *testing.T) {
	want := map[string]struct {
		cc       float64
		category string
		arch     string
	}{
		"NVIDIA B300":          {10.3, CategoryDataCenter, "Blackwell"},
		"NVIDIA H100":          {9.0, CategoryDataCenter, "Hopper"},
		"NVIDIA RTX Spark N1X": {12.1, CategoryWorkstation, "Blackwell"},
		"GeForce RTX 4090":     {8.9, CategoryWorkstation, "Ada"},
		"GeForce RTX 2080 Ti":  {7.5, CategoryWorkstation, "Turing"},
		"NVIDIA V100":          {7.0, CategoryDataCenter, "Volta"},
	}
	for _, gpu := range List() {
		expected, exists := want[gpu.Name]
		if !exists {
			continue
		}
		if gpu.Vendor != "nvidia" || gpu.CC != expected.cc || gpu.Category != expected.category || gpu.Architecture != expected.arch {
			t.Fatalf("%s = %+v, want %+v", gpu.Name, gpu, expected)
		}
		delete(want, gpu.Name)
	}
	if len(want) != 0 {
		t.Fatalf("missing NVIDIA entries: %+v", want)
	}
}

func TestCatalogIncludesLockedDomesticChoices(t *testing.T) {
	want := map[string]string{
		"Ascend 310P": "ascend", "Ascend 910B": "ascend", "Ascend 910C": "ascend", "Ascend 950PR": "ascend", "Ascend 950DT": "ascend",
		"Hygon K100": "hygon", "Hygon K500": "hygon", "Hygon BW1000": "hygon", "Hygon BW1100": "hygon",
		"PPU ZW810E": "ppu", "PPU M890": "ppu",
	}
	for _, gpu := range List() {
		vendor, exists := want[gpu.Name]
		if !exists {
			continue
		}
		if gpu.Vendor != vendor || gpu.Category != CategoryDomestic || gpu.CC != 0 {
			t.Fatalf("%s = %+v", gpu.Name, gpu)
		}
		delete(want, gpu.Name)
	}
	if len(want) != 0 {
		t.Fatalf("missing domestic entries: %+v", want)
	}
}

func TestListReturnsCopy(t *testing.T) {
	first := List()
	first[0].Name = "mutated"
	if List()[0].Name == "mutated" {
		t.Fatal("catalog was mutated through List")
	}
}

// The static catalog is only useful for hypothetical planning if the vendor it
// names is the same word a real node reports for the same card.
func TestCatalogVendorsAreKnownAcceleratorVendors(t *testing.T) {
	known := make(map[string]struct{}, len(accelerator.KnownVendors()))
	for _, vendor := range accelerator.KnownVendors() {
		known[vendor] = struct{}{}
	}
	seen := map[string]struct{}{}
	for _, gpu := range List() {
		if _, ok := known[gpu.Vendor]; !ok {
			t.Errorf("catalog GPU %q has vendor %q, which is not in accelerator.KnownVendors() %v", gpu.Name, gpu.Vendor, accelerator.KnownVendors())
		}
		if got := accelerator.NormalizeVendor(gpu.Vendor); got != gpu.Vendor {
			t.Errorf("accelerator.NormalizeVendor(%q) = %q; a catalog vendor must be canonical", gpu.Vendor, got)
		}
		seen[gpu.Vendor] = struct{}{}
	}
	if len(seen) == 0 {
		t.Fatal("catalog is empty; the subset assertion would be vacuous")
	}
}

func TestCatalogIncludesAMDWithoutNVIDIAComputeCapability(t *testing.T) {
	want := map[string]string{"AMD Instinct MI300X": CategoryDataCenter, "AMD Radeon 8060S (AMD395)": CategoryWorkstation, "AMD Radeon PRO W7900": CategoryWorkstation, "AMD Radeon AI PRO R9700": CategoryWorkstation}
	for _, gpu := range List() {
		category, ok := want[gpu.Name]
		if !ok {
			continue
		}
		if gpu.Name == "AMD Radeon PRO W7900" && gpu.ArchID != "gfx1100" {
			t.Fatalf("W7900 architecture ID = %q", gpu.ArchID)
		}
		if gpu.Name == "AMD Radeon AI PRO R9700" && (gpu.ArchID != "gfx1201" || gpu.Architecture != "RDNA 4") {
			t.Fatalf("R9700 = %q %q", gpu.Architecture, gpu.ArchID)
		}
		if gpu.Vendor != accelerator.VendorAMD || gpu.CC != 0 || gpu.Category != category || gpu.Architecture == "" {
			t.Fatalf("AMD choice = %+v", gpu)
		}
		delete(want, gpu.Name)
	}
	if len(want) != 0 {
		t.Fatalf("missing AMD choices: %v", want)
	}
}

func TestKunlunCatalogArchitecture(t *testing.T) {
	for _, gpu := range List() {
		if gpu.Name == "Kunlunxin P800 PCIe" {
			if gpu.Architecture != "KL3" {
				t.Fatalf("architecture = %q", gpu.Architecture)
			}
			return
		}
	}
	t.Fatal("Kunlunxin P800 PCIe missing")
}

func TestCatalogEntriesHaveValidKeysAndMatchFieldInvariants(t *testing.T) {
	seenKeys := map[string]string{}
	for _, gpu := range List() {
		if gpu.Key == "" || strings.ContainsAny(gpu.Key, "\x00:") || !strings.HasPrefix(gpu.Key, "v1~") {
			t.Fatalf("invalid catalog key for %s: %q", gpu.Name, gpu.Key)
		}
		if prev, dup := seenKeys[gpu.Key]; dup {
			t.Fatalf("duplicate catalog key %q shared by %q and %q", gpu.Key, prev, gpu.Name)
		}
		seenKeys[gpu.Key] = gpu.Name
		if gpu.DisplayName == "" {
			t.Fatalf("catalog entry %s has empty DisplayName", gpu.Name)
		}
		switch accelerator.TemplateMatchField(gpu.Vendor) {
		case "cc":
			if gpu.CC <= 0 || gpu.ArchID != "" {
				t.Fatalf("%s (cc-matched) has cc=%v arch_id=%q", gpu.Name, gpu.CC, gpu.ArchID)
			}
		case "arch_id":
			if gpu.ArchID == "" || gpu.CC != 0 {
				t.Fatalf("%s (arch_id-matched) has cc=%v arch_id=%q", gpu.Name, gpu.CC, gpu.ArchID)
			}
		default:
			if gpu.CC != 0 {
				t.Fatalf("%s (name-matched) should not carry cc=%v", gpu.Name, gpu.CC)
			}
			// Name-matched catalog entries may carry informational ArchID
			// metadata (e.g. MTT S4000 mp_22), but their ChipKey must omit
			// both cc and arch_id slots so detected/catalog/custom keys align.
			if !strings.HasSuffix(gpu.Key, "~~") {
				t.Fatalf("%s (name-matched) key %q must leave cc and arch_id slots empty", gpu.Name, gpu.Key)
			}
		}
	}
}

func TestChipKeyLiteralFormatAndDomesticArchIDAlignment(t *testing.T) {
	// Pin literal v1~ keys so wire/localStorage/URL format drift is caught immediately.
	if got, want := ChipKey("nvidia", "NVIDIA H800D", "9.0", ""), "v1~nvidia~aDgwMGQ~9~"; got != want {
		t.Fatalf("NVIDIA literal key = %q, want %q", got, want)
	}
	if got, want := ChipKey("amd", "AMD Instinct MI300X", "", "GFX942"), "v1~amd~aW5zdGluY3QgbWkzMDB4~~gfx942"; got != want {
		t.Fatalf("AMD literal key = %q, want %q", got, want)
	}
	// Domestic probes report ArchID (e.g. Ascend 910C -> ArchID "910C", Hygon K100_AI -> ArchID "K100_AI"),
	// while catalog and custom entries carry none; both MUST map to the exact same key and display label.
	if got, want := ChipKey("ascend", "Ascend 910C", "", "910C"), "v1~ascend~OTEwYw~~"; got != want {
		t.Fatalf("Ascend detected key = %q, want %q", got, want)
	}
	if a, b := ChipKey("ascend", "Ascend 910C", "", "910C"), ChipKey("ascend", "Ascend 910C", "", ""); a != b {
		t.Fatalf("Ascend detected key %q != catalog key %q", a, b)
	}
	if a, b := ChipKey("hygon", "Hygon K100_AI", "", "K100_AI"), ChipKey("hygon", "K100_AI", "", ""); a != b {
		t.Fatalf("Hygon detected key %q != catalog key %q", a, b)
	}
	if got := DisplayName("ascend", "Ascend 910C", "", "910C"); got != "910C" {
		t.Fatalf("Ascend DisplayName = %q, want 910C (no duplicated arch suffix)", got)
	}
	if got := DisplayName("ascend", "GPU", "9.0", ""); got != "GPU" {
		t.Fatalf("Ascend generic DisplayName with CC = %q, want GPU (CC only applies to cc-matched vendors)", got)
	}
	if got := DisplayName("amd", "AMD Instinct MI300X", "", "gfx942"); got != "Instinct MI300X · gfx942" {
		t.Fatalf("AMD DisplayName = %q, want Instinct MI300X · gfx942", got)
	}
	if a, b := ChipKey("nvidia", "NVIDIA H100", "9", ""), ChipKey("NVIDIA", "H100", "9.0", ""); a != b {
		t.Fatalf("ChipKey drifted between equivalent inputs: %q != %q", a, b)
	}
}

func TestLookupByNameOrAliasAndVendorHintBehavior(t *testing.T) {
	cases := map[string]struct {
		vendor string
		name   string
	}{
		"H20":             {accelerator.VendorNVIDIA, "NVIDIA H20"},
		"6000D":           {accelerator.VendorNVIDIA, "NVIDIA RTX 6000D"},
		"M890":            {accelerator.VendorPPU, "PPU M890"},
		"M890P":           {accelerator.VendorPPU, "PPU M890P"},
		"P800":            {accelerator.VendorKunlunxin, "Kunlunxin P800 PCIe"},
		"Ascend910B":      {accelerator.VendorAscend, "Ascend 910B"},
		"K100AI":          {accelerator.VendorHygon, "Hygon K100_AI"},
		"MI325X":          {accelerator.VendorAMD, "AMD Instinct MI325X"},
		"NVIDIA RTX 4090": {accelerator.VendorNVIDIA, "GeForce RTX 4090"},
		"Radeon 8060S":    {accelerator.VendorAMD, "AMD Radeon 8060S (AMD395)"},
	}
	for query, want := range cases {
		got, ok := LookupByNameOrAlias(query)
		if !ok || got.Vendor != want.vendor || got.Name != want.name {
			t.Fatalf("LookupByNameOrAlias(%q) = (%+v, %v), want %+v", query, got, ok, want)
		}
	}
	if got := SuggestVendorHint("FutureX-999"); got != "" {
		t.Fatalf("SuggestVendorHint must not guess a vendor for unknown models, got %q", got)
	}
	if got := SuggestVendorHint("Quadro P800"); got != "" {
		t.Fatalf("SuggestVendorHint must return empty on ambiguous cross-vendor names, got %q", got)
	}
	if got := SuggestVendorHint("NVIDIA P800"); got != "" {
		t.Fatalf("SuggestVendorHint must return empty on contradictory vendor prefix + alias, got %q", got)
	}
	if got := SuggestVendorHint("H800D"); got != accelerator.VendorNVIDIA {
		t.Fatalf("SuggestVendorHint(H800D) = %q, want nvidia", got)
	}
}

func TestVendorProfilesMatchAcceleratorMatchFields(t *testing.T) {
	profiles := VendorProfiles()
	if len(profiles) != len(accelerator.KnownVendors()) {
		t.Fatalf("len(VendorProfiles()) = %d, want %d", len(profiles), len(accelerator.KnownVendors()))
	}
	for _, p := range profiles {
		wantField := accelerator.TemplateMatchField(p.Vendor)
		if p.ExtraField != wantField {
			t.Errorf("%s ExtraField = %q, want %q", p.Vendor, p.ExtraField, wantField)
		}
		if wantField != "" {
			if !p.ExtraRequired || !p.AllowManualExtra || len(p.Presets) == 0 {
				t.Errorf("%s declares ExtraField=%q but profile is incomplete: %+v", p.Vendor, wantField, p)
			}
		} else if p.ExtraRequired || p.AllowManualExtra || len(p.Presets) != 0 {
			t.Errorf("%s has no ExtraField but profile sets extra options: %+v", p.Vendor, p)
		}
	}
}
