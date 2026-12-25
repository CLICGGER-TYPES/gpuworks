import assert from "node:assert/strict";
import { afterEach, test } from "node:test";
import React from "react";
import "./helpers/dom.ts";

const { cleanup, render, screen } = await import("@testing-library/react");
const { SettingsActions, SettingsActionsSlot } = await import("../src/extensions/settingsActions.tsx");

afterEach(() => cleanup());

test("a settings category's actions go to the title row the page provides", () => {
  const slot = document.createElement("div");
  slot.dataset.testid = "title-row";
  document.body.append(slot);
  render(<SettingsActionsSlot.Provider value={slot}><main><SettingsActions><button type="button">Import</button></SettingsActions></main></SettingsActionsSlot.Provider>);
  assert.equal(screen.getByRole("button", { name: "Import" }).parentElement === slot, true);
  assert.equal(screen.getByRole("main").textContent, "", "nothing stays where it was rendered");
  slot.remove();
});

test("outside the settings page the actions show where they are rendered", () => {
  render(<main><SettingsActions><button type="button">Import</button></SettingsActions></main>);
  assert.ok(screen.getByRole("main").contains(screen.getByRole("button", { name: "Import" })));
});
