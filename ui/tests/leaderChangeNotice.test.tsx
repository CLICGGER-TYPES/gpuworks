import assert from "node:assert/strict";
import { afterEach, test } from "node:test";
import React from "react";
import { I18nextProvider } from "react-i18next";
import { createI18n } from "./helpers/dom.ts";

const en = await createI18n(["leaderChange", "consoleBanners"], "en");
const zh = await createI18n(["leaderChange", "consoleBanners"], "zh");
const { act, cleanup, render, screen } = await import("@testing-library/react");
const userEvent = (await import("@testing-library/user-event")).default;
const { useEvents } = await import("../src/api.ts");
const { SessionUserContext } = await import("../src/components/sessionUser.ts");
const { resetBannerAckForTest } = await import("../src/extensions/bannerAck.ts");
const { formatClock } = await import("../src/i18n/datetime.ts");
const { consoleManifestApi } = await import("../src/consoleManifest.ts");
const { loadConsoleManifest, resetConsoleManifestForTest } = await import("../src/extensions/featureAccess.ts");
const LeaderChangeNotice = (await import("../src/app/LeaderChangeNotice.tsx")).default;

class WorkerFixture {
  static all: WorkerFixture[] = [];
  onerror: (() => void) | null = null;
  sent: Array<Record<string, unknown>> = [];
  port = {
    onmessage: null as ((event: { data: unknown }) => void) | null,
    postMessage: (message: Record<string, unknown>) => { this.sent.push(message); },
    close: () => {},
  };
  constructor() { WorkerFixture.all.push(this); }
  say(data: unknown) { this.port.onmessage?.({ data }); }
}
Object.defineProperty(globalThis, "SharedWorker", { configurable: true, value: WorkerFixture });
const original = consoleManifestApi.manifest;
// What the server's manifest says of raising a leader change (api/leader_change_test.go).
function serverRaises(raised: boolean) {
  consoleManifestApi.manifest = async () => ({ edition: "community", features: [], nav: [], banners: [], actions: [], ...(raised && { leader_change_notice: true }) });
}
const settle = () => act(async () => { await new Promise((resolve) => setTimeout(resolve, 0)); });
afterEach(() => { cleanup(); WorkerFixture.all = []; window.localStorage.clear(); resetBannerAckForTest(); consoleManifestApi.manifest = original; resetConsoleManifestForTest(); });

const from = "192.0.2.1", to = "192.0.2.2";
// What the server sends for each reason (api/leader_change_test.go, messages/leader_change_test.go).
const stall = (kind: string) => ({ code: "CLUSTER_LEADERSHIP_HANDED_OVER_AFTER_STALL", params: { from, to, stall: kind, stall_ms: 2400, election_timeout_ms: 1500 } });
const notices = [
  { name: "disk stall", change: stall("log_write"),
    en: ["the disk on member 192.0.2.1 stalled for 2.4 s (limit 1.5 s), so leadership moved to 192.0.2.2.", "Check the disk of 192.0.2.1: other programs writing heavily, or storage that is too slow."],
    zh: ["成员 192.0.2.1 的磁盘停顿了 2.4 秒（上限 1.5 秒），领导权已转到 192.0.2.2。", "请检查 192.0.2.1 的磁盘：是否有其他程序大量写入，或存储太慢。"] },
  { name: "database stall", change: stall("loop_late"),
    en: ["the database on member 192.0.2.1 did not respond for 2.4 s (limit 1.5 s), so leadership moved to 192.0.2.2.", "Check the CPU and memory load of 192.0.2.1."],
    zh: ["成员 192.0.2.1 的数据库有 2.4 秒没有响应（上限 1.5 秒），领导权已转到 192.0.2.2。", "请检查 192.0.2.1 的 CPU 和内存负载。"] },
  { name: "process stall", change: stall("process"),
    en: ["the server on member 192.0.2.1 got no CPU for 2.4 s (limit 1.5 s), so leadership moved to 192.0.2.2.", "Check the CPU and memory load of 192.0.2.1."],
    zh: ["成员 192.0.2.1 的服务进程有 2.4 秒没分到 CPU（上限 1.5 秒），领导权已转到 192.0.2.2。", "请检查 192.0.2.1 的 CPU 和内存负载。"] },
  { name: "a stall just past the limit", change: { ...stall("log_write"), params: { ...stall("log_write").params, stall_ms: 1520 } },
    en: ["the disk on member 192.0.2.1 stalled for 1.52 s (limit 1.50 s), so leadership moved to 192.0.2.2.", "Check the disk of 192.0.2.1"],
    zh: ["成员 192.0.2.1 的磁盘停顿了 1.52 秒（上限 1.50 秒），领导权已转到 192.0.2.2。", "请检查 192.0.2.1 的磁盘"] },
  { name: "silence a few milliseconds past the limit", change: { code: "CLUSTER_LEADER_SILENT", params: { from, to, silent_ms: 1503, election_timeout_ms: 1500 } },
    en: ["member 192.0.2.2 heard nothing from the leader 192.0.2.1 for 1.503 s (limit 1.500 s) and took over.", "Check that 192.0.2.1 is running"],
    zh: ["成员 192.0.2.2 有 1.503 秒没收到 leader 192.0.2.1 的消息（上限 1.500 秒），已接任。", "请检查 192.0.2.1 是否在运行"] },
  { name: "storage", change: { code: "CLUSTER_LEADERSHIP_HANDED_OVER_FOR_STORAGE", params: { from, to, available_bytes: 50 * 1024 ** 2, required_bytes: 144 * 1024 ** 2 } },
    en: ["the data disk of member 192.0.2.1 is nearly full (50.0 MiB free, 144.0 MiB needed), so leadership moved to 192.0.2.2.", "Free disk space on 192.0.2.1."],
    zh: ["成员 192.0.2.1 的数据盘快满了（剩余 50.0 MiB，需要 144.0 MiB），领导权已转到 192.0.2.2。", "请清理 192.0.2.1 的磁盘空间。"] },
  { name: "silent leader", change: { code: "CLUSTER_LEADER_SILENT", params: { from, to, silent_ms: 1630, election_timeout_ms: 1500 } },
    en: ["member 192.0.2.2 heard nothing from the leader 192.0.2.1 for 1.6 s (limit 1.5 s) and took over.", "Check that 192.0.2.1 is running and that the network between the members works."],
    zh: ["成员 192.0.2.2 有 1.6 秒没收到 leader 192.0.2.1 的消息（上限 1.5 秒），已接任。", "请检查 192.0.2.1 是否在运行，以及成员之间的网络。"] },
  { name: "regained", change: { code: "CLUSTER_LEADERSHIP_REGAINED", params: { from: to, to } },
    en: ["member 192.0.2.2 lost the leadership for a moment and took it back; the reason is in its log.", "See the log of 192.0.2.2 around this time."],
    zh: ["成员 192.0.2.2 短暂失去领导权后又重新当选，原因见它的日志。", "请查看 192.0.2.2 在这个时间前后的日志。"] },
  { name: "unknown", change: { code: "CLUSTER_LEADER_CHANGE_UNKNOWN", params: { from, to } },
    en: ["leadership moved from 192.0.2.1 to 192.0.2.2; the reason is not known.", "See the log of the previous leader 192.0.2.1 around this time."],
    zh: ["领导权从 192.0.2.1 转到 192.0.2.2，原因未知。", "请查看上一任 leader 192.0.2.1 在这个时间前后的日志。"] },
  { name: "unknown, previous leader unknown too", change: { code: "CLUSTER_LEADER_CHANGE_UNKNOWN", params: { to } },
    en: ["leadership moved to 192.0.2.2; the reason is not known.", "See the previous leader's log around this time."],
    zh: ["领导权已转到 192.0.2.2，原因未知。", "请查看上一任 leader 在这个时间前后的日志。"] },
  { name: "a code this console does not know", change: { code: "CLUSTER_LEADER_CHANGED_LATER", params: { from, to } },
    en: ["The server's own words.", ""], zh: ["The server's own words.", ""] },
];
const origin = (change: object, notice = true, at = "2026-12-18T10:14:58Z") =>
  ({ origin: { since: "2026-12-18T10:15:00Z", since_reason: "leader_change", leader_change: { message: "The server's own words.", ...change, at, notice } } });

// The page listens to nothing itself, as API keys or logs do.
function Page({ i18n, user }: { i18n: typeof en.i18n; user: number | null }) {
  return <I18nextProvider i18n={i18n}>
    <SessionUserContext.Provider value={user === null ? undefined : { id: user, username: "ops", role: "admin" }}>
      <LeaderChangeNotice /><button type="button">Page control</button>
    </SessionUserContext.Provider>
  </I18nextProvider>;
}
async function open(i18n = en.i18n, user: number | null = 7) {
  serverRaises(true);
  const view = render(<Page i18n={i18n} user={user} />);
  await settle();
  return { worker: WorkerFixture.all.at(-1)!, show: (next: number | null) => view.rerender(<Page i18n={i18n} user={next} />) };
}

for (const { name, i18n, locale } of [{ name: "en" as const, ...en }, { name: "zh" as const, ...zh }]) {
  const acknowledge = locale.consoleBanners.acknowledge as string;
  for (const item of notices) {
    test(`(${name}) ${item.name}: the notice says when, from whom to whom, why, what it means and what to check`, async () => {
      const { worker } = await open(i18n);
      act(() => worker.say(origin(item.change)));
      const text = screen.getByRole("status").textContent!;
      const [reason, check] = item[name];
      const time = formatClock("2026-12-18T10:14:58Z");
      assert.ok(text.includes(name === "en" ? `Control-plane leader changed at ${time}: ${reason}` : `控制面 leader 于 ${time} 更换：${reason}`), text);
      assert.ok(text.includes(locale.leaderChange.meaning), text);
      assert.ok(text.includes(check), text);
      assert.doesNotMatch(text, /\{\{|NaN|undefined|leaderChange/);
    });
  }

  test(`(${name}) acknowledging by keyboard hides that change for that user, and the next change shows again`, async () => {
    const { worker, show } = await open(i18n);
    act(() => worker.say(origin(stall("log_write"))));
    screen.getByRole("button", { name: acknowledge }).focus();
    await userEvent.keyboard("{Enter}");
    assert.equal(screen.queryByRole("status"), null);
    assert.equal(document.activeElement, screen.getByRole("button", { name: "Page control" }), "focus stays on the page");

    act(() => worker.say({ origin: null }));
    act(() => worker.say(origin(stall("log_write"))));
    assert.equal(screen.queryByRole("status"), null, "the same change after a reconnect");
    show(8);
    assert.ok(screen.getByRole("status"), "another user has not acknowledged it");
    show(7);
    act(() => worker.say(origin(stall("log_write"), true, "2026-12-18T11:02:00Z")));
    assert.ok(screen.getByRole("status"), "a new change");
  });

  test(`(${name}) the notice stays, and the stream with it, while the user moves between pages`, async () => {
    serverRaises(true);
    const Nodes = () => { useEvents("node", () => {}); return <p>Nodes</p>; };
    const Deployments = () => { useEvents("deployment", () => {}); return <p>Deployments</p>; };
    const shell = (page: React.ReactNode) => <I18nextProvider i18n={i18n}>
      <SessionUserContext.Provider value={{ id: 7, username: "ops", role: "admin" }}><LeaderChangeNotice />{page}</SessionUserContext.Provider>
    </I18nextProvider>;
    const view = render(shell(<Nodes />));
    await settle();
    act(() => WorkerFixture.all[0].say(origin(stall("log_write"))));
    const notice = screen.getByRole("status");
    const moveTo = (page: React.ReactNode) => {
      view.rerender(shell(page));
      assert.equal(screen.getByRole("status"), notice, "the same notice, not one that came back");
    };
    moveTo(<Deployments />);
    moveTo(<p>API keys</p>);
    moveTo(<Nodes />);
    assert.equal(WorkerFixture.all.length, 1, "one stream throughout");
  });

  test(`(${name}) nothing shows for a planned change, a first term, or before the user is known`, async () => {
    const { worker, show } = await open(i18n);
    const quiet = [
      origin({ code: "CLUSTER_LEADERSHIP_HANDED_OVER", params: { from, to } }, false),
      origin({ code: "CLUSTER_LEADERSHIP_HANDED_OVER_ON_REQUEST", params: { from, to } }, false),
      { origin: { since: "2026-12-18T10:15:00Z", since_reason: "leader_change" } },
      { origin: null },
    ];
    for (const message of quiet) {
      act(() => worker.say(message));
      assert.equal(screen.queryByRole("status"), null, JSON.stringify(message));
    }
    show(null);
    act(() => worker.say(origin(stall("log_write"))));
    assert.equal(screen.queryByRole("status"), null);
    show(7);
    assert.ok(screen.getByRole("status"));
  });

  test(`(${name}) a single server opens no stream for the notice; a member with a change to raise opens one`, async () => {
    serverRaises(false);
    render(<Page i18n={i18n} user={7} />);
    await settle();
    assert.equal(WorkerFixture.all.length, 0, "no stream");
    assert.equal(screen.queryByRole("status"), null);
    serverRaises(true);
    await act(async () => { await loadConsoleManifest(); });
    assert.deepEqual(WorkerFixture.all.map((worker) => worker.sent.at(-1)), [{ topics: ["node"] }]);
    act(() => WorkerFixture.all[0].say(origin(stall("log_write"))));
    assert.ok(screen.getByRole("status"));
  });

  test(`(${name}) a console left open drops the notice, and its stream, once the server no longer raises the change after 24 hours`, async () => {
    const { worker } = await open(i18n);
    act(() => worker.say(origin(stall("log_write"))));
    assert.ok(screen.getByRole("status"));
    serverRaises(false);
    await act(async () => { await loadConsoleManifest(); });
    assert.equal(screen.queryByRole("status"), null);
    assert.deepEqual(worker.sent.at(-1), { close: true });
    assert.equal(WorkerFixture.all.length, 1, "no new stream");
  });
}
