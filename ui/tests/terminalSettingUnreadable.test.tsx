import assert from "node:assert/strict";
import fs from "node:fs";
import { afterEach, test } from "node:test";
import { JSDOM } from "jsdom";
import React from "react";
import { createInstance } from "i18next";
import { I18nextProvider, initReactI18next } from "react-i18next";

const dom = new JSDOM("<!doctype html><html><body></body></html>", { url: "http://localhost/" });
for (const name of ["window", "document", "navigator", "HTMLElement", "SVGElement", "Element", "Node", "MutationObserver", "ShadowRoot"] as const) {
  Object.defineProperty(globalThis, name, { value: dom.window[name], configurable: true });
}
Object.defineProperty(globalThis, "getComputedStyle", { value: (element: Element) => dom.window.getComputedStyle(element), configurable: true });
Object.defineProperty(dom.window, "matchMedia", { configurable: true, value: () => ({ matches: false, addListener() {}, removeListener() {}, addEventListener() {}, removeEventListener() {}, dispatchEvent: () => false }) });
class ResizeObserverStub { observe() {} unobserve() {} disconnect() {} }
Object.defineProperty(globalThis, "ResizeObserver", { value: ResizeObserverStub, configurable: true });

const settingsLocale = JSON.parse(fs.readFileSync(new URL("../src/i18n/locales/en/settings.json", import.meta.url), "utf8"));
const i18n = createInstance();
await i18n.use(initReactI18next).init({
  lng: "en",
  fallbackLng: "en",
  resources: { en: { settings: settingsLocale } },
  defaultNS: "settings",
  interpolation: { escapeValue: false },
});

const { MemoryRouter, Route, Routes } = await import("react-router-dom");
const { cleanup, render, screen, waitFor, within } = await import("@testing-library/react");
const userEventModule = await import("@testing-library/user-event");
const userEvent = userEventModule.default ?? userEventModule;
const apiModule = await import("../src/api.ts");
const { outboundPolicyApi } = await import("../src/outboundPolicyApi.ts");
const { defaultTerminalSettings } = await import("../src/terminal.ts");
const SettingsPage = (await import("../src/pages/SettingsPage.tsx")).default;

afterEach(() => cleanup());

// What GET /api/v1/settings lists for a setting the server cannot read
// (internal/server/api/settings_values.go): the marker in place of its value.
const unreadableTerminal = {
  error: {
    code: "SETTING_JSON_INVALID",
    params: { setting: "terminal" },
    message: "setting \"terminal\" is not valid JSON",
  },
};

function stubAPI(settings: Record<string, unknown> | Error) {
  const puts: { key: string; value: unknown }[] = [];
  const original = {
    settings: apiModule.api.settings,
    putSetting: apiModule.api.putSetting,
    securitySettings: apiModule.api.securitySettings,
    mcpStatus: apiModule.api.mcpStatus,
    outbound: outboundPolicyApi.get,
  };
  apiModule.api.settings = async () => {
    if (settings instanceof Error) throw settings;
    return settings as never;
  };
  apiModule.api.putSetting = async (key: string, value: unknown) => {
    puts.push({ key, value });
  };
  apiModule.api.securitySettings = async () => ({ playground_preview_network: false, inference_open_access: false, container_host_access: false }) as never;
  apiModule.api.mcpStatus = async () => ({ enabled: false, path: "/api/v1/mcp", protocol_version: "", tools: [] }) as never;
  outboundPolicyApi.get = async () => { throw new Error("not under test"); };
  return {
    puts,
    restore: () => {
      apiModule.api.settings = original.settings;
      apiModule.api.putSetting = original.putSetting;
      apiModule.api.securitySettings = original.securitySettings;
      apiModule.api.mcpStatus = original.mcpStatus;
      outboundPolicyApi.get = original.outbound;
    },
  };
}

function renderPage() {
  return render(
    <I18nextProvider i18n={i18n}>
      <MemoryRouter initialEntries={["/settings#access"]}>
        <Routes>
          <Route path="*" element={<SettingsPage />} />
        </Routes>
      </MemoryRouter>
    </I18nextProvider>,
  );
}

async function terminalCard() {
  const title = await screen.findByText(settingsLocale.terminal.title as string);
  return title.closest("section") as HTMLElement;
}

async function saveTerminalCard() {
  const card = await terminalCard();
  await userEvent.click(within(card).getByRole("button", { name: settingsLocale.common.save as string }));
}

// Lets the settings read settle before saving, so a merge of whatever it
// returned would already have happened.
async function settled() {
  await waitFor(() => assert.ok(screen.getByText(settingsLocale.terminal.title as string)));
  await new Promise((resolve) => setTimeout(resolve, 0));
}

// What the card shows of a policy: the switch and the four limits in order.
async function shownPolicy() {
  const card = await terminalCard();
  return {
    enabled: within(card).getByRole("switch").getAttribute("aria-checked") === "true",
    limits: within(card).getAllByRole("spinbutton").map((input) => (input as HTMLInputElement).value),
  };
}

const defaultsShown = {
  enabled: defaultTerminalSettings.enabled,
  limits: [defaultTerminalSettings.idle_timeout_min, defaultTerminalSettings.grace_sec, defaultTerminalSettings.max_per_node, defaultTerminalSettings.max_global].map(String),
};

test("an unreadable terminal setting shows the defaults and saving writes them in its place", async () => {
  const stub = stubAPI({ terminal: unreadableTerminal, orphan_cleanup: false });
  try {
    renderPage();
    await settled();
    assert.deepEqual(await shownPolicy(), defaultsShown);
    await saveTerminalCard();
    await waitFor(() => assert.equal(stub.puts.length, 1));
    assert.equal(stub.puts[0].key, "terminal");
    // The body is the policy alone: an "error" key would be refused by the
    // server's strict decode, leaving the setting unrepairable from here.
    assert.deepEqual(stub.puts[0].value, defaultTerminalSettings);
  } finally {
    stub.restore();
  }
});

test("a readable terminal setting is shown and saved as stored", async () => {
  const stored = { enabled: false, idle_timeout_min: 30, grace_sec: 10, max_per_node: 2, max_global: 8 };
  const stub = stubAPI({ terminal: stored });
  try {
    renderPage();
    const title = await screen.findByText(settingsLocale.terminal.title as string);
    const card = title.closest("section") as HTMLElement;
    await waitFor(() => assert.equal(within(card).getByRole("switch").getAttribute("aria-checked"), "false"));
    await saveTerminalCard();
    await waitFor(() => assert.equal(stub.puts.length, 1));
    assert.deepEqual(stub.puts[0].value, stored);
  } finally {
    stub.restore();
  }
});

// Values the server lists as they are stored but that are not a policy
// object (a direct database edit): spreading them would add keys such as
// "0", "1", "2" that the server's strict decode refuses on save.
for (const [name, value] of [["a string", "abc"], ["an array", ["x", "y"]], ["a number", 7], ["null", null]] as const) {
  test(`a terminal setting that is ${name} shows the defaults and saving writes them`, async () => {
    const stub = stubAPI({ terminal: value });
    try {
      renderPage();
      await settled();
      assert.deepEqual(await shownPolicy(), defaultsShown);
      await saveTerminalCard();
      await waitFor(() => assert.equal(stub.puts.length, 1));
      assert.deepEqual(stub.puts[0], { key: "terminal", value: defaultTerminalSettings });
    } finally {
      stub.restore();
    }
  });
}

test("with no terminal setting stored the card shows the defaults", async () => {
  const stub = stubAPI({ orphan_cleanup: true });
  try {
    renderPage();
    await settled();
    assert.deepEqual(await shownPolicy(), defaultsShown);
    await saveTerminalCard();
    await waitFor(() => assert.equal(stub.puts.length, 1));
    assert.deepEqual(stub.puts[0].value, defaultTerminalSettings);
  } finally {
    stub.restore();
  }
});

test("when the settings cannot be read the card still offers the defaults and saves them", async () => {
  const stub = stubAPI(new Error("settings unavailable"));
  try {
    renderPage();
    await settled();
    assert.deepEqual(await shownPolicy(), defaultsShown);
    await saveTerminalCard();
    await waitFor(() => assert.equal(stub.puts.length, 1));
    assert.deepEqual(stub.puts[0].value, defaultTerminalSettings);
  } finally {
    stub.restore();
  }
});

test("the terminal card saves from the keyboard", async () => {
  const stored = { enabled: true, idle_timeout_min: 60, grace_sec: 6, max_per_node: 4, max_global: 32 };
  const stub = stubAPI({ terminal: stored });
  try {
    renderPage();
    const card = await terminalCard();
    await waitFor(() => assert.equal((within(card).getAllByRole("spinbutton")[0] as HTMLInputElement).value, "60"));
    // Switch the terminal off with the space key, then save with Enter.
    within(card).getByRole("switch").focus();
    await userEvent.keyboard(" ");
    await waitFor(() => assert.equal(within(card).getByRole("switch").getAttribute("aria-checked"), "false"));
    within(card).getByRole("button", { name: settingsLocale.common.save as string }).focus();
    await userEvent.keyboard("{Enter}");
    await waitFor(() => assert.equal(stub.puts.length, 1));
    assert.deepEqual(stub.puts[0], { key: "terminal", value: { ...stored, enabled: false } });
  } finally {
    stub.restore();
  }
});
