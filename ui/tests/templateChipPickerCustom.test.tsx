import { createI18n } from "./helpers/dom.ts";
import assert from "node:assert/strict";
import { afterEach, test } from "node:test";
import React from "react";
import { I18nextProvider } from "react-i18next";
import type { DetectedTemplateChip, InferenceTemplateChip, TemplateChipResolution, TemplateChipVendorProfile } from "../src/api";
const { api } = await import("../src/api");
const { i18n } = await createI18n(["inferenceTemplates"]);
const { cleanup, render, screen, waitFor } = await import("@testing-library/react");
const userEvent = (await import("@testing-library/user-event")).default;
const { TemplateChipPicker } = await import("../src/pages/inferenceTemplates/TemplateChipPicker");
const { CustomChipForm } = await import("../src/pages/inferenceTemplates/CustomChipForm");
afterEach(cleanup);

const wrap = (children: React.ReactNode) => <I18nextProvider i18n={i18n}>{children}</I18nextProvider>;

const catalog: InferenceTemplateChip[] = [
  { key: "v1~nvidia~aDEwMA~9~", vendor: "nvidia", name: "NVIDIA H100", display_name: "H100", cc: 9, category: "data-center", architecture: "Hopper" },
  { key: "v1~ascend~OTEwYg~~", vendor: "ascend", name: "Ascend 910B", display_name: "910B", category: "domestic", architecture: "Ascend" },
];

const profiles: TemplateChipVendorProfile[] = [
  {
    vendor: "nvidia",
    extra_field: "cc",
    extra_required: true,
    allow_manual_extra: true,
    presets: [{ id: "hopper", architecture: "Hopper", value: "9", examples: ["H100", "H20"] }],
  },
  { vendor: "ascend" },
];

test("adding then deleting a new custom draft leaves changed=false and Cancel closes without discard confirmation", async () => {
  const originalResolve = api.resolveInferenceTemplateChip;
  api.resolveInferenceTemplateChip = (async (params) => {
    if (!params?.name) return { status: "profiles", vendor_profiles: profiles };
    return {
      status: "custom_valid",
      chip: { key: "v1~ascend~OTEwYzM~~", vendor: "ascend", name: "910C3", display_name: "910C3" },
      match_preview: { models: 0, deployable: 0 },
    };
  }) as typeof api.resolveInferenceTemplateChip;

  let closed = 0;
  try {
    render(wrap(
      <TemplateChipPicker
        catalog={catalog}
        existing={[]}
        detectedKeys={new Set()}
        vendorProfiles={profiles}
        onClose={() => { closed++; }}
        onApply={() => {}}
      />,
    ));
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    await user.click(screen.getByRole("button", { name: "Ascend", exact: true }));
    await user.click(screen.getByRole("button", { name: "Add custom model" }));
    await user.type(screen.getByRole("textbox", { name: "Chip model name" }), "910C3");
    await waitFor(() => assert.equal(screen.getByRole("button", { name: "Add to watched" }).hasAttribute("disabled"), false));
    await user.click(screen.getByRole("button", { name: "Add to watched" }));

    assert.ok(await screen.findByRole("button", { name: "Edit 910C3" }));
    await user.click(screen.getByRole("button", { name: "Delete 910C3" }));
    assert.equal(screen.queryByRole("button", { name: "Delete 910C3" }), null);
    assert.equal(screen.getByRole("button", { name: "Save", exact: true }).hasAttribute("disabled"), true);

    await user.click(screen.getByRole("button", { name: "Cancel", exact: true }));
    assert.equal(closed, 1);
    assert.equal(screen.queryByText(/Discard unsaved/i), null);
  } finally {
    api.resolveInferenceTemplateChip = originalResolve;
  }
});

test("CustomChipForm blocks submission while vendor_profiles are loading and ignores stale submit resolution after cancel", async () => {
  const originalResolve = api.resolveInferenceTemplateChip;
  let resolveSubmit: ((res: TemplateChipResolution) => void) | undefined;
  let submitted = 0;
  api.resolveInferenceTemplateChip = ((params) => {
    if (!params?.name) return Promise.resolve({ status: "profiles", vendor_profiles: profiles });
    return new Promise<TemplateChipResolution>((resolve) => {
      resolveSubmit = resolve;
    });
  }) as typeof api.resolveInferenceTemplateChip;

  try {
    // 1. While profilesLoading is true, submit stays disabled.
    const { rerender, unmount } = render(wrap(
      <CustomChipForm
        profiles={[]}
        profilesLoading
        initialVendor="ascend"
        onCancel={() => {}}
        onSubmitCustom={() => { submitted++; }}
        onSelectSuggested={() => {}}
      />,
    ));
    assert.equal(screen.getByRole("button", { name: "Add to watched" }).hasAttribute("disabled"), true);

    // 2. Once profiles arrive, submitting and unmounting before the resolve completes must NOT call onSubmitCustom.
    rerender(wrap(
      <CustomChipForm
        profiles={profiles}
        profilesLoading={false}
        initialVendor="ascend"
        onCancel={() => {}}
        onSubmitCustom={() => { submitted++; }}
        onSelectSuggested={() => {}}
      />,
    ));
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    await user.type(screen.getByRole("textbox", { name: "Chip model name" }), "910C3");
    await user.click(screen.getByRole("button", { name: "Add to watched" }));
    await waitFor(() => assert.ok(resolveSubmit));

    unmount();
    resolveSubmit!({
      status: "custom_valid",
      chip: { key: "v1~ascend~OTEwYzM~~", vendor: "ascend", name: "910C3", display_name: "910C3" },
    });
    await new Promise((r) => setTimeout(r, 20));
    assert.equal(submitted, 0);
  } finally {
    api.resolveInferenceTemplateChip = originalResolve;
  }
});

test("multiple custom chips expose distinct per-chip Edit and Delete aria labels", async () => {
  const customA: DetectedTemplateChip = { key: "v1~ascend~OTEwYzM~~", vendor: "ascend", name: "910C3", display_name: "910C3", source: "custom" };
  const customB: DetectedTemplateChip = { key: "v1~ascend~OTEwYzQ~~", vendor: "ascend", name: "910C4", display_name: "910C4", source: "custom" };
  render(wrap(
    <TemplateChipPicker
      catalog={catalog}
      existing={[customA, customB]}
      detectedKeys={new Set()}
      vendorProfiles={profiles}
      onClose={() => {}}
      onApply={() => {}}
    />,
  ));
  const user = userEvent.setup();
  await user.click(screen.getByRole("button", { name: "Ascend", exact: true }));
  assert.ok(screen.getByRole("button", { name: "Edit 910C3" }));
  assert.ok(screen.getByRole("button", { name: "Edit 910C4" }));
  assert.ok(screen.getByRole("button", { name: "Delete 910C3" }));
  assert.ok(screen.getByRole("button", { name: "Delete 910C4" }));
});

test("unwatching a custom chip keeps it in customChips until explicitly deleted, and editing an unwatched custom chip preserves its unwatched state", async () => {
  const originalResolve = api.resolveInferenceTemplateChip;
  const customH800D: DetectedTemplateChip = {
    key: "v1~nvidia~aDgwMGQ~9~",
    vendor: "nvidia",
    name: "H800D",
    display_name: "H800D",
    cc: "9",
    architecture: "Hopper",
    source: "custom",
  };
  api.resolveInferenceTemplateChip = (async (params) => {
    if (!params?.name) return { status: "profiles", vendor_profiles: profiles };
    return {
      status: "custom_valid",
      chip: {
        key: "v1~nvidia~aDgwMGQ~9~",
        vendor: "nvidia",
        name: "H800D-Rev2",
        display_name: "H800D-Rev2",
        cc: "9",
        architecture: "Hopper",
      },
      match_preview: { models: 10, deployable: 20 },
    };
  }) as typeof api.resolveInferenceTemplateChip;

  try {
    // 1. Uncheck watched custom chip -> removed from watched, retained in customChips.
    let savedWatched: DetectedTemplateChip[] = [];
    let savedCustom: DetectedTemplateChip[] | undefined;
    const { unmount } = render(wrap(
      <TemplateChipPicker
        catalog={catalog}
        existing={[customH800D]}
        customChips={[customH800D]}
        detectedKeys={new Set()}
        vendorProfiles={profiles}
        onClose={() => {}}
        onApply={(watched, _mig, custom) => { savedWatched = watched; savedCustom = custom; }}
      />,
    ));
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    await user.click(screen.getByRole("checkbox", { name: /H800D/ }));
    await user.click(screen.getByRole("button", { name: "Save", exact: true }));
    assert.deepEqual(savedWatched, []);
    assert.equal(savedCustom?.length, 1);
    assert.equal(savedCustom?.[0].key, customH800D.key);
    unmount();

    // 2. Reopen with unwatched custom chip -> appears unchecked; editing preserves unwatched state and enables Save.
    let editedWatched: DetectedTemplateChip[] = [];
    let editedCustom: DetectedTemplateChip[] | undefined;
    const second = render(wrap(
      <TemplateChipPicker
        catalog={catalog}
        existing={[]}
        customChips={savedCustom}
        detectedKeys={new Set()}
        vendorProfiles={profiles}
        onClose={() => {}}
        onApply={(watched, _mig, custom) => { editedWatched = watched; editedCustom = custom; }}
      />,
    ));
    const checkbox = screen.getByRole("checkbox", { name: /H800D/ });
    assert.equal(checkbox.getAttribute("aria-checked"), "false");
    await user.click(screen.getByRole("button", { name: "Edit H800D" }));
    const nameInput = screen.getByRole("textbox", { name: "Chip model name" });
    await user.clear(nameInput);
    await user.type(nameInput, "H800D-Rev2");
    await waitFor(() => assert.equal(screen.getByRole("button", { name: "Update chip" }).hasAttribute("disabled"), false));
    await user.click(screen.getByRole("button", { name: "Update chip" }));
    assert.equal(screen.getByRole("checkbox", { name: /H800D-Rev2/ }).getAttribute("aria-checked"), "false");
    await user.click(screen.getByRole("button", { name: "Save", exact: true }));
    assert.deepEqual(editedWatched, []);
    assert.equal(editedCustom?.[0].name, "H800D-Rev2");
    second.unmount();

    // 3. Reopen and explicitly Delete the unwatched custom chip -> enables Save and clears customChips.
    let afterDeleteCustom: DetectedTemplateChip[] | undefined;
    render(wrap(
      <TemplateChipPicker
        catalog={catalog}
        existing={[]}
        customChips={editedCustom}
        detectedKeys={new Set()}
        vendorProfiles={profiles}
        onClose={() => {}}
        onApply={(_watched, _mig, custom) => { afterDeleteCustom = custom; }}
      />,
    ));
    await user.click(screen.getByRole("button", { name: "Delete H800D-Rev2" }));
    assert.equal(screen.queryByRole("checkbox", { name: /H800D-Rev2/ }), null);
    await user.click(screen.getByRole("button", { name: "Save", exact: true }));
    assert.deepEqual(afterDeleteCustom, []);
  } finally {
    api.resolveInferenceTemplateChip = originalResolve;
  }
});

test("clearing or removing a custom chip from the watched pane only unwatches it, and editing into a watched key preserves watched state", async () => {
  const originalResolve = api.resolveInferenceTemplateChip;
  const customA: DetectedTemplateChip = {
    key: "v1~nvidia~aDgwMGQ~9~",
    vendor: "nvidia",
    name: "H800D",
    display_name: "H800D",
    cc: "9",
    architecture: "Hopper",
    source: "custom",
  };
  const customB: DetectedTemplateChip = {
    key: "v1~nvidia~aDgwMGU~9~",
    vendor: "nvidia",
    name: "H800E",
    display_name: "H800E",
    cc: "9",
    architecture: "Hopper",
    source: "custom",
  };
  api.resolveInferenceTemplateChip = (async (params) => {
    if (!params?.name) return { status: "profiles", vendor_profiles: profiles };
    return {
      status: "custom_valid",
      chip: { ...customA, name: params.name, display_name: params.name },
      match_preview: { models: 10, deployable: 20 },
    };
  }) as typeof api.resolveInferenceTemplateChip;

  try {
    // 1. Clicking Clear in the watched pane un-watches both custom chips while preserving both in customChips.
    let savedWatched: DetectedTemplateChip[] = [];
    let savedCustom: DetectedTemplateChip[] | undefined;
    const first = render(wrap(
      <TemplateChipPicker
        catalog={catalog}
        existing={[customA, customB]}
        customChips={[customA, customB]}
        detectedKeys={new Set()}
        vendorProfiles={profiles}
        onClose={() => {}}
        onApply={(watched, _mig, custom) => { savedWatched = watched; savedCustom = custom; }}
      />,
    ));
    const user = userEvent.setup({ pointerEventsCheck: 0 });
    await user.click(screen.getByRole("button", { name: "Clear", exact: true }));
    await user.click(screen.getByRole("button", { name: "Save", exact: true }));
    assert.deepEqual(savedWatched, []);
    assert.deepEqual(savedCustom?.map((c) => c.key), [customA.key, customB.key]);
    first.unmount();

    // 2. Editing unwatched customB so its canonical key collides with already-watched customA keeps customA watched.
    let mergedWatched: DetectedTemplateChip[] = [];
    let mergedCustom: DetectedTemplateChip[] | undefined;
    render(wrap(
      <TemplateChipPicker
        catalog={catalog}
        existing={[customA]}
        customChips={[customA, customB]}
        detectedKeys={new Set()}
        vendorProfiles={profiles}
        onClose={() => {}}
        onApply={(watched, _mig, custom) => { mergedWatched = watched; mergedCustom = custom; }}
      />,
    ));
    await user.click(screen.getByRole("button", { name: "Edit H800E" }));
    const nameInput = screen.getByRole("textbox", { name: "Chip model name" });
    await user.clear(nameInput);
    await user.type(nameInput, "H800D");
    await waitFor(() => assert.equal(screen.getByRole("button", { name: "Update chip" }).hasAttribute("disabled"), false));
    await user.click(screen.getByRole("button", { name: "Update chip" }));
    assert.equal(screen.getByRole("checkbox", { name: /H800D/ }).getAttribute("aria-checked"), "true");
    await user.click(screen.getByRole("button", { name: "Save", exact: true }));
    assert.deepEqual(mergedWatched.map((c) => c.key), [customA.key]);
    assert.deepEqual(mergedCustom?.map((c) => c.key), [customA.key]);
  } finally {
    api.resolveInferenceTemplateChip = originalResolve;
  }
});
