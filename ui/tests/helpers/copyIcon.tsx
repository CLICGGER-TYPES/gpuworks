import assert from "node:assert/strict";
import React from "react";
import { render } from "@testing-library/react";
import { ConsoleIcon } from "../../src/ui-kit/consoleIcons.ts";

// Compare the drawing independently of the button slot's size and styling.
export function drawing(element: Element) {
  const svg = element.querySelector("svg");
  assert.ok(svg);
  return svg.innerHTML;
}

function reference(Icon: typeof ConsoleIcon.copy) {
  const view = render(<Icon />, { container: document.createElement("div") });
  const result = drawing(view.container);
  view.unmount();
  return result;
}

export const copyIcon = reference(ConsoleIcon.copy);
export const checkIcon = reference(ConsoleIcon.check);
