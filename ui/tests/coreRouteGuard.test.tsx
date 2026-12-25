// Exercises ui/src/app/CoreRouteGuard.tsx through the mounted console shell.
import assert from "node:assert/strict";
import fs from "node:fs";
import { register } from "node:module";
import { after, afterEach, test } from "node:test";
import React from "react";
import { I18nextProvider } from "react-i18next";
import { createI18n, dom } from "./helpers/dom.ts";
import { serverActionsForLevel, serverRouteActions } from "./helpers/serverRouteActions.ts";
import { trackMessageChannels } from "./helpers/trackedMessageChannels.ts";

register(new URL("./deploySleepableCssHook.mjs", import.meta.url));
const closeChannels = trackMessageChannels();
for (const name of ["KeyboardEvent", "PointerEvent", "MouseEvent", "FocusEvent", "Document", "HTMLAnchorElement", "HTMLDivElement", "HTMLSpanElement", "HTMLImageElement", "DocumentFragment", "Text", "Event", "CustomEvent", "AbortController", "AbortSignal"] as const) {
  if (dom.window[name]) Object.defineProperty(globalThis, name, { value: dom.window[name], configurable: true });
}
if (!("getAnimations" in dom.window.Element.prototype)) {
  Object.defineProperty(dom.window.Element.prototype, "getAnimations", { configurable: true, value: () => [] });
}
class SilentEventSource { readyState = 0; addEventListener() {} removeEventListener() {} close() {} }
Object.defineProperty(globalThis, "EventSource", { value: SilentEventSource, configurable: true });
Object.defineProperty(globalThis, "localStorage", { value: dom.window.localStorage, configurable: true });
Object.defineProperty(globalThis, "sessionStorage", { value: dom.window.sessionStorage, configurable: true });

const namespaces = fs.readdirSync(new URL("../src/i18n/locales/en/", import.meta.url)).map((file) => file.replace(/\.json$/, ""));
const { i18n, locale } = await createI18n(["common", ...namespaces.filter((ns) => ns !== "common")]);
const { act, cleanup, render, screen, waitFor } = await import("@testing-library/react");
const userEvent = (await import("@testing-library/user-event")).default;
const { MemoryRouter } = await import("react-router-dom");
const { ConfigProvider } = await import("antd");
const { default: App } = await import("../src/App.tsx");
const { navGroups, navGroupsFor } = await import("../src/navigation.tsx");
const { firstPageOf } = await import("../src/app/FirstPage.tsx");
const { resetBrandingForTest } = await import("../src/branding.tsx");
const { resetConsoleManifestForTest, setManifestDeadlineForTest, refreshConsoleManifest } = await import("../src/extensions/featureAccess.ts");
const { resetAnimationFrameScheduler } = await import("@base-ui/utils/useAnimationFrame");

const originalFetch = globalThis.fetch;
const routes = serverRouteActions();
const adminActions = [...new Set(routes.map(({ action }) => action))];
// Match the complete member ceiling from the server vocabulary, including
// member actions that are currently absent from the route table.
const memberActions = serverActionsForLevel("member");
const deploymentsReadActions = routes.filter(({ level, method, path }) =>
  level === "member" && method === "GET" && path === "/api/v1/deployments").map(({ action }) => action);
const manifest = (actions?: string[], tenantsAvailable = false) => Response.json({ edition: "community", features: [], nav: [], banners: [], actions, tenants_available: tenantsAvailable });
type ManifestReply = () => Response | Promise<Response>;

// Record every request apart from the shell's own endpoints. An unstubbed
// page read gets its own error, making a mounted page observable even if the
// guard immediately replaces it when a manifest answer comes in.
function serve(reply: ManifestReply, role: "admin" | "user" = "user") {
  const pageReads: string[] = [];
  const frame: Record<string, ManifestReply> = {
    "/api/v1/auth/me": () => Response.json({ id: 1, username: "viewer", role }),
    "/api/v1/auth/activity": () => Response.json({}),
    "/api/v1/branding": () => Response.json({ product_name: "", console_title: "", login_description: "", logo: "" }),
    "/api/v1/notices": () => Response.json({ notices: [], unread: 0 }),
    "/api/v1/updates": () => Response.json({ code: "UPDATE_CHECK_FAILED", message: "channel unreachable" }, { status: 502 }),
    "/api/v1/console/manifest": reply,
  };
  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const path = new URL(String(input instanceof Request ? input.url : input), "http://localhost/").pathname;
    if (frame[path]) return frame[path]();
    pageReads.push(path);
    return Response.json({ code: "NOT_FOUND", message: `no stub for ${path}` }, { status: 404 });
  }) as typeof fetch;
  return pageReads;
}

afterEach(() => {
  cleanup();
  globalThis.fetch = originalFetch;
  resetBrandingForTest();
  resetConsoleManifestForTest();
  setManifestDeadlineForTest();
  resetAnimationFrameScheduler();
});
after(() => closeChannels());

function mount(path: string) {
  render(
    <I18nextProvider i18n={i18n}>
      <ConfigProvider theme={{ token: { motion: false } }}>
        <MemoryRouter initialEntries={[path]}><App /></MemoryRouter>
      </ConfigProvider>
    </I18nextProvider>,
  );
}
const denied = { name: locale.routeGuard.title };
const home = { name: locale.routeGuard.goHome };

test("the initial landing page is chosen from the same offered menu entries", () => {
  const actions = { state: "answered" as const, actions: new Set(["tenants.manage"]) };
  const visible = navGroupsFor(navGroups, actions);
  assert.equal(visible.flatMap((group) => group.items).some((item) => item.key === "/tenants"), false);
  assert.equal(firstPageOf(visible), undefined);
});

for (const [path, heading, endpoint] of [
  ["/dashboard", locale.dashboard.title, "/api/v1/dashboard/summary"],
  ["/nodes", locale.nodes.page.title, "/api/v1/nodes"],
  ["/tenants", locale.tenants.title, "/api/v1/tenants"],
]) {
  test(`an administrator can open ${path} directly`, async () => {
    const reads = serve(() => manifest(adminActions, path === "/tenants"), "admin");
    mount(path);
    await screen.findByRole("heading", { name: heading });
    await waitFor(() => assert.ok(reads.includes(endpoint), reads.join(", ")));
    assert.equal(screen.queryByRole("heading", denied), null);
  });
}

for (const [reason, actions, tenantsAvailable] of [
  ["has no offer", adminActions, false],
  ["has no manage action", [], true],
] as const) {
  test(`a tenants page the server ${reason} is not found without reading tenants`, async () => {
    const reads = serve(() => manifest([...actions], tenantsAvailable), "admin");
    mount("/tenants");
    await screen.findByText(locale.common.notFound.title);
    assert.equal(screen.queryByRole("heading", denied), null);
    assert.deepEqual(reads, []);
  });
}

for (const [path, actions = deploymentsReadActions] of [
  ["/nodes"], ["/dashboard"], ["/settings"], ["/Nodes"], ["/%6eodes"],
  ["/networks/guide"], ["/evaluations/123"], ["/zstack"], ["/kubernetes"], ["/ai-store/ai-model?detail=7"],
  ["/monitor/d/123", memberActions.filter((action) => action !== "monitor.read")],
  ["/deploy", memberActions.filter((action) => action !== "deployments.create")],
  ["/deploy?edit=123", memberActions.filter((action) => action !== "deployments.update")],
] as const) {
  test(`${path} shows access denied before the forbidden page can read`, async () => {
    const reads = serve(() => manifest([...actions]));
    mount(path);
    await screen.findByRole("heading", denied);
    assert.deepEqual(reads, []);
  });
}

test("monitor detail allows monitor.read without fleet.read", async () => {
  const reads = serve(() => manifest(["monitor.read"]));
  mount("/monitor/d/123");
  await waitFor(() => assert.ok(reads.includes("/api/v1/monitor/deployments/123"), reads.join(", ")));
  assert.equal(screen.queryByRole("heading", denied), null);
});

test("the full member action ceiling cannot open a node terminal before any page API request", async () => {
  assert.ok(memberActions.includes("nodes.read"));
  assert.ok(!memberActions.includes("nodes.terminal"));
  const reads = serve(() => manifest(memberActions));
  mount("/nodes/123/terminal");
  await screen.findByRole("heading", denied);
  assert.deepEqual(reads, []);
});

for (const [path, action, expectedRead] of [
  ["/deploy", "deployments.create", "/api/v1/inference-templates/index"],
  ["/deploy?edit=0", "deployments.create", "/api/v1/inference-templates/index"],
  ["/deploy?from=123", "deployments.create", "/api/v1/deployments/123/draft"],
  ["/deploy?edit=123&from=456", "deployments.update", "/api/v1/deployments/123/draft"],
] as const) {
  test(`${path} allows the required ${action} action`, async () => {
    const reads = serve(() => manifest([action]));
    mount(path);
    await waitFor(() => assert.ok(reads.includes(expectedRead), reads.join(", ")));
    assert.equal(screen.queryByRole("heading", denied), null);
  });
}

test("analytics GPU detail requires fleet.read without usage.read", async () => {
  const reads = serve(() => manifest(["fleet.read"]));
  mount("/analytics/gpus");
  await screen.findByRole("heading", { name: locale.analytics.title });
  await waitFor(() => assert.ok(reads.includes("/api/v1/analytics/gpus"), reads.join(", ")));
  assert.equal(screen.queryByRole("heading", denied), null);
});

test("analytics GPU detail denies usage.read without fleet.read before any page API request", async () => {
  const reads = serve(() => manifest(["usage.read"]));
  mount("/analytics/gpus");
  await screen.findByRole("heading", denied);
  assert.deepEqual(reads, []);
});

test("a direct core link waits for the first manifest, then offers the first readable page after a refusal", async () => {
  const reply = Promise.withResolvers<Response>();
  const reads = serve(() => reply.promise);
  const user = userEvent.setup({ delay: null });
  mount("/nodes");
  const loading = await screen.findByText(locale.common.consoleExtension.loading);
  assert.ok(loading.closest("[role=status]"));
  assert.equal(screen.queryByRole("heading", { name: locale.nodes.page.title }), null);
  assert.deepEqual(reads, []);

  await act(async () => reply.resolve(manifest(deploymentsReadActions)));
  await screen.findByRole("heading", denied);
  assert.ok(screen.getByText(locale.routeGuard.description));
  assert.deepEqual(reads, []);
  await user.click(screen.getByRole("button", home));
  await screen.findByRole("heading", { name: locale.deployments.page.title });
  await waitFor(() => assert.ok(reads.includes("/api/v1/deployments")));
  assert.equal(screen.queryByRole("heading", denied), null);
});

test("an empty action list shows access denied without a home button", async () => {
  const reads = serve(() => manifest([]));
  mount("/dashboard");
  await screen.findByRole("heading", denied);
  assert.equal(screen.queryByRole("button", home), null);
  assert.deepEqual(reads, []);
});

const unavailable = () => Response.json({ code: "SERVICE_UNAVAILABLE", message: "busy" }, { status: 503 });
for (const [state, reply] of [["failed", unavailable], ["without actions", manifest]] as const) {
  test(`a manifest ${state} still lets a read page mount`, async () => {
    const reads = serve(reply);
    mount("/nodes");
    await screen.findByRole("heading", { name: locale.nodes.page.title });
    await waitFor(() => assert.ok(reads.includes("/api/v1/nodes")));
  });
  test(`a manifest ${state} keeps the tenants page's 404 without reading tenants`, async () => {
    const reads = serve(reply);
    mount("/tenants");
    await screen.findByText(locale.common.notFound.title);
    assert.equal(screen.queryByRole("heading", denied), null);
    assert.deepEqual(reads, []);
  });
}

test("a direct read page can mount past the first deadline even when a reread is pending", async () => {
  setManifestDeadlineForTest(50);
  const first = Promise.withResolvers<Response>();
  const reply = Promise.withResolvers<Response>();
  let manifestReads = 0;
  const reads = serve(() => {
    if (++manifestReads !== 1) return reply.promise;
    // A manifest refresh while the original read is still out.
    void refreshConsoleManifest();
    return first.promise;
  });
  mount("/nodes");
  await screen.findByRole("heading", { name: locale.nodes.page.title }, { timeout: 3000 });
  assert.equal(manifestReads, 2);
  await waitFor(() => assert.ok(reads.includes("/api/v1/nodes")));
  await act(async () => reply.resolve(manifest(deploymentsReadActions)));
  await screen.findByRole("heading", denied);
  await act(async () => first.resolve(manifest(adminActions)));
  assert.equal(screen.queryByRole("heading", { name: locale.nodes.page.title }), null);
  assert.ok(screen.getByRole("heading", denied));
});

for (const path of ["/does-not-exist", "/nodes/does-not-exist"]) {
  test(`an unknown route at ${path} is a 404 even when no actions are granted`, async () => {
    const reads = serve(() => manifest([]));
    mount(path);
    await screen.findByText(locale.common.notFound.title);
    assert.equal(screen.queryByRole("heading", denied), null);
    assert.deepEqual(reads, []);
  });
}

test("an evaluation detail can read when its parent entry is allowed", async () => {
  const actions = routes.filter(({ path, level }) => path === "/api/v1/benchmarks/{id}" && level === "member").map(({ action }) => action);
  assert.ok(actions.length);
  const reads = serve(() => manifest(actions));
  mount("/evaluations/123");
  await screen.findByText(locale.evaluations.detail.loadFailed);
  assert.ok(reads.includes("/api/v1/benchmarks/123"));
  assert.equal(screen.queryByRole("heading", denied), null);
});
