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
const i18n = createInstance();
await i18n.use(initReactI18next).init({ lng: "en", defaultNS: "nodes", interpolation: { escapeValue: false }, resources: { en: { nodes: en } } });

const { cleanup, render, screen } = await import("@testing-library/react");
const { default: TopologyGraph } = await import("../src/components/TopologyGraph.tsx");

afterEach(() => cleanup());

// A node's topology as GET /api/v1/nodes/{uuid} serves it (dto.NodeTopology):
// snake_case keys, numa_groups keyed by the NUMA node as a JSON string. Two
// NVLink pairs on two NUMA nodes, SYS across them.
const link = (raw: string, cls: number, tier: string, bonds = 0) => ({ raw, class: cls, nvlink_bonds: bonds, tier });
const self = link("X", 7, "self");
const nv = link("NV12", 6, "fast", 12);
const sys = link("SYS", 1, "cross_cpu");
const wire = JSON.parse(JSON.stringify({
	gpus: [
		{ index: 0, cpu_affinity: "0-23", numa_node: 0 },
		{ index: 1, cpu_affinity: "0-23", numa_node: 0 },
		{ index: 2, cpu_affinity: "24-47", numa_node: 1 },
		{ index: 3, cpu_affinity: "24-47", numa_node: 1 },
	],
	matrix: [
		[self, nv, sys, sys],
		[nv, self, sys, sys],
		[sys, sys, self, nv],
		[sys, sys, nv, self],
	],
	fast_cliques: [[0, 1], [2, 3]],
	nvlink_cliques: [[0, 1], [2, 3]],
	numa_groups: { 0: [0, 1], 1: [2, 3] },
})) as Topology;

test("the topology graph reads the snake_case wire topology: GPUs, NUMA groups and NVLink pairs", () => {
	render(<I18nextProvider i18n={i18n}><TopologyGraph topology={wire} /></I18nextProvider>);
	assert.ok(screen.getByText("GPU 4"));
	assert.ok(screen.getByText("NUMA 2"));
	assert.ok(screen.getByText("High-speed links 2"));
	assert.equal(screen.getAllByText("NV12").length, 2, "each NVLink pair is labelled with its bond count");
});

test("a topology with no GPUs, or none at all, says nothing was collected", () => {
	const { unmount } = render(<I18nextProvider i18n={i18n}><TopologyGraph topology={{ ...wire, gpus: [] }} /></I18nextProvider>);
	assert.ok(screen.getByText(en.topology.empty));
	unmount();
	render(<I18nextProvider i18n={i18n}><TopologyGraph /></I18nextProvider>);
	assert.ok(screen.getByText(en.topology.empty));
});

test("a link the server classes fast is drawn fast under its own name, whatever the vendor calls it", () => {
	const xl = link("XL", 6, "fast");
	const node = link("NODE", 3, "host");
	const kunlun = JSON.parse(JSON.stringify({
		gpus: [
			{ index: 0, cpu_affinity: "0-15", numa_node: 0 },
			{ index: 1, cpu_affinity: "0-15", numa_node: 0 },
			{ index: 2, cpu_affinity: "0-15", numa_node: 0 },
		],
		matrix: [
			[self, xl, node],
			[xl, self, node],
			[node, node, self],
		],
		fast_cliques: [[0, 1]],
		numa_groups: { 0: [0, 1, 2] },
	})) as Topology;
	render(<I18nextProvider i18n={i18n}><TopologyGraph topology={kunlun} /></I18nextProvider>);
	assert.ok(screen.getByText("High-speed links 1"));
	assert.ok(screen.getByText("XL"));
});

test("a topology of NUMA nodes alone still groups the cards by NUMA node", () => {
	const numaOnly = JSON.parse(JSON.stringify({
		gpus: [
			{ index: 0, cpu_affinity: "", numa_node: 0 },
			{ index: 1, cpu_affinity: "", numa_node: 1 },
		],
		matrix: [],
		numa_groups: { 0: [0], 1: [1] },
	})) as Topology;
	render(<I18nextProvider i18n={i18n}><TopologyGraph topology={numaOnly} /></I18nextProvider>);
	assert.ok(screen.getByText("NUMA 0"));
	assert.ok(screen.getByText("NUMA 1"));
	assert.ok(screen.getByText("High-speed links 0"));
});

// The 950DT report lists one eight-card UB clique across NUMA 1 and 3.
test("a cross-NUMA clique leaves each NUMA heading clear", () => {
	const ids = Array.from({ length: 8 }, (_, i) => i);
	const topology = {
		gpus: ids.map(index => ({ index, cpu_affinity: "", numa_node: index < 4 ? 3 : 1 })),
		matrix: ids.map(a => ids.map(b => a === b ? self : link("UB", 6, "fast"))),
		fast_cliques: [ids], nvlink_cliques: [], numa_groups: { 1: ids.slice(4), 3: ids.slice(0, 4) },
	} as Topology;
	const { container } = render(<I18nextProvider i18n={i18n}><TopologyGraph topology={topology} highlight={{ gpus: [2], numa: [3], links: [[0, 4]] }} /></I18nextProvider>);
	assert.equal(container.querySelectorAll("svg path[d^='M ']").length, 28, "all links retained");
	const bands = Array.from(container.querySelectorAll('rect[stroke-dasharray="4 4"]'));
	assert.ok(bands.length > 0, "clique still visible");
	for (const name of ["NUMA 1", "NUMA 3"]) {
		const y = Number(screen.getByText(name).closest("text")?.getAttribute("y"));
		assert.ok(y > 0 && bands.every(b => {
			const top = Number(b.getAttribute("y"));
			return top > y + 4 || top + Number(b.getAttribute("height")) < y - 12;
		}), name + " stays outside clique shading");
	}
});

test("the second clique label clears the preceding card row within one NUMA group", () => {
	const ids = Array.from({ length: 8 }, (_, i) => i);
	const topology = {
		gpus: ids.map(index => ({ index, cpu_affinity: "", numa_node: 0 })),
		matrix: ids.map(a => ids.map(b => a === b ? self : link("UB", 6, "fast"))),
		fast_cliques: [ids.slice(0, 4), ids.slice(4)], nvlink_cliques: [], numa_groups: { 0: ids },
	} as Topology;
	render(<I18nextProvider i18n={i18n}><TopologyGraph topology={topology} /></I18nextProvider>);
	const labels = screen.getAllByText("4-GPU clique");
	assert.equal(labels.length, 2);
	const first = screen.getByText("GPU0", { selector: "text" }).closest("g")?.querySelector("rect");
	const bottom = Number(first?.getAttribute("y")) + Number(first?.getAttribute("height"));
	const secondTop = Number(labels[1].getAttribute("y")) - Number(labels[1].getAttribute("font-size"));
	assert.ok(bottom > 0 && secondTop > bottom, "reserve space above the second row");
});
