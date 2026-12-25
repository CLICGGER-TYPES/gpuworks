import assert from "node:assert/strict";
import { afterEach, test, beforeEach } from "node:test";
import { loadImageActions } from "./helpers/imageActions.ts";
import React from "react";
import { I18nextProvider } from "react-i18next";
import { createI18n } from "./helpers/dom.ts";
import { chooseOption, openSelect } from "./helpers/zeronSelect.ts";

const { i18n } = await createI18n(["images"]);
const { cleanup, render, screen } = await import("@testing-library/react");
const { useForm } = await import("react-hook-form");
const { default: ImageImportDrawer, imageImportDefaults } = await import("../src/pages/images/ImageImportDrawer.tsx");
beforeEach(loadImageActions);
afterEach(cleanup);

function Harness() {
  const form = useForm({ defaultValues: imageImportDefaults });
  return React.createElement(ImageImportDrawer, {
    open: true,
    onClose: () => {},
    form,
    importing: false,
    importCustom: () => {},
    hasExplicitTag: () => true,
    sourceTab: "custom",
    versions: [],
    onArchiveURLMatched: () => {},
  });
}

// A custom image row records what the image is and where to get it. The form
// used to offer an "adapted model" declaration that the import request never
// sent, so whatever the user picked there was silently dropped.
test("the custom image form offers no adapted model fields", () => {
  render(React.createElement(I18nextProvider, { i18n }, React.createElement(Harness)));

  assert.ok(screen.getByText("Add Custom Image"));
  // The neighbouring fields are still offered.
  assert.ok(screen.getByText("Acquisition addresses"));
  assert.ok(screen.getByRole("combobox", { name: "Acquisition addresses" }), "registry sources field");
  assert.ok(screen.getByRole("textbox", { name: "Series Name (optional)" }), "series name field");
  assert.ok(screen.getByRole("combobox", { name: "Framework", exact: true }), "framework field");

  // The adapted model declaration is gone: no fields, no notice, no labels.
  // Compare presence as booleans: a failing assertion on a DOM node would try
  // to print the whole jsdom graph.
  // Purpose is the server's default and series defaults are not edited here.
  for (const id of ["adapted_model_id", "adapted_model_label", "purpose", "common_args_rows", "common_env_rows"]) {
    assert.equal(document.querySelector(`[name="${id}"], [data-form-field="${id}"]`) !== null, false, `unexpected field ${id}`);
  }
  for (const text of [/adapted model/i, /platform model/i, /import\.(adapted|platformModel)/]) {
    assert.equal(screen.queryByText(text) !== null, false, `unexpected text ${text}`);
  }
});

test("the image reference uses a human-readable label instead of its wire key", () => {
  render(React.createElement(I18nextProvider, { i18n }, React.createElement(Harness)));
  assert.ok(screen.getByRole("textbox", { name: "Image Reference", exact: true }));
  assert.equal(screen.queryByText("image_ref") === null, true);
  assert.equal(screen.queryByText(/registry_sources/) === null, true, "help text must use the acquisition-address label");
  assert.ok(screen.getByPlaceholderText("Leave blank to group automatically by the image repository"));
});

test("the custom image form can select Kunlun XRE without losing existing frameworks", async () => {
  render(React.createElement(I18nextProvider, { i18n }, React.createElement(Harness)));

  const field = screen.getByRole("combobox", { name: "Framework", exact: true });
  assert.deepEqual(await openSelect(field), ["CUDA", "CANN", "ROCm", "HGGC", "DTK", "Metal", "XRE"]);
  const user = (await import("@testing-library/user-event")).default.setup();
  await user.keyboard("{Escape}");
  await chooseOption(field, "XRE");
  assert.equal(field.textContent, "XRE");
});
