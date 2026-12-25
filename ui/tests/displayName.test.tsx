import assert from "node:assert/strict";
import fs from "node:fs";
import { after, afterEach, test } from "node:test";
import { JSDOM } from "jsdom";
import React, { useState } from "react";
import { createInstance } from "i18next";
import { I18nextProvider, initReactI18next } from "react-i18next";
import { trackMessageChannels } from "./helpers/trackedMessageChannels.ts";

// The account's own display name in the header menu (ADR 0135).
// Run: cd ui && npx tsx --import ./tests/helpers/rtlTimeout.ts --import ./tests/helpers/reactDomOrder.ts --import ./tests/helpers/vendorDictionary.ts --test tests/displayName.test.tsx

const dom = new JSDOM("<!doctype html><html><body></body></html>", { url: "http://localhost/" });
for (const name of ["window", "document", "navigator", "HTMLElement", "SVGElement", "Element", "Node", "MutationObserver", "ShadowRoot", "CustomEvent", "Event", "KeyboardEvent"] as const) {
  Object.defineProperty(globalThis, name, { value: dom.window[name], configurable: true });
}
Object.defineProperty(globalThis, "getComputedStyle", { value: (element: Element) => dom.window.getComputedStyle(element), configurable: true });
Object.defineProperty(dom.window, "matchMedia", { configurable: true, value: () => ({ matches: false, addListener() {}, removeListener() {}, addEventListener() {}, removeEventListener() {}, dispatchEvent: () => false }) });
class ResizeObserverStub { observe() {} unobserve() {} disconnect() {} }
Object.defineProperty(globalThis, "ResizeObserver", { value: ResizeObserverStub, configurable: true });
const closeChannels = trackMessageChannels();

const locale = (ns: string) => JSON.parse(fs.readFileSync(new URL(`../src/i18n/locales/en/${ns}.json`, import.meta.url), "utf8"));
const i18n = createInstance();
await i18n.use(initReactI18next).init({
  lng: "en", fallbackLng: "en", resources: { en: { common: locale("common"), auth: locale("auth") } },
  defaultNS: "common", interpolation: { escapeValue: false },
});

const { cleanup, render, screen, waitFor, within } = await import("@testing-library/react");
const userEventModule = await import("@testing-library/user-event");
const userEvent = userEventModule.default ?? userEventModule;
const apiModule = await import("../src/api.ts");
const UserMenu = (await import("../src/components/UserMenu.tsx")).default;
const { SessionUserContext, SessionUserUpdateContext } = await import("../src/components/sessionUser.ts");
const { consoleManifestApi } = await import("../src/consoleManifest.ts");
type ConsoleManifest = import("../src/consoleManifest.ts").ConsoleManifest;
const { resetConsoleManifestForTest } = await import("../src/extensions/featureAccess.ts");
type Me = Awaited<ReturnType<typeof apiModule.api.me>>;

// The menu reads the console manifest, whether to name the tenant; each test
// gets a community server's answer unless it serves another.
const communityManifest: ConsoleManifest = { edition: "community", features: [], nav: [], banners: [], actions: [] };
const originalManifest = consoleManifestApi.manifest;
let manifestAnswer: () => Promise<ConsoleManifest> = async () => communityManifest;
consoleManifestApi.manifest = () => manifestAnswer();

const common = locale("common");
const auth = locale("auth").displayName;
// The two-step verification entry every account has, after the password one.
const mfaEntry: string = locale("auth").mfa.menuItem;
const originalFetch = globalThis.fetch;
afterEach(() => {
  cleanup();
  globalThis.fetch = originalFetch;
  manifestAnswer = async () => communityManifest;
  resetConsoleManifestForTest();
});
after(() => {
  consoleManifestApi.manifest = originalManifest;
  closeChannels();
});

/** UserMenu under a session that keeps the user the way SessionBoundary does. */
function Shell({ initial }: { initial: Me }) {
  const [user, setUser] = useState<Me>(initial);
  return (
    <I18nextProvider i18n={i18n}>
      <SessionUserUpdateContext.Provider value={setUser}>
        <SessionUserContext.Provider value={user}><UserMenu onLogout={() => {}} /></SessionUserContext.Provider>
      </SessionUserUpdateContext.Provider>
    </I18nextProvider>
  );
}

// The /auth/me answers the server gives: a local account may name itself, a
// linked one and a platform token may not.
const local: Me = { id: 2, username: "member", display_name: "", role: "user", local_admin: false, can_set_display_name: true, password_policy: { min_length: 8, max_length: 128 } };
const linked: Me = { ...local, display_name: "Mia Member", can_set_display_name: false };

type Sent = { url: string; method?: string; body: unknown };
/** fetch answers each request with the next of answers, holding one back until release() when asked. */
function answer(answers: Array<{ status: number; body: unknown }>, sent: Sent[], hold = false) {
  let release = () => {};
  const held = new Promise<void>((resolve) => { release = resolve; });
  globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    sent.push({ url: String(input), method: init?.method, body: init?.body ? JSON.parse(String(init.body)) : undefined });
    if (hold) await held;
    const next = answers.shift() ?? { status: 500, body: {} };
    return new Response(JSON.stringify(next.body), { status: next.status, headers: { "Content-Type": "application/json" } });
  }) as typeof fetch;
  return release;
}

const menuButton = (name: string) => screen.getByRole("button", { name: common.header.account.replace("{{name}}", name) });
// While the dialog is open the header is outside the accessibility tree, so a check that it is unchanged looks past that.
const headerBehindDialog = (name: string) => screen.getByRole("button", { name: common.header.account.replace("{{name}}", name), hidden: true });
// The dialog is labelled "Display name" too, so the field is found by its role.
const field = () => screen.getByRole("textbox", { name: auth.label }) as HTMLInputElement;
const fieldErrors = () => [...document.querySelectorAll('[data-slot="field-error"]')].map((e) => e.textContent);

async function openForm(initial: Me = local) {
  render(<Shell initial={initial} />);
  const user = userEvent.setup({ delay: null });
  await user.click(menuButton(initial.display_name || initial.username));
  await user.click(await screen.findByRole("menuitem", { name: auth.menuItem }));
  await screen.findByText(auth.description);
  return user;
}

test("a local account sees the entry; a named account is called by its name with the username in the menu", async () => {
  render(<Shell initial={local} />);
  const user = userEvent.setup({ delay: null });
  await user.click(menuButton("member"));
  const menu = await screen.findByRole("menu");
  assert.deepEqual(within(menu).getAllByRole("menuitem").map((item) => item.textContent), [auth.menuItem, common.header.changePassword, mfaEntry, common.header.logout]);
  assert.equal(within(menu).queryByText("Username: member"), null, "without a display name the header already shows the username");
});

test("an account the server does not let name itself gets no entry, and is still told its username", async () => {
  render(<Shell initial={linked} />);
  const user = userEvent.setup({ delay: null });
  await user.click(menuButton("Mia Member"));
  const menu = await screen.findByRole("menu");
  assert.ok(within(menu).getByText("Username: member"));
  assert.deepEqual(within(menu).getAllByRole("menuitem").map((item) => item.textContent), [common.header.changePassword, mfaEntry, common.header.logout]);
});

test("saving sends the value, shows the server's answer in the header and closes", async () => {
  const sent: Sent[] = [];
  answer([{ status: 200, body: { ...local, display_name: "Mia" } }], sent);
  const user = await openForm();
  assert.equal(field().value, "");
  await user.type(field(), "  Mia ");
  await user.click(screen.getByRole("button", { name: auth.submit }));
  await waitFor(() => assert.ok(menuButton("Mia")));
  assert.deepEqual(sent, [{ url: "/api/v1/auth/display-name", method: "PUT", body: { display_name: "  Mia " } }]);
  await waitFor(() => assert.equal(screen.queryByText(auth.description), null));
  await user.click(menuButton("Mia"));
  assert.ok(await screen.findByText("Username: member"));
});

test("an empty value clears the name and the header goes back to the username", async () => {
  const sent: Sent[] = [];
  answer([{ status: 200, body: { ...local, display_name: "" } }], sent);
  const user = await openForm({ ...local, display_name: "Mia" });
  assert.equal(field().value, "Mia");
  await user.clear(field());
  await user.click(screen.getByRole("button", { name: auth.submit }));
  await waitFor(() => assert.ok(menuButton("member")));
  assert.deepEqual(sent.map((s) => s.body), [{ display_name: "" }]);
});

test("while saving the form cannot be sent twice or closed", async () => {
  const sent: Sent[] = [];
  const release = answer([{ status: 200, body: { ...local, display_name: "Mia" } }], sent, true);
  const user = await openForm();
  await user.type(field(), "Mia");
  await user.click(screen.getByRole("button", { name: auth.submit }));
  await waitFor(() => assert.ok(field().disabled));
  assert.ok((screen.getByRole("button", { name: common.actions.cancel }) as HTMLButtonElement).disabled);
  await user.keyboard("{Escape}");
  assert.ok(screen.getByText(auth.description), "Escape does not close a form that is saving");
  release();
  await waitFor(() => assert.ok(menuButton("Mia")));
  assert.equal(sent.length, 1);
});

test("the server's refusal of the value lands on the field, with its limit", async () => {
  answer([{ status: 400, body: { code: "DISPLAY_NAME_INVALID", error: "invalid", params: { max: 128 } } }], []);
  const user = await openForm();
  await user.type(field(), "Mia");
  await user.click(screen.getByRole("button", { name: auth.submit }));
  await waitFor(() => assert.deepEqual(fieldErrors(), [common.apiError.DISPLAY_NAME_INVALID.replace("{{max}}", "128")]));
  assert.ok(headerBehindDialog("member"), "the header is unchanged");
  assert.equal(document.querySelector('[data-slot="alert"]'), null);
});

test("a refusal because the account was linked meanwhile is shown above the form, and the menu follows the server again", async () => {
  const sent: Sent[] = [];
  answer([
    { status: 403, body: { code: "DISPLAY_NAME_SET_BY_IDENTITY_SOURCE", error: "linked" } },
    { status: 200, body: { ...local, can_set_display_name: false } },
  ], sent);
  const user = await openForm();
  await user.type(field(), "Mia");
  await user.click(screen.getByRole("button", { name: auth.submit }));
  await waitFor(() => assert.ok(document.querySelector('[data-slot="alert"]')?.textContent?.includes(common.apiError.DISPLAY_NAME_SET_BY_IDENTITY_SOURCE)));
  assert.deepEqual(fieldErrors(), []);
  await waitFor(() => assert.deepEqual(sent.map((s) => s.url), ["/api/v1/auth/display-name", "/api/v1/auth/me"]));
  await user.type(field(), "!");
  await waitFor(() => assert.equal(document.querySelector('[data-slot="alert"]'), null));
  await user.click(screen.getByRole("button", { name: common.actions.cancel }));
  await user.click(menuButton("member"));
  const menu = await screen.findByRole("menu");
  await waitFor(() => assert.deepEqual(within(menu).getAllByRole("menuitem").map((item) => item.textContent), [common.header.changePassword, mfaEntry, common.header.logout]));
});

test("another refusal is shown above the form without reading the account again", async () => {
  const sent: Sent[] = [];
  answer([{ status: 403, body: { code: "PLATFORM_READ_ONLY", error: "read-only" } }], sent);
  const user = await openForm();
  await user.type(field(), "Mia");
  await user.click(screen.getByRole("button", { name: auth.submit }));
  await waitFor(() => assert.ok(document.querySelector('[data-slot="alert"]')?.textContent?.includes(common.apiError.PLATFORM_READ_ONLY)));
  assert.equal(sent.length, 1);
});

test("a failed request is shown above the form", async () => {
  globalThis.fetch = (async () => { throw new TypeError("network down"); }) as typeof fetch;
  const user = await openForm();
  await user.type(field(), "Mia");
  await user.click(screen.getByRole("button", { name: auth.submit }));
  await waitFor(() => assert.ok(document.querySelector('[data-slot="alert"]')));
  assert.ok(headerBehindDialog("member"));
});

test("the keyboard opens the entry, submits with Enter and cancels with Escape", async () => {
  const sent: Sent[] = [];
  answer([{ status: 200, body: { ...local, display_name: "Kai" } }], sent);
  render(<Shell initial={local} />);
  const user = userEvent.setup({ delay: null });
  menuButton("member").focus();
  await user.keyboard("{Enter}");
  const entry = await screen.findByRole("menuitem", { name: auth.menuItem });
  entry.focus();
  await user.keyboard("{Enter}");
  await screen.findByText(auth.description);
  field().focus();
  await user.keyboard("Ka{Escape}");
  await waitFor(() => assert.equal(screen.queryByText(auth.description), null));
  assert.equal(sent.length, 0, "Escape sends nothing");

  menuButton("member").focus();
  await user.keyboard("{Enter}");
  (await screen.findByRole("menuitem", { name: auth.menuItem })).focus();
  await user.keyboard("{Enter}");
  await screen.findByText(auth.description);
  assert.equal(field().value, "", "a cancelled edit is not kept");
  field().focus();
  await user.keyboard("Kai{Enter}");
  await waitFor(() => assert.ok(menuButton("Kai")));
  assert.deepEqual(sent.map((s) => s.body), [{ display_name: "Kai" }]);
});

test("the menu names the tenant the session is in, as /auth/me gives it, when the manifest says to name it", async () => {
  const acme: Me = { ...linked, tenant: { id: 2, slug: "acme", name: "Acme Labs", sign_in_path: "/t/acme/login" } };
  manifestAnswer = async () => ({ ...communityManifest, tenant_shown: true });
  render(<Shell initial={acme} />);
  const user = userEvent.setup({ delay: null });
  await user.click(menuButton("Mia Member"));
  const menu = await screen.findByRole("menu");
  assert.ok(await within(menu).findByText("Tenant: Acme Labs"));
  assert.deepEqual(within(menu).getAllByRole("menuitem").map((item) => item.textContent), [common.header.changePassword, mfaEntry, common.header.logout]);
  await user.keyboard("{Escape}");
  cleanup();
  render(<Shell initial={linked} />);
  await user.click(menuButton("Mia Member"));
  assert.ok(within(await screen.findByRole("menu")).queryAllByText(/^Tenant: /).length === 0, "no tenant without one in /auth/me");
});

test("an installation with only the default tenant names no tenant in the menu", async () => {
  // /auth/me always names the account's tenant; the community manifest has
  // no tenant_shown, so the menu leaves it out.
  const defaultTenant: Me = { ...linked, tenant: { id: 1, slug: "default", name: "Default", sign_in_path: "/login" } };
  let reads = 0;
  manifestAnswer = async () => { reads++; return communityManifest; };
  render(<Shell initial={defaultTenant} />);
  const user = userEvent.setup({ delay: null });
  await waitFor(() => assert.equal(reads, 1));
  await user.click(menuButton("Mia Member"));
  const menu = await screen.findByRole("menu");
  assert.deepEqual(within(menu).getAllByRole("menuitem").map((item) => item.textContent), [common.header.changePassword, mfaEntry, common.header.logout]);
  assert.equal(within(menu).queryAllByText(/^Tenant: /).length, 0, "no tenant_shown, no tenant");
  await user.keyboard("{Escape}");
  await waitFor(() => assert.equal(screen.queryByRole("menu"), null));
  assert.equal(document.activeElement, menuButton("Mia Member"), "Escape returns to the menu button");
});

test("the menu names no tenant while the manifest is read or when it cannot be read", async () => {
  const acme: Me = { ...linked, tenant: { id: 2, slug: "acme", name: "Acme Labs", sign_in_path: "/t/acme/login" } };
  let release: (manifest: ConsoleManifest) => void = () => {};
  manifestAnswer = () => new Promise<ConsoleManifest>((resolve) => { release = resolve; });
  render(<Shell initial={acme} />);
  const user = userEvent.setup({ delay: null });
  await user.click(menuButton("Mia Member"));
  assert.equal(within(await screen.findByRole("menu")).queryAllByText(/^Tenant: /).length, 0, "not while the manifest is read");
  release({ ...communityManifest, tenant_shown: true });
  assert.ok(await within(screen.getByRole("menu")).findByText("Tenant: Acme Labs"), "named once the manifest says so");
  await user.keyboard("{Escape}");
  cleanup();
  resetConsoleManifestForTest();
  manifestAnswer = async () => { throw new Error("manifest unreachable"); };
  render(<Shell initial={acme} />);
  await user.click(menuButton("Mia Member"));
  const menu = await screen.findByRole("menu");
  await waitFor(() => assert.ok(within(menu).getAllByRole("menuitem").length === 3, "change password, two-step verification and log out"));
  assert.equal(within(menu).queryAllByText(/^Tenant: /).length, 0, "not when the manifest cannot be read");
});
