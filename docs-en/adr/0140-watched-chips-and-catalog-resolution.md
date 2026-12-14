# ADR 0140: Watched-Chip Catalog Resolution, Canonical Keys, and Server-Owned Validation

Date: 2026-12-10 · Status: Proposed (amends ADR 0009 decision 8)

## Background

The inference templates page lets users pick accelerator models not yet connected to their cluster in order to browse compatible templates. Previously this entry point was labelled "Edit chips" and only allowed ticking items from a fixed static list. Three issues surfaced in practice:

1. **Incomplete coverage of mainstream and domestic variants, and a static list that can never stay ahead of new SKUs**: models such as NVIDIA H20 / H20-3e / L20 / L20X / H800 / A800 / RTX 6000D / RTX 5090D / RTX 4090D, AMD MI325X / MI350X / MI355X, Hygon K100_AI / Z100 / BW100 / BW105 / BW150 / BW200, and PPU M890P were missing, and when a newer model appears users need a way to watch a custom chip and see how many catalog templates match it.
2. **Template filtering shares `chipmatch` predicates with real deployment selection**: built-in seed `gpus` predicates govern real deployment selection and scheduling (ADR 0009 decisions 10–11). Widening built-in `gpus.name` regular expressions just so short names (`M890`, `P800`) match directly would silently alter production scheduling without real-hardware validation evidence.
3. **Cross-layer contract drift and domestic key consistency**: without a canonical cross-layer chip key, a single source of vendor identity, and a server-owned validation endpoint, the UI and server easily duplicate vendor regexes, display prefixes, CC / `arch_id` syntax rules, and error codes; meanwhile domestic agent probes report `ArchID` (such as Ascend `910C` and Hygon `K100_AI`), so encoding `arch_id` into keys for every vendor prevents detected cards from matching static catalog or custom entries.

## Decision

1. **Built-in seed predicates stay untouched; expand the static hypothetical-planning catalog and amend ADR 0009 decision 8 (upholding ADR 0009 decisions 10–11).**
   - Built-in `gpus` predicates under `internal/server/inferencecatalog/seed/catalog/models/**` are never widened for watched chips or custom input; deployment and scheduling continue to evaluate only verified predicates.
   - Amend ADR 0009 decision 8's static card list to add mainstream NVIDIA/AMD and domestic models (NVIDIA H20/H20-3e/H800/A800/L20/L20X/RTX 6000D/RTX 5090D/RTX 4090D, AMD MI325X/MI350X/MI355X, Hygon K100_AI/Z100/BW100/BW105/BW150/BW200, PPU M890P), documenting each group's provenance in `internal/server/hardwarecatalog/catalog.go` (NVIDIA CUDA GPUs table queried 2026-12-10, real-host probe names in `seed/gpu_names_test.go`, AMD ROCm LLVM target docs queried 2026-12-10, ADR 0009 decision 10, and built-in `seed/ppu_m890p_test.go`). The static catalog serves hypothetical template filtering only; it makes no runtime support claim and never participates in scheduling.
   - Short names and common aliases (`M890`, `M890P`, `P800`, `Ascend910B`, `H20`, `6000D`, etc.) resolve through `hardwarecatalog.LookupByNameOrAliasForVendor`, checking the selected vendor first and then cross-vendor entries, onto their canonical static catalog card. Only aliases that do not alter predicate match outcomes are listed (for example, `910C3` is not aliased to `Ascend 910C` so previews never overcount exact `910C` specs).

2. **Vendor identity, model-name hints, display sub-brands, and extra matching dimensions live solely in `internal/accelerator`.**
   - Whether a vendor requires an extra hardware fact beyond vendor and model name (`templateMatchField`: `"cc"` for NVIDIA, `"arch_id"` for AMD, `""` for name-matched vendors), the vendor's unprefixed model-name hint (`modelNameHint`), and secondary display prefixes stripped for concise labels (`displaySubBrands`, such as NVIDIA's `GeForce`/`Quadro`/`Tesla`) are declared on each vendor's `vendorSpec` in `internal/accelerator/<vendor>.go` and exposed through `accelerator.TemplateMatchField`, `accelerator.SuggestVendorByModelName`, and `accelerator.StripDisplaySubBrand`.
   - `internal/server/hardwarecatalog` holds no second vendor regex table and no `switch vendor` branch; it calls `internal/accelerator` to build `VendorProfiles`, compute `ChipKey` and `DisplayName`, and suggest vendor hints. Unlike `accelerator.InferVendor`, `SuggestVendorByModelName` returns `""` when nothing matches or when multiple vendors match (such as `Quadro P800`), never guessing NVIDIA.

3. **Canonical `ChipKey` contract, match-dimension scoping, and server-backed migration of `v26.11`/`v26.12` keys.**
   - Static catalog cards, detected fleet GPUs, and custom watched chips share one URL-safe canonical key: `v1~<vendor>~<base64url(lower(NormalizeGPUName(name)))>~<cc>~<arch_id>`. Using the RFC 3986 unreserved `~` delimiter avoids `URLSearchParams` percent-encoding and prevents spaces or punctuation in model names from colliding.
   - `cc` enters the key only when `accelerator.TemplateMatchField(vendor) == "cc"` (normalized via `FormatCC`, e.g. `9.0` → `9`); `arch_id` enters the key (lowercased) and `DisplayName` only when `accelerator.TemplateMatchField(vendor) == "arch_id"`. Domestic cards whose probes report `ArchID` (Ascend, Hygon, PPU, Kunlunxin) therefore produce the exact same key as catalog and custom entries, enabling accurate deduplication and "Detected" badges.
   - This key is persisted in browser `localStorage` and `?chip=` URL parameters. Future key format changes introduce `v2~...` while keeping `v1~` readable during migration.
   - Pre-`v1~` `localStorage` entries and NUL-delimited `?chip=` URLs shipped in `v26.11` and `v26.12` are upgraded on load through `GET /api/v1/inference-templates/chips/resolve` to obtain canonical `v1~` keys and server `display_name` (covering both catalog and legacy custom entries). TypeScript holds no brand table or `legacyChipTuple`; entries already carrying a `v1~` key match strictly by `key`. **Retirement condition**: remove the `v26.11`/`v26.12` legacy migration code after `v26.14` (beyond the N-2 release window).

4. **`GET /api/v1/inference-templates/chips/resolve` is read-only planning only; the server owns validation and ADR 0067 error codes.**
   - The endpoint performs read-only canonicalization, catalog/alias lookup, cross-vendor conflict detection (`vendor_conflict`), detected-fleet deduplication (`detected_duplicate`), field validation, and catalog-wide match previews using the same `chipmatch` engine as deployment. It writes no database state; watched chips remain a browser-local preference (and overlaps with currently detected cards are not pruned on page load, so watched chips survive a node going offline).
   - All business validation rules (name length `<= 80`, supported vendor, NVIDIA `0 < cc <= 30`, AMD `arch_id` syntax) live on the server. The console form's Zod schema (`CustomChipForm.tsx`) checks presence only (reading `extra_required` from server-supplied `vendor_profiles`) and never duplicates format, length, or numeric bounds. When `vendor_profiles` fails to load or the server is unreachable, submission is blocked with a retry prompt rather than saving unvalidated input offline.
   - Missing vendor returns `status: "vendor_required"` with optional `suggested_vendor`; all 7 codes returned in `field_errors` (`NAME_REQUIRED`, `NAME_TOO_LONG`, `VENDOR_INVALID`, `CC_REQUIRED`, `CC_INVALID`, `ARCH_ID_REQUIRED`, `ARCH_ID_INVALID`) are declared as `ChipFieldError*` constants in `internal/server/messages/catalog_template.go` and verified for `en` and `zh` locale coverage by `scripts/i18n-check.mjs` (ADR 0067).

## Options Not Taken

- **Widen built-in `gpus.name` regexes to match short names and unverified variants directly**: alters real deployment and scheduling selection without hardware verification, violating ADR 0009 decisions 10–11.
- **Encode `arch_id` into `ChipKey` for every vendor**: domestic probes report `ArchID` while catalog and custom entries carry none, so detected domestic cards would never match catalog or custom entries and would appear duplicated without the "Detected" state.
- **Keep vendor hints, sub-brand stripping, or a legacy brand table inside `hardwarecatalog` or TypeScript**: creates a second vendor-identity table outside `internal/accelerator` that drifts whenever a new vendor is added (violating `docs/dev/add-accelerator-vendor.md`).
- **Bundle unknown-CC (`<= 0`) `chipmatch` semantics into this ADR**: alters real deployment selection and pre-launch validation for user-imported templates and belongs in a separate decision and PR if desired.
- **Persist watched chips in the server database**: watched chips are a per-browser browsing filter rather than cluster state and do not warrant schema migrations or multi-client synchronization.

## Consequences

- Adding a new accelerator vendor only requires declaring `modelNameHint`, `displaySubBrands`, and (when applicable) `templateMatchField` in `internal/accelerator/<vendor>.go`; `hardwarecatalog.VendorProfiles`, `DisplayName`, `ChipKey`, `SuggestVendorHint`, and `/chips/resolve` pick it up automatically with no extra `switch` branches.
- The console matches `v1~` chips strictly by `key`, renders server-supplied `display_name`, and resolves shared `?chip=` links targeting static catalog cards; `ListDistinctDetectedGPUs()` failures return HTTP 500 from `/chips/resolve` instead of silently skipping duplicate detection.
- This ADR does not alter `chipmatch` deployment-selection semantics or the existing `/api/v1/inference-templates` list and `/summary` query contracts.

<!-- translation-source-sha256: 07370b8624ded2cfd1eeead7d763b9bfb7540d475915a99f35403516e00b4a5a # ADR 0140: Watched-Chip Catalog Resolution, Canonical Keys, and Server-Owned Validation -->

<!-- translation-source-sha256: 8b362e36a349e53bc01c83494de34e1e9be5f5f3ec364e53c2bd6afdf17ce0b8 ## Background -->

<!-- translation-source-sha256: 4be6378c04c93ff2ae9852a86a4a23566bb121aad13e8184c51a2678b843d917 ## Decision -->

<!-- translation-source-sha256: 4a00431e1b0d000b58c7e90a8cfc7e54813344c7d1c2f2988c108694eca651be ## Options Not Taken -->

<!-- translation-source-sha256: a9028ecce577fae016e004f42e256d26e2a7d14be9bda4ccd65f97d11491b72d ## Consequences -->
