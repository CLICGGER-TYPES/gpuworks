// Package hardwarecatalog provides the static accelerator choices used by
// hypothetical deployment planning. Runtime compatibility never consults this
// package; it evaluates a spec's inline GPU predicate against detected GPUs.
package hardwarecatalog

import (
	"encoding/base64"
	"math"
	"regexp"
	"strconv"
	"strings"

	"gpuworks.ai/gpuworks/internal/accelerator"
)

const (
	CategoryDataCenter  = "data-center"
	CategoryWorkstation = "workstation-consumer"
	CategoryDomestic    = "domestic"
)

type GPU struct {
	Key          string   `json:"key"`
	Vendor       string   `json:"vendor"`
	Name         string   `json:"name"`
	DisplayName  string   `json:"display_name"`
	CC           float64  `json:"cc,omitempty"`
	Category     string   `json:"category"`
	Architecture string   `json:"architecture"`
	ArchID       string   `json:"arch_id,omitempty"`
	Aliases      []string `json:"aliases,omitempty"`
}

// ArchitecturePreset is one selectable generation/architecture option for
// custom watched chips whose templates match by CC (NVIDIA) or arch_id (AMD).
type ArchitecturePreset struct {
	ID           string   `json:"id"`
	Architecture string   `json:"architecture"`
	Value        string   `json:"value"`
	Examples     []string `json:"examples,omitempty"`
}

// VendorProfile tells the console which extra hardware fact (if any) a custom
// watched chip of this vendor needs in order to match catalog predicates.
type VendorProfile struct {
	Vendor           string               `json:"vendor"`
	ExtraField       string               `json:"extra_field,omitempty"`
	ExtraRequired    bool                 `json:"extra_required,omitempty"`
	AllowManualExtra bool                 `json:"allow_manual_extra,omitempty"`
	Presets          []ArchitecturePreset `json:"presets,omitempty"`
}

// List returns a copy so callers cannot mutate the process-wide catalog.
func List() []GPU {
	out := make([]GPU, len(catalog))
	for i, gpu := range catalog {
		if len(gpu.Aliases) > 0 {
			gpu.Aliases = append([]string(nil), gpu.Aliases...)
		}
		out[i] = gpu
	}
	return out
}

// FormatCC normalizes a positive compute capability into a canonical string
// ("9", "8.9", "10.3") so keys and DTOs never drift between "9" and "9.0".
func FormatCC(cc float64) string {
	if math.IsNaN(cc) || math.IsInf(cc, 0) || cc <= 0 {
		return ""
	}
	return strconv.FormatFloat(cc, 'f', -1, 64)
}

var ccInputPattern = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+)?$`)

// ParseCCString validates a user-provided compute capability string.
func ParseCCString(raw string) (float64, string, bool) {
	trimmed := strings.TrimSpace(raw)
	if !ccInputPattern.MatchString(trimmed) {
		return 0, "", false
	}
	value, err := strconv.ParseFloat(trimmed, 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) || value <= 0 || value > 30 {
		return 0, "", false
	}
	return value, FormatCC(value), true
}

var archIDInputPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{2,32}$`)

// ValidArchID reports whether raw is a syntactically valid architecture ID.
func ValidArchID(raw string) bool {
	return archIDInputPattern.MatchString(strings.TrimSpace(raw))
}

// ChipKey produces the canonical, URL-safe key shared across static catalog
// entries, detected fleet GPUs, and custom watched chips. It uses the RFC 3986
// unreserved '~' delimiter so URLSearchParams never percent-encodes separators.
// Only the vendor's extra match dimension (accelerator.TemplateMatchField) is
// included so domestic cards whose agents report ArchID align with catalog and
// custom entries that carry none.
func ChipKey(vendor, name, cc, archID string) string {
	v := accelerator.VendorKey(vendor)
	normName := strings.ToLower(accelerator.NormalizeGPUName(name))
	encodedName := base64.RawURLEncoding.EncodeToString([]byte(normName))
	matchField := accelerator.TemplateMatchField(v)
	ccNorm := ""
	if matchField == "cc" {
		if _, formatted, ok := ParseCCString(cc); ok {
			ccNorm = formatted
		}
	}
	archNorm := ""
	if matchField == "arch_id" {
		archNorm = strings.ToLower(strings.TrimSpace(archID))
	}
	return "v1~" + v + "~" + encodedName + "~" + ccNorm + "~" + archNorm
}

var (
	vgpuPrefix      = regexp.MustCompile(`(?i)^vGPU[-_ ]*`)
	genericChipName = regexp.MustCompile(`(?i)^(?:v?gpu(?:\s*[-_]?[0-9]+\s*(?:g|gb|b)?)?|graphics device|3d controller|unknown|generic)$`)
)

// DisplayName formats a concise, vendor-consistent chip label for filter pills
// and picker rows. Generic placeholder names retain their compute capability,
// and arch_id is appended only for vendors matched by architecture ID.
func DisplayName(vendor, name, cc, archID string) string {
	short := accelerator.StripDisplaySubBrand(vendor, name)
	short = strings.TrimSpace(vgpuPrefix.ReplaceAllString(short, "vGPU "))
	if short == "" {
		short = strings.ToUpper(strings.TrimSpace(vendor))
		if short == "" {
			short = "GPU"
		}
	}
	label := short
	if accelerator.TemplateMatchField(vendor) == "cc" && genericChipName.MatchString(short) {
		if _, formatted, ok := ParseCCString(cc); ok {
			label = short + " · CC " + formatted
		}
	}
	if accelerator.TemplateMatchField(vendor) == "arch_id" {
		if a := strings.TrimSpace(archID); a != "" {
			return label + " · " + a
		}
	}
	return label
}

func ArchitectureForCC(cc float64) string {
	switch {
	case cc >= 10:
		return "Blackwell"
	case cc >= 9:
		return "Hopper"
	case cc >= 8.9:
		return "Ada"
	case cc >= 8:
		return "Ampere"
	case cc >= 7.5:
		return "Turing"
	case cc >= 7:
		return "Volta"
	case cc >= 6:
		return "Pascal"
	default:
		return "Legacy"
	}
}

// ArchitectureLabel returns the human-readable generation/architecture for a
// custom chip's extra fact, falling back to the raw value when unknown.
func ArchitectureLabel(vendor string, cc float64, archID string) string {
	switch accelerator.TemplateMatchField(vendor) {
	case "cc":
		if cc > 0 {
			return ArchitectureForCC(cc)
		}
	case "arch_id":
		if a := strings.ToLower(strings.TrimSpace(archID)); a != "" {
			for _, preset := range amdPresets {
				if strings.EqualFold(preset.Value, a) {
					return preset.Architecture
				}
			}
			return a
		}
	}
	return ""
}

var nvidiaPresets = []ArchitecturePreset{
	{ID: "blackwell-b300", Architecture: "Blackwell", Value: "10.3", Examples: []string{"B300", "GB300"}},
	{ID: "blackwell-b200", Architecture: "Blackwell", Value: "10", Examples: []string{"B200", "GB200"}},
	{ID: "blackwell-rtx", Architecture: "Blackwell", Value: "12", Examples: []string{"RTX PRO 6000", "RTX 6000D", "RTX 5090"}},
	{ID: "blackwell-gb10", Architecture: "Blackwell", Value: "12.1", Examples: []string{"GB10", "DGX Spark"}},
	{ID: "hopper", Architecture: "Hopper", Value: "9", Examples: []string{"H100", "H200", "H20", "H800"}},
	{ID: "ada", Architecture: "Ada", Value: "8.9", Examples: []string{"L40S", "L20", "RTX 4090"}},
	{ID: "ampere-dc", Architecture: "Ampere", Value: "8", Examples: []string{"A100", "A800", "A30"}},
	{ID: "ampere-mainstream", Architecture: "Ampere", Value: "8.6", Examples: []string{"A40", "A10", "RTX 3090"}},
	{ID: "turing", Architecture: "Turing", Value: "7.5", Examples: []string{"T4", "RTX 2080 Ti"}},
	{ID: "volta", Architecture: "Volta", Value: "7", Examples: []string{"V100"}},
}

var amdPresets = []ArchitecturePreset{
	{ID: "cdna3", Architecture: "CDNA 3", Value: "gfx942", Examples: []string{"MI300X", "MI325X"}},
	{ID: "cdna4", Architecture: "CDNA 4", Value: "gfx950", Examples: []string{"MI350X", "MI355X"}},
	{ID: "rdna35", Architecture: "RDNA 3.5", Value: "gfx1151", Examples: []string{"Radeon 8060S"}},
	{ID: "rdna4", Architecture: "RDNA 4", Value: "gfx1201", Examples: []string{"Radeon AI PRO R9700"}},
}

var presetsByMatchField = map[string][]ArchitecturePreset{
	"cc":      nvidiaPresets,
	"arch_id": amdPresets,
}

// VendorProfiles returns the per-vendor custom-chip input schema in canonical
// accelerator vendor order, deriving each vendor's extra match dimension from
// internal/accelerator rather than maintaining a second vendor table here.
func VendorProfiles() []VendorProfile {
	vendors := accelerator.KnownVendors()
	out := make([]VendorProfile, 0, len(vendors))
	for _, vendor := range vendors {
		extraField := accelerator.TemplateMatchField(vendor)
		profile := VendorProfile{Vendor: vendor, ExtraField: extraField}
		if extraField != "" {
			profile.ExtraRequired = true
			profile.AllowManualExtra = true
			if rawPresets := presetsByMatchField[extraField]; len(rawPresets) > 0 {
				presets := make([]ArchitecturePreset, len(rawPresets))
				for i, p := range rawPresets {
					p.Examples = append([]string(nil), p.Examples...)
					presets[i] = p
				}
				profile.Presets = presets
			}
		}
		out = append(out, profile)
	}
	return out
}

// LookupByNameOrAlias finds a static catalog GPU matching a full name,
// normalized display name, or declared alias (case-insensitive).
func LookupByNameOrAlias(name string) (GPU, bool) {
	return LookupByNameOrAliasForVendor("", name)
}

// LookupByNameOrAliasForVendor prefers entries belonging to preferredVendor
// before falling back to cross-vendor matches so shared model tokens never
// shadow a card of the vendor the user selected.
func LookupByNameOrAliasForVendor(preferredVendor, name string) (GPU, bool) {
	raw := strings.ToLower(strings.TrimSpace(name))
	if raw == "" {
		return GPU{}, false
	}
	norm := strings.ToLower(accelerator.NormalizeGPUName(name))
	preferred := accelerator.NormalizeVendor(preferredVendor)
	matches := func(gpu GPU) bool {
		if strings.EqualFold(gpu.Name, raw) || strings.EqualFold(gpu.DisplayName, raw) ||
			strings.EqualFold(gpu.DisplayName, norm) ||
			strings.EqualFold(accelerator.NormalizeGPUName(gpu.Name), norm) {
			return true
		}
		for _, alias := range gpu.Aliases {
			if strings.EqualFold(alias, raw) || strings.EqualFold(alias, norm) {
				return true
			}
		}
		return false
	}
	clone := func(gpu GPU) GPU {
		if len(gpu.Aliases) > 0 {
			gpu.Aliases = append([]string(nil), gpu.Aliases...)
		}
		return gpu
	}
	if preferred != "" {
		for _, gpu := range catalog {
			if gpu.Vendor == preferred && matches(gpu) {
				return clone(gpu), true
			}
		}
	}
	for _, gpu := range catalog {
		if matches(gpu) {
			return clone(gpu), true
		}
	}
	return GPU{}, false
}

// SuggestVendorHint returns a canonical vendor only when the name matches the
// static catalog/aliases or an accelerator vendor's own model-name hint without
// contradicting an explicit leading vendor token. Unlike accelerator.InferVendor,
// it never defaults to NVIDIA for unknown names.
func SuggestVendorHint(name string) string {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return ""
	}
	modelHint := accelerator.SuggestVendorByModelName(trimmed)
	if fields := strings.Fields(trimmed); len(fields) > 1 {
		if prefixVendor := accelerator.NormalizeVendor(fields[0]); prefixVendor != "" {
			if gpu, ok := LookupByNameOrAliasForVendor(prefixVendor, trimmed); ok {
				if gpu.Vendor == prefixVendor {
					return gpu.Vendor
				}
				return ""
			}
			if modelHint != "" && modelHint != prefixVendor {
				return ""
			}
			return prefixVendor
		}
	}
	if gpu, ok := LookupByNameOrAlias(trimmed); ok {
		if modelHint != "" && modelHint != gpu.Vendor {
			return ""
		}
		return gpu.Vendor
	}
	return modelHint
}

func finalizeGPU(gpu GPU) GPU {
	gpu.Key = ChipKey(gpu.Vendor, gpu.Name, FormatCC(gpu.CC), gpu.ArchID)
	gpu.DisplayName = DisplayName(gpu.Vendor, gpu.Name, FormatCC(gpu.CC), gpu.ArchID)
	return gpu
}

func nvidia(category string, cc float64, names ...string) []GPU {
	result := make([]GPU, 0, len(names))
	for _, name := range names {
		result = append(result, finalizeGPU(GPU{Vendor: accelerator.VendorNVIDIA, Name: name, CC: cc, Category: category, Architecture: ArchitectureForCC(cc)}))
	}
	return result
}

func domestic(vendor string, names ...string) []GPU {
	result := make([]GPU, 0, len(names))
	for _, name := range names {
		result = append(result, finalizeGPU(GPU{Vendor: vendor, Name: name, Category: CategoryDomestic, Architecture: strings.ToUpper(vendor)}))
	}
	return result
}

func withAliases(list []GPU, aliasMap map[string][]string) []GPU {
	for i := range list {
		if aliases, ok := aliasMap[list[i].Name]; ok {
			list[i].Aliases = aliases
		}
	}
	return list
}

// apple lists Apple silicon SoCs. They are workstation hardware whose GPU
// shares the host memory, so the generation is the architecture and the tier
// (Pro, Max, Ultra) only changes core count and memory.
func apple(generation string, tiers ...string) []GPU {
	result := make([]GPU, 0, len(tiers))
	for _, tier := range tiers {
		name := strings.TrimSpace("Apple " + generation + " " + tier)
		result = append(result, finalizeGPU(GPU{Vendor: accelerator.VendorApple, Name: name, Category: CategoryWorkstation, Architecture: generation}))
	}
	return result
}

// Static planning catalog (ADR 0009 decision 8, amended by ADR 0140).
// Provenance of entries added beyond the original ADR 0009 list (verified 2026-12-10):
//   - NVIDIA: CC values from https://developer.nvidia.com/cuda/gpus (queried 2026-12-10);
//     China-market SKUs share the exact architecture CC of their base dies:
//     RTX 6000D (CC 12.0, probe capture in seed/gpu_names_test.go:25),
//     H800 / H20 / H20-3e (Hopper CC 9.0, NVIDIA H20/H800 datasheets & ADR 0009 decision 11),
//     A800 (Ampere CC 8.0, NVIDIA A800 datasheet), L20 / L20X (Ada CC 8.9, NVIDIA L20 datasheet),
//     GeForce RTX 5090D (Blackwell CC 12.0) and GeForce RTX 4090D (Ada CC 8.9, NVIDIA China GeForce specs).
//   - AMD: MI325X (gfx942), MI350X / MI355X (gfx950) from AMD ROCm LLVM target docs
//     (https://rocm.docs.amd.com/projects/llvm-project/en/latest/reference/AMDGPUUsage.html, queried 2026-12-10)
//     and built-in seed AMD specs; Radeon AI PRO R9700 (gfx1201) from a probe of two cards (2026-12-22).
//   - Hygon: K100_AI (probe capture in seed/gpu_names_test.go:37), Z100 (accelerator/hygon.go:16),
//     BW100 / BW105 / BW150 / BW200 (Hygon BW DCU series covered by ADR 0009 decision 10 & seed BW regex).
//   - PPU: M890P from built-in M890P seed specs (seed/ppu_m890p_test.go).
//
// Listing a card here enables hypothetical template filtering only; it makes no
// runtime support claim and never alters deployment scheduling.
var catalog = func() []GPU {
	var result []GPU
	result = append(result, withAliases(nvidia(CategoryDataCenter, 12.0,
		"NVIDIA RTX PRO 6000 Blackwell Server Edition", "NVIDIA RTX 6000D", "NVIDIA RTX PRO 4500 Blackwell Server Edition"),
		map[string][]string{
			"NVIDIA RTX 6000D": {"6000D", "RTX 6000D", "RTX PRO 6000D"},
		})...)
	result = append(result, nvidia(CategoryDataCenter, 10.3, "NVIDIA GB300", "NVIDIA B300")...)
	result = append(result, nvidia(CategoryDataCenter, 10.0, "NVIDIA GB200", "NVIDIA B200")...)
	result = append(result, withAliases(nvidia(CategoryDataCenter, 9.0,
		"NVIDIA GH200", "NVIDIA H200", "NVIDIA H100", "NVIDIA H800", "NVIDIA H20", "NVIDIA H20-3e"),
		map[string][]string{
			"NVIDIA H20-3e": {"H20 3e"},
		})...)
	result = append(result, nvidia(CategoryDataCenter, 8.9, "NVIDIA L4", "NVIDIA L40", "NVIDIA L40S", "NVIDIA L20", "NVIDIA L20X")...)
	result = append(result, nvidia(CategoryDataCenter, 8.6, "NVIDIA A40", "NVIDIA A10", "NVIDIA A16", "NVIDIA A2")...)
	result = append(result, nvidia(CategoryDataCenter, 8.0, "NVIDIA A100", "NVIDIA A800", "NVIDIA A30")...)
	result = append(result, nvidia(CategoryDataCenter, 7.5, "NVIDIA T4")...)
	result = append(result, nvidia(CategoryDataCenter, 7.0, "NVIDIA V100")...)

	result = append(result, withAliases(nvidia(CategoryWorkstation, 12.1, "NVIDIA GB10 (DGX Spark)", "NVIDIA RTX Spark N1X"),
		map[string][]string{
			"NVIDIA GB10 (DGX Spark)": {"GB10", "DGX Spark"},
		})...)
	result = append(result, nvidia(CategoryWorkstation, 12.0,
		"NVIDIA RTX PRO 6000 Blackwell Workstation Edition", "NVIDIA RTX PRO 6000 Blackwell Max-Q Workstation Edition",
		"NVIDIA RTX PRO 5000 Blackwell", "NVIDIA RTX PRO 4500 Blackwell", "NVIDIA RTX PRO 4000 Blackwell",
		"NVIDIA RTX PRO 4000 Blackwell SFF Edition", "NVIDIA RTX PRO 2000 Blackwell",
		"GeForce RTX 5090", "GeForce RTX 5090D", "GeForce RTX 5080", "GeForce RTX 5070 Ti", "GeForce RTX 5070",
		"GeForce RTX 5060 Ti", "GeForce RTX 5060", "GeForce RTX 5050")...)
	result = append(result, nvidia(CategoryWorkstation, 8.9,
		"NVIDIA RTX 6000 Ada", "NVIDIA RTX 5000 Ada", "NVIDIA RTX 4500 Ada", "NVIDIA RTX 4000 Ada",
		"NVIDIA RTX 4000 SFF Ada", "NVIDIA RTX 2000 Ada", "GeForce RTX 4090", "GeForce RTX 4090D", "GeForce RTX 4080",
		"GeForce RTX 4070 Ti", "GeForce RTX 4070", "GeForce RTX 4060 Ti", "GeForce RTX 4060", "GeForce RTX 4050")...)
	result = append(result, nvidia(CategoryWorkstation, 8.6,
		"NVIDIA RTX A6000", "NVIDIA RTX A5000", "NVIDIA RTX A4000", "NVIDIA RTX A3000", "NVIDIA RTX A2000",
		"GeForce RTX 3090 Ti", "GeForce RTX 3090", "GeForce RTX 3080 Ti", "GeForce RTX 3080",
		"GeForce RTX 3070 Ti", "GeForce RTX 3070", "GeForce RTX 3060 Ti", "GeForce RTX 3060",
		"GeForce RTX 3050 Ti", "GeForce RTX 3050")...)
	result = append(result, nvidia(CategoryWorkstation, 7.5,
		"QUADRO RTX 8000", "QUADRO RTX 6000", "QUADRO RTX 5000", "QUADRO RTX 4000", "QUADRO RTX 3000",
		"QUADRO T2000", "NVIDIA T1200", "NVIDIA T1000", "NVIDIA T600", "NVIDIA T500", "NVIDIA T400",
		"GeForce GTX 1650 Ti", "NVIDIA TITAN RTX", "GeForce RTX 2080 Ti", "GeForce RTX 2080",
		"GeForce RTX 2070", "GeForce RTX 2060")...)
	// Representative AMD choices for hypothetical planning, not a runtime
	// support or GPU-memory-capacity claim. Device eligibility uses probe facts.
	result = append(result,
		finalizeGPU(GPU{Vendor: accelerator.VendorAMD, Name: "AMD Instinct MI355X", Category: CategoryDataCenter, Architecture: "CDNA 4", ArchID: "gfx950", Aliases: []string{"MI355X"}}),
		finalizeGPU(GPU{Vendor: accelerator.VendorAMD, Name: "AMD Instinct MI350X", Category: CategoryDataCenter, Architecture: "CDNA 4", ArchID: "gfx950", Aliases: []string{"MI350X"}}),
		finalizeGPU(GPU{Vendor: accelerator.VendorAMD, Name: "AMD Instinct MI325X", Category: CategoryDataCenter, Architecture: "CDNA 3", ArchID: "gfx942", Aliases: []string{"MI325X"}}),
		finalizeGPU(GPU{Vendor: accelerator.VendorAMD, Name: "AMD Instinct MI300X", Category: CategoryDataCenter, Architecture: "CDNA 3", ArchID: "gfx942", Aliases: []string{"MI300X"}}),
		finalizeGPU(GPU{Vendor: accelerator.VendorAMD, Name: "AMD Radeon 8060S (AMD395)", Category: CategoryWorkstation, Architecture: "RDNA 3.5", ArchID: "gfx1151", Aliases: []string{"8060S", "Radeon 8060S", "AMD395"}}),
		finalizeGPU(GPU{Vendor: accelerator.VendorAMD, Name: "AMD Radeon PRO W7900", Category: CategoryWorkstation, Architecture: "RDNA 3", ArchID: "gfx1100", Aliases: []string{"W7900"}}),
		finalizeGPU(GPU{Vendor: accelerator.VendorAMD, Name: "AMD Radeon AI PRO R9700", Category: CategoryWorkstation, Architecture: "RDNA 4", ArchID: "gfx1201", Aliases: []string{"R9700"}}),
	)
	result = append(result, apple("M5", "", "Pro", "Max")...)
	result = append(result, apple("M4", "", "Pro", "Max")...)
	result = append(result, apple("M3", "", "Pro", "Max", "Ultra")...)
	result = append(result, apple("M2", "", "Pro", "Max", "Ultra")...)
	result = append(result, apple("M1", "", "Pro", "Max", "Ultra")...)

	result = append(result, withAliases(domestic(accelerator.VendorAscend,
		"Ascend 310P", "Ascend 910B", "Ascend 910C", "Ascend 950PR", "Ascend 950DT"),
		map[string][]string{
			"Ascend 310P": {"310P3", "Ascend310P"},
			"Ascend 910B": {"Ascend910B", "910B4"},
			"Ascend 910C": {"Ascend910C"},
		})...)
	result = append(result, withAliases(domestic(accelerator.VendorHygon,
		"Hygon K100", "Hygon K100_AI", "Hygon K500", "Hygon Z100",
		"Hygon BW100", "Hygon BW105", "Hygon BW150", "Hygon BW200", "Hygon BW1000", "Hygon BW1100"),
		map[string][]string{
			"Hygon K100_AI": {"K100AI", "K100 AI"},
		})...)
	result = append(result, withAliases(domestic(accelerator.VendorPPU,
		"PPU ZW810E", "PPU M890", "PPU M890P"),
		map[string][]string{
			"PPU ZW810E": {"ZW810E", "810E", "Beethoven", "PPU-ZW810E"},
			"PPU M890":   {"M890", "PPU-M890"},
			"PPU M890P":  {"M890P", "ZW M890P", "PPU-M890P"},
		})...)
	result = append(result, finalizeGPU(GPU{
		Vendor:       accelerator.VendorKunlunxin,
		Name:         "Kunlunxin P800 PCIe",
		Category:     CategoryDomestic,
		Architecture: "KL3",
		Aliases:      []string{"P800", "Kunlunxin P800"},
	}))
	// MTT S4000: measured on real hardware (mp_22, 48 GiB). The other
	// products of the line are not listed, because nothing has been read
	// off one of them.
	result = append(result, finalizeGPU(GPU{
		Vendor:       accelerator.VendorMooreThreads,
		Name:         "MTT S4000",
		Category:     CategoryDomestic,
		Architecture: "MP_22",
		ArchID:       "mp_22",
	}))
	return result
}()
