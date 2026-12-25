import assert from "node:assert/strict";
import { after, afterEach, test } from "node:test";
import React from "react";
import { I18nextProvider } from "react-i18next";
import { createI18n } from "./helpers/dom.ts";
import { trackMessageChannels } from "./helpers/trackedMessageChannels.ts";

const closeChannels = trackMessageChannels();
const { i18n, locale } = await createI18n(["settings"]);
const { cleanup, render, screen, waitFor } = await import("@testing-library/react");
const apiModule = await import("../src/api.ts");
const { consoleManifestApi } = await import("../src/consoleManifest.ts");
const { resetConsoleManifestForTest } = await import("../src/extensions/featureAccess.ts");
const settingsPage = await import("../src/pages/SettingsPage.tsx");
const { GeneralSettingsCards } = settingsPage;
const userEvent = (await import("@testing-library/user-event")).default;
const { MemoryRouter } = await import("react-router-dom");

const m = locale.settings.experience as Record<string, string>;

const original = {
  branding: apiModule.api.branding,
  updates: apiModule.api.updates,
  agentFleetSummary: apiModule.api.agentFleetSummary,
  serverListen: apiModule.api.serverListen,
  experience: apiModule.api.experience,
  me: apiModule.api.me,
  settings: apiModule.api.settings,
  manifest: consoleManifestApi.manifest,
};

function stubAPIs(experienceAvailable?: boolean) {
  let manifestCalls = 0;
  let experienceCalls = 0;
  apiModule.api.branding = async () => ({ product_name: "", console_title: "", login_description: "", logo: "" });
  apiModule.api.agentFleetSummary = async () => ({ target: "1.0.0", align: 0, check: 0 });
  // Intentionally never resolve updates to prove ExperienceCard does not wait on GET /api/v1/updates.
  apiModule.api.updates = () => new Promise(() => {});
  apiModule.api.serverListen = async () => ({
    console: ["127.0.0.1:8800"], agent: [], gateway: [],
    running: [{ addr: "127.0.0.1:8800", functions: ["console", "agent", "gateway"] }],
    restart_pending: false, config_path: "/opt/gpuworks/server/server.yaml", editable: true, overridden: false, restart_mode: "self",
  });
  consoleManifestApi.manifest = async () => {
    manifestCalls++;
    return {
      edition: "community",
      features: [],
      nav: [],
      banners: [],
      actions: [],
      ...(experienceAvailable ? { experience_available: true } : {}),
    };
  };
  apiModule.api.experience = async () => {
    experienceCalls++;
    return { enabled: false, ready: false, port: 8810, user: "admin" };
  };
  return { manifestCalls: () => manifestCalls, experienceCalls: () => experienceCalls };
}

afterEach(() => {
  cleanup();
  resetConsoleManifestForTest();
  Object.assign(apiModule.api, {
    branding: original.branding,
    updates: original.updates,
    agentFleetSummary: original.agentFleetSummary,
    serverListen: original.serverListen,
    experience: original.experience,
    me: original.me,
    settings: original.settings,
  });
  consoleManifestApi.manifest = original.manifest;
});
after(() => closeChannels());

test("omitted experience_available in manifest skips GET /api/v1/experience and hides the card", async () => {
  const calls = stubAPIs(false);
  render(<I18nextProvider i18n={i18n}><GeneralSettingsCards /></I18nextProvider>);
  await waitFor(() => assert.equal(calls.manifestCalls(), 1));
  await new Promise((r) => setTimeout(r, 80));
  assert.equal(calls.experienceCalls(), 0);
  assert.equal(screen.queryByText(m.title) === null, true);
});

test("experience_available:true in manifest mounts ExperienceCard immediately without waiting on updates", async () => {
  const calls = stubAPIs(true);
  render(<I18nextProvider i18n={i18n}><GeneralSettingsCards /></I18nextProvider>);
  await waitFor(() => assert.equal(calls.experienceCalls(), 1));
  await waitFor(() => assert.ok(screen.getByText(m.title)));
});

// The settings search finds only cards the page shows: where the server does not offer the experience
// environment (a control-plane cluster member, a build without a launcher), searching for it finds nothing.
for (const available of [false, true]) {
  test(`the settings search ${available ? "finds" : "does not find"} the experience card when experience_available is ${available}`, async () => {
    const calls = stubAPIs(available);
    apiModule.api.me = (async () => ({ id: 1, username: "admin", role: "admin" })) as typeof apiModule.api.me;
    apiModule.api.settings = (async () => ({})) as typeof apiModule.api.settings;
    const user = userEvent.setup();
    render(<I18nextProvider i18n={i18n}><MemoryRouter initialEntries={["/settings"]}><settingsPage.default /></MemoryRouter></I18nextProvider>);
    await waitFor(() => assert.equal(calls.manifestCalls() >= 1, true));
    const page = locale.settings.page as Record<string, any>;
    await user.type(screen.getByRole("combobox", { name: page.search.label }), m.title);
    if (available) await screen.findByRole("option", { name: new RegExp(m.title) });
    else await screen.findByText(page.search.empty);
    assert.equal(screen.queryByRole("option", { name: new RegExp(m.title) }) !== null, available);
  });
}
