import assert from "node:assert/strict";
import { afterEach, test } from "node:test";
import React from "react";
import { I18nextProvider } from "react-i18next";
import { api, detailOf, i18n, locale, nodeStatus, renderDetail, restoreApi, rtl, s, stubDetail } from "./helpers/storageDetailHarness.tsx";
import { nfsStorage } from "./helpers/storageFixtures.ts";

const { changeStorageActions } = await import("./helpers/storageActions.ts");
const { FeedbackHost } = await import("../src/ui-kit/feedback");
const { cleanup, fireEvent, screen, waitFor, within } = rtl;
afterEach(() => { cleanup(); restoreApi(); });

const outdated = { id: "mount_options", status: "warn", message: { code: "STORAGE_MOUNT_OPTIONS_OUTDATED", params: { mounted: "rw,noatime", wanted: "rw,vers=4.1,noatime" }, message: "outdated" } };
const unknown = { id: "mount_options", status: "skip", message: { code: "STORAGE_MOUNT_OPTIONS_UNKNOWN", message: "unknown" } };
const remount = locale.storage.remount;
const apiError = locale.common.apiError;

function archive() {
  return nfsStorage({ id: 5, name: "archive", mount_options: "vers=4.1", nodes: { total: 3, ready: 3, problems: [], all: [
    nodeStatus("n1", "gpu-01", "ready", { path: "/mnt/archive", writable: true, checks: [outdated], can_remount: true }),
    nodeStatus("n2", "gpu-02", "ready", { path: "/mnt/archive", writable: true, checks: [unknown], can_remount: false,
      remount_blocked: { code: "STORAGE_REMOUNT_IN_USE", params: { instances: 2 }, message: "in use" } }),
    nodeStatus("n3", "gpu-03", "ready", { path: "/mnt/archive", writable: true, checks: [outdated], can_remount: false,
      remount_blocked: { code: "STORAGE_REMOUNT_NOT_NEEDED", message: "not needed" } }),
  ] } });
}

function show() {
  const view = renderDetail("/storage/5?tab=nodes");
  rtl.render(<I18nextProvider i18n={i18n}><FeedbackHost /></I18nextProvider>);
  return view;
}

const row = async (name: string) => (await screen.findByText(name, { selector: "tbody a" })).closest("tr") as HTMLElement;

test("a node whose mount can be remounted offers the remount; one that cannot says why the server gave, once", async () => {
  stubDetail({ storage: archive() });
  show();
  const gpu1 = detailOf(await row("gpu-01"));
  assert.ok(within(gpu1).getByRole("button", { name: remount.action }));
  const gpu2 = detailOf(await row("gpu-02"));
  assert.ok(within(gpu2).queryByRole("button", { name: remount.action }) === null, "a node in use offers no remount");
  assert.ok(within(gpu2).getByText(apiError.STORAGE_REMOUNT_IN_USE));
  const gpu3 = detailOf(await row("gpu-03"));
  assert.ok(within(gpu3).queryByRole("button", { name: remount.action }) === null, "a node that needs nothing offers no remount");
  assert.ok(within(gpu3).queryByText(apiError.STORAGE_REMOUNT_NOT_NEEDED) === null, "the check already says the mount needs nothing");
});

test("a viewer sees the check but no remount", async () => {
  stubDetail({ storage: archive(), admin: false });
  show();
  const gpu1 = detailOf(await row("gpu-01"));
  await waitFor(() => assert.ok(within(gpu1).getByText(/mounted the storage with rw,noatime/)));
  assert.ok(within(gpu1).queryByRole("button", { name: remount.action }) === null, "a viewer is offered no remount");
});

test("withdrawing storage management closes the remount confirmation but keeps the node status", async () => {
  stubDetail({ storage: archive(), actions: ["storages.read", "storages.manage", "nodes.read"] });
  show();
  const gpu1 = detailOf(await row("gpu-01"));
  fireEvent.click(within(gpu1).getByRole("button", { name: remount.action }));
  const title = remount.confirmTitle.replace("{{node}}", "gpu-01");
  assert.ok(await screen.findByText(title));
  await changeStorageActions(["storages.read"]);
  await waitFor(() => assert.ok(!screen.queryByText(title)));
  assert.equal(screen.queryByRole("link", { name: "gpu-01" }), null);
  assert.ok(screen.getByText("gpu-01"));
  assert.ok(screen.getByText(/mounted the storage with rw,noatime/));
  assert.equal(screen.queryByRole("button", { name: remount.action }), null);
});

test("a confirmed remount asks for that node only, says how it went, and reloads the storage", async () => {
  const calls = stubDetail({ storage: archive() });
  const asked: unknown[][] = [];
  api.remountStorage = (async (...args: unknown[]) => {
    asked.push(args);
    return { results: [{ node_uuid: "n1", remounted: true, mount_options: "rw,vers=4.1,noatime" }] };
  }) as never;
  show();
  const gpu1 = detailOf(await row("gpu-01"));
  fireEvent.click(within(gpu1).getByRole("button", { name: remount.action }));
  const dialog = await screen.findByRole("dialog");
  assert.ok(within(dialog).getByText(remount.confirmTitle.replace("{{node}}", "gpu-01")));
  assert.equal(asked.length, 0, "nothing is sent before the admin confirms");
  const loads = calls.storage.length;
  fireEvent.click(within(dialog).getByRole("button", { name: remount.action }));
  await waitFor(() => assert.ok(within(gpu1).getByText(remount.doneWith.replace("{{options}}", "rw,vers=4.1,noatime"))));
  assert.deepEqual(asked, [[5, ["n1"]]]);
  await waitFor(() => assert.ok(calls.storage.length > loads, "the storage is read again"));
});

test("a refused remount shows the agent's reason, with the mount's reason in the storage pages' words", async () => {
  stubDetail({ storage: archive() });
  api.remountStorage = (async () => ({ results: [{ node_uuid: "n1", remounted: false,
    error: { code: "STORAGE_REMOUNT_PROBE_FAILED", params: { reason: "unreachable", detail: "mount.nfs: Connection timed out" }, message: "probe failed" } }] })) as never;
  show();
  const gpu1 = detailOf(await row("gpu-01"));
  fireEvent.click(within(gpu1).getByRole("button", { name: remount.action }));
  fireEvent.click(within(await screen.findByRole("dialog")).getByRole("button", { name: remount.action }));
  const text = apiError.STORAGE_REMOUNT_PROBE_FAILED
    .replace("{{reason}}", locale.common.storageReason.unreachable)
    .replace("{{detail}}", "mount.nfs: Connection timed out");
  const alert = await within(gpu1).findByRole("alert");
  assert.equal(alert.textContent, text);
  assert.ok(s.nodes.column.mountOptions);
});
