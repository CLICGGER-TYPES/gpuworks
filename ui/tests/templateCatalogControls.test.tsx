import { createI18n } from "./helpers/dom.ts";
import assert from "node:assert/strict";
import { afterEach, test } from "node:test";
import React from "react";
import { I18nextProvider } from "react-i18next";
import type { DetectedTemplateChip, InferenceTemplateChip, TemplateChipVendorProfile } from "../src/api";
const { api } = await import("../src/api");
const { i18n } = await createI18n(["inferenceTemplates"]);
const { act, cleanup, render, screen, waitFor } = await import("@testing-library/react");
const userEvent = (await import("@testing-library/user-event")).default;
const { TemplateChipPicker } = await import("../src/pages/inferenceTemplates/TemplateChipPicker");
const { TemplateHardwareFilters } = await import("../src/pages/inferenceTemplates/TemplateHardwareFilters");
const { chipKey } = await import("../src/pages/inferenceTemplateFlat");
afterEach(cleanup);
const detected: DetectedTemplateChip = { vendor: "nvidia", name: "NVIDIA H100", display_name: "H100", cc: "9" };
const catalog: InferenceTemplateChip[] = [
  { vendor: "nvidia", name: "NVIDIA H100", display_name: "H100", cc: 9, category: "server", architecture: "Hopper" },
  { vendor: "nvidia", name: "NVIDIA A100", display_name: "A100", cc: 8, category: "server", architecture: "Ampere" },
  { vendor: "amd", name: "AMD Radeon 8060S", display_name: "Radeon 8060S · gfx1151", arch_id: "gfx1151", category: "consumer", architecture: "RDNA" },
];
const wrap = (children: React.ReactNode) => <I18nextProvider i18n={i18n}>{children}</I18nextProvider>;

test("hardware groups show one vendor logo for multiple models without explanatory legends", () => {
  const other = { vendor: "nvidia", name: "NVIDIA A100", display_name: "A100", cc: "8" };
  const { container } = render(wrap(<TemplateHardwareFilters chips={[detected, other]} detectedKeys={new Set([chipKey(detected)])} value="" onChange={() => {}} />));
  assert.equal(container.querySelectorAll('img[alt="NVIDIA"]').length, 1);
  assert.ok(screen.getByRole("button", { name: "H100" }));
  assert.ok(screen.getByRole("button", { name: "A100" }));
  assert.ok(screen.queryByText("Detected in this environment") === null);
  assert.ok(screen.queryByText("Hypothetical model") === null);
  assert.equal(container.querySelectorAll("[title='Detected in this environment'], [title='Hypothetical model']").length, 0);
});

test("GPU picker preserves selections across vendors, supports removal, and submits complete hardware identities", async () => {
  let saved: DetectedTemplateChip[] = [];
  render(wrap(<TemplateChipPicker catalog={catalog} existing={[detected]} detectedKeys={new Set([chipKey(detected)])} onClose={() => {}} onApply={chips => { saved = chips; }} />));
  const user = userEvent.setup();
  assert.ok(screen.getByRole("dialog", { name: "Manage watched chips", exact: true }));
  assert.equal(screen.getByRole("checkbox", { name: /H100/ }).getAttribute("aria-disabled"), "true");
  await user.click(screen.getByRole("checkbox", { name: "A100" }));
  await user.click(screen.getByRole("button", { name: "AMD", exact: true }));
  await user.click(screen.getByRole("checkbox", { name: /gfx1151/ }));
  await user.click(screen.getByRole("button", { name: "Remove A100" }));
  await user.click(screen.getByRole("button", { name: "Save", exact: true }));
  assert.deepEqual(saved, [{ vendor: "amd", name: "AMD Radeon 8060S", display_name: "Radeon 8060S · gfx1151", cc: undefined, arch_id: "gfx1151", architecture: "RDNA" }]);
});

test("search finds models across brands and cancelling never submits the staged selection", async () => {
  let adds = 0, closes = 0;
  render(wrap(<TemplateChipPicker catalog={catalog} existing={[]} detectedKeys={new Set()} onClose={() => { closes++; }} onApply={() => { adds++; }} />));
  const user = userEvent.setup();
  await user.type(screen.getByRole("textbox", { name: "Search vendor, model or architecture" }), "8060");
  await user.click(screen.getByRole("checkbox", { name: /gfx1151/ }));
  await user.click(screen.getByRole("button", { name: "Cancel", exact: true }));
  assert.equal(closes, 1); assert.equal(adds, 0);
});

test("opening the picker before the catalog arrives selects the first available brand when it loads", async () => {
  let saved: DetectedTemplateChip[] = [];
  const props = { existing: [], detectedKeys: new Set<string>(), onClose() {}, onApply(chips: DetectedTemplateChip[]) { saved = chips; } };
  const { rerender } = render(wrap(<TemplateChipPicker {...props} catalog={[]} />));
  assert.equal(screen.queryAllByRole("checkbox").length, 0);
  rerender(wrap(<TemplateChipPicker {...props} catalog={catalog} />));
  const user = userEvent.setup();
  await user.click(screen.getByRole("checkbox", { name: "A100" }));
  await user.click(screen.getByRole("button", { name: "Save", exact: true }));
  assert.deepEqual(saved, [{ vendor: "nvidia", name: "NVIDIA A100", display_name: "A100", cc: "8", arch_id: undefined, architecture: "Ampere" }]);
});

test("saved hypothetical models can be removed even after leaving the catalog, while detected models stay locked", async () => {
  const hypothetical = { vendor: "amd", name: "AMD Radeon 8060S", display_name: "Radeon 8060S · gfx1151", arch_id: "gfx1151" };
  let saved: DetectedTemplateChip[] | undefined;
  render(wrap(<TemplateChipPicker catalog={[catalog[0]]} existing={[detected, hypothetical]} detectedKeys={new Set([chipKey(detected)])} onClose={() => {}} onApply={chips => { saved = chips; }} />));
  const user = userEvent.setup();
  assert.equal(screen.getByRole("checkbox", { name: /H100/ }).getAttribute("aria-disabled"), "true");
  await user.click(screen.getByRole("button", { name: "AMD", exact: true }));
  const checkbox = screen.getByRole("checkbox", { name: /gfx1151/ });
  assert.equal(checkbox.getAttribute("aria-checked"), "true");
  await user.click(checkbox);
  await user.click(screen.getByRole("button", { name: "Save", exact: true }));
  assert.deepEqual(saved, []);
});

test("saved chips arriving after opening the picker stay checked and cancelling a removal does not save", async () => {
  const hypothetical = { vendor: "nvidia", name: "NVIDIA A100", cc: "8" };
  let saves = 0, closes = 0;
  const props = { detectedKeys: new Set<string>(), onClose() { closes++; }, onApply() { saves++; } };
  const { rerender } = render(wrap(<TemplateChipPicker {...props} catalog={[]} existing={[]} />));
  rerender(wrap(<TemplateChipPicker {...props} catalog={catalog} existing={[hypothetical]} />));
  const checkbox = screen.getByRole("checkbox", { name: "A100" });
  assert.equal(checkbox.getAttribute("aria-checked"), "true");
  assert.equal(screen.getByRole("button", { name: "Save", exact: true }).hasAttribute("disabled"), true);
  const user = userEvent.setup();
  await user.click(checkbox);
  await user.click(screen.getByRole("button", { name: "Cancel", exact: true }));
  assert.equal(closes, 1);
  assert.equal(saves, 0);
});

test("the picker's brands follow the server's order once the dictionary arrives, and so does the brand shown", async () => {
  const fs = await import("node:fs");
  const { setVendorDictionary } = await import("../src/vendors.ts");
  const served = JSON.parse(fs.readFileSync(new URL("./fixtures/accelerator-vendors.json", import.meta.url), "utf8"));
  const brands = () => screen.getByRole("navigation").querySelectorAll("button");
  setVendorDictionary([]);
  try {
    render(wrap(<TemplateChipPicker catalog={catalog} existing={[]} detectedKeys={new Set<string>()} onClose={() => {}} onApply={() => {}} />));
    // Without the dictionary the brands sort by name, and AMD's models show.
    assert.deepEqual([...brands()].map((button) => button.getAttribute("aria-label")), ["AMD", "NVIDIA"]);
    assert.ok(screen.getByRole("checkbox", { name: /8060S/ }));
    act(() => setVendorDictionary(served.items));
    assert.deepEqual([...brands()].map((button) => button.getAttribute("aria-label")), ["NVIDIA", "AMD"]);
    assert.ok(screen.getByRole("checkbox", { name: "A100" }));
    assert.equal(screen.queryByRole("checkbox", { name: /8060S/ }), null);
  } finally {
    setVendorDictionary(served.items);
  }
});

test("the hardware filter's brands follow the server's order once the dictionary arrives, and a brand the console has no name for takes the server's", async () => {
  const fs = await import("node:fs");
  const { setVendorDictionary } = await import("../src/vendors.ts");
  const served = JSON.parse(fs.readFileSync(new URL("./fixtures/accelerator-vendors.json", import.meta.url), "utf8"));
  const chips = [{ vendor: "example", name: "Example X1" }, { vendor: "amd", name: "AMD Radeon 8060S", arch_id: "gfx1151" }, detected];
  setVendorDictionary([]);
  try {
    const { container } = render(wrap(<TemplateHardwareFilters chips={chips} detectedKeys={new Set<string>()} value="" onChange={() => {}} />));
    const brands = () => [...container.querySelectorAll(".template-hardware-group .vendor-logo")].map((logo) => logo.className.replace(/.*vendor-logo-/, ""));
    assert.deepEqual(brands(), ["amd", "unknown", "nvidia"]);
    act(() => setVendorDictionary([...served.items, { id: "example", brand: "Example", frameworks: [], runtimes: [], features: [] }]));
    assert.deepEqual(brands(), ["nvidia", "amd", "example"]);
    assert.ok(screen.getByRole("group", { name: "Example" }));
  } finally {
    setVendorDictionary(served.items);
  }
});

const sampleProfiles: TemplateChipVendorProfile[] = [
  {
    vendor: "nvidia",
    extra_field: "cc",
    extra_required: true,
    allow_manual_extra: true,
    presets: [
      { id: "hopper", architecture: "Hopper", value: "9", examples: ["H100", "H200", "H20"] },
      { id: "blackwell", architecture: "Blackwell", value: "10", examples: ["B200", "GB200"] },
      { id: "ada", architecture: "Ada Lovelace", value: "8.9", examples: ["L40S", "L20"] },
    ],
  },
  {
    vendor: "amd",
    extra_field: "arch_id",
    extra_required: true,
    allow_manual_extra: true,
    presets: [
      { id: "cdna3", architecture: "CDNA 3", value: "gfx942", examples: ["MI300X", "MI325X"] },
    ],
  },
  { vendor: "ppu", extra_field: "", extra_required: false, allow_manual_extra: false },
];

async function selectOption(
  user: ReturnType<typeof userEvent.setup>,
  comboboxName: string,
  optionName: string | RegExp,
) {
  await user.click(screen.getByRole("combobox", { name: comboboxName }));
  await user.click(await screen.findByRole("option", { name: optionName }));
}

test("custom NVIDIA chip switches modal to dedicated add view, requires generation, previews matches, and saves", async () => {
  const originalResolve = api.resolveInferenceTemplateChip;
  api.resolveInferenceTemplateChip = (async (params) => {
    if (!params?.name) return { status: "profiles", vendor_profiles: sampleProfiles };
    if (params.vendor === "nvidia" && !params.cc) {
      return { status: "invalid", field_errors: { cc: "CC_REQUIRED" } };
    }
    return {
      status: "custom_valid",
      chip: {
        key: `v1~nvidia~${Buffer.from(params.name.toLowerCase()).toString("base64url")}~${params.cc}~`,
        vendor: "nvidia",
        name: params.name,
        display_name: params.name,
        cc: params.cc,
        architecture: "Hopper",
        source: "custom",
      },
      match_preview: { models: 320, deployable: 580 },
    };
  }) as typeof api.resolveInferenceTemplateChip;

  try {
    let saved: DetectedTemplateChip[] = [];
    render(wrap(
      <TemplateChipPicker
        catalog={catalog}
        existing={[detected]}
        detectedKeys={new Set([chipKey(detected)])}
        vendorProfiles={sampleProfiles}
        onClose={() => {}}
        onApply={(chips) => { saved = chips; }}
      />,
    ));
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    await user.type(screen.getByRole("textbox", { name: "Search vendor, model or architecture" }), "H800D");
    await user.click(screen.getByRole("button", { name: 'Add "H800D" as custom chip' }));

    // Dedicated custom view replaces the modal header, hides watched list & catalog Save, and has one Cancel + one back arrow.
    assert.ok(screen.getByRole("dialog", { name: "Add custom model", exact: true }));
    assert.equal(screen.queryByRole("button", { name: "Save", exact: true }), null);
    assert.equal(screen.getAllByRole("button", { name: "Cancel", exact: true }).length, 1);
    assert.ok(screen.getByRole("button", { name: "Back to catalog", exact: true }));

    // Back arrow returns cleanly to catalog without adding anything.
    await user.click(screen.getByRole("button", { name: "Back to catalog", exact: true }));
    assert.ok(screen.getByRole("dialog", { name: "Manage watched chips", exact: true }));
    await user.click(screen.getByRole("button", { name: 'Add "H800D" as custom chip' }));

    // Choose NVIDIA vendor, submit without generation -> inline CC_REQUIRED error.
    await selectOption(user, "Chip vendor", "NVIDIA");
    await user.click(screen.getByRole("button", { name: "Add to watched" }));
    assert.ok(await screen.findByText("Select or enter a chip generation"));

    // Select Hopper generation -> server preview appears -> add to watched -> Save.
    await selectOption(user, "Chip generation / architecture", /Hopper/);
    assert.ok(await screen.findByText("Matches 320 models / 580 specs"));

    await user.click(screen.getByRole("button", { name: "Add to watched" }));
    await waitFor(() => assert.equal(screen.getByRole("button", { name: "Save", exact: true }).hasAttribute("disabled"), false));
    await user.click(screen.getByRole("button", { name: "Save", exact: true }));

    assert.equal(saved.length, 1);
    assert.equal(saved[0].vendor, "nvidia");
    assert.equal(saved[0].name, "H800D");
    assert.equal(saved[0].cc, "9");
    assert.equal(saved[0].source, "custom");
  } finally {
    api.resolveInferenceTemplateChip = originalResolve;
  }
});

test("cross-vendor conflict suggests the catalog card and switches cleanly to it", async () => {
  const originalResolve = api.resolveInferenceTemplateChip;
  const ppuCatalogCard: InferenceTemplateChip = {
    key: "v1~ppu~cHB1IG04OTA~~",
    vendor: "ppu",
    name: "PPU M890",
    display_name: "PPU M890",
    category: "server",
    architecture: "PPU",
    aliases: ["M890"],
  };
  api.resolveInferenceTemplateChip = (async (params) => {
    if (!params?.name) return { status: "profiles", vendor_profiles: sampleProfiles };
    if (params.vendor === "nvidia" && params.name.toUpperCase() === "M890") {
      return {
        status: "vendor_conflict",
        suggested_chip: ppuCatalogCard,
      };
    }
    return { status: "invalid" };
  }) as typeof api.resolveInferenceTemplateChip;

  try {
    let saved: DetectedTemplateChip[] = [];
    render(wrap(
      <TemplateChipPicker
        catalog={[...catalog, ppuCatalogCard]}
        existing={[]}
        detectedKeys={new Set()}
        vendorProfiles={sampleProfiles}
        onClose={() => {}}
        onApply={(chips) => { saved = chips; }}
      />,
    ));
    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "Add custom model" }));
    await user.type(screen.getByRole("textbox", { name: "Chip model name" }), "M890");
    assert.ok(await screen.findByText(/belongs to T-Head/));
    assert.equal(screen.getByRole("button", { name: "Add to watched" }).hasAttribute("disabled"), true);

    await user.click(screen.getByRole("button", { name: "Switch to PPU M890" }));
    await user.click(screen.getByRole("button", { name: "Save", exact: true }));
    assert.equal(saved.length, 1);
    assert.equal(saved[0].vendor, "ppu");
    assert.equal(saved[0].name, "PPU M890");
  } finally {
    api.resolveInferenceTemplateChip = originalResolve;
  }
});

test("editing a saved custom chip emits keyMigrations when its canonical key changes", async () => {
  const originalResolve = api.resolveInferenceTemplateChip;
  const oldChip: DetectedTemplateChip = {
    key: "v1~nvidia~aDgwMGQ~9~",
    vendor: "nvidia",
    name: "H800D",
    display_name: "H800D",
    cc: "9",
    architecture: "Hopper",
    source: "custom",
  };
  api.resolveInferenceTemplateChip = (async (params) => {
    if (!params?.name) return { status: "profiles", vendor_profiles: sampleProfiles };
    return {
      status: "custom_valid",
      chip: {
        key: `v1~nvidia~aDgwMGQ~${params.cc}~`,
        vendor: "nvidia",
        name: params.name,
        display_name: params.name,
        cc: params.cc,
        architecture: params.cc === "10" ? "Blackwell" : "Hopper",
        source: "custom",
      },
      match_preview: params.cc === "10" ? { models: 280, deployable: 490 } : { models: 320, deployable: 580 },
    };
  }) as typeof api.resolveInferenceTemplateChip;

  try {
    let saved: DetectedTemplateChip[] = [];
    let migrations: Record<string, string> | undefined;
    render(wrap(
      <TemplateChipPicker
        catalog={catalog}
        existing={[oldChip]}
        detectedKeys={new Set()}
        vendorProfiles={sampleProfiles}
        onClose={() => {}}
        onApply={(chips, nextMigrations) => { saved = chips; migrations = nextMigrations; }}
      />,
    ));
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    await user.click(screen.getByRole("button", { name: "Edit H800D" }));
    await selectOption(user, "Chip generation / architecture", /Blackwell/);
    assert.ok(await screen.findByText("Matches 280 models / 490 specs"));
    await user.click(screen.getByRole("button", { name: "Update chip" }));
    await user.click(screen.getByRole("button", { name: "Save", exact: true }));

    assert.equal(saved.length, 1);
    assert.equal(saved[0].cc, "10");
    assert.deepEqual(migrations, { "v1~nvidia~aDgwMGQ~9~": "v1~nvidia~aDgwMGQ~10~" });
  } finally {
    api.resolveInferenceTemplateChip = originalResolve;
  }
});

test("switching vendor while editing a custom chip does not re-inject the old vendor CC and collapses multi-hop edits", async () => {
  const originalResolve = api.resolveInferenceTemplateChip;
  const legacyChip: DetectedTemplateChip = {
    vendor: "nvidia",
    name: "H800D",
    cc: "9",
    architecture: "Hopper",
    source: "custom",
  };
  const legacyKey = chipKey(legacyChip);
  api.resolveInferenceTemplateChip = (async (params) => {
    if (!params?.name) return { status: "profiles", vendor_profiles: sampleProfiles };
    if (params.vendor === "amd" && !params.arch_id) {
      return { status: "invalid", field_errors: { arch_id: "ARCH_ID_REQUIRED" } };
    }
    const key = `v1~${params.vendor}~${Buffer.from(params.name.toLowerCase()).toString("base64url")}~${params.cc ?? ""}~${params.arch_id ?? ""}`;
    return {
      status: "custom_valid",
      chip: {
        key,
        vendor: params.vendor ?? "",
        name: params.name,
        display_name: params.name,
        cc: params.cc,
        arch_id: params.arch_id,
        architecture: params.vendor === "amd" ? "CDNA 3" : params.cc === "10" ? "Blackwell" : "Hopper",
        source: "custom",
      },
      match_preview: { models: 120, deployable: 240 },
    };
  }) as typeof api.resolveInferenceTemplateChip;

  try {
    let saved: DetectedTemplateChip[] = [];
    let migrations: Record<string, string> | undefined;
    render(wrap(
      <TemplateChipPicker
        catalog={catalog}
        existing={[legacyChip]}
        detectedKeys={new Set()}
        vendorProfiles={sampleProfiles}
        onClose={() => {}}
        onApply={(chips, nextMigrations) => { saved = chips; migrations = nextMigrations; }}
      />,
    ));
    const user = userEvent.setup({ pointerEventsCheck: 0 });

    // First edit: legacy chip (no .key) -> CC 10 (K0 -> K1).
    await user.click(screen.getByRole("button", { name: "Edit H800D" }));
    await selectOption(user, "Chip generation / architecture", /Blackwell/);
    await user.click(screen.getByRole("button", { name: "Update chip" }));

    // Second edit: switch vendor from NVIDIA to AMD -> must NOT re-inject "10" as arch_id, then pick CDNA 3 (K1 -> K2).
    await user.click(screen.getByRole("button", { name: "Edit H800D" }));
    await selectOption(user, "Chip vendor", "AMD");
    // Submitting now should show ARCH_ID_REQUIRED, NOT ARCH_ID_INVALID (which would happen if "10" were re-injected).
    await user.click(screen.getByRole("button", { name: "Update chip" }));
    assert.ok(await screen.findByText("Select or enter an architecture ID"));
    await selectOption(user, "Chip generation / architecture", /CDNA 3/);
    await user.click(screen.getByRole("button", { name: "Update chip" }));

    // No ghost H800D row left under NVIDIA; AMD shows the single updated custom chip.
    await user.click(screen.getByRole("button", { name: "Save", exact: true }));
    assert.equal(saved.length, 1);
    assert.equal(saved[0].vendor, "amd");
    assert.equal(saved[0].arch_id, "gfx942");
    assert.deepEqual(migrations, { [legacyKey]: saved[0].key });
  } finally {
    api.resolveInferenceTemplateChip = originalResolve;
  }
});

test("in-place edit preserving canonical key enables Save, server rejects invalid manual CC, and network errors block unvalidated submit", async () => {
  const originalResolve = api.resolveInferenceTemplateChip;
  const existingChip: DetectedTemplateChip = {
    key: "v1~nvidia~aDgwMGQ~9~",
    vendor: "nvidia",
    name: "h800d",
    display_name: "h800d",
    cc: "9",
    architecture: "Hopper",
    source: "custom",
  };
  api.resolveInferenceTemplateChip = (async (params) => {
    if (!params?.name) return { status: "profiles", vendor_profiles: sampleProfiles };
    if (params.cc === "99") return { status: "invalid", field_errors: { cc: "CC_INVALID" } };
    if (params.cc === "11") throw new Error("network down");
    return {
      status: "custom_valid",
      chip: {
        key: "v1~nvidia~aDgwMGQ~9~",
        vendor: "nvidia",
        name: params.name,
        display_name: params.name,
        cc: params.cc,
        architecture: "Hopper",
        source: "custom",
      },
      match_preview: { models: 297, deployable: 585 },
    };
  }) as typeof api.resolveInferenceTemplateChip;

  try {
    let saved: DetectedTemplateChip[] = [];
    render(wrap(
      <TemplateChipPicker
        catalog={catalog}
        existing={[existingChip]}
        detectedKeys={new Set()}
        vendorProfiles={sampleProfiles}
        onClose={() => {}}
        onApply={(chips) => { saved = chips; }}
      />,
    ));
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    await user.click(screen.getByRole("button", { name: "Edit h800d" }));

    // Server rejects invalid manual CC "99" with CC_INVALID (no client-side range check).
    await selectOption(user, "Chip generation / architecture", /Enter compute capability/);
    const ccInput = screen.getByRole("textbox", { name: /Enter compute capability/ });
    await user.type(ccInput, "99");
    assert.ok(await screen.findByText("Enter a positive number (e.g. 9.0, 12.0)"));
    assert.equal(screen.getByRole("button", { name: "Update chip" }).hasAttribute("disabled"), true);

    // Network failure on CC "11" shows warning and blocks submitting unvalidated values.
    await user.clear(ccInput);
    await user.type(ccInput, "11");
    assert.ok(await screen.findByText("Validation unavailable; check your connection and retry"));
    await user.click(screen.getByRole("button", { name: "Update chip" }));
    assert.ok(screen.getByRole("dialog", { name: "Edit custom chip", exact: true }));

    // Restore valid Hopper CC and fix casing h800d -> H800D (same canonical key).
    await selectOption(user, "Chip generation / architecture", /Hopper/);
    const nameInput = screen.getByRole("textbox", { name: "Chip model name" });
    await user.clear(nameInput);
    await user.type(nameInput, "H800D");
    await user.click(screen.getByRole("button", { name: "Update chip" }));

    const saveBtn = screen.getByRole("button", { name: "Save", exact: true });
    assert.equal(saveBtn.hasAttribute("disabled"), false);
    await user.click(saveBtn);
    assert.equal(saved.length, 1);
    assert.equal(saved[0].name, "H800D");
  } finally {
    api.resolveInferenceTemplateChip = originalResolve;
  }
});

test("saved custom chip can be deleted directly from the catalog list", async () => {
  const customChip: DetectedTemplateChip = {
    key: "v1~nvidia~aDgwMGQ~9~",
    vendor: "nvidia",
    name: "H800D",
    display_name: "H800D",
    cc: "9",
    architecture: "Hopper",
    source: "custom",
  };
  let saved: DetectedTemplateChip[] | undefined;
  render(wrap(
    <TemplateChipPicker
      catalog={catalog}
      existing={[detected, customChip]}
      detectedKeys={new Set([chipKey(detected)])}
      vendorProfiles={sampleProfiles}
      onClose={() => {}}
      onApply={(chips) => { saved = chips; }}
    />,
  ));
  const user = userEvent.setup();
  assert.ok(screen.getByRole("checkbox", { name: /H800D/ }));
  await user.click(screen.getByRole("button", { name: "Delete H800D" }));
  assert.equal(screen.queryByRole("checkbox", { name: /H800D/ }), null);
  await user.click(screen.getByRole("button", { name: "Save", exact: true }));
  assert.deepEqual(saved, []);
});

test("watched pane groups chips by vendor and appends newly selected chips to the end of their vendor group", async () => {
  const extendedCatalog: InferenceTemplateChip[] = [
    { vendor: "nvidia", name: "NVIDIA B200", display_name: "B200", cc: 10, category: "server", architecture: "Blackwell" },
    { vendor: "nvidia", name: "NVIDIA H20", display_name: "H20", cc: 9, category: "server", architecture: "Hopper" },
    { vendor: "nvidia", name: "NVIDIA A100", display_name: "A100", cc: 8, category: "server", architecture: "Ampere" },
    { vendor: "amd", name: "AMD Instinct MI325X", display_name: "Instinct MI325X · gfx942", arch_id: "gfx942", category: "server", architecture: "CDNA 3" },
  ];
  render(wrap(
    <TemplateChipPicker
      catalog={extendedCatalog}
      existing={[]}
      detectedKeys={new Set()}
      onClose={() => {}}
      onApply={() => {}}
    />,
  ));
  const user = userEvent.setup();
  // Select A100 first, then B200 (which appears earlier in the catalog) -> B200 must append after A100.
  await user.click(screen.getByRole("checkbox", { name: "A100" }));
  await user.click(screen.getByRole("checkbox", { name: "B200" }));
  await user.click(screen.getByRole("button", { name: "AMD", exact: true }));
  await user.click(screen.getByRole("checkbox", { name: /MI325X/ }));

  const groups = [...screen.getByRole("dialog").querySelectorAll(".template-chip-watched-group")].map((g) => ({
    vendor: g.querySelector(".template-chip-watched-vendor")?.textContent,
    items: [...g.querySelectorAll(".template-chip-watched-name")].map((n) => n.textContent),
  }));
  assert.deepEqual(groups, [
    { vendor: "NVIDIA", items: ["A100", "B200"] },
    { vendor: "AMD", items: ["Instinct MI325X · gfx942"] },
  ]);
  assert.ok(screen.getByRole("button", { name: "Clear", exact: true }));
  assert.equal(screen.getByRole("button", { name: "AMD", exact: true }).getAttribute("aria-pressed"), "true");
  assert.equal(screen.getByRole("button", { name: "NVIDIA", exact: true }).getAttribute("aria-pressed"), "false");
});

test("custom chip form surfaces vendor_profiles load failures with Retry instead of swallowing them", async () => {
  const originalResolve = api.resolveInferenceTemplateChip;
  let attempts = 0;
  api.resolveInferenceTemplateChip = (async (params) => {
    if (!params?.name) {
      attempts++;
      if (attempts === 1) throw new Error("network down");
      return { status: "profiles", vendor_profiles: sampleProfiles };
    }
    return { status: "invalid", field_errors: { cc: "CC_REQUIRED" } };
  }) as typeof api.resolveInferenceTemplateChip;

  try {
    render(wrap(
      <TemplateChipPicker
        catalog={catalog}
        existing={[]}
        detectedKeys={new Set()}
        onClose={() => {}}
        onApply={() => {}}
      />,
    ));
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    await user.click(screen.getByRole("button", { name: "Add custom model" }));
    assert.ok(await screen.findByText("Validation unavailable; check your connection and retry"));
    assert.equal(screen.getByRole("button", { name: "Add to watched" }).hasAttribute("disabled"), true);

    await user.click(screen.getByRole("button", { name: "Retry", exact: true }));
    await waitFor(() => assert.equal(screen.queryByRole("button", { name: "Retry", exact: true }), null));
    assert.equal(screen.getByRole("button", { name: "Add to watched" }).hasAttribute("disabled"), false);

    // Submitting with empty fields wires aria-describedby and aria-invalid to the name input.
    await user.click(screen.getByRole("button", { name: "Add to watched" }));
    const nameInput = screen.getByRole("textbox", { name: "Chip model name" });
    await waitFor(() => assert.equal(nameInput.getAttribute("aria-invalid"), "true"));
    assert.equal(nameInput.getAttribute("aria-describedby"), "custom-chip-name-error");
  } finally {
    api.resolveInferenceTemplateChip = originalResolve;
  }
});
