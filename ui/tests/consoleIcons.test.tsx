import assert from "node:assert/strict";
import { afterEach, test } from "node:test";
import React from "react";
import "./helpers/dom.ts";

const { cleanup, render } = await import("@testing-library/react");
const { ConsoleIcon } = await import("../src/ui-kit/consoleIcons.ts");

afterEach(() => cleanup());

const drawing = (svg: SVGSVGElement) => [...svg.querySelectorAll("path, circle, rect, line, polyline, polygon")]
  .map((shape) => shape.outerHTML).join("");

test("every console icon draws an svg at the size its slot gives", () => {
  for (const [name, Icon] of Object.entries(ConsoleIcon)) {
    const { container, unmount } = render(<Icon size={16} />);
    const svg = container.querySelector("svg");
    assert.ok(svg, `${name} renders an svg`);
    assert.equal(svg.getAttribute("width"), "16", `${name} takes the slot's size`);
    assert.equal(svg.getAttribute("height"), "16", `${name} takes the slot's size`);
    assert.ok(drawing(svg).length > 0, `${name} draws something`);
    unmount();
  }
});

test("the assistant's attach-image and history icons and the playground's decision icon are part of the set", () => {
  for (const name of ["imageAdd", "history", "decision"] as const) {
    const Icon = ConsoleIcon[name];
    const { container, unmount } = render(<Icon size={16} />);
    assert.ok(drawing(container.querySelector("svg")!).length > 0, `${name} draws something`);
    unmount();
  }
});

test("console icons are distinct: no two names draw the same picture", () => {
  const seen = new Map<string, string>();
  for (const [name, Icon] of Object.entries(ConsoleIcon)) {
    const { container, unmount } = render(<Icon />);
    const picture = drawing(container.querySelector("svg")!);
    assert.equal(seen.get(picture), undefined, `${name} draws the same icon as ${seen.get(picture)}`);
    seen.set(picture, name);
    unmount();
  }
});

test("the icons the external platforms page names exist: edit for an account's pencil, external for a vendor's site, chevrons for folding a group", () => {
  for (const name of ["edit", "external", "chevronDown", "chevronRight", "kubernetes"] as const) {
    const { container, unmount } = render(React.createElement(ConsoleIcon[name], { size: 14 }));
    assert.equal(container.querySelector("svg")?.getAttribute("width"), "14", name);
    unmount();
  }
});

for (const name of ["filter", "copy", "check"] as const) {
  test(`the ${name} icon passes the stroke width and decorative attributes through`, () => {
    const Icon = ConsoleIcon[name];
    const { container } = render(<Icon strokeWidth={1.5} aria-hidden className="text-fg-subtle" />);
    const svg = container.querySelector("svg")!;
    assert.equal(svg.getAttribute("aria-hidden"), "true");
    assert.match(svg.getAttribute("class") ?? "", /text-fg-subtle/);
    const strokes = [...svg.querySelectorAll("[stroke-width]")];
    assert.ok(strokes.length > 0);
    assert.ok(strokes.every(shape => shape.getAttribute("stroke-width") === "1.5"), "the stroke width reaches every stroke");
  });
}
