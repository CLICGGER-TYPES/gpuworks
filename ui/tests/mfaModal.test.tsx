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
const i18n = createInstance();
await i18n.use(initReactI18next).init({
  lng: "en", fallbackLng: "en", resources: {
    en: { common: localeOf("en", "common"), auth: localeOf("en", "auth") },
    zh: { common: localeOf("zh", "common"), auth: localeOf("zh", "auth") },
  },
  defaultNS: "common", interpolation: { escapeValue: false },
});

const { cleanup, render, screen, waitFor, within } = await import("@testing-library/react");
const userEventModule = await import("@testing-library/user-event");
const userEvent = userEventModule.default ?? userEventModule;
const apiModule = await import("../src/api.ts");
const UserMenu = (await import("../src/components/UserMenu.tsx")).default;
const MFAModal = (await import("../src/components/mfa/MFAModal.tsx")).default;
const { SessionUserContext } = await import("../src/components/sessionUser.ts");

const originalFetch = globalThis.fetch;
afterEach(async () => {
  cleanup();
  globalThis.fetch = originalFetch;
  await i18n.changeLanguage("en");
});
after(() => closeChannels());

const auth = localeOf("en", "auth").mfa;
const apiError = localeOf("en", "common").apiError;
const method = (over: Record<string, unknown> = {}) => ({
  method: "totp", enrolled: false, enrolled_at: null, last_used_at: null, can_enroll: true, can_remove: false, ...over,
});
const enrollment = { secret: "JBSWY3DPEHPK3PXP", otpauth_uri: "otpauth://totp/gpuworks:ops?secret=JBSWY3DPEHPK3PXP", token: "tok-1", expires_at: "2026-12-13T10:00:00Z", digits: 6, period_seconds: 30 };

type Sent = { method: string; url: string; body: unknown };
type Reply = { status?: number; body: unknown };
/** A fake server: each "METHOD path" maps to its replies in turn (the last one repeats). */
function serve(routes: Record<string, Reply | Reply[]>, sent: Sent[]) {
  const used: Record<string, number> = {};
  globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    const key = `${init?.method ?? "GET"} ${String(input)}`;
    sent.push({ method: init?.method ?? "GET", url: String(input), body: init?.body ? JSON.parse(String(init.body)) : undefined });
    const replies = routes[key];
    if (!replies) return new Response(JSON.stringify({ code: "NOT_FOUND", error: `no route ${key}` }), { status: 404, headers: { "Content-Type": "application/json" } });
    const list = Array.isArray(replies) ? replies : [replies];
    const reply = list[Math.min(used[key] ?? 0, list.length - 1)];
    used[key] = (used[key] ?? 0) + 1;
    return new Response(JSON.stringify(reply.body), { status: reply.status ?? 200, headers: { "Content-Type": "application/json" } });
  }) as typeof fetch;
}

function modal(onChanged: () => void = () => {}, onClose: () => void = () => {}) {
  return <I18nextProvider i18n={i18n}><MFAModal open onClose={onClose} onChanged={onChanged} /></I18nextProvider>;
}
const label = (text: string) => screen.getByLabelText(text, { normalizer: (value) => value.replace(/\s*\*$/, "").trim() });

test("the modal shows a loading state, then every method the server sends", async () => {
  serve({ "GET /api/v1/auth/mfa": { body: { methods: [method(), method({ method: "webauthn", can_enroll: false })] } } }, []);
  render(modal());
  assert.ok(screen.getByText(auth.loading));
  const totp = await screen.findByRole("region", { name: auth.methods.totp });
  assert.ok(within(totp).getByText(auth.statusOff));
  assert.ok(within(totp).getByRole("button", { name: `${auth.enable} ${auth.methods.totp}` }));
  // A method the console has no name for shows its id, and without an enrollment panel it offers no Enable.
  const other = screen.getByRole("region", { name: "webauthn" });
  assert.equal(within(other).queryByRole("button"), null);
});

test("method names follow the language", async () => {
  await i18n.changeLanguage("zh");
  serve({ "GET /api/v1/auth/mfa": { body: { methods: [method()] } } }, []);
  render(modal());
  assert.ok(await screen.findByRole("region", { name: localeOf("zh", "auth").mfa.methods.totp }));
});

test("a failed load says why and Retry loads again", async () => {
  const sent: Sent[] = [];
  serve({ "GET /api/v1/auth/mfa": [{ status: 503, body: { code: "MFA_UNAVAILABLE", error: "unavailable" } }, { body: { methods: [method()] } }] }, sent);
  render(modal());
  assert.ok(await screen.findByText(auth.loadFailed));
  assert.ok(screen.getByText(apiError.MFA_UNAVAILABLE));
  const user = userEvent.setup({ delay: null });
  await user.click(screen.getByRole("button", { name: "Retry" }));
  assert.ok(await screen.findByRole("region", { name: auth.methods.totp }));
  assert.equal(sent.filter((s) => s.method === "GET").length, 2);
});

test("no methods from the server is an empty state", async () => {
  serve({ "GET /api/v1/auth/mfa": { body: { methods: [] } } }, []);
  render(modal());
  assert.ok(await screen.findByText(auth.empty));
});

test("enabling shows the QR code and the key, confirms with code and password, and reports the change", async () => {
  const sent: Sent[] = [];
  const after = { methods: [method({ enrolled: true, enrolled_at: "2026-12-13T09:00:00Z", can_enroll: false, can_remove: true })] };
  serve({
    "GET /api/v1/auth/mfa": { body: { methods: [method()] } },
    "POST /api/v1/auth/mfa/totp/enrollment": { body: enrollment },
    "POST /api/v1/auth/mfa/totp": { body: after },
  }, sent);
  let changed = 0;
  render(modal(() => { changed++; }));
  const user = userEvent.setup({ delay: null });
  await user.click(await screen.findByRole("button", { name: `${auth.enable} ${auth.methods.totp}` }));
  assert.ok(await screen.findByRole("img", { name: auth.qrLabel }));
  assert.equal(screen.getByTestId("mfa-secret").textContent, enrollment.secret);
  const code = label(auth.code) as HTMLInputElement;
  assert.equal(code.getAttribute("autocomplete"), "one-time-code");
  assert.equal(code.getAttribute("inputmode"), "numeric");
  await user.click(screen.getByRole("button", { name: auth.confirmEnable }));
  await waitFor(() => assert.ok(screen.getByText(auth.codeRequired)));
  assert.equal(sent.filter((s) => s.url === "/api/v1/auth/mfa/totp").length, 0, "the server is not asked without a code");
  await user.type(code, "123456");
  await user.type(label(auth.currentPassword), "pw-1");
  await user.click(screen.getByRole("button", { name: auth.confirmEnable }));
  await waitFor(() => assert.equal(changed, 1));
  assert.deepEqual(sent.find((s) => s.url === "/api/v1/auth/mfa/totp")?.body, { token: "tok-1", code: "123456", current_password: "pw-1" });
  const row = await screen.findByRole("region", { name: auth.methods.totp });
  assert.ok(within(row).getByText(auth.statusOn));
  assert.ok(within(row).getByRole("button", { name: `${auth.disable} ${auth.methods.totp}` }));
});

test("a wrong code or password lands on its field and keeps the setup", async () => {
  serve({
    "GET /api/v1/auth/mfa": { body: { methods: [method()] } },
    "POST /api/v1/auth/mfa/totp/enrollment": { body: enrollment },
    "POST /api/v1/auth/mfa/totp": [
      { status: 400, body: { code: "MFA_CODE_INVALID", error: "bad code" } },
      { status: 400, body: { code: "CURRENT_PASSWORD_INVALID", error: "bad password" } },
    ],
  }, []);
  render(modal());
  const user = userEvent.setup({ delay: null });
  await user.click(await screen.findByRole("button", { name: `${auth.enable} ${auth.methods.totp}` }));
  await screen.findByRole("img", { name: auth.qrLabel });
  await user.type(label(auth.code), "000000");
  await user.type(label(auth.currentPassword), "pw-1");
  await user.click(screen.getByRole("button", { name: auth.confirmEnable }));
  await waitFor(() => assert.ok(screen.getByText(apiError.MFA_CODE_INVALID)));
  await user.click(screen.getByRole("button", { name: auth.confirmEnable }));
  await waitFor(() => assert.ok(screen.getByText(apiError.CURRENT_PASSWORD_INVALID)));
  assert.equal(screen.getByTestId("mfa-secret").textContent, enrollment.secret, "the same setup stays on screen");
});

test("an expired setup offers to start over and asks the server for a new secret", async () => {
  const sent: Sent[] = [];
  serve({
    "GET /api/v1/auth/mfa": { body: { methods: [method()] } },
    "POST /api/v1/auth/mfa/totp/enrollment": [{ body: enrollment }, { body: { ...enrollment, secret: "NEWSECRETNEWSECRET", token: "tok-2" } }],
    "POST /api/v1/auth/mfa/totp": { status: 400, body: { code: "MFA_ENROLLMENT_INVALID", error: "expired" } },
  }, sent);
  render(modal());
  const user = userEvent.setup({ delay: null });
  await user.click(await screen.findByRole("button", { name: `${auth.enable} ${auth.methods.totp}` }));
  await screen.findByRole("img", { name: auth.qrLabel });
  await user.type(label(auth.code), "123456");
  await user.type(label(auth.currentPassword), "pw-1");
  await user.click(screen.getByRole("button", { name: auth.confirmEnable }));
  assert.ok(await screen.findByText(apiError.MFA_ENROLLMENT_INVALID));
  await user.click(screen.getByRole("button", { name: auth.restart }));
  await waitFor(() => assert.equal(screen.getByTestId("mfa-secret").textContent, "NEWSECRETNEWSECRET"));
  assert.equal(sent.filter((s) => s.url.endsWith("/enrollment")).length, 2);
});

test("a setup that cannot start says so and can be retried", async () => {
  serve({
    "GET /api/v1/auth/mfa": { body: { methods: [method()] } },
    "POST /api/v1/auth/mfa/totp/enrollment": [{ status: 503, body: { code: "MFA_UNAVAILABLE", error: "no" } }, { body: enrollment }],
  }, []);
  render(modal());
  const user = userEvent.setup({ delay: null });
  await user.click(await screen.findByRole("button", { name: `${auth.enable} ${auth.methods.totp}` }));
  assert.ok(await screen.findByText(auth.startFailed));
  await user.click(screen.getByRole("button", { name: "Retry" }));
  assert.ok(await screen.findByRole("img", { name: auth.qrLabel }));
});

test("disabling asks for a code and the password, and shows when the method was enabled and last used", async () => {
  const sent: Sent[] = [];
  const on = method({ enrolled: true, can_enroll: false, can_remove: true, enrolled_at: "2026-12-01T08:00:00Z", last_used_at: null });
  serve({
    "GET /api/v1/auth/mfa": { body: { methods: [on] } },
    "POST /api/v1/auth/mfa/totp/remove": { body: { methods: [method()] } },
  }, sent);
  let changed = 0;
  render(modal(() => { changed++; }));
  const user = userEvent.setup({ delay: null });
  const row = await screen.findByRole("region", { name: auth.methods.totp });
  assert.ok(within(row).getByText(/^Enabled /));
  assert.ok(within(row).getByText(auth.neverUsed));
  await user.click(within(row).getByRole("button", { name: `${auth.disable} ${auth.methods.totp}` }));
  await user.type(label(auth.code), "654321");
  await user.type(label(auth.currentPassword), "pw-1");
  await user.click(screen.getByRole("button", { name: auth.confirmDisable }));
  await waitFor(() => assert.equal(changed, 1));
  assert.deepEqual(sent.find((s) => s.url === "/api/v1/auth/mfa/totp/remove")?.body, { code: "654321", current_password: "pw-1" });
  const after = await screen.findByRole("region", { name: auth.methods.totp });
  assert.ok(within(after).getByText(auth.statusOff));
  assert.ok(within(after).getByRole("button", { name: `${auth.enable} ${auth.methods.totp}` }));
});

test("a refused removal is shown and the method stays on", async () => {
  serve({
    "GET /api/v1/auth/mfa": { body: { methods: [method({ enrolled: true, can_enroll: false, can_remove: true })] } },
    "POST /api/v1/auth/mfa/totp/remove": { status: 400, body: { code: "MFA_CODE_INVALID", error: "bad code" } },
  }, []);
  render(modal());
  const user = userEvent.setup({ delay: null });
  await user.click(await screen.findByRole("button", { name: `${auth.disable} ${auth.methods.totp}` }));
  await user.type(label(auth.code), "111111");
  await user.type(label(auth.currentPassword), "pw-1");
  await user.click(screen.getByRole("button", { name: auth.confirmDisable }));
  assert.ok(await screen.findByText(apiError.MFA_CODE_INVALID));
  assert.ok(screen.getByText(auth.statusOn));
});

test("the setup works from the keyboard and Cancel returns to the list", async () => {
  serve({
    "GET /api/v1/auth/mfa": { body: { methods: [method()] } },
    "POST /api/v1/auth/mfa/totp/enrollment": { body: enrollment },
  }, []);
  render(modal());
  const user = userEvent.setup({ delay: null });
  const enable = await screen.findByRole("button", { name: `${auth.enable} ${auth.methods.totp}` });
  enable.focus();
  await user.keyboard("{Enter}");
  await screen.findByRole("img", { name: auth.qrLabel });
  await user.click(screen.getByRole("button", { name: "Cancel" }));
  assert.ok(await screen.findByRole("button", { name: `${auth.enable} ${auth.methods.totp}` }));
  assert.equal(screen.queryByRole("img", { name: auth.qrLabel }), null);
});

test("the account menu opens the modal and reads the account again after a change", async () => {
  const sent: Sent[] = [];
  serve({
    "GET /api/v1/auth/mfa": { body: { methods: [method({ enrolled: true, can_enroll: false, can_remove: true })] } },
    "POST /api/v1/auth/mfa/totp/remove": { body: { methods: [method()] } },
    "GET /api/v1/auth/me": { body: { id: 1, username: "ops", role: "admin", mfa_methods: [] } },
  }, sent);
  const updated: unknown[] = [];
  const { SessionUserUpdateContext } = await import("../src/components/sessionUser.ts");
  render(
    <I18nextProvider i18n={i18n}>
      <SessionUserUpdateContext.Provider value={(u) => updated.push(u)}>
        <SessionUserContext.Provider value={{ id: 1, username: "ops", role: "admin", mfa_methods: ["totp"] }}><UserMenu onLogout={() => {}} /></SessionUserContext.Provider>
      </SessionUserUpdateContext.Provider>
    </I18nextProvider>,
  );
  const user = userEvent.setup({ delay: null });
  await user.click(await screen.findByRole("button", { name: "Account: ops" }));
  await user.click(await screen.findByText(auth.menuItem));
  await user.click(await screen.findByRole("button", { name: `${auth.disable} ${auth.methods.totp}` }));
  await user.type(label(auth.code), "123456");
  await user.type(label(auth.currentPassword), "pw-1");
  await user.click(screen.getByRole("button", { name: auth.confirmDisable }));
  await waitFor(() => assert.equal(updated.length, 1));
  assert.deepEqual((updated[0] as { mfa_methods: string[] }).mfa_methods, []);
});
