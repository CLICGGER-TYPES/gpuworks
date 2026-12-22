# ADR 0158: Frontend UI Component Kit Isolation Invariants (Zeron / `ui-kit` and Legacy `antd`) and Exit Conditions

Date: 2026-12-21 · Status: Accepted

## Background

The Web console (`ui/`) is built on React 19, Tailwind 4, and the Zeron design system, while coexisting with legacy Ant Design (`antd` 5) as pages migrate incrementally (see the [UI development guide](../dev/ui.md)).

Component-kit migrations commonly fail in two ways:

1. **Backsliding into the legacy kit**: new features or quick fixes import `antd` components, `@ant-design/icons`, or `.ant-*` style overrides, stalling or reversing retirement.
2. **Test coupling to vendor DOM internals**: unit and browser tests query `.ant-select-item`, `ant-btn-loading`, `.ant-table-tbody`, or similar internal class names; migrating a page from `antd` to Zeron/`ui-kit` (or upgrading a component kit) then breaks unrelated test selectors across the suite.

To guarantee monotonic `antd` retirement and ensure any future component-kit upgrade or swap stays confined to thin wrapper boundaries, this ADR codifies the isolation invariants, selector ratchets, and exit conditions.

## Decision

1. **All new UI uses Zeron and the project's `ui-kit/` wrappers**, with zero new `antd` dependencies; legacy pages migrate off `antd` page by page.
2. **Component-kit adaptation stays in wrapper layers**: CLI-managed Zeron files (`ui/src/components/ui/`) are never hand-edited; product compositions live in `ui/src/ui-kit/` and shared page primitives (`PageHeader`, `ResourceTable`, `DetailDrawer`, `EmptyState`).
3. **Tests target user-visible semantics and never add `ant-` class selectors**: unit and browser tests assert via visible text, ARIA roles, accessible names, labels, or explicit `data-testid`; existing `ant-` class references in tests are locked under a hard `ui_test_ant_selectors` ratchet that can only decrease.

## Invariants That Must Hold

- **No business logic in the UI**: eligibility, bounds, defaults, priorities, and derived states are computed by the server and delivered via DTOs or dictionary endpoints; UI components stay pure presentation, interaction, and localization.
- **Monotonic `antd` retirement in production sources**:
  - `ui_antd_import_files` (`max` ratchet) caps the number of source files importing `antd` so it only shrinks;
  - `ui/antd-inventory.json` per-file hard check (`scripts/ui_antd_inventory.mjs --check`) fails any PR that adds `antd` symbols, `@ant-design/icons` imports, or `.ant-*` CSS rules to an existing file, or introduces `antd` in any new file;
  - icons converge on `ui/src/ui-kit/consoleIcons.ts` (`ui_antd_icon_import_files` tracks retirement).
- **Test selectors decoupled from kit internals**: `ui_test_ant_selectors` (`max` ratchet) counts non-comment lines referencing `ant-` class names across `ui/tests/` and `ui/src/**/*.test.*` so tests never gain new coupling to `antd` DOM internals; every shared building block carries its own unit test (`ui_untested_shared_files = 0`).
- **Managed source and extension overlay boundaries**: CLI-managed Zeron sources are pinned in `ui/src/theme/zeron/source.json` and hash-checked by `scripts/zeron-registry.sh check`; console extension overlays import only `ui/src/extensions/sdk.ts` (`ee_ui_internal_imports = 0`), shielding overlays from kit internals.
- **Browser floor consistency**: shared styles and wrappers continuously honor the Chrome 121 / Firefox 123 browser floor, verified across 1440/1024 viewports, zh/en locales, and light/dark themes by `ui-check`.

## Exit Conditions

Two distinct exit conditions apply:

1. **Retiring `antd` coexistence**: once `ui_antd_import_files`, `ui/antd-inventory.json`, and `ui_test_ant_selectors` all reach 0 and every menu page passes `ui-check`, execute the [migration completion checklist](../dev/ui.md#迁移收尾清单)—remove `antd`, `@ant-design/*`, React 19 compat patches, and temporary adapters, retire the coexistence rules, and enable `ui_raw_color` / `ui_raw_radius` ratchets.
2. **Replacing or adopting ownership of the base component kit (Zeron)**: evaluate swapping or vendoring the base primitives behind `ui-kit/` only if:
   - upstream Zeron / Base UI ceases maintenance or becomes incompatible with a supported React major version;
   - accessibility (a11y) defects or Chrome 121 / Firefox 123 incompatibilities arise that cannot be contained through `ui-kit/` wrappers or bounded patches; or
   - the kit introduces bundle-size or rendering regressions that cannot be isolated locally.

## Rejected Alternatives

- **Big-bang rewrite of all console pages at once**: freezing feature delivery for weeks carries high regression risk; incremental page migration backed by per-file inventory checks (`ui/antd-inventory.json`) guarantees monotonic convergence without blocking product work.
- **Allowing `.ant-*` selectors in tests until migration finishes**: without a test-selector ratchet, new tests keep binding to `antd` DOM internals, inflating the rework required for every subsequent page migration.
- **Indefinite dual-kit coexistence without retirement gates**: maintaining two design systems permanently inflates bundle size, overlay stacking complexity (`src/theme/layers.css`), and dual-theme maintenance cost.

## Consequences

- Adds the `ui_test_ant_selectors` architecture ratchet, locking test references to `ant-` class names at their current baseline so they monotonically decrease as pages and tests migrate.
- `ui_antd_import_files`, `ui/antd-inventory.json`, `ui_test_ant_selectors`, `ui_untested_shared_files`, and `ee_ui_internal_imports` together mechanically protect component-kit isolation.
- Removing `antd` or upgrading/replacing base primitives behind `ui-kit/` remains bounded to wrapper components and remaining unmigrated pages.

<!-- translation-source-sha256: bb21d67b5a8aa5e684be243a85416d835f0561df3d9714a84a22883bc5d7df8d # ADR 0158: Frontend UI Component Kit Isolation Invariants (Zeron / `ui-kit` and Legacy `antd`) and Exit Conditions -->

<!-- translation-source-sha256: ac4911611bdd339476439608a47945726ff28c2c963d2b02bc8ce1675bad4b01 ## Background -->

<!-- translation-source-sha256: f73938906a071470b7a7d94b9a4f5aa93f7f2ec4f741f55ffd2c49992c31266f ## Decision -->

<!-- translation-source-sha256: e1c353317da9fc80d9950234c24c2a4c300e2ff2deacd0998908453ddbe299b0 ## Invariants That Must Hold -->

<!-- translation-source-sha256: 1d6adfe4666f22b2430328788d3a19023f70524c36f5eecd5dd66473a5213e17 ## Exit Conditions -->

<!-- translation-source-sha256: e1362d464d39547a376fe5e387b24d2b44e7717e81240ae1f25fafad59950b82 ## Rejected Alternatives -->

<!-- translation-source-sha256: 4d818b3480adc84bc100a3eef8fd7f73ec996e085b55537e91ad9ae21638a192 ## Consequences -->
