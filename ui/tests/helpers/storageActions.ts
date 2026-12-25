import { act } from "@testing-library/react";
import { consoleManifestApi, type ConsoleManifest } from "../../src/consoleManifest.ts";
import { loadConsoleManifest, resetConsoleManifestForTest } from "../../src/extensions/featureAccess.ts";

const original = consoleManifestApi.manifest;
const all = ["storages.read", "storages.manage", "storages.files", "nodes.read", "models.read", "models.create", "models.delete", "deployments.read"];
const manifest = (actions: string[]): ConsoleManifest => ({ edition: "community", features: [], nav: [], banners: [], actions });

export function setStorageActions(actions = all) {
  resetConsoleManifestForTest();
  consoleManifestApi.manifest = async () => manifest(actions);
}

export function pendingStorageActions() {
  const { promise, resolve } = Promise.withResolvers<ConsoleManifest>();
  consoleManifestApi.manifest = () => promise;
  return (actions: string[]) => resolve(manifest(actions));
}

export async function changeStorageActions(actions: string[]) {
  consoleManifestApi.manifest = async () => manifest(actions);
  await act(async () => { await loadConsoleManifest(); });
}

export function restoreStorageActions() {
  consoleManifestApi.manifest = original;
  resetConsoleManifestForTest();
}
