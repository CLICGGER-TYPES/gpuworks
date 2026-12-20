package api

import (
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/chipmatch"
	"gpuworks.ai/gpuworks/internal/server/hardwarecatalog"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func templateChipDTO(row hardwarecatalog.GPU) dto.TemplateChip {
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

func detectedTemplateChipDTO(vendor, name, cc, archID string) dto.DetectedTemplateChip {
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

func vendorProfileDTOs() []dto.TemplateChipVendorProfile {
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

func vendorProfileByID(vendor string) (hardwarecatalog.VendorProfile, bool) {
	for _, p := range hardwarecatalog.VendorProfiles() {
		if p.Vendor == vendor {
			return p, true
		}
	}
	return hardwarecatalog.VendorProfile{}, false
}

func countChipMatches(models []store.InferenceModel, gpu chipmatch.GPU) (dto.TemplateChipMatchPreview, error) {
	var preview dto.TemplateChipMatchPreview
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

// resolveTemplateChip answers GET /inference-templates/chips/resolve:
// read-only canonicalization, catalog/alias/conflict/duplicate detection,
// validation of required vendor-specific facts (CC / arch_id), and a live
// catalog-wide match count preview using the exact same chipmatch engine.
func (a *apiHandlers) resolveTemplateChip(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	rawName := strings.TrimSpace(q.Get("name"))
	rawVendor := strings.TrimSpace(q.Get("vendor"))
	rawCC := strings.TrimSpace(q.Get("cc"))
	rawArchID := strings.TrimSpace(q.Get("arch_id"))

	if rawName == "" && rawVendor == "" && rawCC == "" && rawArchID == "" {
		writeJSON(w, http.StatusOK, dto.TemplateChipResolution{
			Status:         "profiles",
			VendorProfiles: vendorProfileDTOs(),
		})
		return
	}
	if rawName == "" {
		writeJSON(w, http.StatusOK, dto.TemplateChipResolution{
			Status:      "invalid",
			FieldErrors: map[string]string{"name": messages.ChipFieldErrorNameRequired},
		})
		return
	}
	if len([]rune(rawName)) > 80 {
		writeJSON(w, http.StatusOK, dto.TemplateChipResolution{
			Status:      "invalid",
			FieldErrors: map[string]string{"name": messages.ChipFieldErrorNameTooLong},
		})
		return
	}

	if rawVendor == "" {
		writeJSON(w, http.StatusOK, dto.TemplateChipResolution{
			Status:          "vendor_required",
			SuggestedVendor: hardwarecatalog.SuggestVendorHint(rawName),
		})
		return
	}

	vendor := accelerator.NormalizeVendor(rawVendor)
	profile, knownVendor := vendorProfileByID(vendor)
	if !knownVendor {
		writeJSON(w, http.StatusOK, dto.TemplateChipResolution{
			Status:      "invalid",
			FieldErrors: map[string]string{"vendor": messages.ChipFieldErrorVendorInvalid},
		})
		return
	}

	loadDetectedKeys := func() (map[string]bool, error) {
		keys := map[string]bool{}
		if a.d.Store == nil {
			return keys, nil
		}
		rows, err := a.d.Store.ListDistinctDetectedGPUs()
		if err != nil {
			return nil, err
		}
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

	loadModels := func() ([]store.InferenceModel, error) {
		if a.d.Store == nil {
			return nil, nil
		}
		return a.inTenant(r).VisibleInferenceModels(a.deploymentCaller(r).Account)
	}

	// Catalog & alias resolution checks the selected vendor first, then
	// cross-vendor entries to catch mistakes (e.g. M890 under NVIDIA).
	if hit, ok := hardwarecatalog.LookupByNameOrAliasForVendor(vendor, rawName); ok {
		detectedKeys, err := loadDetectedKeys()
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		suggested := templateChipDTO(hit)
		rawKey := hardwarecatalog.ChipKey(hit.Vendor, rawName, hardwarecatalog.FormatCC(hit.CC), hit.ArchID)
		suggestedDetected := detectedKeys[hit.Key] || detectedKeys[rawKey]
		if hit.Vendor != vendor {
			writeJSON(w, http.StatusOK, dto.TemplateChipResolution{
				Status:            "vendor_conflict",
				SuggestedChip:     &suggested,
				SuggestedVendor:   hit.Vendor,
				SuggestedDetected: suggestedDetected,
			})
			return
		}
		if suggestedDetected {
			writeJSON(w, http.StatusOK, dto.TemplateChipResolution{
				Status:            "detected_duplicate",
				SuggestedChip:     &suggested,
				SuggestedDetected: true,
			})
			return
		}
		models, err := loadModels()
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		preview, err := countChipMatches(models, chipmatch.GPU{
			Name:   accelerator.NormalizeGPUName(hit.Name),
			Vendor: hit.Vendor,
			CC:     hit.CC,
			ArchID: hit.ArchID,
		})
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, http.StatusOK, dto.TemplateChipResolution{
			Status:        "catalog_match",
			SuggestedChip: &suggested,
			MatchPreview:  &preview,
		})
		return
	}

	// Validate vendor-required extra facts before hitting the database.
	fieldErrors := map[string]string{}
	ccVal := 0.0
	ccNorm := ""
	archNorm := ""

	switch profile.ExtraField {
	case "cc":
		if rawCC == "" {
			if profile.ExtraRequired {
				fieldErrors["cc"] = messages.ChipFieldErrorCCRequired
			}
		} else if parsed, formatted, ok := hardwarecatalog.ParseCCString(rawCC); !ok {
			fieldErrors["cc"] = messages.ChipFieldErrorCCInvalid
		} else {
			ccVal = parsed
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

	if len(fieldErrors) > 0 {
		writeJSON(w, http.StatusOK, dto.TemplateChipResolution{
			Status:      "invalid",
			FieldErrors: fieldErrors,
		})
		return
	}

	detectedKeys, err := loadDetectedKeys()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	chip := detectedTemplateChipDTO(vendor, rawName, ccNorm, archNorm)
	if detectedKeys[chip.Key] {
		writeJSON(w, http.StatusOK, dto.TemplateChipResolution{
			Status:            "detected_duplicate",
			Chip:              &chip,
			SuggestedDetected: true,
		})
		return
	}

	models, err := loadModels()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	preview, err := countChipMatches(models, chipmatch.GPU{
		Name:   accelerator.NormalizeGPUName(rawName),
		Vendor: vendor,
		CC:     ccVal,
		ArchID: archNorm,
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, dto.TemplateChipResolution{
		Status:       "custom_valid",
		Chip:         &chip,
		MatchPreview: &preview,
	})
}

func filterInferenceModels(models []store.InferenceModel, r *http.Request) ([]store.InferenceModel, error) {
	query := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
	engine := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("engine")))
	source := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("source")))
	gpuName := strings.TrimSpace(r.URL.Query().Get("gpu"))
	vendor := accelerator.VendorKey(r.URL.Query().Get("vendor"))
	ccRaw := strings.TrimSpace(r.URL.Query().Get("cc"))
	archID := strings.TrimSpace(r.URL.Query().Get("arch_id"))
	cc := 0.0
	if archID != "" && gpuName == "" {
		return nil, fmt.Errorf("arch_id requires gpu")
	}
	if ccRaw != "" {
		var err error
		cc, err = strconv.ParseFloat(ccRaw, 64)
		if err != nil || math.IsNaN(cc) || math.IsInf(cc, 0) || cc <= 0 || gpuName == "" {
			return nil, fmt.Errorf("cc must be positive and requires gpu")
		}
	}
	normalizedGPUName := accelerator.NormalizeGPUName(gpuName)
	if vendor == "" && gpuName != "" {
		vendor = hardwarecatalog.SuggestVendorHint(gpuName)
	}
	var result []store.InferenceModel
	for _, model := range models {
		if query != "" && !strings.Contains(strings.ToLower(model.ModelID+" "+model.DisplayTitle), query) {
			continue
		}
		copy := model
		copy.Specs = nil
		for _, spec := range model.Specs {
			if engine != "" && spec.Engine != engine {
				continue
			}
			if source != "" && spec.Source != source {
				continue
			}
			copy.Specs = append(copy.Specs, spec)
		}
		if normalizedGPUName != "" {
			var err error
			copy.Specs, err = matchingTemplateSpecs(copy, chipmatch.GPU{Name: normalizedGPUName, Vendor: vendor, CC: cc, ArchID: archID})
			if err != nil {
				return nil, err
			}
		}
		if len(copy.Specs) > 0 {
			result = append(result, copy)
		}
	}
	return result, nil
}
