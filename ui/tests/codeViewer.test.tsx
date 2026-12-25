import assert from "node:assert/strict";
import { after, afterEach, test } from "node:test";
import { createRequire } from "node:module";
import { JSDOM } from "jsdom";
import React from "react";

// Render the actual CodeMirror viewer, which browsers use. The page suites
// run without text layout and exercise the plain block instead.
const dom = new JSDOM("<!doctype html><html><body></body></html>", { url: "http://localhost/", pretendToBeVisual: true });
for (const name of ["window", "document", "navigator", "Window", "HTMLElement", "Element", "Node", "Text", "Range", "MutationObserver", "ShadowRoot"] as const) {
  Object.defineProperty(globalThis, name, { value: dom.window[name], configurable: true });
}
Object.defineProperty(globalThis, "getComputedStyle", { value: dom.window.getComputedStyle.bind(dom.window), configurable: true });
Object.defineProperty(globalThis, "requestAnimationFrame", { value: dom.window.requestAnimationFrame.bind(dom.window), configurable: true });
Object.defineProperty(globalThis, "cancelAnimationFrame", { value: dom.window.cancelAnimationFrame.bind(dom.window), configurable: true });
Object.defineProperties(dom.window.Range.prototype, {
  getClientRects: { configurable: true, value: () => [] },
  getBoundingClientRect: { configurable: true, value: () => new dom.window.DOMRect() },
});
const { cleanup, render, screen } = await import("@testing-library/react");
const { default: CodeViewerEditor } = createRequire(import.meta.url)("../src/pages/inferenceTemplates/codeViewerEditor.tsx") as typeof import("../src/pages/inferenceTemplates/codeViewerEditor.tsx");
afterEach(cleanup);
after(() => dom.window.close());

test("the code viewer is a named, read-only text box a keyboard can reach", () => {
  render(<CodeViewerEditor text={"models:\n  - id: a"} label="model.yaml" yaml lineNumbers wrap={false} />);
  const code = screen.getByRole("textbox", { name: "model.yaml" });
  assert.equal(code.getAttribute("contenteditable"), "false");
  assert.equal(code.getAttribute("aria-readonly"), "true");
  assert.equal(code.tabIndex, 0);
  code.focus();
  assert.equal(document.activeElement, code);
  assert.match(code.textContent ?? "", /models:.*- id: a/);
});

test("the code viewer switches wrapping without replacing the code", () => {
  const view = (wrap: boolean) => <CodeViewerEditor text="echo hello" label="pre_start.sh" yaml={false} lineNumbers={false} wrap={wrap} />;
  const { rerender } = render(view(false));
  const code = screen.getByRole("textbox", { name: "pre_start.sh" });
  assert.equal(code.classList.contains("cm-lineWrapping"), false);
  rerender(view(true));
  assert.equal(screen.getByRole("textbox", { name: "pre_start.sh" }), code);
  assert.equal(code.classList.contains("cm-lineWrapping"), true);
  assert.equal(code.textContent, "echo hello");
});
