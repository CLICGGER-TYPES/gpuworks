import assert from "node:assert/strict";
import { execFile } from "node:child_process";
import { register } from "node:module";
import { afterEach, mock, test } from "node:test";
import { promisify } from "node:util";
import React from "react";
import { I18nextProvider } from "react-i18next";
import { createI18n } from "./helpers/dom.ts";

const { i18n, locale } = await createI18n([]);
const { act, cleanup, render, renderHook, screen, waitFor } = await import("@testing-library/react");
const { MemoryRouter } = await import("react-router-dom");
const manifestModule = await import("../src/consoleManifest.ts");
const { default: PlatformNotice } = await import("../src/app/PlatformNotice.tsx");
const {
  forgetConsoleManifest, loadConsoleManifest, resetConsoleManifestForTest, startConsoleManifestRefresh,
  useConsoleActions, useFeatureResolver, MANIFEST_CHANNEL, MANIFEST_FIRST_READ_DEADLINE_MS, MANIFEST_REFRESH_MS,
} = await import("../src/extensions/featureAccess.ts");
const { refreshConsoleManifest } = await import("../src/extensions/sdk.ts");
const { notifySessionAuthenticated } = await import("../src/session.ts");
type ConsoleManifest = import("../src/consoleManifest.ts").ConsoleManifest;
type ConsolePlatform = import("../src/consoleManifest.ts").ConsolePlatform;

const c = locale.common as Record<string, any>;
const original = manifestModule.consoleManifestApi.manifest;
const peers: BroadcastChannel[] = [];
afterEach(() => {
  cleanup();
  manifestModule.consoleManifestApi.manifest = original;
  resetConsoleManifestForTest();
  for (const peer of peers.splice(0)) peer.close();
  setVisibility("visible");
  mock.timers.reset();
});

const locked: ConsolePlatform = { access: "locked", message: { code: "PLATFORM_LOCKED", message: "locked" } };

// GET /api/v1/console/manifest, including the actions used by sessionBoundary.test.tsx.
function serve(initial?: ConsolePlatform) {
  const server = { platform: initial, actions: [] as string[], reads: 0 };
  manifestModule.consoleManifestApi.manifest = async () => {
    server.reads++;
    return { edition: "test", features: [], nav: [], banners: [], platform: server.platform, actions: server.actions };
  };
  return server;
}

function setVisibility(state: "visible" | "hidden") {
  Object.defineProperty(document, "visibilityState", { value: state, configurable: true });
}

// anotherTab is a page of the same browser listening to and talking on the manifest channel.
function anotherTab() {
  const peer = new BroadcastChannel(MANIFEST_CHANNEL);
  peers.push(peer);
  const heard: unknown[] = [];
  peer.onmessage = (event: MessageEvent) => { heard.push(event.data); };
  return { peer, heard };
}

// Match Root in main.tsx. A route can unmount without unmounting the console.
function mountConsole() {
  return renderHook(() => React.useEffect(startConsoleManifestRefresh, []));
}

function renderNotice() {
  return render(
    <I18nextProvider i18n={i18n}>
      <MemoryRouter initialEntries={["/nodes"]}><PlatformNotice /></MemoryRouter>
    </I18nextProvider>,
  );
}

// noticeShown says whether the notice is on the page. A failed assertion on the
// element itself would print a jsdom node, whose inspection blocks the event
// loop for minutes, so the tests compare this boolean.
const noticeShown = () => screen.queryByRole("alert") !== null;

const settle = () => new Promise((resolve) => setTimeout(resolve, 50));

// eventually polls check on the real setTimeout until it passes (at most 5 s). The
// tests that mock setInterval cannot use waitFor or findBy*: Testing Library polls
// with setInterval, which the mock holds back.
async function eventually(check: () => void) {
  const deadline = Date.now() + 5_000;
  for (;;) {
    try { check(); return; } catch (error) { if (Date.now() > deadline) throw error; }
    await settle();
  }
}

test("a refresh in another tab of the browser reaches an open page without a reload", async () => {
  const server = serve(locked);
  mountConsole();
  renderNotice();
  assert.ok((await screen.findByRole("alert")).textContent?.includes(c.apiError.PLATFORM_LOCKED));

  // The other tab lifted the limit (a trial started there) and refreshed.
  server.platform = undefined;
  anotherTab().peer.postMessage("changed");
  await waitFor(() => assert.equal(noticeShown(), false, "the notice went"));
  assert.equal(server.reads, 2);
});

test("a refresh on this page tells the other tabs once its answer shows, and a failed one tells nobody", async () => {
  const server = serve(locked);
  mountConsole();
  renderNotice();
  await screen.findByRole("alert");
  const other = anotherTab();

  manifestModule.consoleManifestApi.manifest = async () => { throw new Error("offline"); };
  assert.equal(await refreshConsoleManifest(), false);
  await settle();
  assert.deepEqual(other.heard, [], "a failed refresh changed nothing the other tabs show");

  serve(undefined);
  assert.equal(await refreshConsoleManifest(), true);
  await waitFor(() => assert.deepEqual(other.heard, ["changed"]));
  assert.equal(noticeShown(), false, "the notice went");
  assert.equal(server.reads, 1, "the first server's one read, before the page changed it");
});

test("a visible page reads the manifest every refresh period and when it shows again; a hidden page reads nothing", async () => {
  mock.timers.enable({ apis: ["setInterval"] });
  const server = serve(locked);
  mountConsole();
  renderNotice();
  await eventually(() => assert.ok(screen.getByRole("alert").textContent?.includes(c.apiError.PLATFORM_LOCKED)));
  assert.equal(server.reads, 1);

  // A limit ending with time reaches a visible page within one period.
  server.platform = undefined;
  mock.timers.tick(MANIFEST_REFRESH_MS);
  await eventually(() => assert.equal(noticeShown(), false, "the notice went"));
  assert.equal(server.reads, 2);

  // Hidden: no polling, and a word from another tab waits for the page to show.
  setVisibility("hidden");
  server.platform = locked;
  mock.timers.tick(MANIFEST_REFRESH_MS * 3);
  anotherTab().peer.postMessage("changed");
  await settle();
  await settle();
  assert.equal(server.reads, 2, "a hidden page does not read the manifest");
  assert.equal(noticeShown(), false, "the hidden page kept what it showed");

  // Shown again: one read, and the page follows the server.
  setVisibility("visible");
  document.dispatchEvent(new window.Event("visibilitychange"));
  await eventually(() => assert.ok(screen.getByRole("alert").textContent?.includes(c.apiError.PLATFORM_LOCKED)));
  assert.equal(server.reads, 3);
});

test("a console that has not read the manifest watches nothing", async () => {
  mock.timers.enable({ apis: ["setInterval"] });
  const server = serve(locked);
  mountConsole();
  renderHook(() => useFeatureResolver(false));
  mock.timers.tick(MANIFEST_REFRESH_MS * 2);
  anotherTab().peer.postMessage("changed");
  document.dispatchEvent(new window.Event("visibilitychange"));
  await settle();
  assert.equal(server.reads, 0);
});

test("a standalone reader does not start background work, even while mounted", async () => {
  mock.timers.enable({ apis: ["setInterval"] });
  setVisibility("visible");
  const server = serve(locked);
  renderNotice();
  await eventually(() => assert.equal(noticeShown(), true));
  mock.timers.tick(MANIFEST_REFRESH_MS);
  document.dispatchEvent(new window.Event("visibilitychange"));
  notifySessionAuthenticated();
  assert.equal(server.reads, 1);
});

test("the console shares a single watch and releases it on unmount", async () => {
  mock.timers.enable({ apis: ["setInterval"] });
  setVisibility("visible");
  const server = serve(locked);
  const root = mountConsole();
  const first = renderNotice();
  const second = renderNotice();
  assert.equal(server.reads, 1, "both readers share the first read");
  first.unmount();
  await eventually(() => assert.equal(noticeShown(), true));

  server.platform = undefined;
  mock.timers.tick(MANIFEST_REFRESH_MS);
  await eventually(() => assert.equal(noticeShown(), false, "the remaining reader still updates"));
  assert.equal(server.reads, 2, "one poll per period");

  second.unmount();
  root.unmount();
  server.platform = locked;
  mock.timers.tick(MANIFEST_REFRESH_MS);
  document.dispatchEvent(new window.Event("visibilitychange"));
  notifySessionAuthenticated();
  assert.equal(server.reads, 2, "no polling, visibility or session reads after unmount");

  mountConsole();
  renderNotice();
  await eventually(() => assert.equal(noticeShown(), true, "the returning reader sees the new limit"));
  assert.equal(server.reads, 3);
});

test("the browser entry picks up revoked actions between readers without a redundant read on remount", async (t) => {
  // Load the real Root. Hold /auth/me open so only the readers below request the manifest.
  register(new URL("./deploySleepableCssHook.mjs", import.meta.url));
  t.mock.method(globalThis, "fetch", () => new Promise<Response>(() => {}));
  const { default: ReactDOM } = await import("react-dom/client");
  const createRoot = t.mock.method(ReactDOM, "createRoot", { times: 1 });
  const container = document.body.appendChild(document.createElement("div"));
  container.id = "root";
  t.after(() => {
    act(() => createRoot.mock.calls[0]?.result.unmount());
    container.remove();
  });
  await act(async () => { await import("../src/main.tsx"); });

  mock.timers.enable({ apis: ["setInterval"] });
  setVisibility("visible");
  const server = serve();
  server.actions = ["tenants.manage"];
  const first = renderHook(useConsoleActions);
  await eventually(() => assert.equal(first.result.current.actions.has("tenants.manage"), true));
  first.unmount();

  const same = renderHook(useConsoleActions);
  assert.equal(same.result.current.actions.has("tenants.manage"), true);
  assert.equal(server.reads, 1, "an unchanged page shares the existing answer");
  same.unmount();

  server.actions = [];
  anotherTab().peer.postMessage("changed");
  await eventually(() => assert.equal(server.reads, 2, "the broadcast was received without a reader"));
  const next = renderHook(useConsoleActions);
  assert.equal(next.result.current.manifest.state, "answered");
  assert.equal(next.result.current.actions.has("tenants.manage"), false, "the revoked action never returns");
  assert.equal(server.reads, 2, "the returning page uses the updated answer");
});

test("sign-out stops refresh and the next sign-in starts one watch again", async () => {
  mock.timers.enable({ apis: ["setInterval"] });
  setVisibility("visible");
  const server = serve();
  assert.equal(await loadConsoleManifest(), true);
  mountConsole();
  notifySessionAuthenticated();
  assert.equal(server.reads, 2, "the root can attach after the first read");
  forgetConsoleManifest();
  mock.timers.tick(MANIFEST_REFRESH_MS);
  notifySessionAuthenticated();
  assert.equal(server.reads, 2, "signed-out pages stay idle");
  assert.equal(await loadConsoleManifest(), true);
  mock.timers.tick(MANIFEST_REFRESH_MS);
  assert.equal(server.reads, 4, "one read on sign-in and one poll");
});

test("remounting during a refresh shares the pending read and still tells other tabs", async () => {
  setVisibility("visible");
  const server = serve(locked);
  mountConsole();
  const first = renderNotice();
  await screen.findByRole("alert");
  const other = anotherTab();
  server.platform = undefined;
  const refreshed = refreshConsoleManifest();
  first.unmount();
  renderNotice();
  assert.equal(await refreshed, true);
  await waitFor(() => assert.deepEqual(other.heard, ["changed"]));
  assert.equal(server.reads, 2);
  assert.equal(noticeShown(), false, "the new reader sees the refresh");
});

test("a new console has its own first-read deadline and ignores the previous console's late refresh", async () => {
  const root = mountConsole();
  const server = serve();
  server.actions = ["tenants.manage"];
  const first = renderHook(useConsoleActions);
  await waitFor(() => assert.equal(first.result.current.actions.has("tenants.manage"), true));

  const oldRead = Promise.withResolvers<ConsoleManifest>();
  manifestModule.consoleManifestApi.manifest = () => oldRead.promise;
  const refresh = refreshConsoleManifest();
  first.unmount();
  root.unmount();

  mock.timers.enable({ apis: ["setTimeout"] });
  const newRead = Promise.withResolvers<ConsoleManifest>();
  let reads = 0;
  manifestModule.consoleManifestApi.manifest = () => { reads++; return newRead.promise; };
  mountConsole();
  const next = renderHook(useConsoleActions);
  assert.equal(reads, 1);
  assert.equal(next.result.current.manifest.state, "pending");
  assert.equal(next.result.current.actions.size, 0);
  act(() => mock.timers.tick(MANIFEST_FIRST_READ_DEADLINE_MS));
  assert.equal(next.result.current.manifest.state, "unread", "the old refresh cannot keep the new page waiting");

  const answer = { edition: "test", features: [], nav: [], banners: [] };
  await act(async () => { newRead.resolve({ ...answer, actions: [] }); });
  assert.equal(next.result.current.manifest.state, "answered", "the new page accepts its late answer");
  oldRead.resolve({ ...answer, actions: ["tenants.manage"] });
  assert.equal(await refresh, false);
  assert.equal(next.result.current.actions.has("tenants.manage"), false);
  assert.equal(reads, 1);
});

test("a refresh without a reader tells other tabs without starting a watch", async () => {
  mock.timers.enable({ apis: ["setInterval"] });
  setVisibility("visible");
  const server = serve();
  const other = anotherTab();
  assert.equal(await refreshConsoleManifest(), true);
  await eventually(() => assert.deepEqual(other.heard, ["changed"]));
  mock.timers.tick(MANIFEST_REFRESH_MS);
  assert.equal(server.reads, 1, "a one-off refresh does not keep polling");
});

// The child must exit on its own even when the parent suite uses --test-force-exit.
function runReader(setup: string, ...args: string[]) {
  const env = { ...process.env };
  delete env.NODE_TEST_CONTEXT;
  return promisify(execFile)(process.execPath, [
    "--import", "tsx", "./tests/fixtures/consoleManifestReader.ts", setup, ...args,
  ], { cwd: new URL("../", import.meta.url), env, timeout: 30_000 });
}

for (const setup of ["shared", "standalone", "plain", "root"]) {
  test(`a manifest reader with a ${setup} DOM exits without --test-force-exit`, async () => {
    const { stdout } = await runReader(setup);
    assert.match(stdout, /manifest loaded/);
  });
}

test("the root reader reports a failed assertion without waiting for the child timeout", async () => {
  await assert.rejects(runReader("root", "--offline"), {
    code: 1, killed: false, stdout: /manifest read failed/,
  });
});
