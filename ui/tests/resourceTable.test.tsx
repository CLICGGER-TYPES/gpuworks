import assert from "node:assert/strict";
import fs from "node:fs";
import { after, afterEach, beforeEach, test } from "node:test";
import { trackMessageChannels } from "./helpers/trackedMessageChannels.ts";
import { JSDOM } from "jsdom";
import React from "react";
import { createInstance } from "i18next";
import { I18nextProvider, initReactI18next } from "react-i18next";

const closeChannels = trackMessageChannels();
const dom = new JSDOM("<!doctype html><html><body></body></html>", { url: "http://localhost/" });
for (const name of ["window", "document", "navigator", "HTMLElement", "HTMLInputElement", "SVGElement", "Element", "Node", "MutationObserver", "ShadowRoot", "KeyboardEvent", "Document", "HTMLBodyElement"] as const) {
  Object.defineProperty(globalThis, name, { value: dom.window[name], configurable: true });
}
Object.defineProperty(globalThis, "localStorage", { value: dom.window.localStorage, configurable: true });
Object.defineProperty(globalThis, "getComputedStyle", { value: (element: Element) => dom.window.getComputedStyle(element), configurable: true });
Object.defineProperty(dom.window, "matchMedia", { configurable: true, value: () => ({ matches: false, addListener() {}, removeListener() {}, addEventListener() {}, removeEventListener() {}, dispatchEvent: () => false }) });
class ResizeObserverStub { observe() {} unobserve() {} disconnect() {} }
Object.defineProperty(globalThis, "ResizeObserver", { value: ResizeObserverStub, configurable: true });

const commonLocale = JSON.parse(fs.readFileSync(new URL("../src/i18n/locales/en/common.json", import.meta.url), "utf8"));
const i18n = createInstance();
await i18n.use(initReactI18next).init({
  lng: "en",
  fallbackLng: "en",
  resources: { en: { common: commonLocale } },
  defaultNS: "common",
  interpolation: { escapeValue: false },
});

const { cleanup, fireEvent, render, screen, waitFor, within } = await import("@testing-library/react");
const userEvent = (await import("@testing-library/user-event")).default;
const { default: ResourceTable, compareSortValues } = await import("../src/components/resourceTable/ResourceTable.tsx");
const { parseColumnPrefs, arrangeColumns, defaultColumnPrefs, storageKey } = await import("../src/components/resourceTable/columnPrefs.ts");
import { sortColumn } from "./helpers/sortColumn";
import type { ResourceColumn } from "../src/components/resourceTable/ResourceTable";

beforeEach(() => localStorage.clear());
afterEach(() => cleanup());
after(() => { closeChannels(); dom.window.close(); });

type Row = { id: number; name: string; gpus: number; state: string };
const rows: Row[] = Array.from({ length: 45 }, (_, i) => ({ id: i + 1, name: `node-${String(i + 1).padStart(2, "0")}`, gpus: (i * 7) % 9, state: i % 3 === 0 ? "offline" : "online" }));

function columns(): ResourceColumn<Row>[] {
  return [
    { key: "name", role: "name", title: "Name", width: 200, sortValue: (row) => row.name, render: (_, row) => row.name },
    { key: "gpus", title: "GPUs", width: 100, sortValue: (row) => row.gpus, render: (_, row) => row.gpus },
    { key: "state", title: "State", width: 120, filters: [{ value: "online", text: "Online" }, { value: "offline", text: "Offline" }], onFilter: (value, row) => row.state === value, render: (_, row) => row.state },
    { key: "zone", title: "Zone", width: 120, defaultHidden: true, render: () => "z1" },
    { key: "actions", role: "actions", width: 90, render: (_, row) => <button type="button">Open {row.name}</button> },
  ];
}

function tableElement(props: Partial<React.ComponentProps<typeof ResourceTable<Row>>> = {}) {
  return (
    <I18nextProvider i18n={i18n}>
      <ResourceTable<Row> tableId="test" rowKey="id" columns={columns()} data={rows} {...props} />
    </I18nextProvider>
  );
}

function renderTable(props: Partial<React.ComponentProps<typeof ResourceTable<Row>>> = {}) {
  return render(tableElement(props));
}

const headerTexts = () => screen.getAllByRole("columnheader", { hidden: true }).map((cell) => cell.getAttribute("aria-label") ?? cell.textContent);
const firstCells = () => screen.getAllByRole("row").slice(1).map((row) => within(row).getAllByRole("cell")[0].textContent);

test("the name column leads frozen left and the actions column trails frozen right under its own header", () => {
  renderTable({ data: rows.slice(0, 1) });
  assert.ok(screen.getByText("1 item"));
  const headers = screen.getAllByRole("columnheader");
  assert.deepEqual(headerTexts(), ["Name", "GPUs", "State", "Actions"]);
  assert.ok(headers[0].matches(".resource-table-name"));
  assert.ok(screen.getByRole("cell", { name: rows[0].name }).matches(".resource-table-name"));
  assert.ok(headers[0].style.position === "sticky" && headers[0].style.left === "0px");
  assert.ok(headers.at(-1)!.style.position === "sticky" && headers.at(-1)!.style.right === "0px");
  const table = screen.getByRole("table") as HTMLTableElement;
  assert.equal(table.style.tableLayout, "fixed");
  assert.equal(table.style.width, "510px", "the scroll width is the sum of the shown columns");
});

test("a key column with lines wraps its text onto that many lines; other columns stay on one line with an ellipsis", () => {
  const long = "gpuworks/gpuworks-runner:cuda12.8-systemone1.0-r1-with-a-long-tail";
  render(
    <I18nextProvider i18n={i18n}>
      <ResourceTable<Row> tableId="wrap" rowKey="id" data={[{ id: 1, name: long, gpus: 1, state: "online" }]} columns={[
        { key: "name", role: "name", title: "Name", width: 200, lines: 3, render: (_, row) => row.name },
        { key: "state", title: "State", width: 120, render: (_, row) => row.state },
      ]} />
    </I18nextProvider>,
  );
  const name = screen.getByRole("cell", { name: long });
  assert.ok(name.matches(".resource-table-wrap") && !name.matches(".whitespace-nowrap, .text-ellipsis"), "the key column may wrap");
  const box = name.querySelector(".resource-table-lines") as HTMLElement;
  assert.equal(box.textContent, long, "the whole text is there to read");
  assert.equal(box.style.webkitLineClamp, "3");
  const state = screen.getByRole("cell", { name: "online" });
  assert.ok(state.matches(".whitespace-nowrap.text-ellipsis") && !state.querySelector(".resource-table-lines"));
});

// A number column sits under its header like any other: the header's title,
// sort and filter marks are a flex row that text-align cannot move, so a
// right-aligned column would leave its values off from its header. No column
// sets its own text alignment.
test("every column is left-aligned like its header, numbers included", () => {
  // ResourceColumn no longer accepts align at compile time.
  // @ts-expect-error align was removed from ResourceColumnBase
  const _rejected: ResourceColumn<Row> = { key: "gpus", title: "GPUs", align: "right" };
  void _rejected;
  // A caller that still passes a right-aligned number column at runtime gets it left-aligned.
  const asked = columns().map((column) => (column.key === "gpus" ? { ...column, align: "right" } as unknown as ResourceColumn<Row> : column));
  renderTable({ data: rows.slice(0, 3), columns: asked });
  const visibleCount = asked.filter((column) => !column.defaultHidden).length;
  const headers = screen.getAllByRole("columnheader");
  const cells = screen.getAllByRole("cell");
  assert.equal(headers.length, visibleCount);
  assert.equal(cells.length, 3 * visibleCount);
  for (const cell of [...headers, ...cells]) {
    assert.equal((cell as HTMLElement).style.textAlign, "", `${cell.textContent} sets no inline alignment`);
    assert.equal(cell.classList.contains("text-right") || cell.classList.contains("text-center"), false, `${cell.textContent} sets no right/center utility`);
  }
  const gpus = screen.getAllByRole("row").slice(1).map((row) => within(row).getAllByRole("cell")[1]);
  assert.deepEqual(gpus.map((cell) => cell.textContent), rows.slice(0, 3).map((row) => String(row.gpus)));
});

test("the page size can be changed and is remembered", async () => {
  renderTable();
  assert.equal(firstCells().length, 20);
  await userEvent.setup().click(screen.getByRole("combobox", { name: "Rows per page" }));
  await userEvent.setup().click(await screen.findByRole("option", { name: "50", exact: true }));
  await waitFor(() => assert.equal(firstCells().length, 45));
  assert.equal(JSON.parse(localStorage.getItem(storageKey("test"))!).pageSize, 50);
  cleanup();
  renderTable();
  assert.equal(firstCells().length, 45, "the size survives a reload");
});

test("a client list sorts by the column's value and filters from the header", async () => {
  renderTable({ data: rows.slice(0, 6) });
  await sortColumn("GPUs", "Ascending");
  const gpus = () => screen.getAllByRole("row").slice(1).map((row) => Number(within(row).getAllByRole("cell")[1].textContent));
  assert.deepEqual(gpus(), [...gpus()].sort((a, b) => a - b));
  await sortColumn("GPUs", "Descending");
  assert.deepEqual(gpus(), [...gpus()].sort((a, b) => b - a));

  await userEvent.setup().click(screen.getByRole("button", { name: "Filter by State" }));
  await userEvent.setup().click(await screen.findByRole("checkbox", { name: /Offline/ }));
  await waitFor(() => assert.deepEqual(firstCells().sort(), ["node-01", "node-04"]));
});

test("filters in effect are listed by column above the table and clear one by one", async () => {
  renderTable({ data: rows.slice(0, 6) });
  assert.equal(screen.queryByRole("group", { name: "Filtered" }), null, "no row while nothing is filtered");
  await userEvent.setup().click(screen.getByRole("button", { name: "Filter by State" }));
  await userEvent.setup().click(await screen.findByRole("checkbox", { name: /Offline/ }));
  const active = await screen.findByRole("group", { name: "Filtered" });
  const chip = within(active).getByRole("button", { name: /^Clear filter: State Offline/ });
  assert.equal(chip.textContent, "State: Offline");
  await userEvent.setup().click(chip);
  await waitFor(() => assert.equal(screen.queryByRole("group", { name: "Filtered" }) === null, true));
  assert.equal(firstCells().length, 6, "every row is back");
});

test("a column's default filter starts the list filtered, shows as a chip and clears like any other", async () => {
  const filtered = columns().map((column) => column.key === "state" ? { ...column, defaultFilteredValue: ["offline"] } : column);
  renderTable({ data: rows.slice(0, 6), columns: filtered });
  assert.deepEqual(firstCells(), ["node-01", "node-04"]);
  const chip = within(screen.getByRole("group", { name: "Filtered" })).getByRole("button", { name: /^Clear filter: State Offline/ });
  await userEvent.setup().click(chip);
  await waitFor(() => assert.equal(firstCells().length, 6, "the default is a start, not a lock"));
});

test("columns can be hidden, shown and restored from the settings drawer", async () => {
  const user = userEvent.setup();
  renderTable();
  await user.click(screen.getByRole("button", { name: "Customize columns" }));
  const drawer = await screen.findByRole("dialog");
  await user.click(within(drawer).getByRole("button", { name: "Hide GPUs" }));
  await waitFor(() => assert.deepEqual(headerTexts(), ["Name", "State", "Actions"]));
  await user.click(within(drawer).getByRole("checkbox", { name: "Zone" }));
  await waitFor(() => assert.deepEqual(headerTexts(), ["Name", "State", "Zone", "Actions"]));
  assert.equal(within(drawer).getByRole("checkbox", { name: "Name" }).getAttribute("aria-disabled"), "true", "the name column never hides");
  const saved = JSON.parse(localStorage.getItem(storageKey("test"))!);
  assert.deepEqual(saved.hidden, ["gpus"]);

  await user.click(within(drawer).getByRole("button", { name: "Restore defaults" }));
  await waitFor(() => assert.deepEqual(headerTexts(), ["Name", "GPUs", "State", "Actions"]));
});

test("a header resize handle changes and remembers the column width; the keyboard can do it too", async () => {
  renderTable();
  const handle = screen.getByRole("separator", { name: "Resize GPUs" });
  handle.focus();
  fireEvent.keyDown(handle, { key: "ArrowRight" });
  await waitFor(() => assert.equal(JSON.parse(localStorage.getItem(storageKey("test"))!).widths.gpus, 116));
  for (let i = 0; i < 4; i++) fireEvent.keyDown(screen.getByRole("separator", { name: "Resize GPUs" }), { key: "ArrowLeft" });
  await waitFor(() => assert.equal(JSON.parse(localStorage.getItem(storageKey("test"))!).widths.gpus, 64), "a column never narrows past its minimum");
  assert.equal(screen.queryByRole("separator", { name: /Actions/ }), null, "the actions column keeps its width");
});

test("a server-sorted list hands the sort to its owner instead of sorting the page", async () => {
  const sorts: unknown[] = [];
  const cols = columns().map((column) => (column.key === "name" ? { ...column, sortValue: undefined, serverSort: true } : column));
  renderTable({ columns: cols, data: rows.slice(0, 3).reverse(), sort: null, onSortChange: (sort) => sorts.push(sort), pagination: { current: 1, pageSize: 20, total: 3 } });
  await sortColumn("Name", "Ascending");
  assert.deepEqual(sorts, [{ key: "name", order: "asc" }]);
  assert.deepEqual(firstCells(), ["node-03", "node-02", "node-01"], "the rows stay as the server sent them");
});

test("loading shows no false empty state; an error offers a keyboard-operable retry", async () => {
  renderTable({ data: [], loading: true, emptyDescription: "Nothing here" });
  assert.ok(screen.getByRole("status"));
  assert.equal(screen.queryByText("Nothing here"), null);
  cleanup();
  renderTable({ data: [], emptyDescription: "Nothing here" });
  assert.ok(screen.getByText("Nothing here"));
  cleanup();
  let retries = 0;
  renderTable({ error: new Error("network down"), onRefresh: () => retries++ });
  assert.ok(screen.getByRole("alert").textContent?.includes("network down"));
  screen.getByRole("button", { name: "Retry" }).focus();
  await userEvent.setup().keyboard("{Enter}");
  assert.equal(retries, 1);
});

test("saved preferences keep the viewer's choices across column changes and fall back when unreadable", () => {
  const cols = columns();
  assert.deepEqual(parseColumnPrefs("{not json", cols), defaultColumnPrefs(cols));
  assert.deepEqual(parseColumnPrefs(JSON.stringify({ order: "x" }), cols), defaultColumnPrefs(cols));
  // A saved layout from before the zone column existed, naming a column that is gone.
  const saved = JSON.stringify({ order: ["state", "gpus", "removed"], hidden: ["gpus", "removed"], widths: { gpus: 10, state: 300.4, removed: 50 }, pageSize: 37 });
  const prefs = parseColumnPrefs(saved, cols);
  // Zone follows state by default, wherever the viewer moved state.
  assert.deepEqual(prefs.order, ["state", "zone", "gpus"], "a new column follows its default predecessor");
  assert.deepEqual(prefs.hidden, ["zone", "gpus"], "a new column takes its default visibility");
  assert.deepEqual(prefs.widths, { gpus: 64, state: 300 }, "widths are clamped and rounded; unknown ones dropped");
  assert.equal(prefs.pageSize, undefined, "an unoffered page size is ignored");
  assert.deepEqual(arrangeColumns(cols, prefs).map((column) => column.key), ["name", "state", "actions"]);
});

test("opt-in skeletons follow visible columns without announcing fake records or a zero total", () => {
  renderTable({ data: [], loading: true, loadingRows: 6, rowSelection: {}, expandable: {}, onRefresh: () => {} });
  assert.equal(screen.getByRole("table").getAttribute("aria-busy"), "true");
  const skeletons = document.querySelectorAll("[data-loading-row]");
  assert.equal(skeletons.length, 6);
  for (const row of skeletons) {
    assert.equal(row.getAttribute("aria-hidden"), "true");
    assert.equal(row.children.length, screen.getAllByRole("columnheader").length);
  }
  assert.equal(screen.getAllByRole("row").length, 1, "assistive technology only encounters the header while data is unknown");
  assert.ok(!document.querySelector(".resource-table-footer"));
  assert.equal((screen.getByRole("button", { name: commonLocale.dataTable.refresh }) as HTMLButtonElement).disabled, true);
});

test("skeleton loading never replaces known rows or a previously loaded empty page", () => {
  for (const data of [rows.slice(0, 2), []]) {
    renderTable({ data, loading: true, loadingRows: 6, updatedAt: new Date(), emptyDescription: "Nothing here" });
    assert.equal(document.querySelectorAll("[data-loading-row]").length, 0);
    assert.ok(document.querySelector(".resource-table-footer"), "a known total remains available during refresh");
    if (data.length) assert.ok(screen.getByText("node-01"));
    cleanup();
  }
});

test("an inline load error keeps column controls and offers keyboard recovery without an empty state", async () => {
  let retried = false;
  renderTable({ data: [], error: new Error("offline"), errorContent: <div role="alert"><button onClick={() => { retried = true; }}>Reload tasks</button></div> });
  assert.deepEqual(headerTexts(), ["Name", "GPUs", "State", "Actions"]);
  assert.equal(screen.getByRole("alert").closest("td")?.colSpan, 4);
  assert.ok(!document.querySelector(".resource-table-footer"));
  screen.getByRole("button", { name: "Reload tasks" }).focus();
  await userEvent.setup().keyboard("{Enter}");
  assert.equal(retried, true);
});

test("sort values put missing values first ascending and compare names naturally", () => {
  // Wrapped: Array.prototype.sort moves bare undefined to the end without asking the comparator.
  const sorted = (values: Array<string | number | null | undefined>) => values.map((v) => ({ v })).sort((a, b) => compareSortValues(a.v, b.v)).map(({ v }) => v);
  assert.deepEqual(sorted(["node-10", "node-9", undefined, "Node-1"]), [undefined, "Node-1", "node-9", "node-10"]);
  assert.deepEqual(sorted([3, null, 1, ""]), [null, "", 1, 3]);
});

test("server paging keeps selected stable IDs across pages and never treats a page as the total", async () => {
  const changes: unknown[] = [];
  const pages: unknown[] = [];
  renderTable({ data: rows.slice(20, 23), pagination: { current: 2, pageSize: 20, total: 65, onChange: (page, size) => pages.push([page, size]) }, rowSelection: { selectedRowKeys: [1], preserveSelectedRowKeys: true, onChange: (keys) => changes.push(keys), getCheckboxProps: (row) => ({ disabled: row.id === 22 }) } });
  await userEvent.setup().click(screen.getByRole("checkbox", { name: "Select this page" }));
  assert.deepEqual(changes, [[1, 21, 23]]);
  assert.ok(screen.getByText("65 items"));
  await userEvent.setup().click(screen.getByRole("button", { name: "Next page" }));
  assert.deepEqual(pages, [[3, 20]]);
});

test("selectAll chooses every choosable row on every page, then clears them", async () => {
  const changes: unknown[][] = [];
  const view = renderTable({ data: rows, rowSelection: { selectedRowKeys: [], onChange: (keys) => changes.push(keys), getCheckboxProps: (row) => ({ disabled: row.id === 2 }), selectAll: { label: "Select every row" } } });
  assert.equal(screen.queryByRole("checkbox", { name: "Select this page" }) === null, true);
  await userEvent.setup().click(screen.getByRole("checkbox", { name: "Select every row" }));
  assert.deepEqual([...changes[0]].map(Number).sort((a, b) => a - b), rows.map((row) => row.id).filter((id) => id !== 2));
  view.rerender(tableElement({ data: rows, rowSelection: { selectedRowKeys: changes[0] as number[], onChange: (keys) => changes.push(keys), getCheckboxProps: (row) => ({ disabled: row.id === 2 }), selectAll: { label: "Select every row" } } }));
  await userEvent.setup().click(screen.getByRole("checkbox", { name: "Select every row" }));
  assert.deepEqual(changes[1], []);
});

test("selectAll is refused when server pagination is set, and allowed with pagination disabled", async () => {
  const originalError = console.error;
  console.error = () => {};
  try {
    assert.throws(
      () => renderTable({ data: rows.slice(0, 20), pagination: { current: 1, pageSize: 20, total: 45 }, rowSelection: { selectedRowKeys: [], selectAll: { label: "Select every row" } } }),
      /rowSelection\.selectAll cannot be used with server pagination/,
    );
  } finally {
    console.error = originalError;
  }
  const changes: unknown[][] = [];
  renderTable({ data: rows.slice(0, 5), pagination: false, rowSelection: { selectedRowKeys: [], onChange: (keys) => changes.push(keys), selectAll: { label: "Select every row" } } });
  await userEvent.setup().click(screen.getByRole("checkbox", { name: "Select every row" }));
  assert.deepEqual([...changes[0]].map(Number).sort((a, b) => a - b), [1, 2, 3, 4, 5]);
});

test("fixed cells retain their opaque surface through selection and deselection", async () => {
  renderTable({ data: rows.slice(0, 1), pagination: false, rowSelection: {}, expandable: { expandedRowRender: () => <div>Details</div> } });
  const row = screen.getByText("node-01").closest("tr")!;
  const checkbox = within(row).getByRole("checkbox");
  const assertOpaque = () => {
    const pinned = [...row.querySelectorAll<HTMLElement>(".resource-table-pinned")];
    assert.equal(pinned.length, 4, "selection, expander, name and actions all stay fixed");
    for (const cell of pinned) assert.equal(cell.style.backgroundColor, "var(--surface-floating)");
  };
  assertOpaque();
  for (let repeat = 0; repeat < 2; repeat++) {
    await userEvent.setup().click(checkbox);
    assert.equal(row.getAttribute("data-state"), "selected");
    assertOpaque();
    await userEvent.setup().click(checkbox);
    assert.equal(row.getAttribute("data-state"), null);
    assertOpaque();
  }
});

test("row presentation and expandable details survive refresh without nested actions expanding", async () => {
  renderTable({ data: rows.slice(0, 2), pagination: false, onRow: (row) => ({ title: row.name, style: { opacity: row.id === 1 ? 0.5 : 1 } }), expandable: { rowExpandable: (row) => row.id === 1, expandRowByClick: true, expandedRowRender: (row) => <div>Details {row.name}</div> } });
  assert.equal(screen.getByTitle("node-01").style.opacity, "0.5");
  await userEvent.setup().click(screen.getByRole("button", { name: "Open node-01" }));
  assert.ok(!screen.queryByText("Details node-01"));
  await userEvent.setup().click(screen.getByRole("button", { name: "Expand row" }));
  assert.ok(screen.getByText("Details node-01"));
  assert.equal(screen.getAllByRole("button", { name: "Collapse row" }).length, 1);
});

// A table wider than its container scrolls sideways; the detail under a row must not scroll away with it.
test("an expanded row's detail sits in a container pinned to the visible width, alone in a cell that spans every column", async () => {
  renderTable({ data: rows.slice(0, 2), pagination: false, expandable: { expandedRowRender: (row) => <div>Details {row.name}</div> } });
  await userEvent.setup().click(screen.getAllByRole("button", { name: "Expand row" })[0]);
  const holder = screen.getByText("Details node-01").parentElement as HTMLElement;
  assert.equal(holder.tagName, "DIV");
  // Sticky at the cell's 12px padding and as wide as the scroll container less that padding on both sides.
  assert.deepEqual([...holder.classList].sort(), ["left-3", "sticky", "w-[calc(100cqw-1.5rem)]"]);
  const cell = holder.parentElement as HTMLTableCellElement;
  assert.equal(cell.tagName, "TD");
  assert.equal(cell.children.length, 1, "the container is all the cell holds");
  const rowCells = within(screen.getByText("node-01").closest("tr") as HTMLElement).getAllByRole("cell");
  assert.equal(cell.colSpan, rowCells.length, "the detail cell spans the expander and every shown column");
  assert.equal((cell.parentElement as HTMLElement).children.length, 1);
  assert.equal(screen.queryAllByText("Details node-02").length, 0, "only the opened row has a detail");
});

test("refreshing inline column callbacks preserves the focused row action", () => {
  const tree = () => <I18nextProvider i18n={i18n}><ResourceTable<Row> tableId="stable-actions" rowKey="id" data={rows.slice(0, 1)} columns={columns()} pagination={false} /></I18nextProvider>;
  const view = render(tree());
  const action = screen.getByRole("button", { name: "Open node-01" });
  action.focus();
  view.rerender(tree());
  assert.ok(action.isConnected, "a new callback must not remount the cell");
  assert.ok(document.activeElement === action, "focus survives data/route-driven rerenders");
});

test("dragging a header resize handle follows the pointer, stops on release and is remembered", async () => {
  renderTable();
  const gpusHeader = () => screen.getByRole("columnheader", { name: "GPUs" });
  const handle = () => screen.getByRole("separator", { name: "Resize GPUs" });
  assert.equal(handle().getAttribute("aria-valuenow"), "100");
  fireEvent.pointerDown(handle(), { clientX: 300, pointerId: 1 });
  fireEvent.pointerMove(window, { clientX: 340, pointerId: 1 });
  await waitFor(() => assert.equal(handle().getAttribute("aria-valuenow"), "140"));
  fireEvent.pointerMove(window, { clientX: 360, pointerId: 1 });
  await waitFor(() => assert.equal(gpusHeader().style.width, "160px", "the width follows the pointer live"));
  fireEvent.pointerUp(window, { clientX: 360, pointerId: 1 });
  fireEvent.pointerMove(window, { clientX: 500, pointerId: 1 });
  assert.equal(handle().getAttribute("aria-valuenow"), "160", "moves after release no longer resize");
  assert.equal(JSON.parse(localStorage.getItem(storageKey("test"))!).widths.gpus, 160);

  // A drag far to the left stops at the column's minimum; a cancelled pointer ends the drag too.
  fireEvent.pointerDown(handle(), { clientX: 300, pointerId: 2 });
  fireEvent.pointerMove(window, { clientX: 0, pointerId: 2 });
  await waitFor(() => assert.equal(handle().getAttribute("aria-valuenow"), "64"));
  fireEvent.pointerCancel(window, { pointerId: 2 });
  fireEvent.pointerMove(window, { clientX: 400, pointerId: 2 });
  assert.equal(handle().getAttribute("aria-valuenow"), "64");

  cleanup();
  renderTable();
  assert.equal(screen.getByRole("columnheader", { name: "GPUs" }).style.width, "64px", "the dragged width survives a reload");
});

// Hides the State column after filtering it to Offline, the way a viewer would.
async function filterStateThenHideIt(user: ReturnType<typeof userEvent.setup>) {
  renderTable({ data: rows.slice(0, 6) });
  await user.click(screen.getByRole("button", { name: "Filter by State" }));
  await user.click(await screen.findByRole("checkbox", { name: /Offline/ }));
  await waitFor(() => assert.deepEqual(firstCells().sort(), ["node-01", "node-04"]));
  await user.keyboard("{Escape}");
  await user.click(screen.getByRole("button", { name: "Customize columns" }));
  const drawer = await screen.findByRole("dialog");
  await user.click(within(drawer).getByRole("button", { name: "Hide State" }));
  await waitFor(() => assert.deepEqual(headerTexts(), ["Name", "GPUs", "Actions"]));
  await user.keyboard("{Escape}");
  await waitFor(() => assert.ok(screen.queryByRole("dialog") === null));
}

test("a filter on a column the user then hides stays listed as a chip and can be cleared", async () => {
  const user = userEvent.setup();
  await filterStateThenHideIt(user);
  const active = screen.getByRole("group", { name: "Filtered" });
  const chip = within(active).getByRole("button", { name: "Clear filter: State Offline" });
  assert.equal(chip.textContent, "State: Offline", "the hidden column's filter is still named");
  await user.click(chip);
  await waitFor(() => assert.ok(screen.queryByRole("group", { name: "Filtered" }) === null));
  assert.equal(firstCells().length, 6);
});

// Known defect: ResourceTable builds the TanStack columns from the shown
// columns only, so a filter on a hidden column has no column to run on and
// every row comes back, while the chip above still says "State: Offline".
// Runs as todo (reported, not failing the suite) so it turns green on the fix.
test("a client-side filter keeps applying while its column is hidden", async () => {
  const user = userEvent.setup();
  await filterStateThenHideIt(user);
  assert.ok(screen.getByRole("button", { name: "Clear filter: State Offline" }));
  assert.deepEqual(firstCells().sort(), ["node-01", "node-04"], "the listed filter still applies");
});

// Filtered down to nothing is not "no data": the empty row says the filters match nothing, in the owner's words when it
// gives them, and offers to clear them; the owner's "no data" text and action are for a list with nothing in it.
const onlineRows = rows.filter((row) => row.state === "online").slice(0, 4);
/** The table's empty row: the one cell that spans the columns when no row is listed. */
const emptyCell = () => {
  const cells = screen.getAllByRole("row").slice(1).flatMap((row) => within(row).getAllByRole("cell"));
  assert.equal(cells.length, 1, "no row is listed, only the empty one");
  return cells[0];
};
const filterOffline = async (user: ReturnType<typeof userEvent.setup>) => {
  await user.click(screen.getByRole("button", { name: "Filter by State" }));
  await user.click(await screen.findByRole("checkbox", { name: /Offline/ }));
  await user.keyboard("{Escape}");
};

test("a filter that matches nothing says so instead of the list's empty text, and its Clear filters brings every row back", async () => {
  const user = userEvent.setup();
  renderTable({ data: onlineRows, emptyDescription: "No nodes yet", filteredEmptyDescription: "Nothing matches the filters", emptyAction: <button type="button">Add node</button> });
  assert.equal(firstCells().length, 4);
  await filterOffline(user);
  await waitFor(() => assert.equal(within(emptyCell()).queryAllByText("Nothing matches the filters").length, 1));
  const cell = emptyCell();
  assert.equal(within(cell).queryAllByText("No nodes yet").length, 0, "the list is not empty, only filtered");
  assert.equal(within(cell).queryAllByRole("button", { name: "Add node" }).length, 0, "nor is adding the way out");
  assert.deepEqual(within(cell).getAllByRole("button").map((button) => button.textContent), ["Clear filters"]);

  await user.click(within(cell).getByRole("button", { name: "Clear filters" }));
  await waitFor(() => assert.equal(firstCells().length, 4, "every row is back"));
  assert.equal(screen.queryByRole("group", { name: "Filtered" }), null, "and no filter is left in effect");
});

test("the owner names what matches nothing; a list that is empty unfiltered, or that names no filtered case, keeps its own text and action", async () => {
  const user = userEvent.setup();
  renderTable({ data: onlineRows, emptyDescription: "No nodes yet", filteredEmptyDescription: "No node matches the filters" });
  await filterOffline(user);
  await waitFor(() => assert.ok(within(emptyCell()).getByText("No node matches the filters")));
  cleanup();

  // A list that does not word the filtered case keeps its own text, which its owner may already word for filtering.
  renderTable({ data: onlineRows, emptyDescription: "No nodes match the search" });
  await filterOffline(user);
  await waitFor(() => assert.ok(within(emptyCell()).getByText("No nodes match the search")));
  assert.equal(within(emptyCell()).queryAllByRole("button", { name: "Clear filters" }).length, 0);
  cleanup();

  renderTable({ data: [], emptyDescription: "No nodes yet", filteredEmptyDescription: "No node matches the filters", emptyAction: <button type="button">Add node</button> });
  assert.deepEqual(within(emptyCell()).getAllByRole("button").map((button) => button.textContent), ["Add node"]);
  assert.ok(within(emptyCell()).getByText("No nodes yet"));
  assert.equal(screen.queryAllByText("No node matches the filters").length, 0);
});

test("a list its owner filters says the filters match nothing, and Clear filters hands the owner no filter at all", async () => {
  const seen: Array<Record<string, string[]>> = [];
  const filtered = columns().map((column) => column.key === "state" ? { ...column, defaultFilteredValue: ["offline"] } : column);
  renderTable({ data: [], columns: filtered, filteredEmptyDescription: "Nothing matches the filters", onFiltersChange: (filters) => seen.push(filters) });
  const cell = emptyCell();
  assert.ok(within(cell).getByText("Nothing matches the filters"));
  await userEvent.setup().click(within(cell).getByRole("button", { name: "Clear filters" }));
  await waitFor(() => assert.deepEqual(seen.at(-1), { state: [] }));
  assert.equal(screen.queryByRole("group", { name: "Filtered" }), null);
});

test("observing local filters does not disable filtering and clearing notifies the owner", async () => {
  const changes: Record<string, string[]>[] = [];
  renderTable({ data: rows.slice(0, 6), onFilterStateChange: filters => changes.push(filters) });
  const user = userEvent.setup();
  await user.click(screen.getByRole("button", { name: "Filter by State" }));
  await user.click(await screen.findByRole("checkbox", { name: /Offline/ }));
  await waitFor(() => assert.deepEqual(firstCells().sort(), ["node-01", "node-04"]));
  assert.deepEqual(changes.at(-1)?.state, ["offline"]);
  await user.keyboard("{Escape}");
  const toolbar = screen.getByRole("button", { name: "Customize columns" }).closest(".resource-table-toolbar") as HTMLElement;
  assert.ok(within(toolbar).getByRole("group", { name: "Filtered" }));
  await user.click(within(toolbar).getByRole("button", { name: /^Clear filter: State Offline/ }));
  await waitFor(() => assert.equal(firstCells().length, 6));
  assert.deepEqual(changes.at(-1)?.state, []);
});

test("a filter its owner applies outside the columns is listed with the column chips, and clearing hands it back to the owner", async () => {
  const user = userEvent.setup();
  function Owner() {
    const [narrowed, setNarrowed] = React.useState(true);
    const data = narrowed ? rows.slice(0, 6).filter((row) => row.gpus > 3) : rows.slice(0, 6);
    return <ResourceTable<Row> tableId="test" rowKey="id" columns={columns()} data={data}
      extraFilters={narrowed ? [{ key: "busy", name: "Signal", value: "Busy nodes", onClear: () => setNarrowed(false) }] : []} />;
  }
  render(<I18nextProvider i18n={i18n}><Owner /></I18nextProvider>);
  const toolbar = screen.getByRole("button", { name: "Customize columns" }).closest(".resource-table-toolbar") as HTMLElement;
  const active = within(toolbar).getByRole("group", { name: "Filtered" });
  const chip = within(active).getByRole("button", { name: "Clear filter: Signal Busy nodes" });
  assert.equal(chip.textContent, "Signal: Busy nodes");
  assert.equal(within(active).queryByRole("button", { name: "Clear filters" }), null, "one filter needs no clear-all");
  assert.ok(firstCells().length < 6);
  await user.click(chip);
  await waitFor(() => assert.equal(screen.queryByRole("group", { name: "Filtered" }) === null, true));
  assert.equal(firstCells().length, 6, "the owner dropped its narrowing");
});

test("Clear filters clears an owner's filter together with the column filters", async () => {
  const user = userEvent.setup();
  function Owner() {
    const [narrowed, setNarrowed] = React.useState(true);
    const data = narrowed ? rows.slice(0, 6).filter((row) => row.gpus > 3) : rows.slice(0, 6);
    return <ResourceTable<Row> tableId="test" rowKey="id" columns={columns()} data={data}
      extraFilters={narrowed ? [{ key: "busy", name: "Signal", value: "Busy nodes", onClear: () => setNarrowed(false) }] : []} />;
  }
  render(<I18nextProvider i18n={i18n}><Owner /></I18nextProvider>);
  await user.click(screen.getByRole("button", { name: "Filter by State" }));
  await user.click(await screen.findByRole("checkbox", { name: /Online/ }));
  await user.keyboard("{Escape}");
  const active = await screen.findByRole("group", { name: "Filtered" });
  await waitFor(() => assert.ok(within(active).getByRole("button", { name: /^Clear filter: State Online/ })));
  assert.ok(within(active).getByRole("button", { name: "Clear filter: Signal Busy nodes" }));
  await user.click(within(active).getByRole("button", { name: "Clear filters" }));
  await waitFor(() => assert.equal(screen.queryByRole("group", { name: "Filtered" }) === null, true));
  assert.equal(firstCells().length, 6, "every row is back");
});

test("clear filters counts a filter whose chip is hidden, so two filters in effect can be cleared at once", () => {
  const quiet = columns().map((column) => column.key === "state" ? { ...column, filterChip: false, filteredValue: ["offline"] } : column);
  renderTable({ data: rows.slice(0, 6), columns: quiet, extraFilters: [{ key: "busy", name: "Signal", value: "Busy nodes", onClear: () => {} }] });
  const active = screen.getByRole("group", { name: "Filtered" });
  assert.equal(within(active).getAllByRole("button", { name: /^Clear filter:/ }).length, 1, "only the signal has a chip");
  assert.ok(within(active).getByRole("button", { name: "Clear filters" }), "the hidden state filter still counts");
});

test("a column whose owner shows its filter itself still filters but lists no chip", () => {
  const quiet = columns().map((column) => column.key === "state" ? { ...column, filterChip: false, filteredValue: ["offline"] } : column);
  renderTable({ data: rows.slice(0, 6), columns: quiet });
  assert.deepEqual(firstCells(), ["node-01", "node-04"]);
  assert.equal(screen.queryByRole("group", { name: "Filtered" }), null);
  cleanup();
  renderTable({ data: onlineRows, columns: quiet, filteredEmptyDescription: "Nothing matches the filters" });
  assert.ok(within(emptyCell()).getByText("Nothing matches the filters"), "a filter without a chip still counts as filtering");
});

test("a table with no toolbar content reserves no toolbar row above its header", () => {
  const bare = renderTable({ columnSettings: false });
  assert.equal(screen.queryByRole("button", { name: "Customize columns" }), null);
  assert.equal(bare.container.querySelector(".resource-table-toolbar"), null, "no empty 44px row between a section title and the table");
  bare.unmount();
  const searched = renderTable({ columnSettings: false, toolbar: <input aria-label="Search rows" /> });
  assert.ok(within(searched.container.querySelector(".resource-table-toolbar") as HTMLElement).getByRole("textbox", { name: "Search rows" }));
});

test("filter chips alone still render the toolbar that contains them", () => {
  const filtered = columns().map((column) => column.key === "state" ? { ...column, defaultFilteredValue: ["offline"] } : column);
  const table = renderTable({ columnSettings: false, columns: filtered });
  const toolbar = table.container.querySelector(".resource-table-toolbar") as HTMLElement;
  assert.ok(within(toolbar).getByRole("group", { name: "Filtered" }));
});
