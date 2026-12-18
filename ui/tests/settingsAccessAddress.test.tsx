import assert from "node:assert/strict";
import fs from "node:fs";
import { after, afterEach, test } from "node:test";
import { JSDOM } from "jsdom";
import React from "react";
import { createInstance } from "i18next";
import { I18nextProvider, initReactI18next } from "react-i18next";
import { MemoryRouter } from "react-router-dom";
import { trackMessageChannels } from "./helpers/trackedMessageChannels.ts";

const dom = new JSDOM("<!doctype html><html><body></body></html>", { url: "http://browser.local/" });
for (const name of ["window", "document", "navigator", "HTMLElement", "SVGElement", "Element", "Node", "MutationObserver", "ShadowRoot"] as const) {
  Object.defineProperty(globalThis, name, { value: dom.window[name], configurable: true });
}
Object.defineProperty(globalThis, "getComputedStyle", { value: (element: Element) => dom.window.getComputedStyle(element), configurable: true });
Object.defineProperty(dom.window, "matchMedia", { configurable: true, value: () => ({ matches: false, addListener() {}, removeListener() {}, addEventListener() {}, removeEventListener() {}, dispatchEvent: () => false }) });
class ResizeObserverStub { observe() {} unobserve() {} disconnect() {} }
Object.defineProperty(globalThis, "ResizeObserver", { value: ResizeObserverStub, configurable: true });
const closeChannels = trackMessageChannels();

const settingsLocale = JSON.parse(fs.readFileSync(new URL("../src/i18n/locales/en/settings.json", import.meta.url), "utf8"));
const commonLocale = JSON.parse(fs.readFileSync(new URL("../src/i18n/locales/en/common.json", import.meta.url), "utf8"));
const i18n = createInstance();
await i18n.use(initReactI18next).init({
  lng: "en",
  fallbackLng: "en",
  resources: { en: { settings: settingsLocale, common: commonLocale } },
  defaultNS: "settings",
  interpolation: { escapeValue: false },
});

const { cleanup, fireEvent, render, screen, waitFor } = await import("@testing-library/react");
const apiModule = await import("../src/api.ts");
const { consoleManifestApi } = await import("../src/consoleManifest.ts");
const { getDefaultAddress, loadConsoleManifest, resetConsoleManifestForTest } = await import("../src/extensions/featureAccess.ts");
const { nodeAccessAddressOf } = await import("../src/nodeSources.ts");
const AccessAddressCard = (await import("../src/pages/settings/AccessAddressCard.tsx")).default;

afterEach(() => {
  cleanup();
  resetConsoleManifestForTest();
});
after(() => closeChannels());

function renderCard() {
  return render(
    <MemoryRouter>
      <I18nextProvider i18n={i18n}>
        <AccessAddressCard />
      </I18nextProvider>
    </MemoryRouter>,
  );
}

test("AccessAddressCard renders loading, empty, error, checks, counting state, warning, and retry", async () => {
  const originalApi = {
    accessAddress: apiModule.api.accessAddress,
    checkAccessAddress: apiModule.api.checkAccessAddress,
    saveAccessAddress: apiModule.api.saveAccessAddress,
    clearAccessAddress: apiModule.api.clearAccessAddress,
    retryAccessAddress: apiModule.api.retryAccessAddress,
  };
  const originalManifest = consoleManifestApi.manifest;
  consoleManifestApi.manifest = async () => ({ edition: "community", features: [], nav: [], banners: [], actions: [] });

  try {
    // Loading -> empty state.
    let resolveInitial!: (v: import("../src/api.ts").AccessAddressStatus) => void;
    apiModule.api.accessAddress = () => new Promise((resolve) => { resolveInitial = resolve; });
    renderCard();
    assert.ok(screen.getByRole("status"));
    resolveInitial({ url: "", pin_count: 0, convergence: { known: 0, total: 0, buckets: [] }, entries: [] });
    await screen.findByText("Not set");
    cleanup();

    // Error state.
    apiModule.api.accessAddress = async () => { throw new Error("fetch failed"); };
    renderCard();
    await screen.findByText(/fetch failed/);
    cleanup();

    // Full populated state: holder, pins, checks, HTTPS warning, counting, reverted retry, entries.
    const retried: unknown[] = [];
    apiModule.api.accessAddress = async () => ({
      url: "http://10.0.0.100:8800",
      holder: "member-1",
      pin_count: 2,
      pins_last_changed_at: "2026-12-10T12:00:00Z",
      check: {
        ok: true,
        url: "http://10.0.0.100:8800",
        checked_at: "2026-12-10T12:00:00Z",
        holder: "member-1",
        items: [
          { id: "format", status: "pass" },
          { id: "https_nodes_stay", status: "warn", code: "ACCESS_ADDRESS_HTTPS_NODES_STAY", params: { count: 2 } },
        ],
      },
      convergence: {
        known: 1,
        total: 3,
        buckets: [
          {
            state: "reverted",
            count: 1,
            samples: [{ node_uuid: "n1", node_name: "gpu-01", code: "AGENT_ACCESS_ADDRESS_REVERTED", reverts: 3 }],
          },
        ],
      },
      entries: [
        {
          kind: "slurm",
          uuid: "s1",
          name: "hpc-1",
          server_url: "http://10.0.0.100:8800",
          managed: false,
          needs_apply: false,
          status: "manual_notice",
          command: "curl -fsSL http://10.0.0.100:8800/slurm/setup.sh | sh",
        },
      ],
    });
    apiModule.api.retryAccessAddress = async (body) => {
      retried.push(body);
      return { items: [{ node_uuid: "n1", ok: true }], total: 1, succeeded: 1, failed: 0 };
    };

    renderCard();
    await screen.findByText("member-1");
    assert.ok(screen.getByText("Counting…"));
    assert.ok(screen.getByText("View these nodes"));
    assert.ok(screen.getByText("hpc-1"));

    fireEvent.click(screen.getByRole("button", { name: "Retry reverted" }));
    await waitFor(() => assert.equal(retried.length, 1));
    assert.deepEqual(retried[0], { filter: "reverted", expected_total: 1 });
    cleanup();

    // Check, save, clear flow.
    let savedURL = "";
    apiModule.api.accessAddress = async () => ({
      url: savedURL,
      pin_count: savedURL ? 1 : 0,
      convergence: { known: 0, total: 0, buckets: [] },
      entries: [],
    });
    apiModule.api.checkAccessAddress = async (u) => ({
      ok: true,
      url: u,
      checked_at: "2026-12-10T12:00:00Z",
      items: [{ id: "entry_proof", status: "pass" }],
    });
    apiModule.api.saveAccessAddress = async (u) => {
      savedURL = u;
      return {
        url: u,
        check: { ok: true, url: u, checked_at: "2026-12-10T12:00:00Z", items: [{ id: "entry_proof", status: "pass" }] },
        pin_count: 1,
        https_nodes_staying: 0,
        https_entries_staying: 0,
      };
    };
    apiModule.api.clearAccessAddress = async () => { savedURL = ""; };

    renderCard();
    const input = await screen.findByLabelText("Access URL");
    fireEvent.change(input, { target: { value: "https://gpu.example.com" } });
    fireEvent.click(screen.getByRole("button", { name: "Check" }));
    await screen.findByText("Entry proof");
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => assert.equal(savedURL, "https://gpu.example.com"));
    const clearBtn = await screen.findByRole("button", { name: "Clear" });
    fireEvent.click(clearBtn);
    await waitFor(() => assert.equal(savedURL, ""));
  } finally {
    Object.assign(apiModule.api, originalApi);
    consoleManifestApi.manifest = originalManifest;
  }
});

test("default_addresses prefill respects unset, shared listener, and split listener configs", async () => {
  const originalManifest = consoleManifestApi.manifest;
  try {
    consoleManifestApi.manifest = async () => ({
      edition: "community", features: [], nav: [], banners: [], actions: [],
    });
    await loadConsoleManifest();
    assert.equal(getDefaultAddress("agent"), "http://browser.local");
    assert.equal(getDefaultAddress("console"), "http://browser.local");
    assert.equal(getDefaultAddress("gateway"), "http://browser.local");

    consoleManifestApi.manifest = async () => ({
      edition: "community", features: [], nav: [], banners: [], actions: [],
      default_addresses: { agent: "https://gpu.example.com", console: "https://gpu.example.com", gateway: "https://gpu.example.com" },
    });
    await loadConsoleManifest();
    assert.equal(getDefaultAddress("agent"), "https://gpu.example.com");
    assert.equal(getDefaultAddress("console"), "https://gpu.example.com");
    assert.equal(getDefaultAddress("gateway"), "https://gpu.example.com");

    consoleManifestApi.manifest = async () => ({
      edition: "community", features: [], nav: [], banners: [], actions: [],
      default_addresses: { agent: "https://agent.example.com", console: "", gateway: "" },
    });
    await loadConsoleManifest();
    assert.equal(getDefaultAddress("agent"), "https://agent.example.com");
    assert.equal(getDefaultAddress("console"), "http://browser.local");
    assert.equal(getDefaultAddress("gateway"), "http://browser.local");
  } finally {
    consoleManifestApi.manifest = originalManifest;
  }
});

test("nodeAccessAddressOf parses ?access_address= filter query parameter", () => {
  assert.deepEqual(nodeAccessAddressOf(new URLSearchParams("")), []);
  assert.deepEqual(nodeAccessAddressOf(new URLSearchParams("access_address=downgrade_refused")), ["downgrade_refused"]);
  assert.deepEqual(nodeAccessAddressOf(new URLSearchParams("access_address=reverted,probe_failed")), ["reverted", "probe_failed"]);
});
