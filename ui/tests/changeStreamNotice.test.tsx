import assert from "node:assert/strict";
import { afterEach, test } from "node:test";
import React from "react";
import { I18nextProvider } from "react-i18next";
import { createI18n } from "./helpers/dom.ts";

const en = await createI18n(["consoleBanners"], "en");
const zh = await createI18n(["consoleBanners"], "zh");
const { act, cleanup, render, screen } = await import("@testing-library/react");
const userEvent = (await import("@testing-library/user-event")).default;
const { useEvents } = await import("../src/api.ts");
const ChangeStreamNotice = (await import("../src/app/ChangeStreamNotice.tsx")).default;

// The shared worker as a page sees it: a port that receives the worker's
// messages ({topic,data}, {stream:"down"|"open"}, {error}) and records what
// the page sends ({topics}, {retry}, {close}).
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
afterEach(() => { cleanup(); WorkerFixture.all = []; });

function Page({ i18n }: { i18n: typeof en.i18n }) {
  useEvents("node", () => {});
  return <I18nextProvider i18n={i18n}><ChangeStreamNotice /><p>Page content</p></I18nextProvider>;
}
const wait = (ms: number) => act(() => new Promise((resolve) => setTimeout(resolve, ms)));

for (const { name, i18n, locale } of [{ name: "en", ...en }, { name: "zh", ...zh }]) {
  const copy = locale.consoleBanners as Record<string, string>;
  test(`(${name}) the change stream notice appears once the stream has been down for a second, offers reconnect by keyboard, and goes when it opens`, async () => {
    render(<Page i18n={i18n} />);
    const worker = WorkerFixture.all.at(-1)!;
    assert.deepEqual(worker.sent.at(-1), { topics: ["node"] });
    assert.equal(screen.queryByRole("status"), null, "nothing while the stream is open");
    act(() => worker.say({ stream: "down" }));
    await wait(500);
    assert.equal(screen.queryByText(copy.liveUpdatesDown), null, "a short reconnect is not worth a notice");
    await wait(600);
    const notice = screen.getByRole("status");
    assert.equal(notice.textContent?.includes(copy.liveUpdatesDown), true);
    assert.ok(screen.getByText("Page content"), "the page stays usable under the notice");
    const reconnect = screen.getByRole("button", { name: copy.reconnectNow });
    reconnect.focus();
    await userEvent.keyboard("{Enter}");
    assert.deepEqual(worker.sent.at(-1), { retry: true });
    act(() => worker.say({ stream: "open" }));
    assert.equal(screen.queryByRole("status"), null);
  });
}

test("a stream that is down and opens again within a second never shows the notice", async () => {
  render(<Page i18n={en.i18n} />);
  const worker = WorkerFixture.all.at(-1)!;
  act(() => worker.say({ stream: "down" }));
  await wait(300);
  act(() => worker.say({ stream: "open" }));
  await wait(1200);
  assert.equal(screen.queryByRole("status"), null);
});

for (const { name, i18n, locale } of [{ name: "en", ...en }, { name: "zh", ...zh }]) {
  const copy = locale.consoleBanners as Record<string, string>;
  test(`(${name}) the disconnected warning says nothing of a leader change, and still works after one`, async () => {
    render(<Page i18n={i18n} />);
    const worker = WorkerFixture.all.at(-1)!;
    for (const since of ["2026-12-18T10:15:00Z", "2026-12-19T08:30:00Z"]) {
      act(() => worker.say({ origin: { since, since_reason: "leader_change" } }));
      await wait(1100);
      assert.equal(screen.queryByRole("status"), null, "the stream is open");
      assert.equal(screen.queryByRole("button"), null, "nothing to reconnect");
    }

    act(() => worker.say({ stream: "down" }));
    await wait(1100);
    assert.ok(screen.getByRole("status").textContent?.includes(copy.liveUpdatesDown));
    assert.ok(screen.getByRole("button", { name: copy.reconnectNow }));

    act(() => worker.say({ stream: "open" }));
    act(() => worker.say({ origin: { since: "2026-12-20T09:00:00Z", since_reason: "leader_change" } }));
    assert.equal(screen.queryByRole("status"), null, "the warning goes with the reconnect and leaves no other notice");
  });
}
