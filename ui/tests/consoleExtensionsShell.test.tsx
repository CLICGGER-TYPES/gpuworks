// Console overlays in the frame: ui/src/App.tsx (extension routes before the
// not-found page, top bar controls), ui/src/app/AppSidebar.tsx (menu entries)
// and ui/src/pages/SettingsPage.tsx (tabs and cards on built-in tabs), each shown the way the server's
// GET /api/v1/console/manifest says: full, read-only, locked or hidden.
//
// The server is a fetch stub answering the frame's own reads and the manifest;
// every other request gets a 404, so pages show their own error state.
import assert from "node:assert/strict";
import fs from "node:fs";
import { register } from "node:module";
import { pathToFileURL } from "node:url";
import { after, afterEach, beforeEach, test } from "node:test";
import React from "react";
import { I18nextProvider, useTranslation } from "react-i18next";
import { dom, createI18n } from "./helpers/dom.ts";
import { serverRouteActions } from "./helpers/serverRouteActions.ts";
import { trackMessageChannels } from "./helpers/trackedMessageChannels.ts";

register(pathToFileURL(new URL("./deploySleepableCssHook.mjs", import.meta.url).pathname));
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
const common = locale.common;

const { cleanup, render, screen, waitFor, within } = await import("@testing-library/react");
const userEvent = (await import("@testing-library/user-event")).default;
const { MemoryRouter } = await import("react-router-dom");
const { ConfigProvider } = await import("antd");
const { default: App } = await import("../src/App.tsx");
const registry = await import("../src/extensions/index.ts");
const { resetConsoleManifestForTest } = await import("../src/extensions/featureAccess.ts");
const { resetBrandingForTest } = await import("../src/branding.tsx");
const { resetAnimationFrameScheduler } = await import("@base-ui/utils/useAnimationFrame");
type SlotProps = import("../src/extensions/types.ts").SlotProps;
type ConsoleExtension = import("../src/extensions/types.ts").ConsoleExtension;

// A fake overlay: a page, a menu entry, a settings tab and a top bar control,
// all behind one feature key, with its own translations.
function AuditPage({ readOnly }: SlotProps) {
  const { t } = useTranslation();
  return (
    <section>
      <h2>{t("audit:page.title")}</h2>
      <p>{readOnly ? "mode: read-only" : "mode: writable"}</p>
      <button type="button" disabled={readOnly}>{t("audit:page.export")}</button>
    </section>
  );
}
function AuditSettings({ readOnly }: SlotProps) {
  return <p>{readOnly ? "audit settings: read-only" : "audit settings: writable"}</p>;
}
function AuditHeader({ readOnly }: SlotProps) {
  return <button type="button" aria-label={readOnly ? "Audit alerts (read-only)" : "Audit alerts"}>!</button>;
}
const auditExtension: ConsoleExtension = {
  id: "audit",
  routes: [{ path: "/audit", component: AuditPage, feature: "audit.log" }],
  navItems: [{ group: "admin", key: "/audit", icon: <span />, labelKey: "audit:nav.audit", feature: "audit.log" }],
  settingsTabs: [{ key: "audit", labelKey: "audit:settings.tab", component: AuditSettings, feature: "audit.log" }],
  headerItems: [{ key: "audit-alerts", component: AuditHeader, feature: "audit.log" }],
  locales: {
    en: { audit: { nav: { audit: "Audit log" }, page: { title: "Audit events", export: "Export" }, settings: { tab: "Audit" } } },
    zh: { audit: { nav: { audit: "审计日志" }, page: { title: "审计事件", export: "导出" }, settings: { tab: "审计" } } },
  },
};
registry.registerExtensionLocales(i18n, [auditExtension]);

const originalFetch = globalThis.fetch;
type Route = () => Response | Promise<Response>;
let unexpected: string[] = [];
let manifestReads = 0;
const frameRoutes: Record<string, Route> = {
  "/api/v1/auth/me": () => Response.json({ id: 1, username: "admin", role: "admin" }),
  "/api/v1/branding": () => Response.json({ product_name: "", console_title: "", login_description: "", logo: "" }),
  "/api/v1/notices": () => Response.json({ notices: [], unread: 0 }),
  "/api/v1/updates": () => Response.json({ code: "UPDATE_CHECK_FAILED", message: "channel unreachable" }, { status: 502 }),
};
// role is what GET /api/v1/auth/me answers: "admin" or "user".
function serve(manifest?: Route, role: "admin" | "user" = "admin") {
  unexpected = [];
  manifestReads = 0;
  const routes: Record<string, Route> = { ...frameRoutes, "/api/v1/auth/me": () => Response.json({ id: 1, username: "viewer", role }) };
  if (manifest) routes["/api/v1/console/manifest"] = () => { manifestReads++; return manifest(); };
  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const path = new URL(String(input instanceof Request ? input.url : input), "http://localhost/").pathname;
    const route = routes[path];
    if (route) return route();
    unexpected.push(path);
    return Response.json({ code: "NOT_FOUND", message: `no stub for ${path}` }, { status: 404 });
  }) as typeof fetch;
}
// The manifest as the server writes it, with audit.log at the given access.
const manifestWith = (access: string) => () => new Response(
  `{"edition":"test","features":[{"key":"audit.log","access":"${access}","presentation":"promote","link":"https://example.com/audit"}],"nav":[],"banners":[]}`,
  { headers: { "Content-Type": "application/json" } },
);

beforeEach(() => {
  localStorage.clear();
  resetBrandingForTest();
  resetConsoleManifestForTest();
});
afterEach(() => {
  cleanup();
  resetAnimationFrameScheduler();
  globalThis.fetch = originalFetch;
  registry.setConsoleExtensionsForTest(undefined);
});
after(() => closeChannels());

async function mountApp(path: string) {
  render(
    <I18nextProvider i18n={i18n}>
      <ConfigProvider theme={{ token: { motion: false } }}>
        <MemoryRouter initialEntries={[path]}><App /></MemoryRouter>
      </ConfigProvider>
    </I18nextProvider>,
  );
  await screen.findByRole("complementary", { name: common.header.navigation });
}
const menu = () => screen.getByRole("complementary", { name: common.header.navigation });
// The frame's top bar (a page header below it is a banner too).
const topBar = () => document.querySelector<HTMLElement>("header.app-header")!;
const adminLinks = () => within(within(menu()).getByRole("region", { name: common.navigation.groups.admin })).getAllByRole("link");
const builtInTabs = ["general", "access", "inference", "integrations", "pull", "sync", "updates", "data", "diagnostics"].map((key) => locale.settings.page.tabs[key]);
// The settings page lists its categories in its own menu.
const settingsNav = () => screen.queryByRole("navigation", { name: locale.settings.page.nav });
const settingsCategories = () => { const nav = settingsNav(); return nav ? within(nav).getAllByRole("link").map((link) => link.textContent) : []; };
// The category the settings page shows is the menu link marked as the current page.
const currentCategory = () => { const nav = settingsNav(); return nav ? within(nav).getAllByRole("link").find((link) => link.getAttribute("aria-current") === "page")?.textContent : undefined; };

test("with no extension the frame is the built-in one and reads the manifest once, for its banners", async () => {
  serve(() => Response.json({ edition: "community", features: [], nav: [], banners: [] }));
  await mountApp("/audit");
  // The whole menu, group by group: name, then each entry's label and address.
  const regions = within(menu()).getAllByRole("region");
  const structure = regions.map((region) => [region.getAttribute("aria-label"), within(region).getAllByRole("link").map((link) => `${link.textContent} ${link.getAttribute("href")}`)]);
  assert.deepEqual(structure, [
    ["Overview", ["Overview /dashboard"]],
    ["Monitoring & Analytics", ["Monitor Center /monitor", "Scheduling analysis /scheduling", "Usage analytics /analytics"]],
    ["Compute", ["External Platforms /providers", "Compute Nodes /nodes", "GPU Devices /gpus", "Storage /storage", "Networks /networks"]],
    ["Models", ["Model Repository /models", "Inference Templates /inference-templates", "Images /images"]],
    ["Inference", ["Inference Services /deployments", "Batches /batches", "Playground /playground/chat", "Evaluations /evaluations"]],
    ["Administration", ["API Tokens /apikeys", "Logs /logs", "Settings /settings"]],
  ]);
  assert.ok(await screen.findByText(common.notFound.title), "an unregistered page is not found");
  assert.equal(within(topBar()).queryByRole("button", { name: /Audit alerts/ }), null);
  cleanup();
  await mountApp("/settings");
  await waitFor(() => assert.deepEqual(settingsCategories(), builtInTabs));
  assert.equal(manifestReads, 1, "the banners read the manifest once and the remount reuses it");
  assert.equal(unexpected.includes("/api/v1/console/manifest"), false);
});

test("a full feature adds its page, menu entry, settings tab, top bar control and translations", async () => {
  registry.setConsoleExtensionsForTest([auditExtension]);
  serve(manifestWith("full"));
  const user = userEvent.setup();
  await mountApp("/dashboard");
  const entry = await within(menu()).findByRole("link", { name: "Audit log" });
  assert.deepEqual(adminLinks().map((link) => link.textContent), [common.navigation.apiKeys, common.navigation.logs, common.navigation.settings, "Audit log"]);
  assert.ok(within(topBar()).getByRole("button", { name: "Audit alerts" }));
  await user.click(entry);
  assert.ok(await screen.findByRole("heading", { name: "Audit events" }));
  assert.ok(screen.getByText("mode: writable"));
  assert.equal((screen.getByRole("button", { name: "Export" }) as HTMLButtonElement).disabled, false);
  await waitFor(() => assert.equal(within(menu()).getByRole("link", { name: "Audit log" }).getAttribute("aria-current"), "page"));
  assert.equal(manifestReads, 1, "the frame's readers share one manifest read");

  await user.click(within(menu()).getByRole("link", { name: common.navigation.settings }));
  await waitFor(() => assert.deepEqual(settingsCategories(), [...builtInTabs, "Audit"]));
  await user.click(within(settingsNav()!).getByRole("link", { name: "Audit" }));
  assert.ok(await screen.findByText("audit settings: writable"));
});

test("a read-only feature renders the same entries with readOnly set", async () => {
  registry.setConsoleExtensionsForTest([auditExtension]);
  serve(manifestWith("read_only"));
  await mountApp("/audit");
  assert.ok(await screen.findByText("mode: read-only"));
  assert.equal((screen.getByRole("button", { name: "Export" }) as HTMLButtonElement).disabled, true);
  assert.ok(within(topBar()).getByRole("button", { name: "Audit alerts (read-only)" }));
  assert.ok(within(menu()).getByRole("link", { name: "Audit log" }));
  cleanup();
  await mountApp("/settings#audit");
  assert.ok(await screen.findByText("audit settings: read-only"));
});

test("a locked feature keeps its menu entry, marked locked, and its page explains with the server's link instead of the content", async () => {
  registry.setConsoleExtensionsForTest([auditExtension]);
  serve(manifestWith("locked"));
  await mountApp("/audit");
  // The lock icon names itself, so the entry reads as the label followed by "Locked".
  const entry = await within(menu()).findByRole("link", { name: new RegExp(`^Audit log\\s*${common.consoleExtension.locked.badge}$`) });
  assert.equal(entry.getAttribute("href"), "/audit");
  assert.ok(await screen.findByText(common.consoleExtension.locked.title));
  const more = screen.getByRole("link", { name: common.consoleExtension.locked.learnMore });
  assert.equal(more.getAttribute("href"), "https://example.com/audit");
  assert.equal(more.getAttribute("target"), "_blank");
  assert.equal(screen.queryByRole("heading", { name: "Audit events" }), null, "the locked page shows none of the content");
  assert.equal(within(topBar()).queryByRole("button", { name: /Audit alerts/ }), null, "the top bar has no locked controls");
  cleanup();
  await mountApp("/settings#audit");
  assert.ok(await screen.findByText(common.consoleExtension.locked.title));
  assert.equal(screen.queryByText(/audit settings/), null);
});

test("a locked page without a server link offers none, and an extension's own locked page replaces the default", async () => {
  const locked = () => Response.json({ edition: "test", features: [{ key: "audit.log", access: "locked", presentation: "promote" }], nav: [], banners: [] });
  registry.setConsoleExtensionsForTest([auditExtension]);
  serve(locked);
  await mountApp("/audit");
  assert.ok(await screen.findByText(common.consoleExtension.locked.title));
  assert.equal(screen.queryByRole("link", { name: common.consoleExtension.locked.learnMore }), null);
  cleanup();
  resetConsoleManifestForTest();
  const OwnLocked = ({ link }: { link?: string }) => <p>{`audit is locked (${link ?? "no link"})`}</p>;
  registry.setConsoleExtensionsForTest([{ ...auditExtension, routes: [{ path: "/audit", component: AuditPage, feature: "audit.log", locked: OwnLocked }] }]);
  serve(locked);
  await mountApp("/audit");
  assert.ok(await screen.findByText("audit is locked (no link)"));
  assert.equal(screen.queryByText(common.consoleExtension.locked.title), null);
});

test("a hidden feature, or one the manifest does not list, leaves no trace and its page is not found", async () => {
  for (const manifest of [manifestWith("hidden"), () => Response.json({ edition: "test", features: [], nav: [], banners: [] })]) {
    registry.setConsoleExtensionsForTest([auditExtension]);
    resetConsoleManifestForTest();
    serve(manifest);
    await mountApp("/audit");
    assert.ok(await screen.findByText(common.notFound.title));
    await waitFor(() => assert.equal(manifestReads, 1));
    assert.deepEqual(adminLinks().map((link) => link.textContent), [common.navigation.apiKeys, common.navigation.logs, common.navigation.settings]);
    assert.equal(within(topBar()).queryByRole("button", { name: /Audit alerts/ }), null);
    cleanup();
    await mountApp("/settings#audit");
    await waitFor(() => assert.deepEqual(settingsCategories(), builtInTabs));
    cleanup();
  }
});

test("until the manifest answers, a feature page waits and its menu entry stays out; a failed read hides it", async () => {
  registry.setConsoleExtensionsForTest([auditExtension]);
  serve(() => new Promise<Response>(() => {}));
  await mountApp("/audit");
  const waiting = await screen.findByText(common.consoleExtension.loading);
  assert.ok(waiting.closest("[role=status]"), "the wait is announced");
  assert.equal(within(menu()).queryByRole("link", { name: /Audit log/ }), null);
  cleanup();
  resetConsoleManifestForTest();
  serve(() => Response.json({ code: "INTERNAL", message: "boom" }, { status: 500 }));
  await mountApp("/audit");
  assert.ok(await screen.findByText(common.notFound.title), "fail closed: a page the server did not confirm is not found");
});

test("the extension's menu entry is reached with the arrow keys and opened with Enter", async () => {
  registry.setConsoleExtensionsForTest([auditExtension]);
  serve(manifestWith("full"));
  const user = userEvent.setup();
  await mountApp("/apikeys");
  await within(menu()).findByRole("link", { name: "Audit log" });
  within(menu()).getByRole("link", { name: common.navigation.settings }).focus();
  await user.keyboard("{ArrowDown}");
  assert.equal(document.activeElement?.textContent, "Audit log");
  await user.keyboard("{Enter}");
  assert.ok(await screen.findByRole("heading", { name: "Audit events" }));
});

// The manifest of a server limited as a whole, with audit.log fully available.
const limitedManifest = (platform: object) => () => Response.json({
  edition: "test", nav: [], banners: [],
  features: [{ key: "audit.log", access: "full", presentation: "promote", limits: [] }],
  platform,
});

test("a locked server shows its pages under an alert, and every menu entry stays reachable", async () => {
  registry.setConsoleExtensionsForTest([auditExtension]);
  serve(limitedManifest({ access: "locked", link: "/audit", action: { code: "ACME_RENEW", message: "Renew now" }, message: { code: "PLATFORM_LOCKED", message: "locked" } }));
  const user = userEvent.setup();
  await mountApp("/settings");
  const notice = await screen.findByText(common.apiError.PLATFORM_LOCKED);
  const alert = notice.closest("[role='alert']") as HTMLElement;
  assert.ok(alert, "a locked limit is an alert");
  assert.equal(within(alert).getByRole("link", { name: "Renew now" }).getAttribute("href"), "/audit");
  await waitFor(() => assert.ok(settingsCategories().length > 0, "the page itself shows: a locked server serves reads"));
  assert.ok(within(menu()).getByRole("link", { name: common.navigation.nodes }), "every entry stays reachable");
  // On the page that lifts the limit the notice is left out.
  await user.click(within(menu()).getByRole("link", { name: "Audit log" }));
  assert.ok(await screen.findByRole("heading", { name: "Audit events" }));
  await waitFor(() => assert.equal(screen.queryByText(common.apiError.PLATFORM_LOCKED), null));
});

test("a locked server that names no page states the limit above the page, without a control", async () => {
  registry.setConsoleExtensionsForTest([auditExtension]);
  serve(limitedManifest({ access: "locked", message: { code: "PLATFORM_LOCKED", message: "locked" } }));
  await mountApp("/audit");
  assert.ok(await screen.findByRole("heading", { name: "Audit events" }));
  const alerts = await screen.findAllByRole("alert");
  assert.ok(alerts.some((alert) => alert.textContent?.includes(common.apiError.PLATFORM_LOCKED)));
  assert.equal(screen.queryByRole("link", { name: common.consoleBanners.details }), null, "with no page to open there is no control");
});

test("an access this console does not know is shown as locked", async () => {
  registry.setConsoleExtensionsForTest([auditExtension]);
  serve(limitedManifest({ access: "frozen", link: "/audit", message: { code: "PLATFORM_LOCKED", message: "locked" } }));
  await mountApp("/settings");
  const notice = await screen.findByText(common.apiError.PLATFORM_LOCKED);
  assert.ok(notice.closest("[role='alert']"), "the stricter of the two notices");
});

test("a read-only server shows its pages and says above them that changes are refused", async () => {
  registry.setConsoleExtensionsForTest([auditExtension]);
  serve(limitedManifest({ access: "read_only", link: "/audit", action: { code: "ACME_RENEW", message: "Renew now" }, message: { code: "PLATFORM_READ_ONLY", message: "read-only" } }));
  const user = userEvent.setup();
  await mountApp("/settings");
  const notice = await screen.findByText(common.apiError.PLATFORM_READ_ONLY);
  const status = notice.closest("[role='status']") as HTMLElement;
  assert.ok(status, "a read-only limit is a status, not an alert");
  // The control that opens the page says what the server says it does.
  assert.equal(within(status).getByRole("link", { name: "Renew now" }).getAttribute("href"), "/audit");
  await waitFor(() => assert.ok(settingsCategories().length > 0, "the page itself shows"));
  assert.ok(within(menu()).getByRole("link", { name: common.navigation.nodes }), "every entry stays reachable");
  // On the page that lifts the limit the notice is left out.
  await user.click(within(menu()).getByRole("link", { name: "Audit log" }));
  assert.ok(await screen.findByRole("heading", { name: "Audit events" }));
  await waitFor(() => assert.equal(screen.queryByText(common.apiError.PLATFORM_READ_ONLY), null));
});

test("a console with extensions shows no page before the manifest answers", async () => {
  registry.setConsoleExtensionsForTest([auditExtension]);
  let answer!: (response: Response) => void;
  serve(() => new Promise<Response>((resolve) => { answer = resolve; }));
  await mountApp("/settings");
  await waitFor(() => assert.equal(manifestReads, 1));
  assert.equal(settingsNav(), null);
  answer(await limitedManifest({ access: "locked", link: "/audit", message: { code: "PLATFORM_LOCKED", message: "locked" } })());
  assert.ok(await screen.findByText(common.apiError.PLATFORM_LOCKED), "the page shows together with its notice, never before it");
  await waitFor(() => assert.ok(settingsCategories().length > 0));
});

// Cards an overlay puts on built-in tabs: on General, one behind audit.log and
// one for administrators only; on Access, a second one behind audit.log.
function AuditCard({ readOnly }: SlotProps) {
  return <section aria-label="Audit clock">{readOnly ? "audit card: read-only" : "audit card: writable"}</section>;
}
function AuditAccessCard({ readOnly }: SlotProps) {
  return <section aria-label="Audit access">{readOnly ? "audit access: read-only" : "audit access: writable"}</section>;
}
function NodeCard() {
  return <section aria-label="Node clock">node card</section>;
}
function AdminCard() {
  return <section aria-label="Admin clock">admin card</section>;
}
const cardsExtension: ConsoleExtension = {
  id: "clock",
  settingsCards: [
    { tab: "general", key: "audit-clock", labelKey: "clock:cards.audit", searchKeys: ["clock:fields.skew"], keywords: ["ntp"], component: AuditCard, feature: "audit.log" },
    { tab: "general", key: "admin-clock", component: AdminCard, admin: true },
    { tab: "access", key: "audit-access", labelKey: "clock:cards.access", component: AuditAccessCard, feature: "audit.log" },
    { tab: "pull-proxies", key: "node-clock", labelKey: "clock:cards.node", component: NodeCard, admin: true },
  ],
  locales: {
    en: { clock: { cards: { audit: "Audit clock", access: "Audit access", node: "Node clock" }, fields: { skew: "Clock skew limit" } } },
    zh: { clock: { cards: { audit: "审计时钟", access: "审计访问", node: "节点时钟" }, fields: { skew: "时钟偏差上限" } } },
  },
};
registry.registerExtensionLocales(i18n, [cardsExtension]);
const { BRANDING_ANCHOR } = await import("../src/pages/settings/BrandingCard.tsx");

test("a card's fragment opens the built-in category it is on, after that category's own cards, and brings it into view", async () => {
  const scrolled: string[] = [];
  const original = dom.window.HTMLElement.prototype.scrollIntoView;
  dom.window.HTMLElement.prototype.scrollIntoView = function (this: HTMLElement) { scrolled.push(this.id); };
  try {
    registry.setConsoleExtensionsForTest([cardsExtension]);
    serve(manifestWith("full"));
    await mountApp("/settings#audit-clock");
    const card = await screen.findByRole("region", { name: "Audit clock" });
    assert.ok(screen.getByText("audit card: writable"));
    assert.equal(currentCategory(), locale.settings.page.tabs.general);
    await waitFor(() => assert.ok(scrolled.includes("audit-clock"), `scrolled to ${scrolled.join(", ") || "nothing"}`));
    const wrapper = document.getElementById("audit-clock")!;
    assert.ok(wrapper.contains(card), "the console wraps the card under its fragment");
    const branding = await waitFor(() => { const el = document.getElementById(BRANDING_ANCHOR); assert.ok(el, "the tab's own branding card"); return el; });
    assert.ok(branding.compareDocumentPosition(wrapper) & dom.window.Node.DOCUMENT_POSITION_FOLLOWING, "after the tab's own cards");
    const admin = screen.getByRole("region", { name: "Admin clock" });
    assert.ok(wrapper.compareDocumentPosition(admin) & dom.window.Node.DOCUMENT_POSITION_FOLLOWING, "cards keep their own order");
    assert.deepEqual(settingsCategories(), builtInTabs, "a card adds no category");
  } finally {
    dom.window.HTMLElement.prototype.scrollIntoView = original;
  }
});

test("a read-only card gets readOnly; a locked or hidden one is left out, and its fragment opens the first category", async () => {
  registry.setConsoleExtensionsForTest([cardsExtension]);
  serve(manifestWith("read_only"));
  await mountApp("/settings#audit-access");
  assert.ok(await screen.findByText("audit access: read-only"));
  assert.equal(currentCategory(), locale.settings.page.tabs.access, "the card's fragment opens its category");
  for (const access of ["locked", "hidden"]) {
    cleanup();
    resetConsoleManifestForTest();
    serve(manifestWith(access));
    await mountApp("/settings#audit-access");
    await screen.findByRole("region", { name: "Admin clock" });
    assert.equal(screen.queryByRole("region", { name: "Audit access" }), null, `${access}: no room for the card`);
    assert.equal(screen.queryByRole("region", { name: "Audit clock" }), null, `${access}: no room for the card`);
    assert.equal(currentCategory(), locale.settings.page.tabs.general, `${access}: the fragment is not an anchor, so the first category opens, not Access`);
  }
});

test("a card on a tab of a category with tabs opens that category and tab, after the tab's own cards", async () => {
  registry.setConsoleExtensionsForTest([cardsExtension]);
  serve(manifestWith("full"));
  await mountApp("/settings#node-clock");
  const card = await screen.findByRole("region", { name: "Node clock" });
  const pull = locale.settings.pull.tabs;
  assert.equal(currentCategory(), locale.settings.page.tabs.pull);
  assert.equal(screen.getByRole("tab", { selected: true }).textContent, pull.proxies, "the card's fragment opens its tab");
  assert.ok(document.getElementById("node-clock")!.contains(card), "the console wraps the card under its fragment");
  const proxies = document.getElementById("pull-proxies")!;
  assert.ok(proxies.compareDocumentPosition(card) & dom.window.Node.DOCUMENT_POSITION_FOLLOWING, "after the tab's own cards");
  assert.deepEqual(screen.getAllByRole("tab").map((tab) => tab.textContent), [pull.rules, pull.proxies, pull.credentials], "a card adds no tab");
});

test("an admin-only card is not shown to a viewer who is not an administrator", async () => {
  registry.setConsoleExtensionsForTest([cardsExtension]);
  serve(manifestWith("full"), "user");
  await mountApp("/settings");
  assert.ok(await screen.findByRole("region", { name: "Audit clock" }));
  assert.equal(screen.queryByRole("region", { name: "Admin clock" }), null);
});

test("settings search finds placed extension cards by title, terms or fallback key and opens their place; hidden or admin-only ones are omitted", async () => {
  registry.setConsoleExtensionsForTest([cardsExtension]);
  serve(manifestWith("full"));
  const user = userEvent.setup();
  await mountApp("/settings#access");
  const searchLabel = (locale.settings.page as Record<string, any>).search.label as string;
  const searchEmpty = (locale.settings.page as Record<string, any>).search.empty as string;
  const search = () => screen.getByRole("combobox", { name: searchLabel });

  // Card on a category without tabs: matched by searchKeys and keyword, opens its category and card.
  await user.type(search(), "Clock skew limit");
  assert.equal((await screen.findByRole("option", { name: /Audit clock/ })) !== null, true);
  await user.clear(search());
  await user.type(search(), "ntp");
  const auditOpt = await screen.findByRole("option", { name: /Audit clock/ });
  await user.click(auditOpt);
  await waitFor(() => assert.equal(currentCategory(), locale.settings.page.tabs.general));
  assert.equal(screen.queryByRole("region", { name: "Audit clock" }) !== null, true);

  // Card on a built-in tab: opens its category and tab.
  await user.clear(search());
  await user.type(search(), "Node clock");
  const nodeOpt = await screen.findByRole("option", { name: /Node clock/ });
  await user.click(nodeOpt);
  await waitFor(() => assert.equal(currentCategory(), locale.settings.page.tabs.pull));
  assert.equal(screen.getByRole("tab", { selected: true }).textContent, locale.settings.pull.tabs.proxies);
  assert.equal(screen.queryByRole("region", { name: "Node clock" }) !== null, true);

  // Card without labelKey still falls back to its fragment key so every linkable card stays findable.
  await user.clear(search());
  await user.type(search(), "admin-clock");
  assert.equal((await screen.findByRole("option", { name: /admin-clock/ })) !== null, true);

  // Hidden/locked feature or non-admin viewer: omitted from search just as from the page.
  for (const access of ["hidden", "locked"]) {
    cleanup();
    resetConsoleManifestForTest();
    serve(manifestWith(access), "user");
    await mountApp("/settings");
    await user.type(search(), "Audit clock");
    await screen.findByText(searchEmpty);
    assert.equal(screen.queryByRole("option", { name: /Audit clock/ }) === null, true);
    await user.clear(search());
    await user.type(search(), "Node clock");
    await screen.findByText(searchEmpty);
    assert.equal(screen.queryByRole("option", { name: /Node clock/ }) === null, true);
  }
});

test("navGroupsFor keeps an entry that needs an action only once the manifest lists it, and an entry that reads only when it lists one of its reads or could not be read", async () => {
  const { navGroupsFor, nonEmptyNavGroups } = await import("../src/navigation.tsx");
  const groups = [
    { id: "a", items: [
      { key: "/free", icon: null, labelKey: "x" },
      { key: "/gated", icon: null, labelKey: "y", action: "tenants.manage" },
      { key: "/keys", icon: null, labelKey: "k", reads: ["apikeys.read", "platform_tokens.manage"] },
    ] },
    { id: "b", labelKey: "z", items: [{ key: "/only-gated", icon: null, labelKey: "w", action: "tenants.manage" }] },
    { id: "c", labelKey: "n", items: [{ key: "/nodes", icon: null, labelKey: "v", reads: ["nodes.read"] }] },
  ];
  const keys = (manifest: Parameters<typeof navGroupsFor>[1]) => nonEmptyNavGroups(navGroupsFor(groups, manifest)).map((g) => [g.id, g.items.map((i) => i.key)]);
  assert.deepEqual(navGroupsFor(groups, { state: "pending" }).map((g) => g.id), ["a", "b", "c"], "an emptied group stays for extension entries");
  assert.deepEqual(keys({ state: "pending" }), [["a", ["/free"]]], "nothing gated before the manifest answers");
  assert.deepEqual(keys({ state: "unread" }), [["a", ["/free", "/keys"]], ["c", ["/nodes"]]], "an unread manifest hides no reading entry and every acting one");
  assert.deepEqual(keys({ state: "answered", actions: new Set() }), [["a", ["/free"]]]);
  assert.deepEqual(keys({ state: "answered", actions: new Set(["platform_tokens.manage"]) }), [["a", ["/free", "/keys"]]], "any one of the reads serves");
  assert.deepEqual(keys({ state: "answered", actions: new Set(["tenants.manage", "nodes.read", "apikeys.read"]) }),
    [["a", ["/free", "/gated", "/keys"]], ["b", ["/only-gated"]], ["c", ["/nodes"]]]);
});

test("navGroupsFor keeps an entry the server offers only once the answered manifest offers it", async () => {
  const { navGroupsFor } = await import("../src/navigation.tsx");
  const groups = [{ id: "a", items: [
    { key: "/free", icon: null, labelKey: "x" },
    { key: "/tenants", icon: null, labelKey: "t", action: "tenants.manage", offer: "tenants" as const },
  ] }];
  const keys = (manifest: Parameters<typeof navGroupsFor>[1]) => navGroupsFor(groups, manifest).flatMap((g) => g.items.map((i) => i.key));
  const manage = new Set(["tenants.manage"]);
  assert.deepEqual(keys({ state: "pending" }), ["/free"]);
  assert.deepEqual(keys({ state: "unread" }), ["/free"], "an unread manifest offers nothing");
  assert.deepEqual(keys({ state: "answered", actions: manage }), ["/free"], "an answer without offers offers nothing");
  assert.deepEqual(keys({ state: "answered", actions: manage, offers: new Set() }), ["/free"]);
  assert.deepEqual(keys({ state: "answered", actions: new Set(), offers: new Set(["tenants"] as const) }), ["/free"], "the offer does not stand in for the action");
  assert.deepEqual(keys({ state: "answered", actions: manage, offers: new Set(["tenants"] as const) }), ["/free", "/tenants"]);
});

// The manifest as the server writes it for a platform administrator, who
// holds tenants.manage, with tenants_available as the server decided it.
const tenantsManifest = (available: boolean) => () => new Response(
  `{"edition":"test","features":[],"nav":[],"banners":[],"actions":["tenants.manage","apikeys.read","logs.read","settings.read"]${available ? `,"tenants_available":true` : ""}}`,
  { headers: { "Content-Type": "application/json" } },
);

test("the menu shows Tenants only when the server offers the tenants page", async () => {
  const tenantsLabel = JSON.parse(fs.readFileSync(new URL("../src/i18n/locales/en/tenants.json", import.meta.url), "utf8")).menu as string;
  serve(tenantsManifest(false));
  await mountApp("/dashboard");
  await waitFor(() => assert.equal(manifestReads, 1));
  await waitFor(() => assert.deepEqual(adminLinks().map((link) => link.textContent), [common.navigation.apiKeys, common.navigation.logs, common.navigation.settings]));
  assert.equal(within(menu()).queryByRole("link", { name: tenantsLabel }), null, "no tenants_available, no entry");
  cleanup();

  resetConsoleManifestForTest();
  serve(tenantsManifest(true));
  await mountApp("/dashboard");
  assert.ok(await within(menu()).findByRole("link", { name: tenantsLabel }));
  assert.deepEqual(adminLinks().map((link) => link.textContent), [common.navigation.apiKeys, common.navigation.logs, common.navigation.settings, tenantsLabel]);
});

test("a manifest of a server that sends no actions reads as unread, not as granting none", async () => {
  const manifestModule = await import("../src/consoleManifest.ts");
  const { useConsoleActions } = await import("../src/extensions/featureAccess.ts");
  const original = manifestModule.consoleManifestApi.manifest;
  function Probe() {
    return <p>{`manifest ${useConsoleActions().manifest.state}`}</p>;
  }
  try {
    resetConsoleManifestForTest();
    manifestModule.consoleManifestApi.manifest = async () => ({ edition: "community", features: [], nav: [], banners: [] }) as unknown as import("../src/consoleManifest.ts").ConsoleManifest;
    render(<Probe />);
    assert.ok(await screen.findByText("manifest unread"));
  } finally {
    manifestModule.consoleManifestApi.manifest = original;
    resetConsoleManifestForTest();
  }
});

test("a first manifest read that does not answer in time counts as unread, and its late answer is still taken", async () => {
  const manifestModule = await import("../src/consoleManifest.ts");
  const { useConsoleActions, setManifestDeadlineForTest } = await import("../src/extensions/featureAccess.ts");
  const original = manifestModule.consoleManifestApi.manifest;
  function Probe() {
    return <p>{`manifest ${useConsoleActions().manifest.state}`}</p>;
  }
  try {
    resetConsoleManifestForTest();
    setManifestDeadlineForTest(30);
    let answer: (value: import("../src/consoleManifest.ts").ConsoleManifest) => void = () => {};
    manifestModule.consoleManifestApi.manifest = () => new Promise((resolve) => { answer = resolve; });
    render(<Probe />);
    assert.ok(screen.getByText("manifest pending"));
    assert.ok(await screen.findByText("manifest unread"), "the deadline passed");
    answer({ edition: "community", features: [], nav: [], banners: [], actions: ["deployments.read"] });
    assert.ok(await screen.findByText("manifest answered"), "the late answer is taken");
  } finally {
    setManifestDeadlineForTest();
    manifestModule.consoleManifestApi.manifest = original;
    resetConsoleManifestForTest();
  }
});

test("a manifest that could not be read stays unread while it is read again, so the menu does not flicker", async () => {
  const manifestModule = await import("../src/consoleManifest.ts");
  const { useConsoleActions, refreshConsoleManifest } = await import("../src/extensions/featureAccess.ts");
  const original = manifestModule.consoleManifestApi.manifest;
  const seen: string[] = [];
  function Probe() {
    const { manifest } = useConsoleActions();
    seen.push(manifest.state);
    return <p>{`manifest ${manifest.state}`}</p>;
  }
  try {
    resetConsoleManifestForTest();
    manifestModule.consoleManifestApi.manifest = async () => { throw new Error("manifest unreadable"); };
    render(<Probe />);
    assert.ok(await screen.findByText("manifest unread"));
    let answer: (value: import("../src/consoleManifest.ts").ConsoleManifest) => void = () => {};
    manifestModule.consoleManifestApi.manifest = () => new Promise((resolve) => { answer = resolve; });
    seen.length = 0;
    const reread = refreshConsoleManifest();
    await new Promise((resolve) => setTimeout(resolve, 20));
    assert.ok(screen.getByText("manifest unread"), "still unread while the reread is out");
    answer({ edition: "community", features: [], nav: [], banners: [], actions: ["nodes.read"] });
    await reread;
    assert.ok(await screen.findByText("manifest answered"));
    assert.ok(!seen.includes("pending"), `states while rereading: ${seen.join(" ")}`);
  } finally {
    manifestModule.consoleManifestApi.manifest = original;
    resetConsoleManifestForTest();
  }
});

// The routes of each page's main view, as its client calls them. Main means
// the call the page cannot render without: not every call it makes (the
// monitor's distributions and the analytics' retention read are side panels
// the page does without).
const mainRoutes: Record<string, string[]> = {
  "/dashboard": ["/api/v1/dashboard/summary"], "/monitor": ["/api/v1/monitor/overview"], "/scheduling": ["/api/v1/scheduling/overview"],
  "/analytics": ["/api/v1/analytics/usage"], "/providers": ["/api/v1/providers"], "/nodes": ["/api/v1/nodes"], "/gpus": ["/api/v1/gpus"],
  "/storage": ["/api/v1/storages"], "/networks": ["/api/v1/networks"], "/models": ["/api/v1/models"],
  "/inference-templates": ["/api/v1/inference-templates"], "/images": ["/api/v1/images"], "/deployments": ["/api/v1/deployments"],
  "/batches": ["/api/v1/batches"], "/playground/chat": ["/api/v1/playground/models"], "/evaluations": ["/api/v1/benchmarks"],
  "/apikeys": ["/api/v1/apikeys", "/api/v1/platform-tokens"], "/logs": ["/api/v1/logs/search"], "/settings": ["/api/v1/settings"],
  "/tenants": ["/api/v1/tenants"],
};

test("each menu entry names exactly the actions of the routes its page's main view reads, as the server's route table gives them", async () => {
  const { navGroups } = await import("../src/navigation.tsx");
  const actionOf = new Map(serverRouteActions().filter((route) => route.method === "GET").map((route) => [route.path, route.action]));
  assert.ok(actionOf.size > 50, `read ${actionOf.size} GET routes from the route table`);
  const items = navGroups.flatMap((group) => group.items);
  assert.deepEqual(items.map((item) => item.key).sort(), Object.keys(mainRoutes).sort(), "every entry has its main routes here");
  for (const item of items) {
    const want = [...new Set(mainRoutes[item.key].map((route) => {
      const action = actionOf.get(route);
      assert.ok(action, `${route} is not in the route table`);
      return action!;
    }))].sort();
    const named = [...(item.action ? [item.action] : []), ...(item.reads ?? [])].sort();
    assert.deepEqual(named, want, `${item.key} names ${named.join(", ")}, its page reads with ${want.join(", ")}`);
  }
});

test("useConsoleActions lists no action until the manifest answers, and none when it cannot be read", async () => {
  const manifestModule = await import("../src/consoleManifest.ts");
  const { useConsoleActions } = await import("../src/extensions/featureAccess.ts");
  const original = manifestModule.consoleManifestApi.manifest;
  const seen: string[] = [];
  function Probe() {
    const { actions, settled } = useConsoleActions();
    seen.push(`${settled}:${[...actions].join(",")}`);
    return <p>{settled ? `settled ${[...actions].join(",") || "none"}` : "pending"}</p>;
  }
  try {
    resetConsoleManifestForTest();
    let answer: (value: import("../src/consoleManifest.ts").ConsoleManifest) => void = () => {};
    manifestModule.consoleManifestApi.manifest = () => new Promise((resolve) => { answer = resolve; });
    render(<Probe />);
    assert.ok(screen.getByText("pending"));
    answer({ edition: "community", features: [], nav: [], banners: [], actions: ["tenants.manage"] });
    assert.ok(await screen.findByText("settled tenants.manage"));
    assert.ok(seen.every((s) => s.startsWith("true:") || s === "false:"), `no action before the answer: ${seen.join(" ")}`);
    cleanup();

    resetConsoleManifestForTest();
    manifestModule.consoleManifestApi.manifest = async () => { throw new Error("manifest unreadable"); };
    render(<Probe />);
    assert.ok(await screen.findByText("settled none"));
  } finally {
    manifestModule.consoleManifestApi.manifest = original;
    resetConsoleManifestForTest();
  }
});
