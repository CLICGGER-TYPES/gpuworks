import { consoleManifestApi, type ConsoleManifest } from "../../src/consoleManifest.ts";
import { loadConsoleManifest, resetConsoleManifestForTest } from "../../src/extensions/featureAccess.ts";

function manifest(actions?: readonly string[]): ConsoleManifest {
  return {
    edition: "community",
    features: [],
    nav: [],
    banners: [],
    ...(actions === undefined ? {} : { actions: [...actions] }),
  } as ConsoleManifest;
}

function replaceManifest(read: typeof consoleManifestApi.manifest) {
  const original = consoleManifestApi.manifest;
  consoleManifestApi.manifest = read;
  resetConsoleManifestForTest();
  return () => {
    consoleManifestApi.manifest = original;
    resetConsoleManifestForTest();
  };
}

export function installModelsManifest(actions?: readonly string[]) {
  return replaceManifest(async () => manifest(actions));
}

export function installPendingModelsManifest() {
  let resolve!: (actions: readonly string[]) => void;
  const pending = new Promise<ConsoleManifest>(done => {
    resolve = actions => done(manifest(actions));
  });
  return { resolve, restore: replaceManifest(() => pending) };
}

export function installChangeableModelsManifest(initial: readonly string[]) {
  let current = initial;
  return {
    restore: replaceManifest(async () => manifest(current)),
    update: async (actions: readonly string[]) => {
      current = actions;
      await loadConsoleManifest();
    },
  };
}
