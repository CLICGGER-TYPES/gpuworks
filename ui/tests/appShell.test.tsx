// The console frame: top bar, side menu (ui/src/app/AppSidebar.tsx), the
// start page the console opens on (ui/src/app/FirstPage.tsx) and the content
// panel of ui/src/App.tsx, mounted whole behind a signed-in session.
//
// The server is a fetch stub that answers only the endpoints the frame itself
// reads; every other request gets a 404 and is recorded, so a page reaching for
// data shows its own error state instead of pretending to succeed.
import assert from "node:assert/strict";
import fs from "node:fs";
import { register } from "node:module";
import { pathToFileURL } from "node:url";
import { after, afterEach, beforeEach, test } from "node:test";
import React from "react";
import { I18nextProvider } from "react-i18next";
import { dom, createI18n } from "./helpers/dom.ts";
import { serverRouteActions } from "./helpers/serverRouteActions.ts";
import { trackMessageChannels } from "./helpers/trackedMessageChannels.ts";

// App.tsx imports page stylesheets; under node they load as empty modules.
register(pathToFileURL(new URL("./deploySleepableCssHook.mjs", import.meta.url).pathname));
const closeChannels = trackMessageChannels();
// Node's own, before the loop below replaces them: the Request bridge below needs both.
const NodeAbortController = globalThis.AbortController;
const NodeAbortSignal = globalThis.AbortSignal;
// Zeron hooks pass an AbortSignal to window.addEventListener; jsdom accepts only its own.
for (const name of ["KeyboardEvent", "PointerEvent", "MouseEvent", "FocusEvent", "Document", "HTMLAnchorElement", "HTMLDivElement", "HTMLSpanElement", "HTMLImageElement", "DocumentFragment", "Text", "Event", "CustomEvent", "AbortController", "AbortSignal"] as const) {
  if (dom.window[name]) Object.defineProperty(globalThis, name, { value: dom.window[name], configurable: true });
}
// Every data router (createMemoryRouter below) builds a Request for each
// navigation, with a signal from the global AbortController, which in this file
// is jsdom's. Node 22's Request accepts any signal-shaped object; Node 24's
// checks that it is Node's own AbortSignal and throws ("Expected signal to be
// an instance of AbortSignal"). A browser has one AbortSignal. Here the Request
// that router code sees takes the jsdom signal and forwards its abort to a Node
// one, for the whole file. (A Request made without a signal is fine: undici
// creates its own and never validates it. Only a signal passed in is checked.)
const NodeRequest = globalThis.Request;
class RequestWithJsdomSignal extends NodeRequest {
  constructor(input: RequestInfo | URL, init?: RequestInit) {
    const foreign = init?.signal;
    if (!foreign || foreign instanceof NodeAbortSignal) { super(input, init); return; }
    const bridge = new NodeAbortController();
    if (foreign.aborted) bridge.abort(foreign.reason);
    else foreign.addEventListener("abort", () => bridge.abort(foreign.reason), { once: true });
    super(input, { ...init, signal: bridge.signal });
  }
}
Object.defineProperty(globalThis, "Request", { value: RequestWithJsdomSignal, configurable: true, writable: true });
// jsdom has no Web Animations API; Base UI's ScrollArea asks which animations are running.
if (!("getAnimations" in dom.window.Element.prototype)) {
  Object.defineProperty(dom.window.Element.prototype, "getAnimations", { configurable: true, value: () => [] });
}
// The server event stream (/api/v1/events) never delivers here: pages show what they loaded.
class SilentEventSource { readyState = 0; addEventListener() {} removeEventListener() {} close() {} }
Object.defineProperty(globalThis, "EventSource", { value: SilentEventSource, configurable: true });
Object.defineProperty(globalThis, "localStorage", { value: dom.window.localStorage, configurable: true });
Object.defineProperty(globalThis, "sessionStorage", { value: dom.window.sessionStorage, configurable: true });

// Zeron's Sidebar reads "(max-width: 1279px)" through window.matchMedia and
// follows its change events. This one answers width queries from a settable
// window width and, like a browser, fires "change" only on lists whose answer flips.
let viewportWidth = 1440;
type MediaListener = (event: { matches: boolean; media: string }) => void;
const mediaLists = new Set<{ media: string; last: boolean; listeners: Set<MediaListener> }>();
function matchesQuery(query: string) {
  const max = /max-width:\s*(\d+(?:\.\d+)?)px/.exec(query);
  const min = /min-width:\s*(\d+(?:\.\d+)?)px/.exec(query);
  if (!max && !min) return false;
  return (!max || viewportWidth <= Number(max[1])) && (!min || viewportWidth >= Number(min[1]));
}
Object.defineProperty(dom.window, "matchMedia", {
  configurable: true,
  value: (media: string) => {
    const list = { media, last: matchesQuery(media), listeners: new Set<MediaListener>() };
    mediaLists.add(list);
    return {
      get matches() { return matchesQuery(media); },
      media,
      onchange: null,
      addListener: (listener: MediaListener) => list.listeners.add(listener),
      removeListener: (listener: MediaListener) => list.listeners.delete(listener),
      addEventListener: (_type: string, listener: MediaListener) => list.listeners.add(listener),
      removeEventListener: (_type: string, listener: MediaListener) => list.listeners.delete(listener),
      dispatchEvent: () => false,
    };
  },
});
function resizeTo(width: number) {
  viewportWidth = width;
  Object.defineProperty(dom.window, "innerWidth", { configurable: true, value: width });
  for (const list of mediaLists) {
    const matches = matchesQuery(list.media);
    if (matches === list.last) continue;
    list.last = matches;
    for (const listener of [...list.listeners]) listener({ matches, media: list.media });
  }
}

const namespaces = fs.readdirSync(new URL("../src/i18n/locales/en/", import.meta.url)).map((file) => file.replace(/\.json$/, ""));
const { i18n, locale } = await createI18n(["common", ...namespaces.filter((ns) => ns !== "common")]);
const common = locale.common;

const { act, cleanup, render, screen, waitFor, within } = await import("@testing-library/react");
const userEvent = (await import("@testing-library/user-event")).default;
const { MemoryRouter, RouterProvider, createMemoryRouter } = await import("react-router-dom");
const { ConfigProvider } = await import("antd");
const { default: App } = await import("../src/App.tsx");
const { navGroups } = await import("../src/navigation.tsx");
const { resetBrandingForTest } = await import("../src/branding.tsx");
// helpers/dom.ts drops a finished test's pending animation frames; Base UI's
// process-wide frame scheduler would then wait forever for the dropped one, and
// the next test's menus never open. Base UI ships this reset for test runners.
const { resetAnimationFrameScheduler } = await import("@base-ui/utils/useAnimationFrame");

const originalFetch = globalThis.fetch;
type Route = () => Response;
let unexpected: string[] = [];
// The actions of the server's route table, with their level: an
// administrator may take every one, a member the member ones, and an
// administrator of another tenant only those of the tenant action allowlist
// (internal/server/auth/action_tenants.go).
const routeActions = new Map(serverRouteActions().map((route) => [route.action, route.level]));
const adminActions = [...routeActions.keys()];
const memberActions = [...routeActions].filter(([, level]) => level === "member").map(([action]) => action);
const authSource = (file: string) => fs.readFileSync(new URL(`../../internal/server/auth/${file}`, import.meta.url), "utf8");
const actionNames = new Map([...authSource("action_vocabulary.go").matchAll(/^\t(Action\w+):\s+\{"([a-z_]+\.[a-z_]+)"/gm)].map((m) => [m[1], m[2]]));
const allowlist = authSource("action_tenants.go");
const allowlistBlock = allowlist.slice(allowlist.indexOf("var tenantActions"), allowlist.indexOf("\n}\n", allowlist.indexOf("var tenantActions")));
const tenantAdminActions = [...allowlistBlock.matchAll(/^\t(Action\w+):\s+true,/gm)].map((m) => actionNames.get(m[1])!);
// Every line of the block that sets an entry was read, whatever follows it
// on its line: the count is the block's own, not a floor that a line the
// parse misses could slip under.
const allowlistEntries = allowlistBlock.split("\n").filter((line) => /:\s+true,/.test(line)).length;
// The manifest as the server writes it: tenants_available only when true
// (omitempty), and only to a viewer whose actions include tenants.manage.
const manifestOf = (actions: string[], tenantsAvailable = false) => {
  // Checked where the fixture is built: inside the fetch stub a failed
  // assertion would only read as a manifest that could not be read.
  assert.ok(!tenantsAvailable || actions.includes("tenants.manage"), "the server offers the tenants page only with tenants.manage");
  return () => Response.json({ edition: "community", features: [], nav: [], banners: [], actions, ...(tenantsAvailable ? { tenants_available: true } : {}) });
};
// The frame's own reads, answered the way the server does for a signed-in administrator.
const frameRoutes: Record<string, Route> = {
  "/api/v1/auth/me": () => Response.json({ id: 1, username: "admin", role: "admin" }),
  "/api/v1/branding": () => Response.json({ product_name: "", console_title: "", login_description: "", logo: "" }),
  "/api/v1/notices": () => Response.json({ notices: [], unread: 0 }),
  // A platform administrator may take every action, tenants.manage included,
  // on an installation where a tenant can be created, so the server offers
  // the tenants page.
  "/api/v1/console/manifest": manifestOf(adminActions, true),
  // No update check result: the server could not reach the channel.
  "/api/v1/updates": () => Response.json({ code: "UPDATE_CHECK_FAILED", message: "channel unreachable" }, { status: 502 }),
};
function serve(overrides: Record<string, Route> = {}) {
  unexpected = [];
  const routes = { ...frameRoutes, ...overrides };
  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const path = new URL(String(input instanceof Request ? input.url : input), "http://localhost/").pathname;
    const route = routes[path];
    if (route) return route();
    unexpected.push(path);
    return Response.json({ code: "NOT_FOUND", message: `no stub for ${path}` }, { status: 404 });
  }) as typeof fetch;
}

beforeEach(() => {
  localStorage.clear();
  sessionStorage.clear();
  resizeTo(1440);
  resetBrandingForTest();
  serve();
});
afterEach(() => { cleanup(); resetAnimationFrameScheduler(); globalThis.fetch = originalFetch; });
after(() => closeChannels());

async function mountApp(path: string) {
  const view = render(
    <I18nextProvider i18n={i18n}>
      <ConfigProvider theme={{ token: { motion: false } }}>
        <MemoryRouter initialEntries={[path]}><App /></MemoryRouter>
      </ConfigProvider>
    </I18nextProvider>,
  );
  await screen.findByRole("complementary", { name: common.header.navigation });
  return view;
}
const menu = () => screen.getByRole("complementary", { name: common.header.navigation });
const sidebarState = () => menu().closest("[data-slot=sidebar]")?.getAttribute("data-state");
const toggleButton = () => within(menu()).getByRole("button", { name: /^(Collapse menu|Expand menu)$/ });

test("the menu lists every group and entry from navigation.tsx and marks the current route's entry", async () => {
  // A path below a menu entry with no page of its own still files under that entry.
  await mountApp("/nodes/does-not-exist");
  for (const group of navGroups) {
    const label = group.labelKey ? i18n.t(group.labelKey) : common.navigation.dashboard;
    const region = within(menu()).getByRole("region", { name: label });
    if (group.labelKey) assert.ok(within(region).getByText(label), `group heading ${label}`);
    const links = within(region).getAllByRole("link");
    assert.deepEqual(links.map((link) => link.textContent), group.items.map((item) => i18n.t(item.labelKey)));
    assert.deepEqual(links.map((link) => link.getAttribute("href")), group.items.map((item) => item.key));
  }
  const current = within(menu()).getAllByRole("link").filter((link) => link.getAttribute("aria-current") === "page");
  assert.deepEqual(current.map((link) => link.textContent), [common.navigation.nodes]);
});

test("following a menu link moves the current mark with the route", async () => {
  const user = userEvent.setup();
  await mountApp("/nodes/does-not-exist");
  await user.click(within(menu()).getByRole("link", { name: common.navigation.apiKeys }));
  await waitFor(() => assert.equal(within(menu()).getByRole("link", { name: common.navigation.apiKeys }).getAttribute("aria-current"), "page"));
  assert.equal(within(menu()).getByRole("link", { name: common.navigation.nodes }).getAttribute("aria-current"), null);
});

const navCollapsedKey = "gpuworks.navCollapsed";

test("the collapse button works from the keyboard, renames itself and the choice survives a reload", async () => {
  const user = userEvent.setup();
  await mountApp("/nodes/does-not-exist");
  assert.equal(sidebarState(), "expanded");
  const collapse = within(menu()).getByRole("button", { name: common.header.collapseNavigation });
  assert.equal(collapse.getAttribute("aria-expanded"), "true");
  collapse.focus();
  await user.keyboard("{Enter}");
  const expand = await within(menu()).findByRole("button", { name: common.header.expandNavigation });
  assert.equal(expand.getAttribute("aria-expanded"), "false");
  assert.equal(sidebarState(), "collapsed");
  assert.equal(localStorage.getItem(navCollapsedKey), "1");
  // Folded to icons, every entry keeps its name for assistive technology.
  assert.ok(within(menu()).getByRole("link", { name: common.navigation.nodes }));

  cleanup();
  await mountApp("/nodes/does-not-exist");
  assert.equal(sidebarState(), "collapsed", "the folded menu is remembered");
  toggleButton().focus();
  await user.keyboard(" ");
  await within(menu()).findByRole("button", { name: common.header.collapseNavigation });
  assert.equal(sidebarState(), "expanded");
  assert.equal(localStorage.getItem(navCollapsedKey), "0");
});

test("a folded menu names each entry in a tooltip", async () => {
  localStorage.setItem(navCollapsedKey, "1");
  const user = userEvent.setup();
  await mountApp("/nodes/does-not-exist");
  await user.hover(within(menu()).getByRole("link", { name: common.navigation.gpus }));
  const tip = await screen.findByRole("tooltip");
  assert.equal(tip.textContent, common.navigation.gpus);
});

test("below 1280px the menu folds to icons on its own and opening it there is not saved", async () => {
  resizeTo(1024);
  const user = userEvent.setup();
  await mountApp("/nodes/does-not-exist");
  assert.equal(sidebarState(), "collapsed");
  assert.equal(localStorage.getItem(navCollapsedKey), null, "folding for the window is not a preference");
  await user.click(within(menu()).getByRole("button", { name: common.header.expandNavigation }));
  await within(menu()).findByRole("button", { name: common.header.collapseNavigation });
  assert.equal(sidebarState(), "expanded");
  assert.equal(localStorage.getItem(navCollapsedKey), null, "a temporary opening is not saved");
  await user.click(toggleButton());
  await waitFor(() => assert.equal(sidebarState(), "collapsed"));
  assert.equal(localStorage.getItem(navCollapsedKey), null);
});

test("the menu follows the window across 1280px and keeps the user's choice above it", async () => {
  await mountApp("/nodes/does-not-exist");
  assert.equal(sidebarState(), "expanded");
  act(() => resizeTo(1100));
  await waitFor(() => assert.equal(sidebarState(), "collapsed"));
  act(() => resizeTo(1440));
  await waitFor(() => assert.equal(sidebarState(), "expanded"));
  assert.equal(localStorage.getItem(navCollapsedKey), null);
});

test("a browser that refuses storage still gets a working menu toggle", async () => {
  const blocked = {
    getItem() { throw new dom.window.DOMException("blocked", "SecurityError"); },
    setItem() { throw new dom.window.DOMException("blocked", "SecurityError"); },
    removeItem() {}, clear() {}, key: () => null, length: 0,
  };
  Object.defineProperty(globalThis, "localStorage", { value: blocked, configurable: true });
  try {
    const user = userEvent.setup();
    await mountApp("/nodes/does-not-exist");
    assert.equal(sidebarState(), "expanded", "unreadable storage means the default, expanded");
    await user.click(within(menu()).getByRole("button", { name: common.header.collapseNavigation }));
    await within(menu()).findByRole("button", { name: common.header.expandNavigation });
    assert.equal(sidebarState(), "collapsed");
  } finally {
    Object.defineProperty(globalThis, "localStorage", { value: dom.window.localStorage, configurable: true });
  }
});

test("every top bar control has a name, and the language and notice menus open from the frame", async () => {
  const { computeAccessibleName } = await import("dom-accessibility-api");
  const user = userEvent.setup();
  await mountApp("/nodes/does-not-exist");
  const banner = screen.getByRole("banner");
  const account = await within(banner).findByRole("button", { name: i18n.t("header.account", { name: "admin" }) });
  const names = within(banner).getAllByRole("button").map((button) => computeAccessibleName(button));
  assert.ok(names.every((name) => name.trim() !== ""), `unnamed top bar button among ${JSON.stringify(names)}`);
  assert.deepEqual(names, [common.notices.title, locale.ai.title, common.language.switch, account.getAttribute("aria-label")]);
  assert.ok(within(banner).queryByRole("button", { name: common.header.updateAvailable }) === null, "a failed update check says nothing");

  const language = within(banner).getByRole("button", { name: common.language.switch });
  await user.click(language);
  assert.ok(await screen.findByRole("menuitemradio", { name: "English" }));
  await user.keyboard("{Escape}");
  await waitFor(() => assert.ok(screen.queryByRole("menuitemradio", { name: "English" }) === null, "Escape closes the language menu"));
  assert.equal(language.getAttribute("aria-expanded"), "false");

  await user.click(within(banner).getByRole("button", { name: common.notices.title }));
  const panel = await screen.findByRole("dialog");
  assert.ok(await within(panel).findByText(common.notices.empty));

  await user.keyboard("{Escape}");
  await user.click(account);
  assert.ok(await screen.findByRole("menuitem", { name: common.header.logout }));
});

test("the assistant button opens and closes the resident panel and says so", async () => {
  const user = userEvent.setup();
  await mountApp("/nodes/does-not-exist");
  const banner = screen.getByRole("banner");
  const button = within(banner).getByRole("button", { name: locale.ai.title });
  assert.equal(button.getAttribute("aria-pressed"), "false");
  await user.click(button);
  await waitFor(() => assert.equal(button.getAttribute("aria-pressed"), "true"));
  await user.click(button);
  await waitFor(() => assert.equal(button.getAttribute("aria-pressed"), "false"));
});

test("a configured console title follows the logo in the top bar", async () => {
  serve({ "/api/v1/branding": () => Response.json({ product_name: "Acme AI", console_title: "Lab Console", login_description: "", logo: "" }) });
  await mountApp("/nodes/does-not-exist");
  const banner = screen.getByRole("banner");
  assert.ok(await within(banner).findByText("Lab Console"));
});

test("a menu page has no breadcrumb; a page below one names its section, parent and current page", async () => {
  await mountApp("/apikeys");
  assert.ok(await screen.findByRole("heading", { level: 2, name: locale.apikeys.title }));
  assert.ok(screen.queryByRole("navigation", { name: "breadcrumb" }) === null);
  // The page inside the frame asked for its own data and shows the server's refusal.
  assert.ok(unexpected.includes("/api/v1/apikeys"), `requests: ${unexpected.join(", ")}`);
  await waitFor(() => assert.ok(screen.getAllByRole("alert").some((alert) => alert.textContent?.includes("no stub for /api/v1/apikeys"))));
  cleanup();
  await mountApp("/evaluations/compare");
  const trail = await screen.findByRole("navigation", { name: "breadcrumb" });
  assert.deepEqual(within(trail).getAllByRole("listitem").map((item) => item.textContent), [common.navigation.groups.inference, locale.evaluations.list.breadcrumb.evaluations, locale.evaluations.compare.title]);
  assert.equal(within(trail).getByRole("link", { name: locale.evaluations.list.breadcrumb.evaluations }).getAttribute("href"), "/evaluations");
  assert.equal(within(menu()).getByRole("link", { name: common.navigation.evaluations }).getAttribute("aria-current"), "page");
});

test("the old models address lands on the models entry with its query", async () => {
  await mountApp("/ai-store/ai-model?detail=7");
  await waitFor(() => assert.equal(within(menu()).getByRole("link", { name: common.navigation.models }).getAttribute("aria-current"), "page"));
});

// The private cloud page and the Kubernetes page became the external platforms list
// (ui/src/pages/CloudProvidersPage.tsx), opened on private clouds and on what connects Kubernetes.
// The accounts as GET /api/v1/providers answers them, each with its kind's category and resources and the
// nodes that joined through it; the cluster entries as GET /api/v1/kube/clusters does: one connected on its
// own, which is a row of the list, and one made from the Alibaba Cloud account's cluster, which is not.
const kubeEntry = {
  id: 1, uuid: "7c1b6f0e-0000-4000-8000-000000000001", name: "edge-k3s", namespace: "gpuworks-system", server_url: "http://localhost", agent_image: "",
  agent_image_source: "dockerhub", effective_agent_image: "gpuworks/gpuworks-agent:v1",
  node_selector: "", state_dir: "/opt/gpuworks", runtime_class: "", image_pull_secret: "", containerd_socket: "", api_server: "",
  engine_ports: "40000-42767", idle_return_seconds: 60, priority: 10000, allow_preemption: false, cluster_uid: "0f7d2c1a-0000-4000-8000-00000000000a", revoked: false,
  node_count: 2, vendors: [{ vendor: "nvidia", nodes: 2 }],
  created_at: "2026-11-01T08:00:00Z", apply_command: "kubectl apply -f 'http://localhost/kube/manifest.yaml?token=t'", stalled: false, pool_ids: [], namespace_shared_with: [],
  can_apply: false, can_remove: false, operation_blocked: "no_source", state: "active", category: "kubernetes", resources: [{ type: "kubernetes" }],
};
const platforms = {
  "/api/v1/providers": () => Response.json({ items: [
    { id: 1, name: "Pods", kind: "runpod", category: "public_cloud", state: "valid", instance_count: 3, resources: [{ type: "container", product: "Pod" }], node_count: 1, created_at: "2026-11-01T08:00:00Z", updated_at: "2026-11-01T08:00:00Z" },
    { id: 2, name: "Hosts", kind: "zstack", category: "private_cloud", state: "valid", instance_count: 2, resources: [{ type: "host" }], node_count: 0, created_at: "2026-11-01T08:00:00Z", updated_at: "2026-11-01T08:00:00Z" },
    { id: 3, name: "Ali", kind: "aliyun", category: "public_cloud", state: "valid", instance_count: 5, resources: [{ type: "vm", product: "ECS" }, { type: "kubernetes", product: "ACK" }], node_count: 4, created_at: "2026-11-01T08:00:00Z", updated_at: "2026-11-01T08:00:00Z" },
  ], total: 3 }),
  "/api/v1/providers/kinds": () => Response.json({ items: [], total: 0, categories: [{ id: "kubernetes", resources: [{ type: "kubernetes" }], kube_cluster: true, kinds: [] }] }),
  "/api/v1/kube/clusters": () => Response.json({ items: [
    kubeEntry,
    { ...kubeEntry, id: 2, uuid: "7c1b6f0e-0000-4000-8000-000000000002", name: "ack-prod", node_count: 4, pool_ids: ["np-l20"], can_apply: true, can_remove: true, operation_blocked: undefined,
      source: { provider_id: 3, provider_name: "Ali", provider_kind: "aliyun", cluster_id: "c-ack-prod" } },
  ], total: 2 }),
};

test("the old private cloud address opens the external platforms page on the private clouds", async () => {
  serve(platforms);
  await mountApp("/zstack");
  assert.ok(await screen.findByRole("heading", { level: 2, name: locale.providers.platforms.title }));
  assert.ok(await screen.findByText("Hosts"));
  // What the old page listed: private clouds, without the public ones.
  assert.equal(screen.queryAllByText("Pods").length, 0);
  assert.ok(within(screen.getByRole("group", { name: "Filtered" })).getByRole("button", { name: /^Clear filter: Platform type Private cloud/ }));
  assert.equal(within(menu()).getByRole("link", { name: common.navigation.platforms }).getAttribute("aria-current"), "page");
});

test("going back from the old private cloud address returns to the page before it, not to the old address", async () => {
  serve(platforms);
  const router = createMemoryRouter([{ path: "*", element: <App /> }], { initialEntries: ["/apikeys", "/zstack"], initialIndex: 1 });
  render(<I18nextProvider i18n={i18n}><ConfigProvider theme={{ token: { motion: false } }}><RouterProvider router={router} /></ConfigProvider></I18nextProvider>);
  await screen.findByRole("heading", { level: 2, name: locale.providers.platforms.title });
  assert.equal(router.state.location.pathname + router.state.location.search, "/providers?category=private_cloud");
  await act(() => router.navigate(-1));
  assert.equal(router.state.location.pathname, "/apikeys");
  assert.ok(await screen.findByRole("heading", { level: 2, name: locale.apikeys.title }));
});

test("the old Kubernetes address opens the external platforms page on what connects Kubernetes", async () => {
  serve(platforms);
  await mountApp("/kubernetes");
  assert.ok(await screen.findByRole("heading", { level: 2, name: locale.providers.platforms.title }));
  // What the old page listed, where it is now: the cluster connected on its own and the account whose clusters connect.
  assert.ok(await screen.findByText("edge-k3s"));
  assert.ok(screen.getByText("Ali"));
  assert.equal(screen.queryAllByText("Pods").length, 0, "an account that connects no Kubernetes is filtered out");
  assert.equal(screen.queryAllByText("Hosts").length, 0);
  assert.ok(within(screen.getByRole("group", { name: "Filtered" })).getByRole("button", { name: /^Clear filter: Connects Kubernetes/ }));
  assert.equal(within(menu()).getByRole("link", { name: common.navigation.platforms }).getAttribute("aria-current"), "page");
});

test("going back from the old Kubernetes address returns to the page before it, not to the old address", async () => {
  serve(platforms);
  const router = createMemoryRouter([{ path: "*", element: <App /> }], { initialEntries: ["/apikeys", "/kubernetes"], initialIndex: 1 });
  render(<I18nextProvider i18n={i18n}><ConfigProvider theme={{ token: { motion: false } }}><RouterProvider router={router} /></ConfigProvider></I18nextProvider>);
  await screen.findByRole("heading", { level: 2, name: locale.providers.platforms.title });
  assert.equal(router.state.location.pathname + router.state.location.search, "/providers?resource=kubernetes");
  await act(() => router.navigate(-1));
  assert.equal(router.state.location.pathname, "/apikeys");
  assert.ok(await screen.findByRole("heading", { level: 2, name: locale.apikeys.title }));
});

test("without a session the frame is not shown, only the sign-in form", async () => {
  serve({ "/api/v1/auth/me": () => Response.json({ code: "AUTHENTICATION_REQUIRED", message: "sign in" }, { status: 401 }) });
  render(<I18nextProvider i18n={i18n}><MemoryRouter initialEntries={["/nodes"]}><App /></MemoryRouter></I18nextProvider>);
  assert.ok(await screen.findByRole("textbox", { name: locale.auth.username }));
  assert.ok(screen.queryByRole("complementary", { name: common.header.navigation }) === null);
  assert.ok(screen.queryByRole("banner") === null);
});

test("a successful password change keeps its notice visible after the shell signs out", async () => {
  const auth = locale.auth.changePassword;
  const sent: string[] = [];
  serve({
    "/api/v1/auth/password": () => { sent.push("password"); return Response.json({ status: "password_changed" }); },
    "/api/v1/auth/logout": () => { sent.push("logout"); return Response.json({ ok: true }); },
  });
  await mountApp("/nodes/does-not-exist");
  const user = userEvent.setup({ delay: null });
  await user.click(screen.getByRole("button", { name: "Account: admin" }));
  await user.click(await screen.findByText(common.header.changePassword));
  await user.type(await screen.findByLabelText(auth.current, { normalizer: (text) => text.replace(/\s*\*$/, "").trim() }), "old-password-1");
  await user.type(screen.getByLabelText(auth.next, { normalizer: (text) => text.replace(/\s*\*$/, "").trim() }), "Tiger#Lake9");
  await user.type(screen.getByLabelText(auth.confirm, { normalizer: (text) => text.replace(/\s*\*$/, "").trim() }), "Tiger#Lake9");
  await user.keyboard("{Enter}");
  await screen.findByRole("textbox", { name: locale.auth.username });
  assert.equal(screen.queryByRole("banner"), null, "the authenticated shell unmounted");
  assert.deepEqual(sent, ["password", "logout"]);
  assert.ok(await screen.findByText(auth.done), "password success notice survives logout");
  const { message } = await import("../src/ui-kit/feedback/index.tsx");
  message.destroy();
});

/** The shell under a memory router whose address the test reads, signed in as /auth/me answers. */
async function mountAt(path: string) {
  const router = createMemoryRouter([{ path: "*", element: <App /> }], { initialEntries: [path] });
  render(<I18nextProvider i18n={i18n}><ConfigProvider theme={{ token: { motion: false } }}><RouterProvider router={router} /></ConfigProvider></I18nextProvider>);
  await screen.findByRole("complementary", { name: common.header.navigation });
  return router;
}

async function signOut(account: string) {
  const user = userEvent.setup({ delay: null });
  await user.click(screen.getByRole("button", { name: `Account: ${account}` }));
  await user.click(await screen.findByRole("menuitem", { name: common.header.logout }));
  await screen.findByRole("textbox", { name: locale.auth.username });
}

test("a tenant's user who signs out lands on the tenant's sign-in page that /auth/me names", async () => {
  serve({
    "/api/v1/auth/me": () => Response.json({ id: 7, username: "chief", role: "admin", tenant: { id: 2, slug: "acme", name: "Acme Labs", sign_in_path: "/t/acme/login" } }),
    "/api/v1/auth/logout": () => Response.json({ ok: true }),
    "/api/v1/auth/sign-in-options": () => Response.json({ local_password: "all", password_form: "shown", entries: [], tenant: { slug: "acme", name: "Acme Labs" } }),
    "/api/v1/updates/prefetch": () => Response.json({}),
  });
  const router = await mountAt("/nodes/does-not-exist");
  await signOut("chief");
  assert.equal(router.state.location.pathname, "/t/acme/login");
});

test("the default tenant's user who signs out keeps the address, to come back to it", async () => {
  serve({
    "/api/v1/auth/me": () => Response.json({ id: 1, username: "admin", role: "admin", tenant: { id: 1, slug: "default", name: "Default", sign_in_path: "/login" } }),
    "/api/v1/auth/logout": () => Response.json({ ok: true }),
    "/api/v1/auth/sign-in-options": () => Response.json({ local_password: "all", password_form: "shown", entries: [] }),
    "/api/v1/updates/prefetch": () => Response.json({}),
  });
  const router = await mountAt("/nodes/does-not-exist");
  await signOut("admin");
  assert.equal(router.state.location.pathname, "/nodes/does-not-exist");
});

test("a signed-in visit to a tenant's sign-in page opens the dashboard", async () => {
  const router = await mountAt("/t/acme/login");
  await waitFor(() => assert.equal(router.state.location.pathname, "/dashboard"));
});

test("the menu shows what the manifest lets each viewer use, and the console opens on its first entry", async () => {
  const { resetConsoleManifestForTest } = await import("../src/extensions/featureAccess.ts");
  assert.ok(memberActions.length > 20 && memberActions.length < adminActions.length, `${memberActions.length} member actions of ${adminActions.length}`);
  assert.ok(allowlistEntries > 0 && tenantAdminActions.length === allowlistEntries && tenantAdminActions.every(Boolean),
    `the tenant action allowlist: ${tenantAdminActions.length} of ${allowlistEntries} entries read: ${tenantAdminActions.join(", ")}`);
  const label = (key: string) => i18n.t(navGroups.flatMap((group) => group.items).find((item) => item.key === key)!.labelKey);
  const everyEntry = navGroups.flatMap((group) => group.items).map((item) => item.key);
  for (const viewer of [
    { name: "an administrator", role: "admin", tenant: 1, actions: adminActions, tenantsAvailable: true, entries: everyEntry, opens: "/dashboard" },
    // tenants.manage alone does not show the entry: the server offers the
    // page only while a tenant can be created or one besides the default
    // exists, and says so with tenants_available.
    { name: "an administrator not offered the tenants page", role: "admin", tenant: 1, actions: adminActions, entries: everyEntry.filter((key) => key !== "/tenants"), opens: "/dashboard" },
    { name: "a member", role: "user", tenant: 1, actions: memberActions, entries: everyEntry.filter((key) => key !== "/tenants"), opens: "/dashboard" },
    { name: "an administrator of another tenant", role: "admin", tenant: 2, actions: tenantAdminActions,
      entries: ["/models", "/inference-templates", "/images", "/deployments", "/batches", "/evaluations", "/apikeys"], opens: "/models" },
  ]) {
    resetConsoleManifestForTest();
    serve({
      "/api/v1/auth/me": () => Response.json({ id: 7, username: "chief", role: viewer.role,
        tenant: viewer.tenant === 1 ? { id: 1, slug: "default", name: "Default", sign_in_path: "/login" } : { id: 2, slug: "acme", name: "Acme Labs", sign_in_path: "/t/acme/login" } }),
      "/api/v1/console/manifest": manifestOf(viewer.actions, viewer.tenantsAvailable),
    });
    const router = await mountAt("/");
    await waitFor(() => assert.equal(router.state.location.pathname, viewer.opens, `${viewer.name} opens on ${viewer.opens}`));
    await waitFor(() => assert.deepEqual(within(menu()).getAllByRole("link").map((link) => link.textContent), viewer.entries.map(label), `${viewer.name}'s menu`));
    cleanup();
  }
  resetConsoleManifestForTest();
});

test("signing in on a tenant's page opens the first page the manifest grants, not a refused dashboard", async () => {
  const { resetConsoleManifestForTest } = await import("../src/extensions/featureAccess.ts");
  resetConsoleManifestForTest();
  serve({
    "/api/v1/auth/me": () => Response.json({ id: 7, username: "chief", role: "admin", tenant: { id: 2, slug: "acme", name: "Acme Labs", sign_in_path: "/t/acme/login" } }),
    "/api/v1/console/manifest": manifestOf(tenantAdminActions),
  });
  const router = await mountAt("/t/acme/login");
  await waitFor(() => assert.equal(router.state.location.pathname, "/models"));
  assert.ok(within(menu()).queryByRole("link", { name: common.navigation.dashboard }) === null, "no dashboard entry");
  resetConsoleManifestForTest();
});

test("a manifest that answers after its deadline: the console opens without it, then the menu and the start page follow the answer", async () => {
  const { resetConsoleManifestForTest, setManifestDeadlineForTest } = await import("../src/extensions/featureAccess.ts");
  resetConsoleManifestForTest();
  setManifestDeadlineForTest(50);
  try {
    for (const followsALink of [false, true]) {
      resetConsoleManifestForTest();
      let answer: () => void = () => {};
      serve({
        "/api/v1/auth/me": () => Response.json({ id: 7, username: "chief", role: "admin", tenant: { id: 2, slug: "acme", name: "Acme Labs", sign_in_path: "/t/acme/login" } }),
        "/api/v1/console/manifest": () => new Promise<Response>((resolve) => { answer = () => resolve(manifestOf(tenantAdminActions)()); }),
      });
      const router = await mountAt("/");
      // Past the deadline: every reading entry shows and the console opens on the dashboard.
      await waitFor(() => assert.equal(router.state.location.pathname, "/dashboard"));
      await waitFor(() => assert.ok(within(menu()).getByRole("link", { name: common.navigation.nodes })));
      // The viewer is on the page once it shows: the current menu entry says so.
      const current = () => within(menu()).getAllByRole("link").filter((link) => link.getAttribute("aria-current") === "page").map((link) => link.getAttribute("href"));
      await waitFor(() => assert.deepEqual(current(), ["/dashboard"]));
      if (followsALink) {
        const user = userEvent.setup({ delay: null });
        await user.click(within(menu()).getByRole("link", { name: common.navigation.batches }));
        await waitFor(() => assert.equal(router.state.location.pathname, "/batches"));
        await waitFor(() => assert.deepEqual(current(), ["/batches"]));
      }
      answer();
      // The answer comes: the menu keeps only what it grants ...
      await waitFor(() => assert.ok(within(menu()).queryByRole("link", { name: common.navigation.nodes }) === null, "the nodes entry goes"));
      assert.deepEqual(within(menu()).getAllByRole("link").map((link) => link.getAttribute("href")), ["/models", "/inference-templates", "/images", "/deployments", "/batches", "/evaluations", "/apikeys"]);
      // ... and a start page chosen without it moves, unless the viewer has gone on.
      await waitFor(() => assert.equal(router.state.location.pathname, followsALink ? "/batches" : "/models"));
      cleanup();
    }
  } finally {
    setManifestDeadlineForTest();
    resetConsoleManifestForTest();
  }
});

test("a manifest that cannot be read hides no page's entry but the tenants one, and the console opens on the dashboard", async () => {
  const { resetConsoleManifestForTest } = await import("../src/extensions/featureAccess.ts");
  resetConsoleManifestForTest();
  serve({ "/api/v1/console/manifest": () => Response.json({ code: "SERVICE_UNAVAILABLE", error: "busy" }, { status: 503 }) });
  const router = await mountAt("/");
  await waitFor(() => assert.equal(router.state.location.pathname, "/dashboard"));
  const keys = navGroups.flatMap((group) => group.items).filter((item) => item.key !== "/tenants").map((item) => i18n.t(item.labelKey));
  await waitFor(() => assert.deepEqual(within(menu()).getAllByRole("link").map((link) => link.textContent), keys));
  resetConsoleManifestForTest();
});
