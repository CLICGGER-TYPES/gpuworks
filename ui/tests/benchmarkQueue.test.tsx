import assert from "node:assert/strict";
import fs from "node:fs";
import { afterEach, test } from "node:test";
import { JSDOM } from "jsdom";
import React from "react";
import { createInstance } from "i18next";
import { I18nextProvider, initReactI18next } from "react-i18next";

// The console's side of the benchmark queue (ADR 0124 decision 9): the list
// says where a queued run stands and what it waits for, the detail shows the
// run's lifecycle with the observed wait, and what the user may do with a run
// (cancel, delete) is the server's can_cancel / can_delete, and whether it
// ended is the server's ended, not the state.

const dom = new JSDOM("<!doctype html><html><body></body></html>", { url: "http://localhost/" });
for (const name of ["window", "document", "navigator", "HTMLElement", "HTMLInputElement", "SVGElement", "Element", "Node", "MutationObserver", "ShadowRoot", "Document", "KeyboardEvent", "HTMLBodyElement"] as const) {
	Object.defineProperty(globalThis, name, { value: dom.window[name], configurable: true });
}
Object.defineProperty(globalThis, "localStorage", { value: dom.window.localStorage, configurable: true });
Object.defineProperty(globalThis, "getComputedStyle", { value: (element: Element) => dom.window.getComputedStyle(element), configurable: true });
Object.defineProperty(dom.window, "matchMedia", { configurable: true, value: () => ({ matches: false, addListener() {}, removeListener() {}, addEventListener() {}, removeEventListener() {}, dispatchEvent: () => false }) });
Object.defineProperty(globalThis, "ResizeObserver", { value: class { observe() {} unobserve() {} disconnect() {} }, configurable: true });
Object.defineProperties(dom.window.HTMLElement.prototype, {
	attachEvent: { configurable: true, value() {} },
	detachEvent: { configurable: true, value() {} },
});
// echarts needs a 2d context JSDOM cannot provide.
const anyContext = new Proxy(function () {} as never, {
	get: (_target: never, prop: string | symbol) => {
		if (prop === "canvas") return { width: 300, height: 200, style: {} };
		if (prop === "dpr") return 1;
		if (prop === "measureText") return () => ({ width: 10 });
		return anyContext;
	},
	set: () => true,
	apply: () => anyContext,
});
dom.window.HTMLCanvasElement.prototype.getContext = () => anyContext as CanvasRenderingContext2D;
class Events { addEventListener() {} removeEventListener() {} close() {} }
Object.defineProperty(globalThis, "EventSource", { value: Events, configurable: true });
class ShimPort {
	onmessage: ((ev: { data: unknown }) => void) | null = null;
	postMessage(data: unknown) { setTimeout(() => this.onmessage?.({ data }), 0); }
}
Object.defineProperty(globalThis, "MessageChannel", { value: class { port1 = new ShimPort(); port2 = new ShimPort(); }, configurable: true });

const read = (name: string) => JSON.parse(fs.readFileSync(new URL(`../src/i18n/locales/en/${name}.json`, import.meta.url), "utf8"));
const evaluations = read("evaluations");
const i18n = createInstance();
await i18n.use(initReactI18next).init({
	lng: "en",
	fallbackLng: "en",
	resources: { en: { evaluations, common: read("common") } },
	defaultNS: "evaluations",
	interpolation: { escapeValue: false },
});

const { MemoryRouter, Route, Routes } = await import("react-router-dom");
const { cleanup, fireEvent, render, screen, waitFor, within } = await import("@testing-library/react");
const { api } = await import("../src/api.ts");
const { default: EvaluationsPage } = await import("../src/pages/EvaluationsPage.tsx");
const { default: EvaluationDetailPage } = await import("../src/pages/evaluations/EvaluationDetailPage.tsx");
import type { BenchmarkMeta, BenchmarkRun } from "../src/api";
import { benchmarkRunsPage } from "./helpers/listPage.ts";

const meta = {
	modes: [{ value: "saturation", label: { en: "Saturation", zh: "饱和" }, description: { en: "d", zh: "d" } }],
	statuses: [
		{ value: "queued", label: { en: "Queued", zh: "排队中" }, color: "purple" },
		{ value: "running", label: { en: "Running", zh: "运行中" }, color: "blue" },
		{ value: "done", label: { en: "Done", zh: "完成" }, color: "green" },
		{ value: "canceled", label: { en: "Canceled", zh: "已取消" }, color: "default" },
	],
	conflict_kinds: [
		{ value: "load_origin", label: { en: "Same load origin", zh: "发压位置相同" }, description: { en: "d", zh: "d" } },
		{ value: "target_node", label: { en: "Same target node", zh: "目标节点相同" }, description: { en: "d", zh: "d" } },
	],
	queue_max_wait_s: 86400,
	mode_defaults: { saturation: { concurrency: [1], max_concurrency: 8, isl: [128], osl: [128], requests_per_point_multiplier: 10, min_throughput_gain: 0.05, objective: "output_tps" } },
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

const base = {
	target_kind: "external", base_url: "http://endpoint.test", model: "m", load_origin: "server", num_gpus: 0, mode: "saturation",
	dataset: { kind: "random" }, search: {}, keep_detail: false, detail_cap_mb: 20, created_at: "2026-12-04T08:00:00Z", queue_wait_ms: null,
};
const queued = {
	...base, id: 21, name: "waiting run", state: "queued", can_cancel: true, can_delete: false, ended: false,
	queue: { position: 2, blockers: [{ run_id: 7, run_name: "holder", kind: "load_origin" }, { run_id: 9, run_name: "", kind: "target_node" }], expires_at: "2026-12-05T08:00:00Z" },
} as unknown as BenchmarkRun;
const done = {
	...base, id: 22, name: "finished run", state: "done", can_cancel: false, can_delete: true, ended: true,
	admitted_at: "2026-12-04T08:01:30.500Z", queue_wait_ms: 90_500, started_at: "2026-12-04T08:01:31Z", ended_at: "2026-12-04T08:05:00Z",
} as unknown as BenchmarkRun;
// A run from before admission was recorded: no admission, wait unknown.
const legacy = { ...base, id: 23, name: "old run", state: "done", can_cancel: false, can_delete: true, ended: true, started_at: "2026-12-04T08:00:01Z", ended_at: "2026-12-04T08:02:00Z" } as unknown as BenchmarkRun;
const expired = {
	...base, id: 24, name: "expired run", state: "canceled", can_cancel: false, can_delete: true, ended: true, ended_at: "2026-12-05T08:00:00Z",
	error: "BENCHMARK_QUEUE_EXPIRED", failure: { code: "BENCHMARK_QUEUE_EXPIRED", params: { waited_s: 86400 }, message: "waited 86400 s" },
} as unknown as BenchmarkRun;

const originals = { ...api };
let canceled: number[] = [];
function stubApi(runs: BenchmarkRun[], detail?: BenchmarkRun | (() => Promise<BenchmarkRun>)) {
	canceled = [];
	api.benchmarksPage = async (query) => benchmarkRunsPage(runs, query);
	api.benchmarkMeta = async () => meta;
	api.benchmark = typeof detail === "function" ? detail : async () => detail ?? runs[0];
	api.benchmarkCurve = async () => ({ points: [] }) as never;
	api.cancelBenchmark = (async (id: number) => { canceled.push(id); return {}; }) as never;
}
afterEach(() => { cleanup(); Object.assign(api, originals); });

const wrap = (path: string, element: React.ReactElement, route = "/evaluations") => render(
	<I18nextProvider i18n={i18n}>
		<MemoryRouter initialEntries={[path]}>
			<Routes><Route path={route} element={element} /></Routes>
		</MemoryRouter>
	</I18nextProvider>,
);

const rowOf = async (name: string) => (await screen.findByRole("button", { name })).closest("tr") as HTMLElement;

test("the list says where a queued run stands and what it waits for", async () => {
	stubApi([queued, done]);
	wrap("/evaluations", <EvaluationsPage />);
	const row = await rowOf("waiting run");
	assert.ok(within(row).getByText("Queued"), "the status is the server's queued label");
	// Blockers are named as the server listed them; an unnamed run by its id.
	const text = within(row).getByText("#2 · waiting for holder, #9");
	fireEvent.focus(text);
	const tip = await screen.findByRole("tooltip");
	assert.match(tip.textContent || "", /holder \(Same load origin\)/);
	assert.match(tip.textContent || "", /#9 \(Same target node\)/);
	// A finished run has no queue text.
	const finished = await rowOf("finished run");
	assert.equal(within(finished).queryByText(/waiting for/), null);
});

test("delete follows the server's can_delete, not the run's state", async () => {
	// A done run the server says cannot be deleted, and a queued one it says
	// can: the buttons follow the flags.
	stubApi([{ ...queued, can_delete: true } as BenchmarkRun, { ...done, can_delete: false } as BenchmarkRun]);
	wrap("/evaluations", <EvaluationsPage />);
	const deleteIn = async (name: string) => within(await rowOf(name)).getByRole("button", { name: "Delete" });
	assert.equal((await deleteIn("waiting run")).hasAttribute("disabled"), false);
	assert.equal((await deleteIn("finished run")).hasAttribute("disabled"), true);
});

test("an empty list still renders without queue text", async () => {
	stubApi([]);
	wrap("/evaluations", <EvaluationsPage />);
	await screen.findByText(evaluations.list.empty);
	assert.equal(screen.queryByText(/waiting for/), null);
});

test("a queued run's detail shows its place, its lifecycle so far, and can be canceled", async () => {
	stubApi([queued]);
	wrap("/evaluations/21", <EvaluationDetailPage />, "/evaluations/:id");
	await screen.findByText("Queued · Position 2");
	assert.ok(screen.getByText(/Starts by itself once holder, #9 ends\./));
	const lifecycle = await screen.findByRole("list", { name: "Run lifecycle" });
	const steps = within(lifecycle).getAllByRole("listitem").map((step) => step.textContent);
	assert.equal(steps.length, 4);
	assert.match(steps[0] || "", /^Created2026-12-04 \d\d:00:00$/);
	// Steps not reached yet are ahead, not "not recorded", while the run is open.
	assert.deepEqual(steps.slice(1), ["Admitted—", "Started—", "Ended—"]);
	fireEvent.click(screen.getByRole("button", { name: /Cancel/ }));
	fireEvent.click(await screen.findByRole("button", { name: /^OK$/ }));
	await waitFor(() => assert.deepEqual(canceled, [21]));
});

test("an ended run shows the observed wait, its clock in the ⓘ, and no cancel", async () => {
	stubApi([done]);
	wrap("/evaluations/22", <EvaluationDetailPage />, "/evaluations/:id");
	const lifecycle = await screen.findByRole("list", { name: "Run lifecycle" });
	const wait = within(lifecycle).getByText("Queued 1 min 30 s");
	// Where the number comes from is the ⓘ's, not the page's (docs/dev/ui.md "Never inline").
	assert.equal(within(lifecycle).queryByText(/observed|clock/), null);
	within(wait).getByRole("button").focus();
	assert.equal((await screen.findByRole("tooltip")).textContent, evaluations.lifecycle.observedWaitHelp);
	assert.deepEqual(within(lifecycle).getAllByRole("listitem").map((step) => step.getAttribute("data-recorded")), ["true", "true", "true", "true"]);
	assert.equal(screen.queryByRole("button", { name: /Cancel/ }), null);
});

test("a run with no admission recorded says so and claims no wait", async () => {
	stubApi([legacy]);
	wrap("/evaluations/23", <EvaluationDetailPage />, "/evaluations/:id");
	const lifecycle = await screen.findByRole("list", { name: "Run lifecycle" });
	const admitted = within(lifecycle).getAllByRole("listitem")[1];
	assert.equal(admitted.textContent, "AdmittedNot recorded");
	assert.equal(within(lifecycle).queryByText(/observed/), null);
});

test("a run canceled because its wait ran out says why", async () => {
	stubApi([expired]);
	wrap("/evaluations/24", <EvaluationDetailPage />, "/evaluations/:id");
	await screen.findByText(evaluations.utility.verdict.canceledTitle);
	assert.ok(screen.getByText(evaluations.benchmarkError.BENCHMARK_QUEUE_EXPIRED.replace("{{waited_s}}", "86400")));
});

test("the detail shows a spinner while loading and an error when the run cannot be read", async () => {
	let release: (run: BenchmarkRun) => void = () => {};
	stubApi([queued], () => new Promise<BenchmarkRun>((resolve) => { release = resolve; }));
	wrap("/evaluations/21", <EvaluationDetailPage />, "/evaluations/:id");
	await waitFor(() => assert.ok(document.querySelector(".ant-spin")));
	assert.equal(screen.queryByRole("list", { name: "Run lifecycle" }), null);
	release(queued);
	await screen.findByRole("list", { name: "Run lifecycle" });
	cleanup();
	stubApi([queued], async () => { throw new Error("run 21 is gone"); });
	wrap("/evaluations/21", <EvaluationDetailPage />, "/evaluations/:id");
	await screen.findByText(evaluations.detail.loadFailed);
	assert.ok(screen.getByText("run 21 is gone"));
	assert.equal(screen.queryByRole("list", { name: "Run lifecycle" }), null);
});
