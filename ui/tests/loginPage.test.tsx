import assert from "node:assert/strict";
import fs from "node:fs";
import { after, afterEach, test } from "node:test";
import { JSDOM } from "jsdom";
import React from "react";
import { createInstance } from "i18next";
import { I18nextProvider, initReactI18next } from "react-i18next";
import { trackMessageChannels } from "./helpers/trackedMessageChannels.ts";

const dom = new JSDOM("<!doctype html><html><body></body></html>", { url: "http://localhost/" });
for (const name of ["window", "document", "navigator", "HTMLElement", "SVGElement", "Element", "Node", "MutationObserver", "ShadowRoot", "CustomEvent", "Event"] as const) {
  Object.defineProperty(globalThis, name, { value: dom.window[name], configurable: true });
}
Object.defineProperty(globalThis, "getComputedStyle", { value: (element: Element) => dom.window.getComputedStyle(element), configurable: true });
Object.defineProperty(dom.window, "matchMedia", { configurable: true, value: () => ({ matches: false, addListener() {}, removeListener() {}, addEventListener() {}, removeEventListener() {}, dispatchEvent: () => false }) });
class ResizeObserverStub { observe() {} unobserve() {} disconnect() {} }
Object.defineProperty(globalThis, "ResizeObserver", { value: ResizeObserverStub, configurable: true });
const closeChannels = trackMessageChannels();

const localeOf = (lng: string, ns: string) => JSON.parse(fs.readFileSync(new URL(`../src/i18n/locales/${lng}/${ns}.json`, import.meta.url), "utf8"));
const locale = (ns: string) => localeOf("en", ns);
const i18n = createInstance();
await i18n.use(initReactI18next).init({
  lng: "en", fallbackLng: "en", resources: {
    en: { common: locale("common"), auth: locale("auth") },
    zh: { common: localeOf("zh", "common"), auth: localeOf("zh", "auth") },
  },
  defaultNS: "common", interpolation: { escapeValue: false },
});

const { cleanup, render, screen, waitFor, within } = await import("@testing-library/react");
const userEventModule = await import("@testing-library/user-event");
const userEvent = userEventModule.default ?? userEventModule;
const apiModule = await import("../src/api.ts");
const LoginPage = (await import("../src/pages/LoginPage.tsx")).default;
const { DEFAULT_LOGO, resetBrandingForTest } = await import("../src/branding.tsx");
const { APIError } = await import("../src/apiError.ts");

const originalPrefetch = apiModule.api.prefetchUpdates;
const originalBranding = apiModule.api.branding;
const originalSignInOptions = apiModule.api.signInOptions;
type Refusal = { code: string; params?: Record<string, unknown>; message: string };
const options = (local_password: "all" | "local_admin", password_form: "shown" | "folded" | "hidden", entries: { source: string; label: string; url: string }[], refusal?: Refusal, notice?: Refusal) =>
  ({ local_password, password_form, entries, ...(refusal ? { refusal } : {}), ...(notice ? { notice } : {}) });
const passwordOnly = async () => options("all", "shown", []);
apiModule.api.signInOptions = passwordOnly;
const originalFetch = globalThis.fetch;
const defaultBranding = async () => ({ product_name: "", console_title: "", login_description: "", logo: "" });
apiModule.api.branding = defaultBranding;
afterEach(() => {
  cleanup();
  apiModule.api.prefetchUpdates = originalPrefetch;
  apiModule.api.branding = defaultBranding;
  apiModule.api.signInOptions = passwordOnly;
  globalThis.fetch = originalFetch;
  window.history.replaceState(null, "", "/");
  resetBrandingForTest();
});
after(() => { apiModule.api.branding = originalBranding; apiModule.api.signInOptions = originalSignInOptions; });
after(() => closeChannels());

function page(onLogin: () => void = () => {}) {
  return (
    <I18nextProvider i18n={i18n}>
      <LoginPage onLogin={onLogin} />
    </I18nextProvider>
  );
}

test("opening the sign-in page starts the server's update check once", async () => {
  let prefetches = 0;
  apiModule.api.prefetchUpdates = async () => { prefetches++; };
  const view = render(page());
  await screen.findByRole("button", { name: "Sign in" });
  assert.equal(prefetches, 1);
  view.rerender(page());
  assert.equal(prefetches, 1, "a re-render must not ask again");
});

test("the sign-in page works when the update check cannot be started", async () => {
  apiModule.api.prefetchUpdates = () => Promise.reject(new Error("server unreachable"));
  const requests: string[] = [];
  globalThis.fetch = (async (input: RequestInfo | URL) => {
    requests.push(String(input));
    return new Response("{}", { status: 200, headers: { "Content-Type": "application/json" } });
  }) as typeof fetch;
  let signedIn = 0;
  render(page(() => { signedIn++; }));
  const user = userEvent.setup();
  await user.type(await screen.findByLabelText("Username"), "admin");
  await user.type(screen.getByLabelText("Password"), "password{Enter}");
  await waitFor(() => assert.equal(signedIn, 1));
  assert.deepEqual(requests, ["/api/v1/auth/login"]);
  assert.equal(screen.queryByRole("alert"), null);
});

test("a throttled sign-in shows the retry delay and permits a later successful attempt", async () => {
  apiModule.api.prefetchUpdates = async () => {};
  let attempts = 0;
  let signedIn = 0;
  globalThis.fetch = (async () => {
    attempts++;
    return attempts === 1
      ? new Response('{"code":"LOGIN_THROTTLED"}', { status: 429, headers: { "Retry-After": "900" } })
      : new Response("{}", { status: 200 });
  }) as typeof fetch;
  render(page(() => { signedIn++; }));
  const user = userEvent.setup();
  await user.type(await screen.findByLabelText("Username"), "admin");
  await user.type(screen.getByLabelText("Password"), "password{Enter}");
  const alert = await screen.findByRole("alert");
  assert.equal(alert.textContent?.includes("Too many sign-in attempts. Try again in 900 seconds."), true);
  assert.equal(signedIn, 0);
  await user.click(screen.getByRole("button", { name: "Sign in" }));
  await waitFor(() => assert.equal(signedIn, 1));
  assert.equal(screen.queryByRole("alert"), null);
});

for (const retryAfter of [null, "invalid", "-1", "9007199254740992"]) {
  test(`a throttled sign-in with Retry-After ${retryAfter} shows a safe fallback`, async () => {
    apiModule.api.prefetchUpdates = async () => {};
    globalThis.fetch = (async () => new Response('{"code":"LOGIN_THROTTLED"}', {
      status: 429,
      headers: retryAfter === null ? {} : { "Retry-After": retryAfter },
    })) as typeof fetch;
    render(page());
    const user = userEvent.setup();
    await user.type(await screen.findByLabelText("Username"), "admin");
    await user.type(screen.getByLabelText("Password"), "password{Enter}");
    assert.ok((await screen.findByRole("alert")).textContent?.includes(locale("common").apiError.LOGIN_THROTTLED));
  });
}

test("the update check asks the server without a session and reads no answer", async () => {
  const calls: { url: string; init?: RequestInit }[] = [];
  globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    calls.push({ url: String(input), init });
    return new Response(null, { status: 204 });
  }) as typeof fetch;
  await apiModule.api.prefetchUpdates();
  assert.equal(calls.length, 1);
  assert.equal(calls[0].url, "/api/v1/updates/prefetch");
  assert.equal(calls[0].init?.method, "POST");
  assert.equal(new Headers(calls[0].init?.headers).get("Authorization"), null);
});

test("the sign-in page shows the built-in branding and no account hint by default", async () => {
  apiModule.api.prefetchUpdates = async () => {};
  render(page());
  const panel = await screen.findByRole("region", { name: "GPUWorks product information" });
  // The built-in wordmark spells the name, so it is not repeated as text.
  const mark = within(panel).getByRole("img", { name: "GPUWorks" });
  assert.equal(mark.getAttribute("src"), DEFAULT_LOGO);
  assert.equal(panel.querySelector(".auth-brand-name"), null);
  assert.ok(panel.textContent?.includes(locale("common").branding.defaultLoginDescription));
  assert.equal(screen.queryByText(/administrator account/i), null);
  await waitFor(() => assert.equal(document.title, "GPUWorks"));
});

test("the sign-in page shows the configured product name, logo and text", async () => {
  apiModule.api.prefetchUpdates = async () => {};
  const logo = "data:image/png;base64,AA==";
  apiModule.api.branding = async () => ({ product_name: "Acme AI", console_title: "", login_description: "Line one\nLine two", logo });
  render(page());
  const panel = await screen.findByRole("region", { name: "Acme AI product information" });
  assert.equal(panel.querySelector(".auth-brand-name")?.textContent, "Acme AI");
  assert.equal(panel.querySelector(".auth-brand-copy")?.textContent, "Line one\nLine two");
  assert.equal(panel.querySelector("img")?.getAttribute("src"), logo);
  await waitFor(() => assert.equal(document.title, "Acme AI"));
});

test("the sign-in page keeps the built-in branding when it cannot be loaded", async () => {
  apiModule.api.prefetchUpdates = async () => {};
  let asked = 0;
  apiModule.api.branding = async () => { asked++; throw new Error("server unreachable"); };
  render(page());
  await waitFor(() => assert.equal(asked, 1));
  assert.ok(await screen.findByRole("region", { name: "GPUWorks product information" }));
  assert.ok(screen.getByRole("button", { name: "Sign in" }));
});

for (const failure of [new TypeError("Failed to fetch"), new TypeError("NetworkError when attempting to fetch resource."), new Error("connection closed")]) {
  test(`unreachable sign-in service shows a retry hint instead of ${failure.message}`, async () => {
    apiModule.api.prefetchUpdates = async () => {};
    globalThis.fetch = async () => { throw failure; };
    let signedIn = 0;
    render(page(() => { signedIn++; }));
    const user = userEvent.setup();
    await user.type(await screen.findByLabelText("Username"), "admin");
    await user.type(screen.getByLabelText("Password"), "password{Enter}");
    const alert = await screen.findByRole("alert");
    assert.ok(alert.textContent?.includes("Sign-in failed. Try again later."));
    assert.ok(!alert.textContent?.includes(failure.message), "browser transport text must not become the user-facing message");
    assert.equal(signedIn, 0);
  });
}

test("invalid credentials retain their specific sign-in guidance", async () => {
  apiModule.api.prefetchUpdates = async () => {};
  globalThis.fetch = async () => new Response(JSON.stringify({ code: "AUTH_INVALID_CREDENTIALS" }), { status: 401 });
  render(page());
  const user = userEvent.setup();
  await user.type(await screen.findByLabelText("Username"), "admin");
  await user.type(screen.getByLabelText("Password"), "password{Enter}");
  assert.ok((await screen.findByRole("alert")).textContent?.includes("Incorrect username or password. Check your credentials and try again."));
});

const acme = { source: "acme", label: "Acme ID", url: "/api/v1/auth/sign-in/start?source=acme" };

test("while the sign-in options load, and when they fail, the password form is all there is", async () => {
  apiModule.api.prefetchUpdates = async () => {};
  let resolve!: (v: Awaited<ReturnType<typeof passwordOnly>>) => void;
  apiModule.api.signInOptions = () => new Promise((r) => { resolve = r; });
  const view = render(page());
  assert.ok(await screen.findByRole("button", { name: "Sign in" }));
  assert.equal(screen.queryByRole("navigation"), null);
  resolve(options("all", "shown", []));
  await waitFor(() => assert.ok(screen.getByLabelText("Password")));
  assert.equal(screen.queryByRole("navigation"), null, "no entries, no list");
  view.unmount();

  apiModule.api.signInOptions = async () => { throw new Error("server unreachable"); };
  render(page());
  assert.ok(await screen.findByLabelText("Password"));
  assert.equal(screen.queryByRole("navigation"), null);
});

test("sign-in options that fail to load say so, and a retry lists the entries", async () => {
  apiModule.api.prefetchUpdates = async () => {};
  let calls = 0;
  apiModule.api.signInOptions = async () => {
    calls++;
    if (calls === 1) throw new Error("server unreachable");
    return options("all", "shown", [acme]);
  };
  render(page());
  const alert = await screen.findByRole("alert");
  assert.match(alert.textContent ?? "", /The other ways to sign in could not be loaded\./);
  assert.ok(screen.getByLabelText("Password"), "the password form stays while the options are missing");
  assert.equal(screen.queryByRole("navigation"), null);
  // Keyboard: the retry is a button reached by focus and pressed with Enter.
  const user = userEvent.setup();
  const retry = within(alert).getByRole("button", { name: "Retry" });
  retry.focus();
  await user.keyboard("{Enter}");
  assert.ok(await screen.findByRole("link", { name: "Acme ID" }));
  assert.equal(calls, 2);
  assert.equal(screen.queryByRole("alert"), null, "the error is gone once the options load");
});

test("a retry that fails again keeps the error and the retry", async () => {
  apiModule.api.prefetchUpdates = async () => {};
  let calls = 0;
  apiModule.api.signInOptions = async () => { calls++; throw new Error("server unreachable"); };
  render(page());
  const user = userEvent.setup();
  await user.click(within(await screen.findByRole("alert")).getByRole("button", { name: "Retry" }));
  await waitFor(() => assert.equal(calls, 2));
  assert.ok(within(await screen.findByRole("alert")).getByRole("button", { name: "Retry" }));
});

test("the identity sources the server offers are links under the password form", async () => {
  apiModule.api.prefetchUpdates = async () => {};
  apiModule.api.signInOptions = async () => options("all", "shown", [acme]);
  render(page());
  const nav = await screen.findByRole("navigation", { name: "Or sign in with" });
  const link = within(nav).getByRole("link", { name: "Acme ID" });
  assert.equal(link.getAttribute("href"), "/api/v1/auth/sign-in/start?source=acme");
  assert.ok(screen.getByLabelText("Password"), "the password form stays for everyone");
  // Keyboard: the entry is the next stop after the password form's last
  // control, and Enter follows it.
  const user = userEvent.setup();
  screen.getByRole("button", { name: "Forgot password?" }).focus();
  await user.tab();
  assert.ok(document.activeElement === link, "one Tab from the password form reaches the entry");
  await user.tab({ shift: true });
  assert.ok(document.activeElement === screen.getByRole("button", { name: "Forgot password?" }), "Shift+Tab goes back to the form");
  link.focus();
  let followed = "";
  link.addEventListener("click", (e) => { followed = link.getAttribute("href") ?? ""; e.preventDefault(); });
  await user.keyboard("{Enter}");
  assert.equal(followed, "/api/v1/auth/sign-in/start?source=acme");
});

test("when only local administrators use a password, the form is one click away", async () => {
  apiModule.api.prefetchUpdates = async () => {};
  apiModule.api.signInOptions = async () => options("local_admin", "folded", [acme]);
  render(page());
  assert.ok(await screen.findByRole("link", { name: "Acme ID" }));
  assert.equal(screen.queryByLabelText("Password"), null);
  const user = userEvent.setup();
  const reveal = screen.getByRole("button", { name: "Sign in with a password as a local administrator" });
  reveal.focus();
  await user.keyboard("{Enter}");
  assert.ok(await screen.findByLabelText("Password"));
});

test("local administrators keep the password form when no identity source is offered", async () => {
  apiModule.api.prefetchUpdates = async () => {};
  apiModule.api.signInOptions = async () => options("local_admin", "shown", [], undefined,
    { code: "IDENTITY_SOURCES_UNAVAILABLE", message: "only local administrators can sign in with a password, and no identity source can sign anyone in now" });
  render(page());
  await waitFor(() => assert.ok(screen.getByLabelText("Password")));
  assert.equal(screen.queryByRole("button", { name: "Sign in with a password as a local administrator" }), null);
  // Everyone else is told why there is no way in for them, as the server says.
  const notice = await screen.findByRole("status");
  assert.match(notice.textContent ?? "", /only local administrators can sign in, with a password/);
  assert.equal(screen.queryByRole("alert"), null, "the notice is not an error");
});

test("the notice reads in the page's language", async () => {
  apiModule.api.prefetchUpdates = async () => {};
  apiModule.api.signInOptions = async () => options("local_admin", "shown", [], undefined, { code: "IDENTITY_SOURCES_UNAVAILABLE", message: "x" });
  await i18n.changeLanguage("zh");
  try {
    render(page());
    assert.match((await screen.findByRole("status")).textContent ?? "", /只有本地管理员能用密码登录/);
  } finally {
    await i18n.changeLanguage("en");
  }
});

test("a refused sign-in shows the refusal the server reads back, with its params", async () => {
  apiModule.api.prefetchUpdates = async () => {};
  apiModule.api.signInOptions = async () => options("all", "shown", [acme],
    { code: "IDENTITY_USERNAME_TAKEN", params: { username: "alice" }, message: "another account already has this username" });
  const view = render(page());
  const alert = await screen.findByRole("alert");
  assert.equal(alert.textContent, "Another account already has the username alice.");
  view.unmount();

  apiModule.api.signInOptions = async () => options("all", "shown", [acme],
    { code: "IDENTITY_SIGN_IN_FAILED", params: { source: "acme", label: "Acme ID" }, message: "the identity source did not confirm this sign-in" });
  const failed = render(page());
  assert.equal((await screen.findByRole("alert")).textContent, "Acme ID did not confirm this sign-in. Try again, or sign in another way.");
  failed.unmount();

  // No refusal from the server: nothing is shown.
  apiModule.api.signInOptions = async () => options("all", "shown", [acme]);
  render(page());
  assert.ok(await screen.findByRole("link", { name: "Acme ID" }), "the entry renders");
  assert.ok(screen.queryByRole("alert") === null, "no refusal, no alert");
});

test("a sign-in the server could not complete reads in the page's language, with no English detail", async () => {
  apiModule.api.prefetchUpdates = async () => {};
  apiModule.api.signInOptions = async () => options("all", "shown", [acme], { code: "SERVICE_UNAVAILABLE", message: "" });
  const view = render(page());
  assert.equal((await screen.findByRole("alert")).textContent, "Service unavailable");
  view.unmount();

  await i18n.changeLanguage("zh");
  try {
    render(page());
    assert.equal((await screen.findByRole("alert")).textContent, "服务暂不可用");
  } finally {
    cleanup();
    await i18n.changeLanguage("en");
  }
});

test("a code in the address bar shows nothing: only the server says what was refused", async () => {
  apiModule.api.prefetchUpdates = async () => {};
  window.history.replaceState(null, "", "/login?code=USER_DISABLED");
  apiModule.api.signInOptions = async () => options("all", "shown", [acme]);
  render(page());
  assert.ok(await screen.findByRole("link", { name: "Acme ID" }), "the entry renders");
  assert.ok(screen.queryByRole("alert") === null, "a code in the URL is not shown");
});

test("the password form follows the server: folded, or shown", async () => {
  apiModule.api.prefetchUpdates = async () => {};
  // local_admin with a source, but the server says shown: the form is there.
  apiModule.api.signInOptions = async () => options("local_admin", "shown", [acme]);
  const view = render(page());
  assert.ok(await screen.findByRole("link", { name: "Acme ID" }), "the entry renders");
  assert.ok(screen.queryByLabelText("Password"), "the server says shown, so the form is there");
  assert.ok(screen.queryByRole("button", { name: "Sign in with a password as a local administrator" }) === null, "no fold link when shown");
  view.unmount();

  apiModule.api.signInOptions = async () => options("all", "folded", [acme]);
  render(page());
  assert.ok(await screen.findByRole("button", { name: "Sign in with a password as a local administrator" }), "the fold link renders");
  assert.ok(screen.queryByLabelText("Password") === null, "the server says folded, so the form is folded");
});

/** Records the sign-in requests' bodies and answers them with status. */
function recordSignIns(status = 200) {
  const bodies: Record<string, unknown>[] = [];
  globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    if (String(input).endsWith("/api/v1/auth/login")) bodies.push(JSON.parse(String(init?.body)));
    return new Response(status === 200 ? "{}" : '{"code":"INVALID_CREDENTIALS"}', { status, headers: { "Content-Type": "application/json" } });
  }) as typeof fetch;
  return bodies;
}

test("a tenant's sign-in page asks for its options by the slug, names the tenant, and signs in to it", async () => {
  window.history.replaceState(null, "", "/t/acme/login");
  const asked: (string | undefined)[] = [];
  apiModule.api.signInOptions = async (tenant?: string) => {
    asked.push(tenant);
    return { ...options("all", "shown", []), tenant: { slug: "acme", name: "Acme Labs" } };
  };
  const bodies = recordSignIns();
  let signedIn = 0;
  render(page(() => { signedIn++; }));
  await screen.findByText("Tenant: Acme Labs");
  assert.deepEqual(asked, ["acme"]);
  const user = userEvent.setup();
  await user.type(screen.getByLabelText("Username"), "chief");
  await user.type(screen.getByLabelText("Password"), "acme-chief-password{Enter}");
  await waitFor(() => assert.equal(signedIn, 1));
  assert.deepEqual(bodies, [{ username: "chief", password: "acme-chief-password", tenant: "acme" }]);
});

test("/login goes back to the tenant's page a refused sign-in began on, which shows the refusal", async () => {
  window.history.replaceState(null, "", "/login");
  const refusal = { code: "IDENTITY_SIGN_IN_FAILED", params: { source: "acme_id", label: "Acme ID" }, message: "refused" };
  const entries = [{ source: "acme_id", label: "Acme ID", url: "/api/v1/auth/sign-in/start?source=acme_id&tenant=acme" }];
  const asked: (string | undefined)[] = [];
  apiModule.api.signInOptions = async (tenant?: string) => {
    asked.push(tenant);
    return tenant === undefined
      ? { ...options("all", "shown", [], refusal), return_path: "/t/acme/login" }
      : { ...options("all", "shown", entries, refusal), tenant: { slug: "acme", name: "Acme Labs" } };
  };
  render(page());
  await screen.findByText("Tenant: Acme Labs");
  assert.equal(window.location.pathname, "/t/acme/login");
  assert.deepEqual(asked, [undefined, "acme"]);
  assert.ok((await screen.findByRole("alert")).textContent?.includes("Acme ID"));
  assert.equal(screen.getByRole("link", { name: "Acme ID" }).getAttribute("href"), entries[0].url);
});

test("/login stays put when a return path is no tenant's sign-in page of this console", async () => {
  window.history.replaceState(null, "", "/login");
  apiModule.api.signInOptions = async () => ({ ...options("all", "shown", []), return_path: "//evil.example.com/login" });
  render(page());
  await screen.findByRole("button", { name: "Sign in" });
  assert.equal(window.location.pathname, "/login");
});

test("a tenant's page with no use for a password offers its identity sources alone", async () => {
  window.history.replaceState(null, "", "/t/acme/login");
  const tenant = { slug: "acme", name: "Acme Labs" };
  apiModule.api.signInOptions = async () => ({ ...options("local_admin", "hidden",
    [{ source: "acme_id", label: "Acme ID", url: "/api/v1/auth/sign-in/start?source=acme_id&tenant=acme" }]), tenant });
  render(page());
  await screen.findByRole("link", { name: "Acme ID" });
  assert.equal(screen.queryByLabelText("Password"), null);
  assert.equal(screen.queryByRole("button", { name: locale("auth").localAdminSignIn }), null);
  assert.equal(screen.queryByText(locale("auth").signInWithOthers), null);
  assert.equal(screen.queryByRole("link", { name: locale("auth").defaultTenantSignIn }), null);
});

test("a tenant's page with neither a password form nor an identity source leads to the default tenant's page", async () => {
  window.history.replaceState(null, "", "/t/acme/login");
  apiModule.api.signInOptions = async () => ({ ...options("local_admin", "hidden", [], undefined,
    { code: "IDENTITY_SOURCES_NOT_CONFIGURED", message: "only local administrators can sign in with a password, and this sign-in page offers no identity source" }),
    tenant: { slug: "acme", name: "Acme Labs" } });
  render(page());
  const link = await screen.findByRole("link", { name: "Sign in to the default tenant" });
  assert.equal(link.getAttribute("href"), "/login");
  assert.ok(screen.getByRole("status"), "the notice stays");
  assert.ok(screen.queryByLabelText("Password") === null, "no password field");
  const user = userEvent.setup();
  for (let i = 0; i < 10 && document.activeElement !== link; i++) await user.tab();
  assert.ok(document.activeElement === link, "the way out is reachable from the keyboard");
});

test("the default tenant's /login names no tenant and sends none", async () => {
  window.history.replaceState(null, "", "/login");
  const asked: (string | undefined)[] = [];
  apiModule.api.signInOptions = async (tenant?: string) => { asked.push(tenant); return options("all", "shown", []); };
  const bodies = recordSignIns();
  render(page());
  const user = userEvent.setup();
  await user.type(await screen.findByLabelText("Username"), "admin");
  await user.type(screen.getByLabelText("Password"), "password{Enter}");
  await waitFor(() => assert.equal(bodies.length, 1));
  assert.deepEqual(asked, [undefined]);
  assert.deepEqual(bodies, [{ username: "admin", password: "password" }]);
  assert.ok(screen.queryAllByText(/^Tenant: /).length === 0, "the default tenant's page names no tenant");
});

test("a wrong password on a tenant's page reads as one, and the tenant stays named", async () => {
  window.history.replaceState(null, "", "/t/acme/login");
  apiModule.api.signInOptions = async () => ({ ...options("all", "shown", []), tenant: { slug: "acme", name: "Acme Labs" } });
  const bodies = recordSignIns(401);
  render(page());
  const user = userEvent.setup();
  await user.type(await screen.findByLabelText("Username"), "chief");
  await user.type(screen.getByLabelText("Password"), "wrong{Enter}");
  await screen.findByRole("alert");
  assert.equal(screen.getByRole("alert").textContent, locale("auth").invalidCredentials);
  assert.ok(screen.getByText("Tenant: Acme Labs"));
  assert.equal(bodies[0].tenant, "acme");
});

test("a slug no tenant has: the page says so, offers the default tenant's page and no form", async () => {
  window.history.replaceState(null, "", "/t/nowhere/login");
  apiModule.api.signInOptions = async () => { throw new APIError("TENANT_NOT_FOUND", { slug: "nowhere" }, "no tenant has this slug", 404); };
  render(page());
  const alert = await screen.findByRole("alert");
  assert.equal(alert.textContent, "This tenant does not exist.");
  const link = screen.getByRole("link", { name: "Sign in to the default tenant" });
  assert.equal(link.getAttribute("href"), "/login");
  assert.ok(screen.queryByLabelText("Password") === null, "no password field");
  assert.ok(screen.queryByRole("button", { name: "Sign in" }) === null, "no sign-in button");
  const user = userEvent.setup();
  for (let i = 0; i < 10 && document.activeElement !== link; i++) await user.tab();
  assert.ok(document.activeElement === link, "the way out is reachable from the keyboard");
});

for (const c of [
  { path: "/login", tenant: undefined, error: new APIError("NOT_FOUND", {}, "not found", 404) },
  { path: "/login", tenant: undefined, error: new APIError("TENANT_NOT_FOUND", { slug: "" }, "no tenant has this slug", 404) },
  { path: "/t/acme/login", tenant: "acme", error: new APIError("NOT_FOUND", {}, "not found", 404) },
]) {
  test(`a 404 ${c.error.code} on ${c.path} that does not say the page's tenant is missing keeps the form`, async () => {
    window.history.replaceState(null, "", c.path);
    apiModule.api.signInOptions = async () => { throw c.error; };
    const bodies = recordSignIns();
    render(page());
    await screen.findByText(locale("auth").signInOptionsFailed);
    assert.ok(screen.queryByRole("link", { name: "Sign in to the default tenant" }) === null, "no way out offered");
    const user = userEvent.setup();
    await user.type(screen.getByLabelText("Username"), "chief");
    await user.type(screen.getByLabelText("Password"), "pw{Enter}");
    await waitFor(() => assert.equal(bodies.length, 1));
    assert.equal(bodies[0].tenant, c.tenant);
  });
}

test("a tenant's page whose options fail to load keeps the form, which still names the tenant's slug", async () => {
  window.history.replaceState(null, "", "/t/acme/login");
  apiModule.api.signInOptions = async () => { throw new Error("network down"); };
  const bodies = recordSignIns();
  render(page());
  await screen.findByText(locale("auth").signInOptionsFailed);
  const user = userEvent.setup();
  await user.type(screen.getByLabelText("Username"), "chief");
  await user.type(screen.getByLabelText("Password"), "pw{Enter}");
  await waitFor(() => assert.equal(bodies.length, 1));
  assert.equal(bodies[0].tenant, "acme");
});

test("the zh page names the tenant in Chinese", async () => {
  window.history.replaceState(null, "", "/t/acme/login");
  apiModule.api.signInOptions = async () => ({ ...options("all", "shown", []), tenant: { slug: "acme", name: "Acme Labs" } });
  await i18n.changeLanguage("zh");
  try {
    render(page());
    await screen.findByText("租户：Acme Labs");
  } finally {
    await i18n.changeLanguage("en");
  }
});
