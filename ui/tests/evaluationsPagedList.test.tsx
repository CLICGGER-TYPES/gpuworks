import assert from "node:assert/strict";
import { after, afterEach, beforeEach, test } from "node:test";
import React from "react";
import { I18nextProvider } from "react-i18next";
import { createI18n, dom } from "./helpers/dom.ts";
import { trackMessageChannels } from "./helpers/trackedMessageChannels.ts";
import { benchmarkRunsPage } from "./helpers/listPage.ts";
import type { BenchmarkMeta, BenchmarkRun, ListQuery } from "../src/api";

// The evaluations list is one page of the runs, as GET /api/v1/benchmarks
// answers it: the page and the status filter are the server's, the total
// counts every match, and a filter that matches nothing is worded as such
// instead of as "no evaluations yet".

const closeChannels = trackMessageChannels();
Object.defineProperty(dom.window.document, "hidden", { value: false, configurable: true });
Object.defineProperty(globalThis, "localStorage", { value: dom.window.localStorage, configurable: true });
class Events { addEventListener() {} removeEventListener() {} close() {} }
Object.defineProperty(globalThis, "EventSource", { value: Events, configurable: true });
const { i18n, locale } = await createI18n(["evaluations"]);
const { cleanup, fireEvent, render, screen, waitFor, within } = await import("@testing-library/react");
const userEvent = (await import("@testing-library/user-event")).default;
const { MemoryRouter, Route, Routes } = await import("react-router-dom");
const { api } = await import("../src/api.ts");
const { default: EvaluationsPage } = await import("../src/pages/EvaluationsPage.tsx");

const e = locale.evaluations;
const meta = {
	modes: [{ value: "grid", label: { en: "Parameter scan", zh: "参数扫描" }, description: { en: "d", zh: "d" } }],
	statuses: [
		{ value: "running", label: { en: "Running", zh: "运行中" }, color: "blue" },
		{ value: "done", label: { en: "Done", zh: "完成" }, color: "green" },
		{ value: "failed", label: { en: "Failed", zh: "失败" }, color: "red" },
	],
	conflict_kinds: [],
	queue_max_wait_s: 86400,
	mode_defaults: { grid: { concurrency: [1], isl: [128], osl: [128], requests_per_point_multiplier: 10 } },
	datasets: [{ value: "random", label: { en: "Random", zh: "随机" } }],
	sla_constraints: [],
	detail_cap_mb: { default: 20, min: 1, max: 50 },
	load_defaults: { warmup_requests: 1, max_warmup_requests: 1000, request_timeout_s: 600, min_request_timeout_s: 10, max_request_timeout_s: 7200, burstiness: 1, point_duration_s: 60, min_point_duration_s: 5, max_point_duration_s: 3600, min_open_loop_requests: 20, max_request_rate: 10000, max_request_rates: 32, max_burstiness: 100, max_in_flight: 100000, ignore_eos: true, ignore_eos_datasets: ["random", "agentic"] },
	tokenizer_schemes: { huggingface: "hf", modelscope: "ms" },
	agentic_presets: [],
	agentic_defaults: { preset: "agentic-80k-v1", turns: 13, subsequent_turn_input_tokens: 753, output_tokens: 220, seed: 42, concurrency: [1], sessions_per_point: { "1": 4 }, sessions_per_concurrency: 2, min_sessions_per_point: 4 },
	dataset_profiles: {},
	objectives: [{ value: "output_tps", label: { en: "Output", zh: "输出" } }],
} as unknown as BenchmarkMeta;

// 45 ended runs, newest first as the server lists them: ids 45..1, every
// fifth failed.
const runs = Array.from({ length: 45 }, (_, index) => {
	const id = 45 - index;
	return {
		id, name: `run-${id}`, target_kind: "external", base_url: "http://endpoint.test", model: "m", load_origin: "server", num_gpus: 0, mode: "grid",
		dataset: { kind: "random" }, search: {}, keep_detail: false, detail_cap_mb: 20, created_at: "2026-12-04T08:00:00Z", queue_wait_ms: null,
		state: id % 5 === 0 ? "failed" : "done", can_cancel: false, can_delete: true, ended: true,
	} as unknown as BenchmarkRun;
});

const originals = { ...api };
let queries: ListQuery[] = [];
function serve(all: BenchmarkRun[]) {
	api.benchmarksPage = async (query) => { queries.push({ ...query }); return benchmarkRunsPage(all, query); };
	api.benchmarkMeta = async () => meta;
}
beforeEach(() => { localStorage.clear(); queries = []; });
afterEach(() => { cleanup(); Object.assign(api, originals); });
after(() => closeChannels());

function mount() {
	render(
		<I18nextProvider i18n={i18n}>
			<MemoryRouter initialEntries={["/evaluations"]}>
				<Routes><Route path="/evaluations" element={<EvaluationsPage />} /></Routes>
			</MemoryRouter>
		</I18nextProvider>,
	);
	return userEvent.setup({ document: dom.window.document });
}
const shown = () => screen.getAllByRole("button", { name: /^run-\d+$/ }).map((button) => button.textContent);

test("the list reads one page, counts every run, and asks the server for the next page", async () => {
	serve(runs);
	mount();
	await screen.findByRole("button", { name: "run-45" });
	assert.deepEqual(queries[0], { state: [], page: 1, page_size: 20 });
	assert.deepEqual(shown(), runs.slice(0, 20).map((run) => run.name));
	// The total is the server's count of every run, not the rows on the page.
	assert.ok(screen.getByText("45 items"));
	fireEvent.click(screen.getByRole("button", { name: "Next page" }));
	await screen.findByRole("button", { name: "run-25" });
	assert.deepEqual(queries.at(-1), { state: [], page: 2, page_size: 20 });
	assert.deepEqual(shown(), runs.slice(20, 40).map((run) => run.name));
});

test("the status filter is the server's: it finds runs on other pages and starts again at page one", async () => {
	serve(runs);
	const user = mount();
	await screen.findByRole("button", { name: "run-45" });
	fireEvent.click(screen.getByRole("button", { name: "Next page" }));
	await screen.findByRole("button", { name: "run-25" });
	await user.click(screen.getByRole("button", { name: `Filter by ${e.list.column.status}` }));
	await user.click(await screen.findByRole("checkbox", { name: "Failed" }));
	await waitFor(() => assert.deepEqual(queries.at(-1), { state: ["failed"], page: 1, page_size: 20 }));
	// Failed runs from every page of the unfiltered list, and their count.
	await waitFor(() => assert.deepEqual(shown(), ["run-45", "run-40", "run-35", "run-30", "run-25", "run-20", "run-15", "run-10", "run-5"]));
	assert.ok(screen.getByText("9 items"));
});

test("a filter nothing matches says so and can be cleared; it is not the first-run empty state", async () => {
	serve(runs);
	const user = mount();
	await screen.findByRole("button", { name: "run-45" });
	await user.click(screen.getByRole("button", { name: `Filter by ${e.list.column.status}` }));
	await user.click(await screen.findByRole("checkbox", { name: "Running" }));
	assert.ok(await screen.findByText(e.list.emptyFiltered));
	assert.equal(screen.queryByText(e.list.empty), null);
	await user.keyboard("{Escape}");
	await user.click(screen.getByRole("button", { name: "Clear filters" }));
	await screen.findByRole("button", { name: "run-45" });
	assert.deepEqual(queries.at(-1), { state: [], page: 1, page_size: 20 });
});

test("with no run at all the page offers the questions to start from", async () => {
	serve([]);
	mount();
	assert.ok(await screen.findByText(e.list.empty));
	assert.ok(screen.getByText("Parameter scan"));
	assert.equal(screen.queryByRole("button", { name: "Next page" }), null);
});

test("a failed read shows the error with a retry that reads the page again", async () => {
	let fail = true;
	api.benchmarkMeta = async () => meta;
	api.benchmarksPage = async (query) => {
		queries.push({ ...query });
		if (fail) throw new Error("boom");
		return benchmarkRunsPage(runs, query);
	};
	const user = mount();
	assert.ok(await screen.findByText(e.list.loadFailed));
	assert.ok(screen.getByText("boom"));
	fail = false;
	await user.click(screen.getByRole("button", { name: /Retry/ }));
	await screen.findByRole("button", { name: "run-45" });
});

test("a spinner shows until the first page answers, and neither the empty state nor a table before it", async () => {
	let release!: () => void;
	const gate = new Promise<void>((resolve) => { release = resolve; });
	api.benchmarkMeta = async () => meta;
	api.benchmarksPage = async (query) => { await gate; return benchmarkRunsPage(runs, query); };
	mount();
	await waitFor(() => assert.ok(document.querySelector('.ant-spin[aria-busy="true"]')));
	// Not knowing yet is neither "no evaluations" nor an empty table.
	assert.equal(screen.queryByText(e.list.empty), null);
	assert.equal(screen.queryByRole("table"), null);
	assert.equal(screen.queryByRole("button", { name: "Next page" }), null);
	release();
	await screen.findByRole("button", { name: "run-45" });
	assert.equal(document.querySelector(".ant-spin"), null);
});

test("paging and the status filter work from the keyboard", async () => {
	serve(runs);
	const user = mount();
	await screen.findByRole("button", { name: "run-45" });
	// The pager: focus Next page and press Enter, then Previous page with Space.
	screen.getByRole("button", { name: "Next page" }).focus();
	await user.keyboard("{Enter}");
	await screen.findByRole("button", { name: "run-25" });
	assert.deepEqual(queries.at(-1), { state: [], page: 2, page_size: 20 });
	screen.getByRole("button", { name: "Previous page" }).focus();
	await user.keyboard(" ");
	await screen.findByRole("button", { name: "run-45" });
	assert.deepEqual(queries.at(-1), { state: [], page: 1, page_size: 20 });
	// The filter: open it with Enter, tick Failed with Space, close with Escape.
	screen.getByRole("button", { name: `Filter by ${e.list.column.status}` }).focus();
	await user.keyboard("{Enter}");
	(await screen.findByRole("checkbox", { name: "Failed" })).focus();
	await user.keyboard(" ");
	await waitFor(() => assert.deepEqual(queries.at(-1), { state: ["failed"], page: 1, page_size: 20 }));
	await user.keyboard("{Escape}");
	await waitFor(() => assert.equal(screen.queryByRole("checkbox", { name: "Failed" }), null));
	assert.deepEqual(shown().slice(0, 2), ["run-45", "run-40"]);
	// A run's name is a button: Enter opens it (the route changes away from the list).
	screen.getByRole("button", { name: "run-45" }).focus();
	await user.keyboard("{Enter}");
	await waitFor(() => assert.equal(screen.queryByRole("button", { name: "run-45" }), null));
});
