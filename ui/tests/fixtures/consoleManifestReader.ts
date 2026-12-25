import assert from "node:assert/strict";
import { after, test } from "node:test";

const setup = process.argv[2];
if (setup === "shared") {
  await import("../helpers/dom.ts");
} else {
  if (setup === "standalone") {
    // deployAcquisition installs its own document and tracks message channels.
    const { trackMessageChannels } = await import("../helpers/trackedMessageChannels.ts");
    after(trackMessageChannels());
  }
  const { JSDOM } = await import("jsdom");
  const dom = new JSDOM("", { url: "http://localhost/" });
  Object.defineProperty(globalThis, "window", { value: dom.window, configurable: true });
  Object.defineProperty(globalThis, "document", { value: dom.window.document, configurable: true });
  after(() => dom.window.close());
}

// Like the signed-in console in sessionBoundary.test.tsx, using real timers and BroadcastChannel.
test("manifest loaded", async (t) => {
  const { consoleManifestApi } = await import("../../src/consoleManifest.ts");
  const {
    loadConsoleManifest, refreshConsoleManifest, startConsoleManifestRefresh, useExperienceAvailable,
  } = await import("../../src/extensions/featureAccess.ts");
  consoleManifestApi.manifest = async () => {
    if (process.argv[3] === "--offline") throw new Error("offline");
    return { edition: "community", features: [], nav: [], banners: [], actions: [], experience_available: true };
  };
  if (setup === "plain") {
    // Like SettingsPage in aiEgressNotice, unmount without either DOM helper.
    const { renderHook, waitFor } = await import("@testing-library/react");
    const reader = renderHook(useExperienceAvailable);
    await waitFor(() => assert.equal(reader.result.current, true));
    reader.unmount();
    assert.equal(await refreshConsoleManifest(), true);
    return;
  }
  // Shared and standalone exercise their existing DOM cleanup helpers.
  // The root case must release the watch without either helper.
  const stop = startConsoleManifestRefresh();
  if (setup === "root") t.after(stop);
  assert.equal(await loadConsoleManifest(), true, "manifest read failed");
});
