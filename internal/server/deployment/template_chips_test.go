package deployment

import (
	"maps"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func chipFake() *templateFake {
	return &templateFake{
		models: []store.InferenceModel{hardwareTemplate()},
		detected: []store.DetectedGPU{
			{Vendor: "nvidia", Name: "NVIDIA H100", CC: "9.0"},
			{Vendor: "ppu", Name: "PPU-ZW810E", ArchID: "Beethoven"},
			{Vendor: "hygon", Name: "BW999", ArchID: "BW999"},
			{Vendor: "nvidia", Name: "NVIDIA H200", CC: "8.0"},
		},
	}
}

func TestResolveChip(t *testing.T) {
	detected, catalog := []string{"detected"}, []string{"detected", "catalog"}
	for _, tc := range []struct {
		name   string
		chip   CustomChip
		status string
		// suggested and resolved are the names of the chips answered.
		suggested, resolved, vendor string
		seen                        bool
		preview                     *dto.TemplateChipMatchPreview
		fields                      map[string]string
		reads                       []string
	}{
		{name: "nothing typed", chip: CustomChip{Name: " "}, status: "profiles"},
		{name: "no name", chip: CustomChip{Vendor: "nvidia"}, status: "invalid", fields: map[string]string{"name": messages.ChipFieldErrorNameRequired}},
		{name: "name too long, before the vendor", chip: CustomChip{Name: strings.Repeat("界", 81)}, status: "invalid", fields: map[string]string{"name": messages.ChipFieldErrorNameTooLong}},
		{name: "no vendor", chip: CustomChip{Name: "H800D"}, status: "vendor_required", vendor: "nvidia"},
		{name: "no vendor to suggest", chip: CustomChip{Name: "FutureX-999"}, status: "vendor_required"},
		{name: "unknown vendor", chip: CustomChip{Name: "X1", Vendor: "bogus"}, status: "invalid", fields: map[string]string{"vendor": messages.ChipFieldErrorVendorInvalid}},
		{name: "cc missing", chip: CustomChip{Name: "H800D", Vendor: "nvidia"}, status: "invalid", fields: map[string]string{"cc": messages.ChipFieldErrorCCRequired}},
		{name: "cc invalid", chip: CustomChip{Name: "H800D", Vendor: "nvidia", CC: "99"}, status: "invalid", fields: map[string]string{"cc": messages.ChipFieldErrorCCInvalid}},
		{name: "architecture missing", chip: CustomChip{Name: "MI308X", Vendor: "amd"}, status: "invalid", fields: map[string]string{"arch_id": messages.ChipFieldErrorArchIDRequired}},
		{name: "architecture invalid", chip: CustomChip{Name: "MI308X", Vendor: "amd", ArchID: "bad arch!"}, status: "invalid", fields: map[string]string{"arch_id": messages.ChipFieldErrorArchIDInvalid}},
		{name: "another vendor's chip", chip: CustomChip{Name: "M890", Vendor: "nvidia"}, status: "vendor_conflict", suggested: "PPU M890", vendor: "ppu", reads: detected},
		{name: "another vendor's detected chip", chip: CustomChip{Name: "ZW810E", Vendor: "nvidia"}, status: "vendor_conflict", suggested: "PPU ZW810E", vendor: "ppu", seen: true, reads: detected},
		{name: "detected catalog chip", chip: CustomChip{Name: "H100", Vendor: "nvidia"}, status: "detected_duplicate", suggested: "NVIDIA H100", seen: true, reads: detected},
		{name: "detected custom chip", chip: CustomChip{Name: "BW999", Vendor: "hygon"}, status: "detected_duplicate", resolved: "BW999", seen: true, reads: detected},
		{name: "catalog chip", chip: CustomChip{Name: "H20", Vendor: "nvidia"}, status: "catalog_match", suggested: "NVIDIA H20", preview: &dto.TemplateChipMatchPreview{Models: 1, Deployable: 1}, reads: catalog},
		{name: "detected with another cc", chip: CustomChip{Name: "H200", Vendor: "nvidia"}, status: "catalog_match", suggested: "NVIDIA H200", preview: &dto.TemplateChipMatchPreview{Models: 1, Deployable: 1}, reads: catalog},
		{name: "custom chip", chip: CustomChip{Name: " H800D ", Vendor: "NVIDIA", CC: "9.0"}, status: "custom_valid", resolved: "H800D", preview: &dto.TemplateChipMatchPreview{Models: 1, Deployable: 1}, reads: catalog},
		{name: "custom chip nothing runs on", chip: CustomChip{Name: "MI308X", Vendor: "amd", ArchID: "GFX950"}, status: "custom_valid", resolved: "MI308X", preview: &dto.TemplateChipMatchPreview{}, reads: catalog},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := chipFake()
			got, err := ResolveChip(f, tc.chip)
			if err != nil {
				t.Fatal(err)
			}
			suggested, resolved := "", ""
			if got.SuggestedChip != nil {
				suggested = got.SuggestedChip.Name
			}
			if got.Chip != nil {
				resolved = got.Chip.Name
			}
			if got.Status != tc.status || suggested != tc.suggested || resolved != tc.resolved || got.SuggestedVendor != tc.vendor ||
				got.SuggestedDetected != tc.seen || !maps.Equal(got.FieldErrors, tc.fields) || (len(got.VendorProfiles) > 0) != (tc.status == "profiles") {
				t.Fatalf("resolution = %+v (suggested %q, chip %q)", got, suggested, resolved)
			}
			if (got.MatchPreview == nil) != (tc.preview == nil) || (tc.preview != nil && *got.MatchPreview != *tc.preview) {
				t.Fatalf("preview = %+v, want %+v", got.MatchPreview, tc.preview)
			}
			f.wantCalls(t, tc.reads...)

			// Each read it makes can fail, and ends it there.
			for i, read := range tc.reads {
				f := chipFake()
				f.fail = map[string]error{read: errTemplateRead}
				_, err := ResolveChip(f, tc.chip)
				wantTemplateError(t, err, KindInternal, errTemplateRead.Error())
				f.wantCalls(t, tc.reads[:i+1]...)
			}
		})
	}
}

func TestResolveChipIdentity(t *testing.T) {
	got, err := ResolveChip(chipFake(), CustomChip{Name: "H800D", Vendor: "nvidia", CC: "9.0"})
	if err != nil {
		t.Fatal(err)
	}
	want := dto.DetectedTemplateChip{Key: "v1~nvidia~aDgwMGQ~9~", Vendor: "nvidia", Name: "H800D", DisplayName: "H800D", CC: "9", Architecture: "Hopper"}
	if got.Chip == nil || *got.Chip != want {
		t.Fatalf("chip = %+v, want %+v", got.Chip, want)
	}
}

func TestResolveChipAgainstABrokenTemplate(t *testing.T) {
	for _, chip := range []CustomChip{{Name: "H20", Vendor: "nvidia"}, {Name: "H800D", Vendor: "nvidia", CC: "9"}} {
		f := chipFake()
		f.models[0].Specs[0].GPUs = `[]`
		_, err := ResolveChip(f, chip)
		wantTemplateError(t, err, KindInternal, "spec nv-general has invalid gpus predicate: ")
	}
}

func TestTemplateChipLists(t *testing.T) {
	if len(TemplateChips()) == 0 {
		t.Fatal("the static catalog is empty")
	}
	for _, chip := range TemplateChips() {
		if chip.Key == "" || chip.Name == "" || chip.DisplayName == "" {
			t.Fatalf("catalog chip = %+v", chip)
		}
	}
	f := chipFake()
	chips, err := DetectedTemplateChips(f)
	if err != nil || len(chips) != len(f.detected) || chips[0].Name != "NVIDIA H100" || chips[0].CC != "9.0" || chips[0].Architecture != "Hopper" {
		t.Fatalf("chips = %+v err = %v", chips, err)
	}
	f.fail = map[string]error{"detected": errTemplateRead}
	_, err = DetectedTemplateChips(f)
	wantTemplateError(t, err, KindInternal, errTemplateRead.Error())
}
