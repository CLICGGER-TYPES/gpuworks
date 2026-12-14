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
const { GeneralSettingsCards } = await import("../src/pages/SettingsPage.tsx");

const m = locale.settings.experience as Record<string, string>;

const original = {
  branding: apiModule.api.branding,
  updates: apiModule.api.updates,
  agentFleetSummary: apiModule.api.agentFleetSummary,
  serverListen: apiModule.api.serverListen,
  experience: apiModule.api.experience,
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
  });
  consoleManifestApi.manifest = original.manifest;
});
after(() => closeChannels());

test("omitted experience_available in manifest skips GET /api/v1/experience and hides the card", async () => {
  const calls = stubAPIs(false);
  render(<I18nextProvider i18n={i18n}><GeneralSettingsCards active /></I18nextProvider>);
  await waitFor(() => assert.equal(calls.manifestCalls(), 1));
  await new Promise((r) => setTimeout(r, 80));
  assert.equal(calls.experienceCalls(), 0);
  assert.equal(screen.queryByText(m.title), null);
});

test("experience_available:true in manifest mounts ExperienceCard immediately without waiting on updates", async () => {
  const calls = stubAPIs(true);
  render(<I18nextProvider i18n={i18n}><GeneralSettingsCards active /></I18nextProvider>);
  await waitFor(() => assert.equal(calls.experienceCalls(), 1));
  await waitFor(() => assert.ok(screen.getByText(m.title)));
});
