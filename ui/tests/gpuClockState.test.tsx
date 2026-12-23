import assert from "node:assert/strict";
import fs from "node:fs";
import { afterEach, test } from "node:test";
import { JSDOM } from "jsdom";
import React from "react";
import { createInstance } from "i18next";
import { I18nextProvider, initReactI18next } from "react-i18next";
import type { GPUClocks } from "../src/api.ts";

const dom = new JSDOM("<!doctype html><html><body></body></html>", { url: "http://localhost/" });
for (const name of ["window", "document", "navigator", "HTMLElement", "SVGElement", "Element", "Node", "MutationObserver", "ShadowRoot"] as const) {
	Object.defineProperty(globalThis, name, { value: dom.window[name], configurable: true });
}
Object.defineProperty(globalThis, "getComputedStyle", { value: (element: Element) => dom.window.getComputedStyle(element), configurable: true });

const zh = JSON.parse(fs.readFileSync(new URL("../src/i18n/locales/zh/gpus.json", import.meta.url), "utf8"));
const i18n = createInstance();
await i18n.use(initReactI18next).init({ lng: "zh", defaultNS: "gpus", interpolation: { escapeValue: false }, resources: { zh: { gpus: zh } } });

const { cleanup, render, screen } = await import("@testing-library/react");
const { default: GPUClockState } = await import("../src/components/GPUClockState.tsx");

afterEach(() => cleanup());

const wrap = (clocks?: GPUClocks) => render(<I18nextProvider i18n={i18n}><GPUClockState clocks={clocks} /></I18nextProvider>);

test("a throttled card shows its clock against the maximum and each decoded reason", () => {
	const { container } = wrap(JSON.parse(`{"sm_mhz":1530,"sm_max_mhz":2430,"limits":[{"code":"SW_THERMAL","level":"warning"},{"code":"POWER_CAP","level":"info"}],"level":"warning"}`));
	assert.ok(screen.getByText(`${(1530).toLocaleString()} / ${(2430).toLocaleString()} MHz`));
	assert.ok(screen.getByText("温度降频"));
	assert.ok(screen.getByText("功耗封顶"));
	assert.ok(Boolean(container.querySelector(".justify-start")));
	assert.equal(container.querySelector(".justify-end"), null);
});

test("a card nothing holds back shows only its clock; one without readings a dash", () => {
	const { unmount } = wrap({ sm_mhz: 2415, sm_max_mhz: 2430, limits: [], level: "ok" });
	assert.ok(screen.getByText(`${(2415).toLocaleString()} / ${(2430).toLocaleString()} MHz`));
	assert.equal(screen.queryByText("温度降频"), null);
	unmount();
	wrap(undefined);
	assert.ok(screen.getByText("-"));
});

test("a measured core frequency needs no invented maximum", () => {
	wrap({ sm_mhz: 100, sm_max_mhz: null, level: "", limits: null });
	assert.equal(screen.queryAllByText("100 MHz").length, 1);
});
