import assert from "node:assert/strict";
import fs from "node:fs";
import { afterEach, test } from "node:test";
import { JSDOM } from "jsdom";
import React from "react";
import { createInstance } from "i18next";
import { I18nextProvider, initReactI18next } from "react-i18next";

const dom = new JSDOM("<!doctype html><html><body></body></html>", { url: "http://gpuworks.example/nodes" });
for (const name of ["window", "document", "navigator", "HTMLElement", "HTMLTextAreaElement", "SVGElement", "Element", "Node", "MutationObserver", "ShadowRoot"] as const) {
  Object.defineProperty(globalThis, name, { value: dom.window[name], configurable: true });
}
Object.defineProperty(globalThis, "getComputedStyle", { value: (element: Element) => dom.window.getComputedStyle(element), configurable: true });
Object.defineProperty(dom.window, "matchMedia", {
  configurable: true,
  value: () => ({ matches: false, addListener() {}, removeListener() {}, addEventListener() {}, removeEventListener() {}, dispatchEvent: () => false }),
});
class ResizeObserverStub { observe() {} unobserve() {} disconnect() {} }
Object.defineProperty(globalThis, "ResizeObserver", { value: ResizeObserverStub, configurable: true });

const locale = (lang: string, ns: string) => JSON.parse(fs.readFileSync(new URL(`../src/i18n/locales/${lang}/${ns}.json`, import.meta.url), "utf8"));
const i18n = createInstance();
await i18n.use(initReactI18next).init({
  lng: "en",
  fallbackLng: "en",
  resources: {
    en: { nodes: locale("en", "nodes"), common: locale("en", "common"), consoleBanners: locale("en", "consoleBanners") },
    zh: { nodes: locale("zh", "nodes"), common: locale("zh", "common"), consoleBanners: locale("zh", "consoleBanners") },
  },
  defaultNS: "nodes",
  interpolation: { escapeValue: false },
});

const { act, cleanup, fireEvent, render, screen, waitFor, within } = await import("@testing-library/react");
const userEvent = (await import("@testing-library/user-event")).default;
const { api } = await import("../src/api.ts");
const { default: RejectedAgentsNotice, rejectedAgents } = await import("../src/components/RejectedAgentsNotice.tsx");
const { formatClock, formatTime } = await import("../src/i18n/datetime.ts");
const { SessionUserContext } = await import("../src/components/sessionUser.ts");

const original = api.agentRejects;
afterEach(async () => {
  await act(async () => { cleanup(); });
  api.agentRejects = original;
  await i18n.changeLanguage("en");
  window.localStorage.clear();
});

const en = locale("en", "nodes").rejects as Record<string, string> & { fix: Record<string, string> };
const dismiss = { name: en.ignore };
const howTo = { name: en.howTo };
// The how-to opens from its link-style button, by keyboard as by pointer.
const openHowTo = async () => {
  const user = userEvent.setup();
  const trigger = await screen.findByRole("button", howTo);
  trigger.focus();
  assert.equal(document.activeElement, trigger, "a keyboard reaches the how-to");
  await user.keyboard("{Enter}");
  return within(await screen.findByRole("dialog"));
};
const minutesAgo = (minutes: number) => new Date(Date.now() - minutes * 60_000).toISOString();
// What GET /api/v1/agent/rejects answers: newest first, the remote with the
// port of that attempt, the credential cut to the eight characters the server
// also logs.
const reject = (remote: string, prefix: string, minutes: number, reason = "bad_token") =>
  ({ token_prefix: prefix, reason, remote, at: minutesAgo(minutes) });
const list = <T,>(items: T[]) => ({ items, total: items.length });

const mount = (onAddNode?: () => void) =>
  render(<I18nextProvider i18n={i18n}><RejectedAgentsNotice onAddNode={onAddNode} /></I18nextProvider>);

test("sources are grouped by host and credential prefix, counted, and ordered by their latest attempt", () => {
  const now = Date.parse("2026-11-17T08:40:00Z");
  const at = (time: string) => `2026-11-17T${time}Z`;
  const groups = rejectedAgents([
    { token_prefix: "7830dac2", reason: "bad_token", remote: "172.25.17.88:50112", at: at("08:36:18") },
    { token_prefix: "99125708", reason: "bad_token", remote: "172.30.8.32:41000", at: at("08:36:17") },
    { token_prefix: "ae7d8b75", reason: "bad_token", remote: "172.25.17.88:50090", at: at("08:33:40") },
    { token_prefix: "7830dac2", reason: "bad_token", remote: "172.25.17.88:49800", at: at("08:31:18") },
    { token_prefix: "7830dac2", reason: "bad_token", remote: "[fd00::88]:49000", at: at("08:30:00") },
    { token_prefix: "0ld0ld0l", reason: "bad_token", remote: "172.30.8.31:40000", at: at("07:50:00") },
    { token_prefix: "d32933a0", reason: "stale_session", remote: "172.25.17.105:40000", at: at("08:36:00") },
    { token_prefix: "d32933a0", reason: "proto_mismatch", remote: "172.25.17.105:40001", at: at("08:36:01") },
    { token_prefix: "bad0bad0", reason: "bad_token", remote: "172.25.17.106:1", at: "not a time" },
  ], now);
  assert.deepEqual(groups, [
    { host: "172.25.17.88", tokenPrefix: "7830dac2", count: 2, first: at("08:31:18"), last: at("08:36:18") },
    { host: "172.30.8.32", tokenPrefix: "99125708", count: 1, first: at("08:36:17"), last: at("08:36:17") },
    { host: "172.25.17.88", tokenPrefix: "ae7d8b75", count: 1, first: at("08:33:40"), last: at("08:33:40") },
    { host: "fd00::88", tokenPrefix: "7830dac2", count: 1, first: at("08:30:00"), last: at("08:30:00") },
  ]);
});

test("nothing is shown while the answer is loading or when no Agent is refused", async () => {
  let answer: (value: ReturnType<typeof list>) => void = () => {};
  api.agentRejects = (() => new Promise((resolve) => { answer = resolve as never; })) as never;
  const view = mount();
  assert.equal(view.container.textContent, "", "loading shows nothing");
  await act(async () => { answer(list([])); });
  assert.equal(view.container.textContent, "", "an empty list shows nothing");
});

test("a refusal that is not about the credential, or is no longer recent, is not reported", async () => {
  api.agentRejects = (async () => list([
    reject("192.0.2.9:4000", "aaaaaaaa", 2, "stale_session"),
    reject("192.0.2.10:4000", "bbbbbbbb", 45),
  ])) as never;
  const view = mount();
  await act(async () => { await Promise.resolve(); });
  assert.equal(view.container.textContent, "");
});

test("the notice states the hosts and the latest attempt in one line, and the fix behind How to fix", async () => {
  const events = [reject("192.0.2.230:41374", "891e71d7", 1), reject("192.0.2.230:41001", "891e71d7", 6), reject("192.0.2.231:5000", "", 3)];
  api.agentRejects = (async () => list(events)) as never;
  let opened = 0;
  const view = mount(() => { opened += 1; });
  assert.ok(await screen.findByText(en.summary.replace("{{count}}", "2")));
  // One compact line, as the upgrade notice's facts: the hosts and the
  // latest attempt. The per-source lines and the fixes are not on the page.
  assert.equal(view.container.querySelector('[data-part="facts"]')?.textContent, `192.0.2.230, 192.0.2.231 · last ${formatTime(events[0].at)}`);
  assert.equal(view.container.querySelector('[data-part="sources"]'), null);
  assert.equal(view.container.querySelector('[data-part="fixes"]'), null);
  assert.ok(!document.body.textContent?.includes("41374"), "the per-attempt port is not shown");
  // The tone of the upgrade notice, not a warning box.
  assert.equal(view.container.querySelector('[data-slot="alert"]')?.getAttribute("data-status"), "default");

  const how = await openHowTo();
  const rows = [...document.querySelectorAll('[data-part="sources"] li')].map((li) => li.textContent);
  assert.deepEqual(rows, [
    `192.0.2.230 · credential 891e71d7… · 2 attempts · first ${formatTime(events[1].at)} · last ${formatTime(events[0].at)}`,
    `192.0.2.231 · credential ${en.emptyToken}… · 1 attempts · first ${formatTime(events[2].at)} · last ${formatTime(events[2].at)}`,
  ]);
  // Both ways out, one line each, and the uninstall command as a block that
  // names the state directory, since two Agents on one host differ only by it.
  const fixes = document.querySelector('[data-part="fixes"]') as HTMLElement;
  assert.deepEqual([...fixes.querySelectorAll("p")].map((p) => p.textContent), [en.fix.readd, en.fix.uninstall]);
  assert.equal(how.getByLabelText(en.fix.uninstall).textContent, `gpuworks-agent uninstall --state ${en.stateDir}`);
  assert.ok(how.getByRole("button", { name: locale("en", "nodes").gpuIsolation.copy }));

  // The explanation and both actions are buttons a keyboard reaches.
  const help = screen.getByRole("button", { name: locale("en", "common").helpTip.label });
  help.focus();
  assert.equal(document.activeElement, help);
  const add = screen.getByRole("button", { name: locale("en", "nodes").action.add });
  add.focus();
  assert.equal(document.activeElement, add);
  fireEvent.click(add);
  assert.equal(opened, 1);
  assert.ok(screen.getByRole("button", dismiss));
});

test("a viewer who cannot add nodes sees the refusals without the action", async () => {
  api.agentRejects = (async () => list([reject("192.0.2.230:41374", "891e71d7", 1)])) as never;
  mount();
  assert.ok(await screen.findByText(en.summary.replace("{{count}}", "1")));
  assert.equal(screen.queryByRole("button", { name: locale("en", "nodes").action.add }), null);
  assert.ok(screen.getByRole("button", dismiss), "a viewer can still dismiss it");
});

test("more hosts than the line names are counted, and more sources than the how-to lists", async () => {
  api.agentRejects = (async () => list(Array.from({ length: 7 }, (_, index) => reject(`192.0.2.${index + 1}:4000`, `tok${index}tok${index}`, index + 1)))) as never;
  mount();
  assert.ok(await screen.findByText(en.summary.replace("{{count}}", "7")));
  assert.equal(document.querySelector('[data-part="facts"]')?.textContent?.split(" · ")[0],
    en.hostsMore.replace("{{hosts}}", "192.0.2.1, 192.0.2.2, 192.0.2.3").replace("{{count}}", "7"));
  const how = await openHowTo();
  assert.equal(document.querySelectorAll('[data-part="sources"] li').length, 6);
  assert.ok(how.getByText(en.more.replace("{{count}}", "2")));
});

test("a list that cannot be read shows nothing and adds no second Retry to the page", async () => {
  let calls = 0;
  api.agentRejects = (async () => {
    calls += 1;
    throw new Error("boom");
  }) as never;
  const { container } = mount();
  await waitFor(() => assert.equal(calls, 1));
  await waitFor(() => assert.equal(container.textContent, ""));
  assert.equal(screen.queryByRole("button"), null);
});

test("the Chinese copy names the same facts", async () => {
  await i18n.changeLanguage("zh");
  const zh = locale("zh", "nodes").rejects as Record<string, string>;
  const event = reject("192.0.2.230:41374", "891e71d7", 1);
  api.agentRejects = (async () => list([event])) as never;
  mount();
  assert.ok(await screen.findByText(zh.summary.replace("{{count}}", "1")));
  assert.equal(document.querySelector('[data-part="facts"]')?.textContent, `192.0.2.230 · 最近 ${formatTime(event.at)}`);
  assert.ok(screen.getByRole("button", { name: "忽略本次提示" }));
  const user = userEvent.setup();
  screen.getByRole("button", { name: "查看处理方法" }).focus();
  await user.keyboard("{Enter}");
  const how = within(await screen.findByRole("dialog"));
  assert.ok(how.getByText(`192.0.2.230 · 凭据 891e71d7… · 1 次 · 首次 ${formatTime(event.at)} · 最近 ${formatTime(event.at)}`));
});

test("several sources on one host are one host in the line, in Chinese joined by 、", async () => {
  await i18n.changeLanguage("zh");
  const zh = locale("zh", "nodes").rejects as Record<string, string>;
  const events = [reject("192.0.2.230:1", "aaaaaaaa", 1), reject("192.0.2.230:2", "bbbbbbbb", 2), reject("192.0.2.231:3", "cccccccc", 3),
    reject("192.0.2.232:4", "dddddddd", 4), reject("192.0.2.233:5", "eeeeeeee", 5)];
  api.agentRejects = (async () => list(events)) as never;
  mount();
  assert.ok(await screen.findByText(zh.summary.replace("{{count}}", "5")));
  assert.equal(document.querySelector('[data-part="facts"]')?.textContent,
    `192.0.2.230、192.0.2.231、192.0.2.232 等 4 台 · 最近 ${formatTime(events[0].at)}`);
});

test("an address with no port, IPv6 included, is the host as it stands", () => {
  // Behind a proxy the server reports the forwarded address, which carries no
  // port; a bare IPv6 address must not lose its last group to the port rule.
  const now = Date.parse("2026-11-17T08:40:00Z");
  const groups = rejectedAgents([
    { token_prefix: "aaaaaaaa", reason: "bad_token", remote: "fd00::88", at: "2026-11-17T08:36:00Z" },
    { token_prefix: "aaaaaaaa", reason: "bad_token", remote: "[fd00::88]:49000", at: "2026-11-17T08:31:00Z" },
    { token_prefix: "bbbbbbbb", reason: "bad_token", remote: "10.0.0.7", at: "2026-11-17T08:35:00Z" },
  ], now);
  assert.deepEqual(groups.map((group) => [group.host, group.tokenPrefix, group.count]), [["fd00::88", "aaaaaaaa", 2], ["10.0.0.7", "bbbbbbbb", 1]]);
});

test("the title states the problem, the help holds only the causes, and the fix is its own text", () => {
  for (const lang of ["en", "zh"]) {
    const rejects = locale(lang, "nodes").rejects as Record<string, string> & { fix: Record<string, string> };
    // The title states the observation; it does not tell the operator to
    // uninstall an Agent that may be the node's own.
    assert.ok(!/uninstall|卸载/i.test(rejects.summary), rejects.summary);
    // What to do is read on the notice. A fix inside the help is one the
    // operator finds only by hovering, and a command there cannot be copied.
    assert.ok(!/uninstall|卸载|gpuworks-agent/i.test(rejects.causeHelp), rejects.causeHelp);
    assert.ok(/uninstall|卸载/i.test(rejects.fix.uninstall), rejects.fix.uninstall);
    // The command is built by the component, not written into a sentence.
    for (const text of [rejects.summary, rejects.fix.readd, rejects.fix.uninstall]) assert.ok(!text.includes("--state"), text);
  }
});

const mountAs = (userID: number) =>
  render(<I18nextProvider i18n={i18n}>
    <SessionUserContext.Provider value={{ id: userID, username: "preview", role: "admin" }}><RejectedAgentsNotice /></SessionUserContext.Provider>
  </I18nextProvider>);

test("dismissing hides the listed sources for this user until another host or credential is refused", async () => {
  let events = [reject("192.0.2.230:41374", "891e71d7", 1), reject("192.0.2.231:5000", "aaaaaaaa", 2)];
  api.agentRejects = (async () => list(events)) as never;
  const close = dismiss;
  const first = mountAs(101);
  assert.ok(await screen.findByText(en.summary.replace("{{count}}", "2")));
  const button = screen.getByRole("button", close);
  button.focus();
  assert.equal(document.activeElement, button, "a keyboard reaches Close");
  fireEvent.click(button);
  assert.equal(first.container.textContent, "");
  first.unmount();

  // The same sources keep retrying: the same user does not see them again.
  events = [reject("192.0.2.230:41374", "891e71d7", 0), ...events];
  const same = mountAs(101);
  await act(async () => { await Promise.resolve(); });
  assert.equal(same.container.textContent, "");
  same.unmount();

  // Another user has not closed it.
  const other = mountAs(102);
  assert.ok(await screen.findByText(en.summary.replace("{{count}}", "2")));
  other.unmount();

  // A new source brings the notice back with only that source.
  events = [reject("192.0.2.240:6000", "bbbbbbbb", 0), ...events];
  mountAs(101);
  assert.ok(await screen.findByText(en.summary.replace("{{count}}", "1")));
  assert.equal(document.querySelector('[data-part="facts"]')?.textContent?.split(" · ")[0], "192.0.2.240");
});

test("without a session user, dismissing lasts for this visit and stored garbage is ignored", async () => {
  window.localStorage.setItem("gpuworks.rejects-notice.101", "{not json");
  api.agentRejects = (async () => list([reject("192.0.2.230:41374", "891e71d7", 1)])) as never;
  const view = mount();
  fireEvent.click(await screen.findByRole("button", dismiss));
  assert.equal(view.container.textContent, "");
  view.unmount();
  mountAs(101);
  assert.ok(await screen.findByText(en.summary.replace("{{count}}", "1")));
});

// Right after login the page renders before /auth/me answers, so the session
// user is unknown at first and known a moment later, in the same mounted
// notice (GWKS-726).
const mountUntilKnown = () => {
  const tree = (userID?: number) => <I18nextProvider i18n={i18n}>
    <SessionUserContext.Provider value={userID === undefined ? undefined : { id: userID, username: "preview", role: "admin" }}><RejectedAgentsNotice /></SessionUserContext.Provider>
  </I18nextProvider>;
  const view = render(tree());
  return { view, knowAs: (userID: number) => view.rerender(tree(userID)) };
};

// What the notice lists once the answer is in: the summary count and the
// hosts of its one line. Waiting for a listed source, rather than for an
// empty notice, proves the answer was read, not merely still loading.
const listed = async (count: number, hosts: string) => {
  assert.ok(await screen.findByText(en.summary.replace("{{count}}", String(count))));
  assert.equal(document.querySelector('[data-part="facts"]')?.textContent?.split(" · ")[0], hosts);
};

test("sources a user closed stay hidden when the notice renders before the user is known", async () => {
  // User 101 closed 192.0.2.230 on an earlier visit; 192.0.2.231 is new.
  window.localStorage.setItem("gpuworks.rejects-notice.101", JSON.stringify(["192.0.2.230\n891e71d7"]));
  api.agentRejects = (async () => list([reject("192.0.2.230:41374", "891e71d7", 1), reject("192.0.2.231:5000", "aaaaaaaa", 2)])) as never;
  const { knowAs } = mountUntilKnown();
  // Before the user is known nothing is known to be closed.
  await listed(2, "192.0.2.230, 192.0.2.231");
  knowAs(101);
  await listed(1, "192.0.2.231");
});

test("a close made before the user is known stays closed once the user is known, and is remembered", async () => {
  let events = [reject("192.0.2.230:41374", "891e71d7", 1)];
  api.agentRejects = (async () => list(events)) as never;
  const { view, knowAs } = mountUntilKnown();
  fireEvent.click(await screen.findByRole("button", dismiss));
  assert.equal(view.container.textContent, "");
  // Another host is refused by the time the user is known: it is listed,
  // the one closed before is not.
  events = [reject("192.0.2.231:5000", "aaaaaaaa", 0), ...events];
  knowAs(101);
  await listed(1, "192.0.2.231");
  view.unmount();
  // The next visit of the same user remembers the close.
  mountAs(101);
  await listed(1, "192.0.2.231");
});

test("a close made before the user is known is not handed to the next user of the tab", async () => {
  api.agentRejects = (async () => list([reject("192.0.2.230:41374", "891e71d7", 1)])) as never;
  const tree = (userID?: number) => <I18nextProvider i18n={i18n}>
    <SessionUserContext.Provider value={userID === undefined ? undefined : { id: userID, username: "preview", role: "admin" }}><RejectedAgentsNotice /></SessionUserContext.Provider>
  </I18nextProvider>;
  const view = render(tree());
  fireEvent.click(await screen.findByRole("button", dismiss));
  view.rerender(tree(101));
  await act(async () => { await Promise.resolve(); });
  // Signed out, then another user signs in in the same tab.
  view.rerender(tree());
  view.rerender(tree(102));
  assert.ok(await screen.findByText(en.summary.replace("{{count}}", "1")), "user 102 never closed it");
  assert.equal(window.localStorage.getItem("gpuworks.rejects-notice.102"), null);
});

test("leader-change origin is shown on cluster leaders in en and zh, and omitted on single servers", async () => {
  const since = new Date(Date.now() - 5 * 60_000).toISOString();
  const event = reject("192.0.2.230:41374", "891e71d7", 1);

  api.agentRejects = (async () => list([event])) as never;
  const single = mount();
  assert.ok(await screen.findByText(en.summary.replace("{{count}}", "1")));
  assert.equal(single.container.querySelector('[data-part="memory-since"]'), null);
  single.unmount();

  api.agentRejects = (async () => ({ ...list([event]), since, since_reason: "leader_change" })) as never;
  const clusterEn = mount();
  assert.ok(await screen.findByText(en.summary.replace("{{count}}", "1")));
  assert.equal(
    clusterEn.container.querySelector('[data-part="memory-since"]')?.textContent,
    `Since ${formatClock(since)} (leader change)`,
  );
  clusterEn.unmount();

  await i18n.changeLanguage("zh");
  const clusterZh = mount();
  assert.ok(await screen.findByText((locale("zh", "nodes").rejects as Record<string, string>).summary.replace("{{count}}", "1")));
  assert.equal(
    clusterZh.container.querySelector('[data-part="memory-since"]')?.textContent,
    `自 ${formatClock(since)}（换主）起`,
  );
});
