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
const { ResetUserMFAAction, UserMFATag } = await import("../src/components/mfa/UserMFAAdmin.tsx");
const { FeedbackHost } = await import("../src/ui-kit/feedback/index.tsx");
import type { ManagedUser } from "../src/api";

const originalFetch = globalThis.fetch;
afterEach(() => {
  cleanup();
  globalThis.fetch = originalFetch;
});
after(() => closeChannels());

const auth = localeOf("en", "auth").mfa.admin;
const apiError = localeOf("en", "common").apiError;
const user = (canReset: boolean, methods: string[] = ["totp"]): ManagedUser => ({
  id: 7, username: "ana", display_name: "", role: "user", local_admin: false, state: "enabled",
  mfa_methods: methods, actions: { can_reset_mfa: canReset },
});
const view = (node: React.ReactNode) => render(<I18nextProvider i18n={i18n}>{node}<FeedbackHost /></I18nextProvider>);

test("the reset action appears only when the server allows it", () => {
  view(<ResetUserMFAAction user={user(false)} onReset={() => {}} />);
  assert.equal(screen.queryByRole("button", { name: auth.reset }), null);
  cleanup();
  view(<ResetUserMFAAction user={user(true)} onReset={() => {}} />);
  assert.ok(screen.getByRole("button", { name: auth.reset }));
});

test("the reset is confirmed first, then sent, and the updated account is handed back", async () => {
  const sent: string[] = [];
  const updated = { ...user(false, []) };
  globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    sent.push(`${init?.method} ${String(input)}`);
    return new Response(JSON.stringify(updated), { status: 200, headers: { "Content-Type": "application/json" } });
  }) as typeof fetch;
  const got: ManagedUser[] = [];
  view(<ResetUserMFAAction user={user(true)} onReset={(u) => got.push(u)} />);
  const events = userEvent.setup({ delay: null });
  await events.click(screen.getByRole("button", { name: auth.reset }));
  const dialog = await screen.findByRole("dialog");
  assert.ok(within(dialog).getByText(auth.resetTitle.replace("{{username}}", "ana")));
  assert.ok(within(dialog).getByText(auth.resetBody));
  assert.deepEqual(sent, [], "nothing is sent before the confirmation");
  await events.click(within(dialog).getByRole("button", { name: auth.resetConfirm }));
  await waitFor(() => assert.deepEqual(got, [updated]));
  assert.deepEqual(sent, ["POST /api/v1/users/7/mfa/reset"]);
});

test("a refusal is shown in the confirmation and nothing is handed back", async () => {
  globalThis.fetch = (async () => new Response(JSON.stringify({ code: "LOCAL_ADMIN_MFA_RESET", error: "local admin" }), { status: 409, headers: { "Content-Type": "application/json" } })) as typeof fetch;
  const got: ManagedUser[] = [];
  view(<ResetUserMFAAction user={user(true)} onReset={(u) => got.push(u)} />);
  const events = userEvent.setup({ delay: null });
  await events.click(screen.getByRole("button", { name: auth.reset }));
  const dialog = await screen.findByRole("dialog");
  await events.click(within(dialog).getByRole("button", { name: auth.resetConfirm }));
  assert.ok(await within(dialog).findByText(apiError.LOCAL_ADMIN_MFA_RESET));
  assert.deepEqual(got, []);
  await events.click(within(dialog).getByRole("button", { name: "Cancel" }));
  await waitFor(() => assert.equal(screen.queryByRole("dialog"), null));
});

test("the tag names the methods in the language, and an account without any shows nothing", async () => {
  view(<UserMFATag methods={["totp", "webauthn"]} />);
  assert.ok(screen.getByText("Two-factor: Authenticator app (TOTP), webauthn"));
  cleanup();
  const empty = view(<UserMFATag methods={[]} />);
  assert.equal(empty.container.textContent, "");
  cleanup();
  await i18n.changeLanguage("zh");
  view(<UserMFATag methods={["totp"]} />);
  assert.ok(screen.getByText("两步验证：身份验证器应用 (TOTP)"));
  await i18n.changeLanguage("en");
});
