import assert from "node:assert/strict";
import fs from "node:fs";
import { afterEach, test } from "node:test";
import { JSDOM } from "jsdom";
import React from "react";
import { createInstance } from "i18next";
import { I18nextProvider, initReactI18next } from "react-i18next";
import type { Topology } from "../src/api.ts";

const dom = new JSDOM("<!doctype html><html><body></body></html>", { url: "http://localhost/" });
for (const name of ["window", "document", "navigator", "HTMLElement", "SVGElement", "Element", "Node", "MutationObserver", "ShadowRoot"] as const) {
	Object.defineProperty(globalThis, name, { value: dom.window[name], configurable: true });
}
Object.defineProperty(globalThis, "getComputedStyle", { value: (element: Element) => dom.window.getComputedStyle(element), configurable: true });
Object.defineProperty(dom.window, "matchMedia", { configurable: true, value: () => ({ matches: false, addListener() {}, removeListener() {}, addEventListener() {}, removeEventListener() {}, dispatchEvent: () => false }) });

const en = JSON.parse(fs.readFileSync(new URL("../src/i18n/locales/en/nodes.json", import.meta.url), "utf8"));
const common = JSON.parse(fs.readFileSync(new URL("../src/i18n/locales/en/common.json", import.meta.url), "utf8"));
const i18n = createInstance();
await i18n.use(initReactI18next).init({ lng: "en", defaultNS: "nodes", interpolation: { escapeValue: false }, resources: { en: { nodes: en, common } } });

const { cleanup, render, screen, within } = await import("@testing-library/react");
const { default: TopologyMatrix, TopologySpreadNotice } = await import("../src/components/TopologyMatrix.tsx");
const { default: TopologyGraph } = await import("../src/components/TopologyGraph.tsx");

afterEach(() => cleanup());

// Wire topologies as GET /api/v1/nodes/{uuid} serves them (dto.NodeTopology),
// tier and spread decided by the server.
const link = (raw: string, cls: number, tier: string) => ({ raw, class: cls, nvlink_bonds: 0, tier });
const self = link("X", 7, "self");
const pix = link("PIX", 5, "switch");
const node = link("NODE", 3, "host");
const sys = link("SYS", 1, "cross_cpu");
const gpus = (numa: number[]) => numa.map((n, index) => ({ index, cpu_affinity: "", numa_node: n }));

// Three cards under CPU 0, the fourth under CPU 1.
const threePlusOne = JSON.parse(JSON.stringify({
	gpus: gpus([0, 0, 0, 1]),
	matrix: [[self, pix, node, sys], [pix, self, node, sys], [node, node, self, sys], [sys, sys, sys, self]],
	fast_cliques: null, nvlink_cliques: null, numa_groups: { 0: [0, 1, 2], 1: [3] },
	spread: { numa: [{ numa: 0, gpus: [0, 1, 2] }, { numa: 1, gpus: [3] }], cross_cpu_pairs: [[0, 3], [1, 3], [2, 3]] },
})) as Topology;

// Four cards under one CPU in two PCIe-switch pairs.
const oneSocket = JSON.parse(JSON.stringify({
	gpus: gpus([1, 1, 1, 1]),
	matrix: [[self, pix, node, node], [pix, self, node, node], [node, node, self, pix], [node, node, pix, self]],
	fast_cliques: null, nvlink_cliques: null, numa_groups: { 1: [0, 1, 2, 3] },
	spread: { numa: [{ numa: 1, gpus: [0, 1, 2, 3] }], cross_cpu_pairs: [] },
})) as Topology;

const wrap = (node: React.ReactNode) => <I18nextProvider i18n={i18n}>{node}</I18nextProvider>;

test("cards across CPUs: the notice names the pairs, the next step and where each card sits", () => {
	render(wrap(<TopologySpreadNotice topology={threePlusOne} />));
	const alert = screen.getByRole("alert");
	assert.ok(within(alert).getByText("GPUs 0–3, 1–3, 2–3 talk across CPUs; for multi-GPU parallelism, pick cards on one NUMA node"));
	assert.ok(within(alert).getByText("NUMA 0: GPU 0, 1, 2 · NUMA 1: GPU 3"));
});

test("cards under one CPU raise no notice", () => {
	render(wrap(<TopologySpreadNotice topology={oneSocket} />));
	assert.equal(screen.queryByRole("alert"), null);
	render(wrap(<TopologySpreadNotice topology={undefined} />));
	assert.equal(screen.queryByRole("alert"), null);
});

test("the link matrix shows every pair's raw link and names the tiers present in its legend", () => {
	render(wrap(<TopologyMatrix topology={threePlusOne} />));
	const table = screen.getByRole("table", { name: "Links between cards" });
	const rows = within(table).getAllByRole("row");
	assert.equal(rows.length, 5, "a header row and one row per card");
	assert.deepEqual(within(rows[4]).getAllByRole("cell").map((cell) => cell.textContent), ["SYS", "SYS", "SYS", "—"]);
	assert.equal(within(rows[4]).getAllByRole("cell")[0].getAttribute("title"), "Across CPUs");
	for (const name of ["Through a PCIe switch", "Through the CPU's PCIe host bridge", "Across CPUs"]) assert.ok(screen.getByText(name), name);
	assert.equal(screen.queryByText("High-speed link"), null, "a tier no pair has is not in the legend");
});

test("the graph header says whether the cards cross CPUs, and names the PCIe-switch pairs", () => {
	const { unmount } = render(wrap(<TopologyGraph topology={threePlusOne} />));
	assert.ok(screen.getByText("Cross-CPU pairs 3"));
	unmount();
	render(wrap(<TopologyGraph topology={oneSocket} />));
	assert.ok(screen.getByText("No cross-CPU links"));
	assert.equal(screen.getAllByText("PIX").length, 2, "each switch pair is labelled");
});

test("a topology without a matrix (only the cards' NUMA nodes) shows no link table", () => {
	const numaOnly = JSON.parse(JSON.stringify({
		gpus: gpus([0, 1]), matrix: [], fast_cliques: null, nvlink_cliques: null, numa_groups: { 0: [0], 1: [1] },
		spread: { numa: [{ numa: 0, gpus: [0] }, { numa: 1, gpus: [1] }], cross_cpu_pairs: [] },
	})) as Topology;
	render(wrap(<TopologyMatrix topology={numaOnly} />));
	assert.equal(screen.queryByRole("table"), null);
});

test("Ascend 950DT UB links follow server tier=fast in both the graph and matrix", () => {
	const ub = link("UB", 6, "fast");
	const ubMesh = JSON.parse(JSON.stringify({
		gpus: gpus([-1, -1, -1]),
		matrix: [[self, ub, ub], [ub, self, ub], [ub, ub, self]],
		fast_cliques: [[0, 1, 2]], nvlink_cliques: [[0, 1, 2]], numa_groups: {},
		spread: { numa: [], cross_cpu_pairs: [] },
	})) as Topology;
	render(wrap(<>
		<TopologySpreadNotice topology={ubMesh} />
		<TopologyGraph topology={ubMesh} />
		<TopologyMatrix topology={ubMesh} />
	</>));
	assert.equal(screen.queryByRole("alert"), null);
	assert.ok(screen.getByText("High-speed links 3"));
	assert.ok(screen.getAllByText("UB").length >= 9, "3 graph edge labels plus 6 matrix cells");
	assert.equal(screen.getAllByText("High-speed link").length, 2, "both graph and matrix legends show fast links");
});

test("Moore Threads MT4, MPB, and NODE links follow server tiers in graph and matrix", () => {
	const mt4 = link("MT4", 6, "fast");
	const mpb = link("MPB", 4, "switch");
	const node = link("NODE", 3, "host");
	const musaHost = JSON.parse(JSON.stringify({
		gpus: gpus([0, 0, 0]),
		matrix: [[self, mt4, mpb], [mt4, self, node], [mpb, node, self]],
		fast_cliques: [[0, 1]], nvlink_cliques: [[0, 1]], numa_groups: { 0: [0, 1, 2] },
		spread: { numa: [{ numa: 0, gpus: [0, 1, 2] }], cross_cpu_pairs: [] },
	})) as Topology;
	render(wrap(<>
		<TopologySpreadNotice topology={musaHost} />
		<TopologyGraph topology={musaHost} />
		<TopologyMatrix topology={musaHost} />
	</>));
	assert.equal(screen.queryByRole("alert"), null);
	assert.ok(screen.getByText("High-speed links 1"));
	assert.ok(screen.getAllByText("MT4").length >= 3, "1 graph edge label plus 2 matrix cells");
	assert.ok(screen.getAllByText("MPB").length >= 3, "1 graph edge label plus 2 matrix cells");
	assert.equal(screen.getAllByText("NODE").length, 2);
});
