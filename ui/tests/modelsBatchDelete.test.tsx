import assert from "node:assert/strict";
import { after, afterEach, beforeEach, test } from "node:test";
import React from "react";
import { I18nextProvider } from "react-i18next";
import { createI18n, dom } from "./helpers/dom.ts";
import { keepToastsOpen } from "./helpers/stickyToasts.ts";
import type { ListQuery, ModelBatchDeleteResult, ModelPage } from "../src/api";

const { i18n, locale } = await createI18n(["models"]);
const batch = locale.models.batch;
const tt = (key: string, options?: Record<string, unknown>) => i18n.t(key, options);
class Events { addEventListener() {} removeEventListener() {} close() {} }
Object.defineProperty(globalThis, "EventSource", { value: Events, configurable: true });
Object.defineProperty(globalThis, "localStorage", { value: dom.window.localStorage, configurable: true });

const { MemoryRouter } = await import("react-router-dom");
const { act, cleanup, render, screen, waitFor, within } = await import("@testing-library/react");
const userEvent = (await import("@testing-library/user-event")).default;
const { api } = await import("../src/api.ts");
const { FeedbackHost, message } = await import("../src/ui-kit/feedback");
// The toasts these tests read come after several other waits (helpers/stickyToasts.ts).
const restoreToasts = keepToastsOpen(message);
const { default: ModelsPage } = await import("../src/pages/ModelsPage.tsx");
const { installFleet } = await import("./helpers/fakeFleet.ts");
const { installModelsManifest } = await import("./helpers/modelsManifest.ts");

const presence = { ready_nodes: 1, cached_nodes: 0, ready_storages: 0, in_flight: 0, in_flight_percent: 0, failed: 0 };
const fleet = Array.from({ length: 45 }, (_, i) => ({
  id: 45 - i, source: i % 2 ? "modelscope" : "huggingface", source_id: `org/model-${45 - i}`, revision: "main", name: `model-${45 - i}`,
  arch: "", quant_label: "", weight_gib: 1, operations: [], input_modalities: ["text"], created_at: "2026-10-01T00:00:00Z", presence,
}));

let limit = 200;
let restoreManifest = () => {};
const sent: unknown[] = [];
let answers: Array<{ status: number; body: unknown }> = [];
// While set, a batch deletion's answer waits for it.
let hold: Promise<void> | null = null;
const originals = { modelsPage: api.modelsPage, models: api.models, nodes: api.nodes, nodesPage: api.nodesPage, nodeFacets: api.nodeFacets };
const originalFetch = globalThis.fetch;
beforeEach(() => {
  localStorage.clear();
  localStorage.setItem("gpuworks-model-view", "list");
  limit = 200; sent.length = 0; answers = []; hold = null;
  restoreManifest = installModelsManifest(["models.read", "models.delete"]);
  installFleet(api as never, [] as never);
  api.models = async () => { throw new Error("the page fetched every model"); };
  api.modelsPage = async (query: ListQuery): Promise<ModelPage> => {
    const sources = query.extra?.source ?? [];
    const matched = fleet.filter((m) => (!sources.length || sources.includes(m.source)) && (!query.q || m.name.includes(query.q)));
    const start = (query.page - 1) * query.page_size;
    return { items: matched.slice(start, start + query.page_size), page: query.page, page_size: query.page_size, total: matched.length, summary: { registered: 45, ready_files: 45, sources: 2, weight_gib: 45 }, batch_delete_limit: limit, batch_delete_filter_selectable: matched.length > 0 && matched.length <= limit } as never;
  };
  // The batch deletion goes through the real client: method, path and body
  // are what the server reads, and its answers what the server writes.
  globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = String(input);
    if (!url.endsWith("/api/v1/models/batch-delete")) return originalFetch(input, init);
    assert.equal(init?.method, "POST");
    sent.push(JSON.parse(String(init?.body)));
    if (hold) await hold;
    const answer = answers.shift();
    assert.ok(answer, "an unexpected batch deletion");
    return new Response(JSON.stringify(answer.body), { status: answer.status, headers: { "Content-Type": "application/json" } });
  }) as typeof fetch;
});
afterEach(async () => {
  await act(async () => { message.destroy(); cleanup(); });
  restoreManifest();
  Object.assign(api, originals);
  globalThis.fetch = originalFetch;
});
after(() => { restoreToasts(); dom.window.close(); });

function renderPage() {
  render(<I18nextProvider i18n={i18n}><FeedbackHost /><MemoryRouter initialEntries={["/models"]}><ModelsPage /></MemoryRouter></I18nextProvider>);
}

const inUse = { count: 1, deletable_with_deployments: true, deployments: [{ id: 9, name: "shell", state: "stopped", instances: 0 }] };
const result = (over: Partial<ModelBatchDeleteResult>): ModelBatchDeleteResult => ({ total: 0, deleted: 0, not_found: 0, failed: 0, items: [], ...over });

test("checked rows are deleted after a confirmation that names their count, and every model left says why", async () => {
  restoreManifest();
  restoreManifest = installModelsManifest(["models.read", "models.delete", "deployments.read"]);
  renderPage();
  const user = userEvent.setup();
  await user.click(await screen.findByRole("checkbox", { name: tt("models:batch.selectModel", { name: "model-45" }) }));
  // The keyboard checks a row too.
  screen.getByRole("checkbox", { name: tt("models:batch.selectModel", { name: "model-44" }) }).focus();
  await user.keyboard(" ");
  await user.click(screen.getByRole("checkbox", { name: tt("models:batch.selectModel", { name: "model-43" }) }));
  const bar = screen.getByRole("group", { name: batch.aria });
  within(bar).getByText(tt("models:batch.selected", { count: 3 }));

  await user.click(within(bar).getByRole("button", { name: tt("models:batch.delete", { count: 3 }) }));
  const confirm = await screen.findByRole("dialog", { name: tt("models:batch.confirmSelected", { count: 3 }) });
  // Escape leaves without deleting anything; the selection stays.
  await user.keyboard("{Escape}");
  await waitFor(() => assert.equal(screen.queryByRole("dialog"), null));
  assert.equal(sent.length, 0);
  assert.ok(confirm);

  answers.push({ status: 200, body: result({ total: 3, deleted: 1, not_found: 1, failed: 1, items: [
    { id: 43, status: "not_found" },
    { id: 44, name: "model-44", status: "failed", code: "MODEL_IN_USE", message: "The model is referenced by a deployment. Delete the related deployments first.", params: inUse },
    { id: 45, name: "model-45", status: "deleted" },
  ] }) });
  await user.click(within(bar).getByRole("button", { name: tt("models:batch.delete", { count: 3 }) }));
  const dialog = await screen.findByRole("dialog", { name: tt("models:batch.confirmSelected", { count: 3 }) });
  within(dialog).getByText(batch.confirmBody);
  await user.click(within(dialog).getByRole("button", { name: tt("models:batch.confirmAction", { count: 3 }) }));
  // The order is the table's; the server takes the ids as a set.
  await waitFor(() => assert.deepEqual(sent.map((r) => ({ ...r, ids: [...((r as { ids?: number[] }).ids ?? [])].sort((x, y) => x - y) })), [{ ids: [43, 44, 45] }]));

  const results = await screen.findByRole("dialog", { name: batch.resultTitle });
  within(results).getByText(tt("models:batch.summary", { deleted: 1, notFound: 1, failed: 1 }));
  const failed = within(results).getByRole("list", { name: batch.failedList });
  assert.equal(within(failed).getAllByRole("listitem").length, 1, "only the model left is listed");
  within(failed).getByText("model-44");
  within(failed).getByText(tt("common:apiError.MODEL_IN_USE"));
  assert.equal(within(failed).getByRole("link", { name: "shell" }).getAttribute("href"), "/deployments?deployment=9");
  // The selection went with the deletion.
  assert.equal(screen.queryByRole("group", { name: batch.aria }), null);

  // The server said its deployments are stopped: they can go with it.
  answers.push({ status: 200, body: result({ total: 1, deleted: 1, items: [{ id: 44, name: "model-44", status: "deleted", deleted_deployments: [{ id: 9, name: "shell" }] }] }) });
  await user.click(within(results).getByRole("button", { name: tt("models:batch.deleteWithStopped", { count: 1 }) }));
  await waitFor(() => assert.deepEqual(sent.at(-1), { ids: [44], delete_stopped_deployments: true }));
  await waitFor(() => assert.equal(screen.queryByRole("dialog", { name: batch.resultTitle }), null));
  await screen.findByText(tt("models:batch.summary", { deleted: 1, notFound: 0, failed: 0 }));
});

test("a batch that empties the last page leaves the list on the previous page", async () => {
  // Models 5..1 are page 3; the deletion takes them all.
  const gone = new Set<number>();
  const pages: number[] = [];
  api.modelsPage = async (query: ListQuery): Promise<ModelPage> => {
    pages.push(query.page);
    const live = fleet.filter((m) => !gone.has(m.id));
    const start = (query.page - 1) * query.page_size;
    return { items: live.slice(start, start + query.page_size), page: query.page, page_size: query.page_size, total: live.length, summary: { registered: live.length, ready_files: live.length, sources: 2, weight_gib: live.length }, batch_delete_limit: limit, batch_delete_filter_selectable: true } as never;
  };
  renderPage();
  const user = userEvent.setup();
  await screen.findByText("model-45");
  await user.click(screen.getByRole("button", { name: tt("common:resourceTable.nextPage") }));
  await screen.findByText("model-25");
  await user.click(screen.getByRole("button", { name: tt("common:resourceTable.nextPage") }));
  await screen.findByText("model-5");
  await user.click(screen.getByRole("checkbox", { name: tt("common:resourceTable.selectPage") }));
  const bar = screen.getByRole("group", { name: batch.aria });
  answers.push({ status: 200, body: result({ total: 5, deleted: 5, items: [5, 4, 3, 2, 1].map((id) => ({ id, name: `model-${id}`, status: "deleted" as const })) }) });
  hold = Promise.resolve().then(() => { for (const id of [5, 4, 3, 2, 1]) gone.add(id); });
  await user.click(within(bar).getByRole("button", { name: tt("models:batch.delete", { count: 5 }) }));
  const dialog = await screen.findByRole("dialog", { name: tt("models:batch.confirmSelected", { count: 5 }) });
  await user.click(within(dialog).getByRole("button", { name: tt("models:batch.confirmAction", { count: 5 }) }));
  await waitFor(() => assert.deepEqual(sent, [{ ids: [1, 2, 3, 4, 5] }]));
  await screen.findByText("model-25");
  assert.equal(screen.queryByText("model-5"), null);
  // The emptied page 3 is read, its total says two pages, page 2 is read.
  assert.deepEqual(pages.slice(-2), [3, 2]);
});

test("a full page offers the whole filter results, sent as the filter and the count confirmed", async () => {
  renderPage();
  const user = userEvent.setup();
  await screen.findByText("model-45");
  await user.click(screen.getByRole("checkbox", { name: tt("common:resourceTable.selectPage") }));
  const bar = screen.getByRole("group", { name: batch.aria });
  within(bar).getByText(tt("models:batch.selected", { count: 20 }));
  await user.click(within(bar).getByRole("button", { name: tt("models:batch.selectAllFiltered", { count: 45 }) }));
  within(bar).getByText(tt("models:batch.allFiltered", { count: 45 }));

  // The list changed under the confirmation: the server refuses, and nothing goes.
  answers.push({ status: 409, body: { code: "BATCH_SELECTION_CHANGED", error: "the filter matches another number of resources than confirmed; review the list and confirm again", params: { expected: 45, matched: 44 } } });
  await user.click(within(bar).getByRole("button", { name: tt("models:batch.delete", { count: 45 }) }));
  const dialog = await screen.findByRole("dialog", { name: tt("models:batch.confirmFiltered", { count: 45 }) });
  await user.click(within(dialog).getByRole("button", { name: tt("models:batch.confirmAction", { count: 45 }) }));
  await within(dialog).findByText(tt("common:apiError.BATCH_SELECTION_CHANGED", { expected: 45, matched: 44 }));
  assert.deepEqual(sent, [{ filter: { q: "", source: [], operation: [] }, expected_total: 45 }]);
  assert.ok(screen.getByRole("dialog", { name: tt("models:batch.confirmFiltered", { count: 45 }) }), "the confirmation stays open on a refusal");
});

test("past the server's limit the whole filter results cannot be chosen, and a new page clears the selection", async () => {
  limit = 40;
  renderPage();
  const user = userEvent.setup();
  await screen.findByText("model-45");
  await user.click(screen.getByRole("checkbox", { name: tt("common:resourceTable.selectPage") }));
  const bar = screen.getByRole("group", { name: batch.aria });
  within(bar).getByText(tt("models:batch.overLimit", { limit: 40 }));
  assert.equal(within(bar).queryByRole("button", { name: tt("models:batch.selectAllFiltered", { count: 45 }) }), null);
  await user.click(screen.getByRole("button", { name: tt("common:resourceTable.nextPage") }));
  await screen.findByText("model-25");
  assert.equal(screen.queryByRole("group", { name: batch.aria }), null);
});

test("a user who may not delete models sees no selection", async () => {
  restoreManifest();
  restoreManifest = installModelsManifest(["models.read"]);
  renderPage();
  await screen.findByText("model-45");
  // Give the manifest lookup its turn before asserting nothing appears.
  await new Promise((done) => setTimeout(done, 50));
  assert.equal(screen.queryByRole("checkbox", { name: tt("models:batch.selectModel", { name: "model-45" }) }), null);
  assert.equal(screen.queryByRole("checkbox", { name: tt("common:resourceTable.selectPage") }), null);
});

test("while the deletion is under way the confirmation cannot send it again", async () => {
  renderPage();
  const user = userEvent.setup();
  await user.click(await screen.findByRole("checkbox", { name: tt("models:batch.selectModel", { name: "model-45" }) }));
  const bar = screen.getByRole("group", { name: batch.aria });
  let answer = () => {};
  hold = new Promise((resolve) => { answer = resolve; });
  answers.push({ status: 200, body: result({ total: 1, deleted: 1, items: [{ id: 45, name: "model-45", status: "deleted" }] }) });
  await user.click(within(bar).getByRole("button", { name: tt("models:batch.delete", { count: 1 }) }));
  const dialog = await screen.findByRole("dialog", { name: tt("models:batch.confirmSelected", { count: 1 }) });
  const confirmButton = within(dialog).getByRole("button", { name: tt("models:batch.confirmAction", { count: 1 }) });
  await user.click(confirmButton);
  await waitFor(() => assert.equal(sent.length, 1));
  assert.ok((confirmButton as HTMLButtonElement).disabled, "the pending confirmation is disabled");
  assert.ok((within(dialog).getByRole("button", { name: tt("models:action.cancel") }) as HTMLButtonElement).disabled, "and so is leaving it");
  // A disabled button takes no pointer; a click dispatched on it anyway
  // still sends nothing.
  await act(async () => { confirmButton.click(); });
  assert.equal(sent.length, 1, "a second click sends nothing");
  await act(async () => { answer(); });
  await waitFor(() => assert.equal(screen.queryByRole("dialog"), null));
  assert.equal(sent.length, 1);
});
