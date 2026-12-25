import assert from "node:assert/strict";
import { after, test } from "node:test";
import { JSDOM } from "jsdom";

const dom = new JSDOM("<!doctype html><html><body></body></html>", { url: "http://localhost/" });
for (const name of ["window", "document", "navigator", "HTMLElement", "Element", "Node", "MutationObserver", "HTMLBodyElement"] as const) {
  Object.defineProperty(globalThis, name, { value: dom.window[name], configurable: true });
}

const { act, renderHook, waitFor } = await import("@testing-library/react");
const { fetchAllPages, usePagedList } = await import("../src/pagedList.ts");
import type { ListFilters } from "../src/pagedList";
import type { ListPage, ListQuery } from "../src/api";

after(() => dom.window.close());

// A list of 95 rows the fake pages through as the server does.
function server() {
  const queries: ListQuery[] = [];
  const fetchPage = async (query: ListQuery): Promise<ListPage<number>> => {
    queries.push(query);
    const rows = Array.from({ length: 95 }, (_, i) => i + 1).filter((row) => !query.q || String(row).includes(query.q));
    const start = (query.page - 1) * query.page_size;
    return { items: rows.slice(start, start + query.page_size), page: query.page, page_size: query.page_size, total: rows.length };
  };
  return { queries, fetchPage };
}

test("the hook pages, and a new filter or page size starts again from page 1", async () => {
  const { queries, fetchPage } = server();
  const view = renderHook(({ filters }: { filters: ListFilters }) => usePagedList(fetchPage, { filters, pageSize: 20 }), { initialProps: { filters: {} } });
  await waitFor(() => assert.equal(view.result.current.data?.total, 95));
  assert.deepEqual(queries.at(-1), { page: 1, page_size: 20 });
  assert.deepEqual(view.result.current.pagination.total, 95);

  act(() => view.result.current.pagination.onChange(3, 20));
  await waitFor(() => assert.deepEqual(view.result.current.data?.items[0], 41));
  assert.equal(view.result.current.pagination.current, 3);

  // A new filter reads page 1, never the old page under the new filter.
  view.rerender({ filters: { q: "9" } });
  assert.equal(view.result.current.page, 1);
  await waitFor(() => assert.deepEqual(queries.at(-1), { q: "9", page: 1, page_size: 20 }));
  assert.ok(!queries.some((query) => query.q === "9" && query.page === 3), "a stale page was requested under the new filter");

  act(() => view.result.current.pagination.onChange(2, 20));
  await waitFor(() => assert.equal(view.result.current.page, 2));
  // A new page size starts from the first page too.
  act(() => view.result.current.pagination.onChange(2, 50));
  await waitFor(() => assert.deepEqual(queries.at(-1), { q: "9", page: 1, page_size: 50 }));
  view.unmount();
});

// A list whose rows the test removes between polls, paged as the server
// pages it: a page past the end answers no items and the true total.
// `failPage` makes the next read of that page an error.
function shrinkingServer(count: number) {
  const rows = Array.from({ length: count }, (_, i) => i + 1);
  const queries: ListQuery[] = [];
  const state: { failPage: number | null } = { failPage: null };
  const fetchPage = async (query: ListQuery): Promise<ListPage<number>> => {
    queries.push(query);
    if (state.failPage === query.page) {
      state.failPage = null;
      throw new Error("unavailable");
    }
    const start = (query.page - 1) * query.page_size;
    return { items: rows.slice(start, start + query.page_size), page: query.page, page_size: query.page_size, total: rows.length };
  };
  return { rows, queries, state, fetchPage };
}

test("deleting the only row of the last page asks for the previous page", async () => {
  const { rows, queries, fetchPage } = shrinkingServer(41);
  const view = renderHook(() => usePagedList(fetchPage, { pageSize: 20 }));
  await waitFor(() => assert.equal(view.result.current.data?.total, 41));
  act(() => view.result.current.pagination.onChange(3, 20));
  await waitFor(() => assert.deepEqual(view.result.current.data?.items, [41]));

  rows.pop();
  await act(() => view.result.current.refresh());
  assert.deepEqual(queries.at(-1), { page: 2, page_size: 20 });
  assert.deepEqual(view.result.current.data?.items[0], 21);
  assert.equal(view.result.current.pagination.current, 2);
  assert.equal(view.result.current.pagination.total, 40);
  // The list is on page 2 now: the next poll asks for it and nothing else.
  const before = queries.length;
  await act(() => view.result.current.refresh());
  assert.deepEqual(queries.slice(before), [{ page: 2, page_size: 20 }]);
  view.unmount();
});

test("a page far past the end goes to the last page with rows in one step", async () => {
  const { rows, queries, fetchPage } = shrinkingServer(95);
  const view = renderHook(() => usePagedList(fetchPage, { pageSize: 20 }));
  await waitFor(() => assert.equal(view.result.current.data?.total, 95));
  act(() => view.result.current.pagination.onChange(5, 20));
  await waitFor(() => assert.deepEqual(view.result.current.data?.items[0], 81));

  rows.length = 25;
  const before = queries.length;
  await act(() => view.result.current.refresh());
  // Page 5 is asked, the total says two pages, page 2 is asked: never 4 or 3.
  assert.deepEqual(queries.slice(before), [{ page: 5, page_size: 20 }, { page: 2, page_size: 20 }]);
  assert.deepEqual(view.result.current.data?.items, [21, 22, 23, 24, 25]);
  assert.equal(view.result.current.page, 2);

  rows.length = 3;
  const again = queries.length;
  await act(() => view.result.current.refresh());
  assert.deepEqual(queries.slice(again), [{ page: 2, page_size: 20 }, { page: 1, page_size: 20 }]);
  assert.equal(view.result.current.page, 1);
  view.unmount();
});

test("an emptied list stays on page 1 and asks once", async () => {
  const { rows, queries, fetchPage } = shrinkingServer(1);
  const view = renderHook(() => usePagedList(fetchPage, { pageSize: 20 }));
  await waitFor(() => assert.equal(view.result.current.data?.total, 1));
  rows.pop();
  await act(() => view.result.current.refresh());
  assert.equal(view.result.current.data?.total, 0);
  assert.equal(view.result.current.page, 1);
  assert.deepEqual(queries, [{ page: 1, page_size: 20 }, { page: 1, page_size: 20 }]);
  view.unmount();
});

test("a failed read of the emptied page keeps the page and the error, and the next answer steps back", async () => {
  const { rows, queries, state, fetchPage } = shrinkingServer(41);
  const view = renderHook(() => usePagedList(fetchPage, { pageSize: 20 }));
  await waitFor(() => assert.equal(view.result.current.data?.total, 41));
  act(() => view.result.current.pagination.onChange(3, 20));
  await waitFor(() => assert.deepEqual(view.result.current.data?.items, [41]));

  rows.pop();
  state.failPage = 3;
  await act(() => view.result.current.refresh());
  assert.equal(view.result.current.error?.message, "unavailable");
  assert.equal(view.result.current.page, 3);
  assert.deepEqual(view.result.current.data?.items, [41], "the last answer stays on screen under the error");

  // The emptied page answers, the read of the previous page fails: the
  // same, and no half-made move.
  state.failPage = 2;
  await act(() => view.result.current.refresh());
  assert.equal(view.result.current.error?.message, "unavailable");
  assert.equal(view.result.current.page, 3);
  assert.deepEqual(view.result.current.data?.items, [41]);

  const before = queries.length;
  await act(() => view.result.current.refresh());
  assert.equal(view.result.current.error, null);
  assert.deepEqual(queries.slice(before), [{ page: 3, page_size: 20 }, { page: 2, page_size: 20 }]);
  assert.equal(view.result.current.page, 2);
  assert.deepEqual(view.result.current.data?.items[0], 21);
  view.unmount();
});

test("an answer under an earlier filter does not move the page chosen under the next one", async () => {
  // Filter "a" has 40 rows, filter "b" 95. The read of a's page 3 is held
  // back until b's page 3 is on screen; a's total (two pages) is not b's.
  const queries: ListQuery[] = [];
  const held: Array<() => void> = [];
  const fetchPage = async (query: ListQuery): Promise<ListPage<number>> => {
    queries.push(query);
    const total = query.q === "a" ? 40 : 95;
    if (query.q === "a" && query.page > 1) await new Promise<void>((release) => held.push(release));
    const start = (query.page - 1) * query.page_size;
    const items = Array.from({ length: Math.max(0, Math.min(query.page_size, total - start)) }, (_, i) => start + i + 1);
    return { items, page: query.page, page_size: query.page_size, total };
  };
  const view = renderHook(({ filters }: { filters: ListFilters }) => usePagedList(fetchPage, { filters, pageSize: 20 }), { initialProps: { filters: { q: "a" } as ListFilters } });
  await waitFor(() => assert.equal(view.result.current.data?.total, 40));
  act(() => view.result.current.pagination.onChange(3, 20));
  await waitFor(() => assert.equal(held.length, 1));
  view.rerender({ filters: { q: "b" } });
  act(() => view.result.current.pagination.onChange(3, 20));
  // a's page 3 answers (empty, total 40), then its read goes on to a's page 2.
  await act(async () => { held.shift()?.(); });
  await waitFor(() => assert.equal(held.length, 1));
  await act(async () => { held.shift()?.(); });
  await waitFor(() => assert.deepEqual(view.result.current.data?.items[0], 41));
  assert.equal(view.result.current.data?.total, 95);
  assert.equal(view.result.current.page, 3);
  assert.deepEqual(queries.at(-1), { q: "b", page: 3, page_size: 20 });
  assert.ok(!queries.some((query) => query.q === "b" && query.page === 2), "b was pulled to page 2 by a's total");
  view.unmount();
});

test("a page the user chose is not pulled back by the answer to an earlier query", async () => {
  // One row matches the filter, so the answer on screen says total 1 while
  // page 5 of the unfiltered list loads.
  const { fetchPage } = server();
  const view = renderHook(({ filters }: { filters: ListFilters }) => usePagedList(fetchPage, { filters, pageSize: 20 }), { initialProps: { filters: { q: "95" } as ListFilters } });
  await waitFor(() => assert.equal(view.result.current.data?.total, 1));
  view.rerender({ filters: {} });
  act(() => view.result.current.pagination.onChange(5, 20));
  await waitFor(() => assert.deepEqual(view.result.current.data?.items[0], 81));
  assert.equal(view.result.current.page, 5);
  view.unmount();
});

test("fetchAllPages reads the first page, then the rest together", async () => {
  const { queries, fetchPage } = server();
  const rows = await fetchAllPages(fetchPage, { q: "1" }, 10);
  assert.deepEqual(rows, Array.from({ length: 95 }, (_, i) => i + 1).filter((row) => String(row).includes("1")));
  assert.deepEqual(queries.map((query) => query.page), [1, 2]);
  assert.ok(queries.every((query) => query.q === "1" && query.page_size === 10));

  const one = server();
  assert.equal((await fetchAllPages(one.fetchPage, {}, 200)).length, 95);
  assert.equal(one.queries.length, 1, "a list that fits one page is read once");
});
