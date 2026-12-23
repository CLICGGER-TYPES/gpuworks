import assert from "node:assert/strict";
import { after, afterEach, test } from "node:test";
import React from "react";
import { I18nextProvider } from "react-i18next";
import { createI18n, dom } from "./helpers/dom.ts";
import { trackMessageChannels } from "./helpers/trackedMessageChannels.ts";

const closeChannels = trackMessageChannels();
// The updates card announces its answer to the header with a window event.
Object.defineProperty(globalThis, "CustomEvent", { value: dom.window.CustomEvent, configurable: true });

const en = await createI18n(["settings", "nodes", "leaderChange"], "en");
const zh = await createI18n(["settings", "nodes", "leaderChange"], "zh");
const { act, cleanup, render, screen, waitFor, within } = await import("@testing-library/react");
const { api } = await import("../src/api.ts");
const { formatTime } = await import("../src/i18n/datetime.ts");
const UpdatesCard = (await import("../src/pages/settings/UpdatesCard.tsx")).default;
type UpdateStatus = import("../src/api.ts").UpdateStatus;

// The shared worker as the page sees it: what it says to the page, and the topics the page asked for.
class WorkerFixture {
  static all: WorkerFixture[] = [];
  onerror: (() => void) | null = null;
  sent: Array<Record<string, unknown>> = [];
  port = {
    onmessage: null as ((event: { data: unknown }) => void) | null,
    postMessage: (message: Record<string, unknown>) => this.sent.push(message),
    close: () => {},
  };
  constructor() { WorkerFixture.all.push(this); }
  say(data: unknown) { this.port.onmessage?.({ data }); }
}
Object.defineProperty(globalThis, "SharedWorker", { configurable: true, value: WorkerFixture });

const original = { updates: api.updates, agentFleetSummary: api.agentFleetSummary, usageReport: api.usageReport };
function stub(clusterMember: boolean) {
  const status: UpdateStatus = {
    channel: "release", channel_editable: true, has_channel: true, auto_check: true, checked_at: "2026-12-20T02:00:00Z", available: true,
    source: "https://dl.example.com", sources: [],
    server: {
      current: "v26.13.0", latest: "v26.13.0", update_available: false, installable: true, self_upgrade: !clusterMember,
      ...(clusterMember && { self_upgrade_blocker: "cluster_member" }),
    },
    image_catalog: { current: "2026-12-09.f085e40b", latest: "2026-12-09.f085e40b", update_available: false, compatible: true },
    template_catalog: { current: "2026-12-14.24bd7470", latest: "2026-12-14.24bd7470", update_available: false, compatible: true },
  };
  api.updates = async () => status;
  api.agentFleetSummary = async () => ({ target: "v26.13.0", align: 0, check: 0 });
  api.usageReport = async () => { throw new Error("not offered"); };
}
afterEach(() => { cleanup(); WorkerFixture.all = []; Object.assign(api, original); });
after(() => closeChannels());

for (const { name, i18n, locale } of [{ name: "en", ...en }, { name: "zh", ...zh }]) {
  const u = locale.settings.updates;
  const show = async () => {
    render(<I18nextProvider i18n={i18n}><UpdatesCard /></I18nextProvider>);
    return within(await screen.findByRole("region", { name: u.currentBuild }));
  };
  // The row opens the stream in an effect, which can run after the region is found.
  const opened = () => waitFor(() => {
    const worker = WorkerFixture.all.at(-1);
    assert.ok(worker?.sent.length, "the row asked the change stream for its topics");
    return worker;
  });

  test(`(${name}) a cluster member's settings show when the current leader took over and follow the next leader change`, async () => {
    stub(true);
    const build = await show();
    const worker = await opened();
    assert.deepEqual(worker.sent.at(-1), { topics: ["node"] }, "the row opens the change stream itself");
    assert.equal(build.queryByText(u.buildFields.leaderSince), null, "nothing before the server sends an origin");

    const valueOf = () => build.getByText(u.buildFields.leaderSince).closest("dt")?.nextElementSibling?.textContent;
    const first = "2026-12-18T10:15:00Z";
    act(() => worker.say({ origin: { since: first, since_reason: "leader_change" } }));
    assert.equal(valueOf(), formatTime(first));
    assert.equal(build.getByText(u.buildFields.leaderSince).closest("[role=status], [role=alert]"), null, "a fact, not a notice");

    const next = "2026-12-19T08:30:00Z";
    act(() => worker.say({ origin: { since: next, since_reason: "leader_change" } }));
    assert.equal(valueOf(), formatTime(next));

    act(() => worker.say({ origin: null }));
    assert.equal(build.queryByText(u.buildFields.leaderSince), null, "gone once the server sends no origin");
  });

  test(`(${name}) the row also says why the leader changed, planned or not, and says nothing for a first term`, async () => {
    stub(true);
    const build = await show();
    const worker = await opened();
    const since = "2026-12-18T14:00:00Z", at = "2026-12-18T10:00:00Z", from = "192.0.2.1", to = "192.0.2.2";
    const value = () => build.getByText(u.buildFields.leaderSince).closest("dt")?.nextElementSibling?.textContent;
    const say = (code: string, notice: boolean, params: object) => act(() => worker.say({ origin: { since, since_reason: "leader_change",
      leader_change: { at, notice, code, params: { from, to, ...params }, message: "English fallback" } } }));
    const stalled = { stall: "log_write", stall_ms: 2400, election_timeout_ms: 1500 };
    for (const [code, notice, params, want] of [
      ["CLUSTER_LEADERSHIP_HANDED_OVER", false, {}, { en: `member ${from} stopped normally, so leadership moved to ${to}.`, zh: `成员 ${from} 正常停止，领导权已转到 ${to}。` }],
      ["CLUSTER_LEADERSHIP_HANDED_OVER_ON_REQUEST", false, {}, { en: `leadership was handed from ${from} to ${to} for an upgrade or a membership change.`, zh: `因升级或成员变更，领导权从 ${from} 交给 ${to}。` }],
      ["CLUSTER_LEADERSHIP_HANDED_OVER_AFTER_STALL", true, stalled, { en: `the disk on member ${from} stalled for 2.4 s (limit 1.5 s), so leadership moved to ${to}.`, zh: `成员 ${from} 的磁盘停顿了 2.4 秒（上限 1.5 秒），领导权已转到 ${to}。` }],
      ["CLUSTER_LEADER_CHANGE_UNKNOWN", true, {}, { en: `leadership moved from ${from} to ${to}; the reason is not known.`, zh: `领导权从 ${from} 转到 ${to}，原因未知。` }],
    ] as const) {
      say(code, notice, params);
      assert.equal(value(), formatTime(at) + want[name as "en" | "zh"], "the time is the change's, not the later term's");
    }
    act(() => worker.say({ origin: { since, since_reason: "leader_change" } }));
    assert.equal(value(), formatTime(since), "a first term has a time and no reason");
  });

  test(`(${name}) a single server's settings show no leader time and open no change stream for it`, async () => {
    stub(false);
    const build = await show();
    assert.equal(build.queryByText(u.buildFields.leaderSince), null);
    assert.equal(WorkerFixture.all.length, 0);
  });
}
