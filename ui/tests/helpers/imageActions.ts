import type { TestContext } from "node:test";

const imagePageActions = [
  "images.read", "images.manage", "images.distribute", "nodes.read", "pull.read", "server.configure",
];

// Component tests start with a settled manifest. Page tests exercise the
// request itself, including a missing answer and permissions changing.
export async function loadImageActions(t: TestContext, actions = imagePageActions) {
  const { consoleManifestApi } = await import("../../src/consoleManifest.ts");
  const { loadConsoleManifest, resetConsoleManifestForTest } = await import("../../src/extensions/featureAccess.ts");
  resetConsoleManifestForTest();
  t.mock.method(consoleManifestApi, "manifest", async () => ({
    edition: "community", features: [], nav: [], banners: [], actions,
  }));
  await loadConsoleManifest();
  t.after(resetConsoleManifestForTest);
}
