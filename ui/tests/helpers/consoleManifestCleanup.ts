import { after } from "node:test";

// Register once through the DOM helpers. A global preload also registers
// after() in non-DOM files, where Node 22 can cancel tests declared after
// a top-level await with --test-force-exit.
after(async () => {
  if (typeof document === "undefined") return;
  const { resetConsoleManifestForTest } = await import("../../src/extensions/featureAccess.ts");
  resetConsoleManifestForTest();
});
