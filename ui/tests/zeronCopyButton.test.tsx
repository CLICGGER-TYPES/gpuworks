import { createI18n } from "./helpers/dom.ts";
import assert from "node:assert/strict";
import { afterEach, test } from "node:test";
import React from "react";
import { I18nextProvider } from "react-i18next";
const { act, render, screen, fireEvent, waitFor, cleanup } = await import("@testing-library/react");
const { default: CopyButton } = await import("../src/components/CopyButton.tsx");
const { drawing, copyIcon, checkIcon } = await import("./helpers/copyIcon.tsx");
const { i18n } = await createI18n([]);
const value = "batch_identifier_with_a_long_untruncated_suffix";

afterEach(() => {
  cleanup();
  Reflect.deleteProperty(navigator, "clipboard");
  Reflect.deleteProperty(document, "execCommand");
});

function renderCopyButton(writeText: (text: string) => Promise<void>, children?: React.ReactNode) {
  Object.defineProperty(navigator, "clipboard", { configurable: true, value: { writeText } });
  render(<I18nextProvider i18n={i18n}><CopyButton text={value} label="Copy identifier">{children}</CopyButton></I18nextProvider>);
  return screen.getByRole("button", { name: "Copy identifier" });
}

test("copy preserves the full value and shows the check icon for two seconds", async (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  let copied = "";
  const button = renderCopyButton(async text => { copied = text; });
  assert.equal(drawing(button), copyIcon);
  await act(async () => { fireEvent.click(button); });
  assert.equal(copied, value);
  assert.equal(drawing(button), checkIcon);
  act(() => t.mock.timers.tick(1999));
  assert.equal(drawing(button), checkIcon);
  act(() => t.mock.timers.tick(1));
  assert.equal(drawing(button), copyIcon);
});

test("copy keeps the copy icon and offers selectable text when the browser refuses", async () => {
  Object.defineProperty(document, "execCommand", { configurable: true, value: () => false });
  const button = renderCopyButton(async () => { throw new Error("denied"); });
  fireEvent.click(button);
  const input = await screen.findByRole("textbox", { name: "Copy manually" }) as HTMLTextAreaElement;
  assert.equal(drawing(button), copyIcon);
  assert.equal(input.value, value);
  fireEvent.focus(input);
  assert.equal(input.selectionEnd - input.selectionStart, value.length);
  fireEvent.click(screen.getByRole("button", { name: "Done" }));
  await waitFor(() => assert.ok(!screen.queryByRole("dialog")));
});

for (const label of ["Copy", 0]) {
  test(`copy keeps the label "${label}" beside the leading icon`, async () => {
    const button = renderCopyButton(async () => {}, label);
    assert.ok(button.querySelector('[data-slot="button-leading-icon"]'));
    fireEvent.click(button);
    await waitFor(() => assert.equal(drawing(button), checkIcon));
    assert.equal(button.textContent, String(label));
    assert.ok(button.querySelector('[data-slot="button-leading-icon"]'));
  });
}
