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

const { cleanup, render, screen, waitFor } = await import("@testing-library/react");
const userEventModule = await import("@testing-library/user-event");
const userEvent = userEventModule.default ?? userEventModule;
const { LoginForm } = await import("../src/pages/LoginPage.tsx");

const originalFetch = globalThis.fetch;
afterEach(async () => {
  cleanup();
  globalThis.fetch = originalFetch;
  await i18n.changeLanguage("en");
});
after(() => closeChannels());

const auth = localeOf("en", "auth");
const apiError = localeOf("en", "common").apiError;
const challenge = { next_step: "mfa", methods: ["totp"], ticket: "tkt-1", expires_at: "2026-12-13T10:05:00Z" };

type Sent = { url: string; body: Record<string, unknown> };
type Reply = { status?: number; body?: unknown; headers?: Record<string, string> };
/** A fake server answering each path with its replies in turn (the last repeats). */
function serve(routes: Record<string, Reply | Reply[]>, sent: Sent[]) {
  const used: Record<string, number> = {};
  globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = String(input);
    sent.push({ url, body: init?.body ? JSON.parse(String(init.body)) : {} });
    const replies = routes[url];
    if (!replies) throw new Error(`no route ${url}`);
    const list = Array.isArray(replies) ? replies : [replies];
    const reply = list[Math.min(used[url] ?? 0, list.length - 1)];
    used[url] = (used[url] ?? 0) + 1;
    return new Response(JSON.stringify(reply.body ?? {}), { status: reply.status ?? 200, headers: { "Content-Type": "application/json", ...reply.headers } });
  }) as typeof fetch;
}

function form(onLogin: () => void = () => {}, tenant?: string) {
  return <I18nextProvider i18n={i18n}><LoginForm onLogin={onLogin} tenant={tenant} /></I18nextProvider>;
}
async function enterPassword(user: ReturnType<typeof userEvent.setup>, username = "ana", password = "pw-secret") {
  const name = screen.getByLabelText(auth.username) as HTMLInputElement;
  await user.clear(name);
  await user.type(name, username);
  await user.type(screen.getByLabelText(auth.password), password);
  await user.click(screen.getByRole("button", { name: auth.submit }));
}
const stripRequired = { normalizer: (text: string) => text.replace(/\s*\*$/, "").trim() };
const codeBox = () => screen.getByLabelText(auth.mfa.code, stripRequired) as HTMLInputElement;
const findCode = () => screen.findByLabelText(auth.mfa.code, stripRequired);

test("an account without second factors signs in in one step", async () => {
  const sent: Sent[] = [];
  serve({ "/api/v1/auth/login": { body: { token: "t", user: { id: 1 } } } }, sent);
  let signedIn = 0;
  render(form(() => { signedIn++; }));
  await enterPassword(userEvent.setup({ delay: null }));
  await waitFor(() => assert.equal(signedIn, 1));
  assert.deepEqual(sent.map((s) => s.url), ["/api/v1/auth/login"]);
  assert.equal(screen.queryByLabelText(auth.mfa.code, stripRequired), null);
});

test("a right password for an account with second factors asks for a code, and signs in only with it", async () => {
  const sent: Sent[] = [];
  serve({ "/api/v1/auth/login": { body: challenge }, "/api/v1/auth/login/mfa": { body: { token: "t", user: { id: 1 } } } }, sent);
  let signedIn = 0;
  render(form(() => { signedIn++; }, "acme"));
  const user = userEvent.setup({ delay: null });
  await enterPassword(user);
  await findCode();
  assert.equal(signedIn, 0, "the password alone does not sign in");
  assert.ok(screen.getByText(auth.mfa.signIn.description.replace("{{username}}", "ana")));
  assert.equal(screen.queryByRole("radio"), null, "one method needs no picker");
  assert.equal(codeBox().getAttribute("autocomplete"), "one-time-code");
  assert.equal(codeBox().getAttribute("inputmode"), "numeric");
  assert.equal(document.activeElement, codeBox());
  await user.type(codeBox(), "123456");
  await user.click(screen.getByRole("button", { name: auth.mfa.signIn.submit }));
  await waitFor(() => assert.equal(signedIn, 1));
  assert.deepEqual(sent[1], { url: "/api/v1/auth/login/mfa", body: { ticket: "tkt-1", method: "totp", code: "123456", tenant: "acme" } });
  assert.ok(!JSON.stringify(sent[1]).includes("pw-secret"), "the password is not sent again");
});

test("the code step submits from the keyboard and leaves tenant out on the default page", async () => {
  const sent: Sent[] = [];
  serve({ "/api/v1/auth/login": { body: challenge }, "/api/v1/auth/login/mfa": { body: {} } }, sent);
  let signedIn = 0;
  render(form(() => { signedIn++; }));
  const user = userEvent.setup({ delay: null });
  await enterPassword(user);
  await findCode();
  await user.keyboard("654321{Enter}");
  await waitFor(() => assert.equal(signedIn, 1));
  assert.deepEqual(sent[1].body, { ticket: "tkt-1", method: "totp", code: "654321" });
});

test("a wrong code is shown, clears the box and stays on the code step", async () => {
  serve({
    "/api/v1/auth/login": { body: challenge },
    "/api/v1/auth/login/mfa": { status: 401, body: { code: "MFA_CODE_INVALID", params: { method: "totp" } } },
  }, []);
  let signedIn = 0;
  render(form(() => { signedIn++; }));
  const user = userEvent.setup({ delay: null });
  await enterPassword(user);
  await findCode();
  await user.type(codeBox(), "000000");
  await user.click(screen.getByRole("button", { name: auth.mfa.signIn.submit }));
  assert.ok(await screen.findByText(apiError.MFA_CODE_INVALID));
  assert.equal(signedIn, 0);
  assert.equal(codeBox().value, "");
});

test("an empty code is caught before the server is asked", async () => {
  const sent: Sent[] = [];
  serve({ "/api/v1/auth/login": { body: challenge } }, sent);
  render(form());
  const user = userEvent.setup({ delay: null });
  await enterPassword(user);
  await findCode();
  await user.click(screen.getByRole("button", { name: auth.mfa.signIn.submit }));
  assert.ok(await screen.findByText(auth.mfa.codeRequired));
  assert.equal(sent.length, 1);
});

test("an expired ticket returns to the password step with the server's message and the username", async () => {
  serve({
    "/api/v1/auth/login": { body: challenge },
    "/api/v1/auth/login/mfa": { status: 401, body: { code: "MFA_CHALLENGE_INVALID" } },
  }, []);
  render(form());
  const user = userEvent.setup({ delay: null });
  await enterPassword(user);
  await user.type(await findCode(), "123456");
  await user.click(screen.getByRole("button", { name: auth.mfa.signIn.submit }));
  assert.ok(await screen.findByText(apiError.MFA_CHALLENGE_INVALID));
  assert.ok(screen.getByLabelText(auth.password));
  assert.equal((screen.getByLabelText(auth.username) as HTMLInputElement).value, "ana");
  assert.equal((screen.getByLabelText(auth.password) as HTMLInputElement).value, "", "the password is gone");
});

test("a throttled code uses the server's wait; an unavailable second factor says so", async () => {
  serve({
    "/api/v1/auth/login": { body: challenge },
    "/api/v1/auth/login/mfa": [
      { status: 429, body: { code: "LOGIN_THROTTLED" }, headers: { "Retry-After": "30" } },
      { status: 503, body: { code: "MFA_UNAVAILABLE" } },
    ],
  }, []);
  render(form());
  const user = userEvent.setup({ delay: null });
  await enterPassword(user);
  await user.type(await findCode(), "123456");
  await user.click(screen.getByRole("button", { name: auth.mfa.signIn.submit }));
  assert.ok(await screen.findByText(auth.throttledRetry.replace("{{seconds}}", "30")));
  await user.click(screen.getByRole("button", { name: auth.mfa.signIn.submit }));
  assert.ok(await screen.findByText(apiError.MFA_UNAVAILABLE));
});

test("the back link returns to the password step without signing in", async () => {
  const sent: Sent[] = [];
  serve({ "/api/v1/auth/login": { body: challenge } }, sent);
  let signedIn = 0;
  render(form(() => { signedIn++; }));
  const user = userEvent.setup({ delay: null });
  await enterPassword(user);
  await findCode();
  await user.click(screen.getByRole("button", { name: auth.mfa.signIn.back }));
  assert.ok(await screen.findByLabelText(auth.password));
  assert.equal((screen.getByLabelText(auth.username) as HTMLInputElement).value, "ana");
  assert.equal(signedIn, 0);
  assert.equal(sent.length, 1);
});

test("with several methods a picker chooses which one the code is for", async () => {
  const sent: Sent[] = [];
  serve({
    "/api/v1/auth/login": { body: { ...challenge, methods: ["totp", "webauthn"] } },
    "/api/v1/auth/login/mfa": { body: {} },
  }, sent);
  render(form());
  const user = userEvent.setup({ delay: null });
  await enterPassword(user);
  await findCode();
  assert.equal(screen.getByRole("radio", { name: localeOf("en", "auth").mfa.methods.totp }).getAttribute("aria-checked"), "true");
  await user.click(screen.getByRole("radio", { name: "webauthn" }));
  await user.type(codeBox(), "123456");
  await user.click(screen.getByRole("button", { name: auth.mfa.signIn.submit }));
  await waitFor(() => assert.equal(sent.length, 2));
  assert.equal(sent[1].body.method, "webauthn");
});

test("the code step follows the language", async () => {
  await i18n.changeLanguage("zh");
  serve({ "/api/v1/auth/login": { body: challenge } }, []);
  render(form());
  const zh = localeOf("zh", "auth");
  const user = userEvent.setup({ delay: null });
  await user.type(screen.getByLabelText(zh.username), "ana");
  await user.type(screen.getByLabelText(zh.password), "pw");
  // antd spaces two CJK characters apart in a button.
  await user.click(screen.getByRole("button", { name: new RegExp(zh.submit.split("").join("\\s?")) }));
  assert.ok(await screen.findByLabelText(zh.mfa.code, stripRequired));
  assert.ok(screen.getByRole("button", { name: zh.mfa.signIn.back }));
});
