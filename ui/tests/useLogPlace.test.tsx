// A log keeps its reader's place when its lines are laid out again. JSDOM has
// no layout, so the log here is laid out by the test: rows of 10px, a line
// folded at the log's width, scrolling held to the content.
import assert from "node:assert/strict";
import { afterEach, beforeEach, test } from "node:test";
import { JSDOM } from "jsdom";
import React, { useLayoutEffect, useRef } from "react";

const dom = new JSDOM("<!doctype html><html><body></body></html>", { url: "http://localhost/" });
for (const name of ["window", "document", "navigator", "HTMLElement", "Element", "Node", "MutationObserver"] as const) {
  Object.defineProperty(globalThis, name, { value: dom.window[name], configurable: true });
}

const DRAWER = { columns: 10, rows: 6 };
const LOG_TOP = 100;
let view = DRAWER;
let scrolled = 0;
let notifyResize = () => {};
Object.defineProperty(globalThis, "ResizeObserver", { configurable: true, value: class {
  constructor(notify: () => void) { notifyResize = notify; }
  observe() {}
  disconnect() {}
} });

const heightOf = (line: Element) => 10 * (line.parentElement!.hasAttribute("data-wrap") ? Math.ceil(line.textContent!.length / view.columns) : 1);
const total = (lines: Element[]) => lines.reduce((sum, line) => sum + heightOf(line), 0);
const furthest = (log: Element) => Math.max(0, total([...log.children]) - view.rows * 10);
function layout(name: string, get: (element: HTMLElement) => unknown, set?: (element: HTMLElement, value: number) => void) {
  Object.defineProperty(dom.window.HTMLElement.prototype, name, {
    configurable: true,
    get() { return get(this); },
    set(value: number) { set?.(this, value); },
  });
}
layout("clientWidth", () => view.columns * 10);
layout("clientHeight", () => view.rows * 10);
layout("scrollHeight", (log) => Math.max(total([...log.children]), view.rows * 10));
layout("scrollTop", (log) => Math.min(scrolled, furthest(log)), (log, value) => { scrolled = Math.max(0, Math.min(value, furthest(log))); });
layout("getBoundingClientRect", (element) => () => {
  if (element.tagName === "PRE") return { top: LOG_TOP };
  const log = element.parentElement;
  if (!log) return { top: 0, bottom: 0, height: 0 };
  const lines = [...log.children];
  const top = LOG_TOP + total(lines.slice(0, lines.indexOf(element))) - log.scrollTop;
  return { top, bottom: top + heightOf(element), height: heightOf(element) };
});

const { cleanup, fireEvent, render } = await import("@testing-library/react");
const { useLogPlace } = await import("../src/pages/useLogPlace.ts");

function Log({ lines, wrap = true }: { lines: string[]; wrap?: boolean }) {
  const log = useRef<HTMLPreElement>(null);
  const record = useLogPlace(log, wrap);
  useLayoutEffect(record, [lines, record]);
  return <pre ref={log} data-wrap={wrap || undefined}>{lines.map((line) => <span key={line}>{line}</span>)}</pre>;
}

// Every third line takes four rows in the drawer, the others one.
const someLines = (count: number, name = "") => Array.from({ length: count }, (_, i) => `${name}${i}`.padEnd(i % 3 ? 8 : 35, "."));
const log = () => document.querySelector("pre")!;

// A browser tells of a new size once it has laid the log out, and in the next
// frame of the scrolling that came of it.
let painted = { scrollTop: 0, view: DRAWER };
function paint() {
  if (view !== painted.view) notifyResize();
  if (log().scrollTop !== painted.scrollTop) fireEvent.scroll(log());
  painted = { scrollTop: log().scrollTop, view };
}
function resize(to: { columns: number; rows: number }) {
  view = to;
  paint();
}
// read puts a line at the top, cut by the given part of it.
function read(index: number, cut = 0) {
  const lines = [...log().children];
  log().scrollTop = total(lines.slice(0, index)) + cut * heightOf(lines[index]);
  paint();
}
function reading() {
  const lines = [...log().children];
  const index = lines.findIndex((line) => line.getBoundingClientRect().bottom > LOG_TOP);
  const at = lines[index].getBoundingClientRect();
  return { index, cut: (LOG_TOP - at.top) / at.height };
}
const atEnd = () => log().scrollTop === furthest(log());

beforeEach(() => {
  view = DRAWER;
  scrolled = 0;
  painted = { scrollTop: 0, view };
});
afterEach(cleanup);

test("the end of the log stays in view", () => {
  const lines = someLines(30);
  const { rerender } = render(<Log lines={lines} />);
  log().scrollTop = Infinity;
  paint();
  resize({ columns: 40, rows: 12 });
  assert.ok(atEnd(), "in full screen");
  resize(DRAWER);
  assert.ok(atEnd(), "back in the drawer");
  rerender(<Log lines={lines} wrap={false} />);
  assert.ok(atEnd(), "without wrapping");
});

test("the line being read stays at the top, cut where it was", () => {
  const lines = someLines(30);
  const { rerender } = render(<Log lines={lines} />);
  read(9, 0.5);
  const place = { index: 9, cut: 0.5 };
  resize({ columns: 20, rows: 8 });
  assert.deepEqual(reading(), place, "in full screen");
  resize(DRAWER);
  assert.deepEqual(reading(), place, "back in the drawer");
  rerender(<Log lines={lines} wrap={false} />);
  paint();
  assert.deepEqual(reading(), place, "without wrapping");
  rerender(<Log lines={lines} />);
  paint();
  assert.deepEqual(reading(), place, "wrapped again");
});

test("a log that fits full screen comes back to the line it was at", () => {
  render(<Log lines={someLines(30)} />);
  read(9, 0.5);
  resize({ columns: 40, rows: 40 });
  assert.equal(log().scrollTop, 0, "all of it is on screen");
  resize(DRAWER);
  assert.deepEqual(reading(), { index: 9, cut: 0.5 });
});

test("a scroll in full screen decides where leaving it goes", () => {
  render(<Log lines={someLines(30)} />);
  const fullScreen = { columns: 40, rows: 8 };
  read(9);
  resize(fullScreen);
  read(15);
  resize(DRAWER);
  assert.deepEqual(reading(), { index: 15, cut: 0 });
  resize(fullScreen);
  read(3);
  read(15);
  resize(DRAWER);
  assert.deepEqual(reading(), { index: 15, cut: 0 }, "also when it ends where it began");
});

test("new lines do not move a reader who does not follow them", () => {
  const { rerender } = render(<Log lines={someLines(30)} />);
  read(9);
  view = { columns: 40, rows: 8 };
  rerender(<Log lines={someLines(40)} />);
  paint();
  assert.deepEqual(reading(), { index: 9, cut: 0 }, "a line that comes before the new size is told of");
  resize(DRAWER);
  log().scrollTop = Infinity;
  paint();
  const last = reading();
  rerender(<Log lines={someLines(50)} />);
  resize({ columns: 10, rows: 8 });
  assert.deepEqual(reading(), last, "the end they were at is no longer the end");
});

test("lines replaced by their stored copies keep the place", () => {
  const { rerender } = render(<Log lines={someLines(30)} />);
  read(9);
  resize({ columns: 20, rows: 8 });
  rerender(<Log lines={someLines(30, "x")} />);
  resize(DRAWER);
  assert.deepEqual(reading(), { index: 9, cut: 0 });
});
