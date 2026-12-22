package deployment

import (
	"strings"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/chipmatch"
	"gpuworks.ai/gpuworks/internal/server/hardwarecatalog"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// TemplateChips is the static catalog of chips templates can be filtered by
// without owning one.
func TemplateChips() []dto.TemplateChip {
	rows := hardwarecatalog.List()
	chips := make([]dto.TemplateChip, 0, len(rows))
	for _, row := range rows {
		chips = append(chips, templateChip(row))
	}
	return chips
}

// DetectedTemplateChips are the distinct cards the nodes reported, as chips
// to filter templates by. Its errors are KindInternal.
func DetectedTemplateChips(cards DetectedCards) ([]dto.DetectedTemplateChip, error) {
	rows, err := cards.ListDistinctDetectedGPUs()
	if err != nil {
		return nil, internal(err)
	}
	chips := make([]dto.DetectedTemplateChip, 0, len(rows))
	for _, row := range rows {
		chips = append(chips, detectedTemplateChip(row.Vendor, row.Name, row.CC, row.ArchID))
	}
	return chips, nil
}

func templateChip(row hardwarecatalog.GPU) dto.TemplateChip {
	var aliases []string
	if len(row.Aliases) > 0 {
		aliases = append([]string(nil), row.Aliases...)
	}
	return dto.TemplateChip{
		Key:          row.Key,
		Vendor:       row.Vendor,
		Name:         row.Name,
		DisplayName:  row.DisplayName,
		CC:           row.CC,
		Category:     row.Category,
		Architecture: row.Architecture,
		ArchID:       row.ArchID,
		Aliases:      aliases,
	}
}

func detectedTemplateChip(vendor, name, cc, archID string) dto.DetectedTemplateChip {
	normVendor := accelerator.VendorKey(vendor)
	ccTrim := strings.TrimSpace(cc)
	ccVal := 0.0
	if v, _, ok := hardwarecatalog.ParseCCString(ccTrim); ok {
		ccVal = v
	}
	archTrim := strings.TrimSpace(archID)
	return dto.DetectedTemplateChip{
		Key:          hardwarecatalog.ChipKey(normVendor, name, ccTrim, archTrim),
		Vendor:       normVendor,
		Name:         name,
		DisplayName:  hardwarecatalog.DisplayName(normVendor, name, ccTrim, archTrim),
		CC:           ccTrim,
		ArchID:       archTrim,
		Architecture: hardwarecatalog.ArchitectureLabel(normVendor, ccVal, archTrim),
	}
}

func chipVendorProfiles() []dto.TemplateChipVendorProfile {
	profiles := hardwarecatalog.VendorProfiles()
	out := make([]dto.TemplateChipVendorProfile, 0, len(profiles))
	for _, p := range profiles {
		presets := make([]dto.TemplateChipArchitecturePreset, 0, len(p.Presets))
		for _, preset := range p.Presets {
			presets = append(presets, dto.TemplateChipArchitecturePreset{
				ID:           preset.ID,
				Architecture: preset.Architecture,
				Value:        preset.Value,
				Examples:     append([]string(nil), preset.Examples...),
			})
		}
		out = append(out, dto.TemplateChipVendorProfile{
			Vendor:           p.Vendor,
			ExtraField:       p.ExtraField,
			ExtraRequired:    p.ExtraRequired,
			AllowManualExtra: p.AllowManualExtra,
			Presets:          presets,
		})
	}
	return out
}

func chipVendorProfile(vendor string) (hardwarecatalog.VendorProfile, bool) {
	for _, p := range hardwarecatalog.VendorProfiles() {
		if p.Vendor == vendor {
			return p, true
		}
	}
	return hardwarecatalog.VendorProfile{}, false
}

// ChipReader reads what a custom chip is compared with: the cards already
// detected and the templates it would run; *store.Store is one.
type ChipReader interface {
	DetectedCards
	TemplateCatalog
}

// CustomChip is a chip a user describes to filter templates by, as typed.
type CustomChip struct {
	Vendor, Name, CC, ArchID string
}

// ResolveChip judges a custom chip: read-only canonicalization,
// catalog/alias/conflict/duplicate detection, validation of required
// vendor-specific facts (CC / arch_id), and a live catalog-wide match count
// preview using the exact same chipmatch engine. An empty chip asks for the
// vendors' input profiles.
//
// A chip that cannot be taken is an answer (its Status and FieldErrors), not
// an error, and is given before anything is read that it does not need.
// Errors are KindInternal: the detected cards, read first, or the catalog
// could not be read or matched.
func ResolveChip(read ChipReader, chip CustomChip) (dto.TemplateChipResolution, error) {
	rawName := strings.TrimSpace(chip.Name)
	rawVendor := strings.TrimSpace(chip.Vendor)
	rawCC := strings.TrimSpace(chip.CC)
	rawArchID := strings.TrimSpace(chip.ArchID)

	if rawName == "" && rawVendor == "" && rawCC == "" && rawArchID == "" {
		return dto.TemplateChipResolution{Status: "profiles", VendorProfiles: chipVendorProfiles()}, nil
	}
	if rawName == "" {
		return invalidChip(map[string]string{"name": messages.ChipFieldErrorNameRequired}), nil
	}
	if len([]rune(rawName)) > 80 {
		return invalidChip(map[string]string{"name": messages.ChipFieldErrorNameTooLong}), nil
	}
	if rawVendor == "" {
		return dto.TemplateChipResolution{
			Status:          "vendor_required",
			SuggestedVendor: hardwarecatalog.SuggestVendorHint(rawName),
		}, nil
	}
	vendor := accelerator.NormalizeVendor(rawVendor)
	profile, knownVendor := chipVendorProfile(vendor)
	if !knownVendor {
		return invalidChip(map[string]string{"vendor": messages.ChipFieldErrorVendorInvalid}), nil
	}

	// Catalog & alias resolution checks the selected vendor first, then
	// cross-vendor entries to catch mistakes (e.g. M890 under NVIDIA).
	if hit, ok := hardwarecatalog.LookupByNameOrAliasForVendor(vendor, rawName); ok {
		return resolveCatalogChip(read, vendor, rawName, hit)
	}

	// Validate vendor-required extra facts before hitting the database.
	cc, ccNorm, archNorm, fieldErrors := chipExtraFact(profile, rawCC, rawArchID)
	if len(fieldErrors) > 0 {
		return invalidChip(fieldErrors), nil
	}
	detectedKeys, err := detectedChipKeys(read)
	if err != nil {
		return dto.TemplateChipResolution{}, internal(err)
	}
	resolved := detectedTemplateChip(vendor, rawName, ccNorm, archNorm)
	if detectedKeys[resolved.Key] {
		return dto.TemplateChipResolution{Status: "detected_duplicate", Chip: &resolved, SuggestedDetected: true}, nil
	}
	preview, err := chipMatchPreview(read, chipmatch.GPU{
		Name:   accelerator.NormalizeGPUName(rawName),
		Vendor: vendor,
		CC:     cc,
		ArchID: archNorm,
	})
	if err != nil {
		return dto.TemplateChipResolution{}, internal(err)
	}
	return dto.TemplateChipResolution{Status: "custom_valid", Chip: &resolved, MatchPreview: &preview}, nil
}

func invalidChip(fieldErrors map[string]string) dto.TemplateChipResolution {
	return dto.TemplateChipResolution{Status: "invalid", FieldErrors: fieldErrors}
}

// resolveCatalogChip answers a chip typed as rawName under vendor that the
// static catalog knows as hit.
func resolveCatalogChip(read ChipReader, vendor, rawName string, hit hardwarecatalog.GPU) (dto.TemplateChipResolution, error) {
	detectedKeys, err := detectedChipKeys(read)
	if err != nil {
		return dto.TemplateChipResolution{}, internal(err)
	}
	suggested := templateChip(hit)
	rawKey := hardwarecatalog.ChipKey(hit.Vendor, rawName, hardwarecatalog.FormatCC(hit.CC), hit.ArchID)
	suggestedDetected := detectedKeys[hit.Key] || detectedKeys[rawKey]
	if hit.Vendor != vendor {
		return dto.TemplateChipResolution{
			Status:            "vendor_conflict",
			SuggestedChip:     &suggested,
			SuggestedVendor:   hit.Vendor,
			SuggestedDetected: suggestedDetected,
		}, nil
	}
	if suggestedDetected {
		return dto.TemplateChipResolution{Status: "detected_duplicate", SuggestedChip: &suggested, SuggestedDetected: true}, nil
	}
	preview, err := chipMatchPreview(read, chipmatch.GPU{
		Name:   accelerator.NormalizeGPUName(hit.Name),
		Vendor: hit.Vendor,
		CC:     hit.CC,
		ArchID: hit.ArchID,
	})
	if err != nil {
		return dto.TemplateChipResolution{}, internal(err)
	}
	return dto.TemplateChipResolution{Status: "catalog_match", SuggestedChip: &suggested, MatchPreview: &preview}, nil
}

// chipExtraFact reads the one fact beyond vendor and name that profile's
// vendor matches chips by: the compute capability, as a number and as
// written in a key, or the architecture id. The errors are by field.
func chipExtraFact(profile hardwarecatalog.VendorProfile, rawCC, rawArchID string) (cc float64, ccNorm, archNorm string, fieldErrors map[string]string) {
	fieldErrors = map[string]string{}
	switch profile.ExtraField {
	case "cc":
		if rawCC == "" {
			if profile.ExtraRequired {
				fieldErrors["cc"] = messages.ChipFieldErrorCCRequired
			}
		} else if parsed, formatted, ok := hardwarecatalog.ParseCCString(rawCC); !ok {
			fieldErrors["cc"] = messages.ChipFieldErrorCCInvalid
		} else {
			cc = parsed
			ccNorm = formatted
		}
	case "arch_id":
		if rawArchID == "" {
			if profile.ExtraRequired {
				fieldErrors["arch_id"] = messages.ChipFieldErrorArchIDRequired
			}
		} else if !hardwarecatalog.ValidArchID(rawArchID) {
			fieldErrors["arch_id"] = messages.ChipFieldErrorArchIDInvalid
		} else {
			archNorm = strings.ToLower(rawArchID)
		}
	}
	return cc, ccNorm, archNorm, fieldErrors
}

// detectedChipKeys are the keys of the detected cards, and of the catalog
// chips they are.
func detectedChipKeys(cards DetectedCards) (map[string]bool, error) {
	rows, err := cards.ListDistinctDetectedGPUs()
	if err != nil {
		return nil, err
	}
	keys := map[string]bool{}
	for _, row := range rows {
		normVendor := accelerator.NormalizeVendor(row.Vendor)
		keys[hardwarecatalog.ChipKey(normVendor, row.Name, row.CC, row.ArchID)] = true
		// A detected probe name can be a catalog alias with different
		// punctuation (e.g. "PPU-ZW810E" vs catalog "PPU ZW810E", or
		// "910B4" vs "Ascend 910B"). Also index the matching same-vendor
		// catalog key when the vendor's match fact (CC/arch_id) agrees.
		if hit, ok := hardwarecatalog.LookupByNameOrAliasForVendor(normVendor, row.Name); ok && hit.Vendor == normVendor {
			switch accelerator.TemplateMatchField(normVendor) {
			case "cc":
				_, rowCC, hasRowCC := hardwarecatalog.ParseCCString(row.CC)
				if !hasRowCC || rowCC == hardwarecatalog.FormatCC(hit.CC) {
					keys[hit.Key] = true
				}
			case "arch_id":
				rowArch := strings.TrimSpace(row.ArchID)
				if rowArch == "" || strings.EqualFold(rowArch, strings.TrimSpace(hit.ArchID)) {
					keys[hit.Key] = true
				}
			default:
				keys[hit.Key] = true
			}
		}
	}
	return keys, nil
}

// chipMatchPreview counts the templates, and their specs, that gpu runs.
func chipMatchPreview(catalog TemplateCatalog, gpu chipmatch.GPU) (dto.TemplateChipMatchPreview, error) {
	var preview dto.TemplateChipMatchPreview
	models, err := catalog.ListInferenceModels()
	if err != nil {
		return preview, err
	}
	for _, model := range models {
		matched, err := matchingTemplateSpecs(model, gpu)
		if err != nil {
			return preview, err
		}
		if len(matched) > 0 {
			preview.Models++
			preview.Deployable += int64(len(matched))
		}
	}
	return preview, nil
}
