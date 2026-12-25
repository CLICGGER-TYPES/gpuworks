import assert from "node:assert/strict";
import { afterEach, test } from "node:test";
import React from "react";
import { I18nextProvider } from "react-i18next";
import { createI18n, dom } from "./helpers/dom.ts";

// The change stream's keepalive watchdog (keepalive.ts): the server pings
// every 2 s, and a stream that has pinged and then delivers no frame for 4 s
// (a connection that hangs without a reset, as after the control-plane
// address moves) is closed and opened again at once, with the same "down"
// state and notice a break gives. Refusals keep their growing backoff.

const en = await createI18n(["consoleBanners"], "en");
const { act, cleanup, render, screen } = await import("@testing-library/react");
const { useEvents } = await import("../src/api.ts");
const ChangeStreamNotice = (await import("../src/app/ChangeStreamNotice.tsx")).default;
const { openChangeStream } = await import("../src/events/changeStream.ts");
const { CHANGE_STREAM_IDLE_MS } = await import("../src/events/keepalive.ts");
const { sseServer } = await import("./helpers/sseServer.ts");

// The browser's EventSource as the page sees it: named events dispatched to
// listeners (comments never are), onopen, and onerror with readyState
// CONNECTING (the browser retries itself) or CLOSED (a refusal).
class EventSourceFixture extends dom.window.EventTarget {
  static sources: EventSourceFixture[] = [];
  static CONNECTING = 0;
  static OPEN = 1;
  static CLOSED = 2;
  readyState = EventSourceFixture.CONNECTING;
  onopen: (() => void) | null = null;
  onerror: (() => void) | null = null;
  closeCount = 0;
  constructor(readonly url: string) {
    super();
    EventSourceFixture.sources.push(this);
  }
  close() { this.closeCount++; this.readyState = EventSourceFixture.CLOSED; }
  opened() { this.readyState = EventSourceFixture.OPEN; this.onopen?.(); }
  emit(topic: string, data = "{}") {
    if (this.readyState !== EventSourceFixture.OPEN) throw new Error("an EventSource only dispatches events while open");
    this.dispatchEvent(new dom.window.MessageEvent(topic, { data }));
  }
  fail(readyState: number) { this.readyState = readyState; this.onerror?.(); }
}
Object.defineProperty(globalThis, "EventSource", { configurable: true, writable: true, value: EventSourceFixture });
// Without SharedWorker the page keeps its own EventSource (the native path).
Reflect.deleteProperty(globalThis, "SharedWorker");
const originalFetch = globalThis.fetch;
afterEach(() => {
  cleanup();
  globalThis.fetch = originalFetch;
  EventSourceFixture.sources = [];
});

// Session checks a "down" stream makes: the login is still valid.
function answerSessionChecks() {
  let checks = 0;
  globalThis.fetch = (async (input: RequestInfo | URL) => {
    assert.equal(String(input), "/api/v1/auth/me");
    checks++;
    return Response.json({ name: "admin" });
  }) as typeof fetch;
  return () => checks;
}

function Page() {
  useEvents("node", () => {});
  return <I18nextProvider i18n={en.i18n}><ChangeStreamNotice /><p>Page content</p></I18nextProvider>;
}
const copy = en.locale.consoleBanners as Record<string, string>;

test("a native stream that pinged and then goes silent for 4 s is reopened once, at once, and the page shows the reconnect notice", async (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  const checks = answerSessionChecks();
  render(<Page />);
  const first = EventSourceFixture.sources.at(-1)!;
  assert.equal(first.url, "/api/v1/events");
  act(() => first.opened());
  act(() => { first.emit("node", '{"reason":"connected"}'); first.emit("ping"); });
  // Pings and changes keep it open.
  for (let i = 0; i < 10; i++) {
    act(() => t.mock.timers.tick(2_000));
    act(() => first.emit(i % 2 ? "ping" : "node"));
  }
  assert.equal(EventSourceFixture.sources.length, 1, "a stream that delivers frames is left alone");
  act(() => t.mock.timers.tick(CHANGE_STREAM_IDLE_MS - 1));
  assert.equal(EventSourceFixture.sources.length, 1, "not before 4 s of silence");
  assert.equal(screen.queryByRole("status"), null);
  await act(async () => { t.mock.timers.tick(1); });
  assert.equal(EventSourceFixture.sources.length, 2, "reopened at once, without the refusal backoff");
  assert.equal(first.closeCount, 1, "the silent connection is closed");
  assert.equal(checks(), 1, "a silent stream checks the login as a break does");
  // The notice the page shows for any break (after its own 1 s grace).
  act(() => t.mock.timers.tick(999));
  assert.equal(screen.queryByRole("status"), null, "a reconnect within a second is not worth a notice");
  act(() => t.mock.timers.tick(1));
  assert.equal(screen.getByRole("status").textContent?.includes(copy.liveUpdatesDown), true);
  assert.ok(screen.getByRole("button", { name: copy.reconnectNow }));
  const second = EventSourceFixture.sources.at(-1)!;
  act(() => second.opened());
  assert.equal(screen.queryByRole("status"), null, "the notice goes when the stream opens");
  act(() => second.emit("ping"));
  act(() => t.mock.timers.tick(CHANGE_STREAM_IDLE_MS - 1));
  act(() => second.emit("ping"));
  act(() => t.mock.timers.tick(CHANGE_STREAM_IDLE_MS - 1));
  assert.equal(EventSourceFixture.sources.length, 2, "exactly one reconnect");
});

test("a native stream from a server that never pings is never dropped for silence, and a closed stream leaves no watchdog behind", (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  const states: string[] = [];
  const stream = openChangeStream(() => {}, (state) => states.push(state));
  try {
    stream.addEventListener("node", () => {});
    const source = EventSourceFixture.sources.at(-1)!;
    source.opened();
    source.emit("node", '{"reason":"connected"}');
    t.mock.timers.tick(60_000);
    assert.equal(EventSourceFixture.sources.length, 1);
    assert.equal(source.closeCount, 0);
    assert.deepEqual(states, ["open"]);
  } finally { stream.close(); }
  const watched = openChangeStream(() => {}, (state) => states.push(state));
  watched.addEventListener("node", () => {});
  const source = EventSourceFixture.sources.at(-1)!;
  source.opened();
  source.emit("ping");
  watched.close();
  t.mock.timers.tick(60_000);
  assert.equal(EventSourceFixture.sources.length, 2, "no reopen after close");
  assert.deepEqual(states, ["open", "open"], "no down after close");
});

test("a native stream a refusal closed keeps its growing backoff, and a break is left to the browser", (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  t.mock.method(Math, "random", () => 0.5);
  const states: string[] = [];
  let errors = 0;
  const stream = openChangeStream(() => { errors++; }, (state) => states.push(state));
  try {
    stream.addEventListener("node", () => {});
    const first = EventSourceFixture.sources.at(-1)!;
    first.opened();
    first.emit("ping");
    // A break: the browser reconnects the same EventSource itself.
    t.mock.timers.tick(1_000);
    first.fail(EventSourceFixture.CONNECTING);
    t.mock.timers.tick(60_000);
    assert.equal(EventSourceFixture.sources.length, 1, "a break disarms the watchdog until the next ping");
    first.opened();
    first.emit("ping");
    // A refusal 0 ms after a ping: 3 s, then 6 s (times 0.9). The watchdog
    // that ping armed would fire 1.3 s into the second wait; it does not.
    first.fail(EventSourceFixture.CLOSED);
    t.mock.timers.tick(2_699);
    assert.equal(EventSourceFixture.sources.length, 1);
    t.mock.timers.tick(1);
    const second = EventSourceFixture.sources.at(-1)!;
    assert.notEqual(second, first);
    second.fail(EventSourceFixture.CLOSED);
    t.mock.timers.tick(5_399);
    assert.equal(EventSourceFixture.sources.length, 2, "the watchdog does not cut the 5.4 s backoff short");
    t.mock.timers.tick(1);
    assert.equal(EventSourceFixture.sources.length, 3);
    assert.deepEqual(states, ["open", "down", "open", "down", "down"]);
    assert.equal(errors, 3);
  } finally { stream.close(); }
});

test("the shared worker's stream reopens at once after 4 s of silence that follows a ping, and keeps a break's and a refusal's waits", async (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  t.mock.method(Math, "random", () => 0.5);
  const flush = async () => { for (let i = 0; i < 8; i++) await new Promise((resolve) => setImmediate(resolve)); };
  const server = sseServer("/api/v1/events", [], (async (input: RequestInfo | URL) => {
    assert.equal(String(input), "/api/v1/auth/me");
    return Response.json({ name: "admin" });
  }) as typeof fetch);
  globalThis.fetch = server.fetch;
  const worker = new dom.window.EventTarget();
  const original = Object.getOwnPropertyDescriptor(globalThis, "self");
  Object.defineProperty(globalThis, "self", { configurable: true, value: worker });
  try {
    await import("../src/events/sharedWorker.ts");
    const messages: unknown[] = [];
    const port = Object.assign(new dom.window.EventTarget(), {
      postMessage(message: unknown) { messages.push(message); },
      onmessage: null as null | ((event: { data: { topics?: string[] } }) => void),
      close() {},
    });
    worker.dispatchEvent(Object.assign(new dom.window.Event("connect"), { ports: [port] }));
    port.onmessage!({ data: { topics: ["network"] } });
    await flush();
    const states = () => messages.flatMap((m) => (m as { stream?: string }).stream ?? []);
    const changes = () => messages.filter((m) => (m as { topic?: string }).topic);

    // A server from before the keepalive: never dropped for silence.
    const old = server.latest();
    old.send('{"reason":"connected"}', "node");
    t.mock.timers.tick(60_000);
    await flush();
    assert.equal(server.connections.length, 1);
    assert.deepEqual(states(), ["open"]);
    old.end();
    await flush();
    t.mock.timers.tick(1_800);
    await flush();
    assert.equal(server.connections.length, 2);

    // Pings and changes keep it open; 4 s of silence after them reopens it at once.
    const first = server.latest();
    first.send('{"reason":"connected"}', "node");
    first.send("{}", "ping");
    await flush();
    for (let i = 0; i < 10; i++) {
      t.mock.timers.tick(2_000);
      first.send(i % 2 ? "{}" : '{"id":1}', i % 2 ? "ping" : "network");
      await flush();
    }
    assert.equal(server.connections.length, 2);
    assert.equal(changes().some((m) => (m as { topic: string }).topic === "ping"), false, "pings are not handed to pages");
    t.mock.timers.tick(CHANGE_STREAM_IDLE_MS - 1);
    await flush();
    assert.equal(server.connections.length, 2, "not before 4 s of silence");
    t.mock.timers.tick(1);
    await flush();
    assert.equal(first.aborted, true, "the silent connection is dropped");
    assert.equal(server.connections.length, 3, "and the next one asked for at once");
    assert.deepEqual(states(), ["open", "down", "open", "down", "open"]);
    assert.deepEqual(changes().at(-1), { topic: "network", data: '{"reason":"resync"}' }, "pages refetch what they may have missed");
    const second = server.latest();
    second.send("{}", "ping");
    await flush();
    t.mock.timers.tick(CHANGE_STREAM_IDLE_MS - 1);
    second.send("{}", "ping");
    await flush();
    t.mock.timers.tick(CHANGE_STREAM_IDLE_MS - 1);
    await flush();
    assert.equal(server.connections.length, 3, "exactly one reconnect");

    // A break after a ping still waits the network retry (1.8 s here), once.
    second.reset();
    await flush();
    t.mock.timers.tick(1_799);
    await flush();
    assert.equal(server.connections.length, 3);
    t.mock.timers.tick(1);
    await flush();
    assert.equal(server.connections.length, 4);
    t.mock.timers.tick(CHANGE_STREAM_IDLE_MS);
    await flush();
    assert.equal(server.connections.length, 4, "a connection that has not pinged yet is not watched");

    // A refusal without Retry-After after a ping keeps its backoff (2.7 s here)
    // and is not asked again when 4 s have passed since the ping.
    const third = server.latest();
    third.send("{}", "ping");
    await flush();
    const gateway = sseServer("/api/v1/events", [{ kind: "refuse", status: 502, body: "bad gateway" }]);
    globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
      if (String(input) === "/api/v1/events") return gateway.fetch(input, init);
      return server.fetch(input, init);
    }) as typeof fetch;
    third.end();
    await flush();
    t.mock.timers.tick(1_800);
    await flush();
    assert.equal(gateway.requests.length, 1, "the refused request");
    t.mock.timers.tick(2_699);
    await flush();
    assert.equal(gateway.requests.length, 1, "not before the refusal backoff, though 4 s passed since the ping");
    t.mock.timers.tick(1);
    await flush();
    assert.equal(gateway.connections.length, 1);
    assert.equal(states().at(-1), "open");

    // Leader failover: a retryable end event reconnects within <= 3 s and
    // forwards the new leader term's origin to subscribed pages.
    const origins = () => messages.filter((m) => typeof m === "object" && m !== null && "origin" in m).map((m) => (m as { origin: unknown }).origin);
    const beforeFailover = gateway.connections.length;
    const fourth = gateway.latest();
    fourth.send('{"code":"CLUSTER_LEADER_CHANGING","error":"changing","retry":true}', "end");
    fourth.end();
    await flush();
    t.mock.timers.tick(3_000);
    await flush();
    assert.equal(gateway.connections.length, beforeFailover + 1, "reconnected to the new leader within 3 s");
    const newLeader = gateway.latest();
    newLeader.send('{"reason":"connected","since":"2026-12-18T10:15:00Z","since_reason":"leader_change","leader_change":{"at":"2026-12-18T10:14:58Z","notice":true,"code":"CLUSTER_LEADER_CHANGE_UNKNOWN","params":{"to":"192.0.2.2"},"message":"x"}}', "node");
    await flush();
    assert.deepEqual(origins().at(-1), { since: "2026-12-18T10:15:00Z", since_reason: "leader_change", leader_change: { at: "2026-12-18T10:14:58Z", notice: true, code: "CLUSTER_LEADER_CHANGE_UNKNOWN", params: { to: "192.0.2.2" }, message: "x" } });
  } finally {
    if (original) Object.defineProperty(globalThis, "self", original);
    else Reflect.deleteProperty(globalThis, "self");
  }
});

test("the native fallback forwards leader-change origin and reconnects within 3 s after a refusal", (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  t.mock.method(Math, "random", () => 1);
  const origins: unknown[] = [];
  const stream = openChangeStream(() => {}, () => {}, (origin) => origins.push(origin));
  try {
    stream.addEventListener("node", () => {});
    const first = EventSourceFixture.sources.at(-1)!;
    first.opened();
    first.emit("node", '{"reason":"connected"}');
    assert.deepEqual(origins, [null]);
    first.fail(EventSourceFixture.CLOSED);
    t.mock.timers.tick(3_000);
    assert.equal(EventSourceFixture.sources.length, 2, "native fallback reconnects within 3 s");
    const second = EventSourceFixture.sources.at(-1)!;
    second.opened();
    second.emit("node", '{"reason":"connected","since":"2026-12-18T10:15:00Z","since_reason":"leader_change","leader_change":{"at":"2026-12-18T10:14:58Z","notice":true,"code":"CLUSTER_LEADER_CHANGE_UNKNOWN","params":{"to":"192.0.2.2"},"message":"x"}}');
    assert.deepEqual(origins.at(-1), { since: "2026-12-18T10:15:00Z", since_reason: "leader_change", leader_change: { at: "2026-12-18T10:14:58Z", notice: true, code: "CLUSTER_LEADER_CHANGE_UNKNOWN", params: { to: "192.0.2.2" }, message: "x" } });
  } finally {
    stream.close();
  }
});
