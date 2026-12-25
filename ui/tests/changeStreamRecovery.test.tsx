import assert from "node:assert/strict";
import { afterEach, test } from "node:test";
import React from "react";
import { I18nextProvider } from "react-i18next";
import { createI18n, dom } from "./helpers/dom.ts";

const en = await createI18n(["consoleBanners", "deployments", "common"], "en");
const { act, cleanup, render, screen } = await import("@testing-library/react");
const { openLiveStream } = await import("../src/liveStream.ts");
const { openChangeStream } = await import("../src/events/changeStream.ts");
const {
  CHANGE_STREAM_CONNECT_TIMEOUT_MS,
  CHANGE_STREAM_IDLE_MS,
} = await import("../src/events/keepalive.ts");
const { useEvents } = await import("../src/api.ts");
const ChangeStreamNotice = (await import("../src/app/ChangeStreamNotice.tsx")).default;
const { LogStream } = await import("../src/pages/InstanceLogStream.tsx");
const { sseServer } = await import("./helpers/sseServer.ts");

class ResizeObserverStub { observe() {} unobserve() {} disconnect() {} }
Object.defineProperty(globalThis, "ResizeObserver", { configurable: true, value: ResizeObserverStub });

const originalFetch = globalThis.fetch;
const originalSharedWorker = Object.getOwnPropertyDescriptor(globalThis, "SharedWorker");
const originalEventSource = Object.getOwnPropertyDescriptor(globalThis, "EventSource");

afterEach(() => {
  cleanup();
  globalThis.fetch = originalFetch;
  if (originalSharedWorker) Object.defineProperty(globalThis, "SharedWorker", originalSharedWorker);
  else Reflect.deleteProperty(globalThis, "SharedWorker");
  if (originalEventSource) Object.defineProperty(globalThis, "EventSource", originalEventSource);
  else Reflect.deleteProperty(globalThis, "EventSource");
});

const flush = async () => {
  for (let i = 0; i < 8; i++) await new Promise((resolve) => setImmediate(resolve));
};

test("openLiveStream aborts a hung fetch after connectTimeoutMs, reports retrying, and recovers when server answers", async (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  t.mock.method(Math, "random", () => 0.5);

  const server = sseServer("/api/v1/events");
  let attempts = 0;
  let firstAborted = false;
  globalThis.fetch = ((input: RequestInfo | URL, init?: RequestInit) => {
    attempts++;
    if (attempts === 1) {
      return new Promise<Response>((_resolve, reject) => {
        init?.signal?.addEventListener("abort", () => {
          firstAborted = true;
          reject(new DOMException("aborted", "AbortError"));
        });
      });
    }
    return server.fetch(input, init);
  }) as typeof fetch;

  const states: string[] = [];
  const stream = openLiveStream({
    url: "/api/v1/events",
    connectTimeoutMs: CHANGE_STREAM_CONNECT_TIMEOUT_MS,
    onEvent: () => {},
    onState: (s) => states.push(s),
  });
  try {
    await flush();
    assert.equal(attempts, 1);
    assert.deepEqual(states, []);

    t.mock.timers.tick(CHANGE_STREAM_CONNECT_TIMEOUT_MS - 1);
    await flush();
    assert.equal(firstAborted, false);

    t.mock.timers.tick(1);
    await flush();
    assert.equal(firstAborted, true, "hung fetch must be aborted at connectTimeoutMs");
    assert.deepEqual(states, ["retrying"]);

    // Retries after network retry delay (2000 * 0.9 = 1800 ms) and opens cleanly.
    t.mock.timers.tick(1_800);
    await flush();
    assert.equal(attempts, 2);
    assert.equal(server.connections.length, 1);
    assert.deepEqual(states, ["retrying", "open"]);
  } finally {
    stream.close();
  }
});

test("shared worker change stream shows the disconnected banner within 3 s when fetch hangs and clears it on recovery", async (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  t.mock.method(Math, "random", () => 0.5);
  assert.equal(CHANGE_STREAM_CONNECT_TIMEOUT_MS, 2_000);

  // Wire a real in-process SharedWorker port to sharedWorker.ts so the full
  // sharedWorker -> changeStream -> api/events -> ChangeStreamNotice pipeline runs.
  const workerScope = new dom.window.EventTarget();
  const originalSelf = Object.getOwnPropertyDescriptor(globalThis, "self");
  Object.defineProperty(globalThis, "self", { configurable: true, value: workerScope });

  const server = sseServer("/api/v1/events", [], (async () => Response.json({ name: "admin" })) as typeof fetch);
  let eventFetches = 0;
  globalThis.fetch = ((input: RequestInfo | URL, init?: RequestInit) => {
    if (String(input) === "/api/v1/events") {
      eventFetches++;
      if (eventFetches <= 2) {
        return new Promise<Response>((_resolve, reject) => {
          init?.signal?.addEventListener("abort", () => reject(new DOMException("aborted", "AbortError")));
        });
      }
    }
    return server.fetch(input, init);
  }) as typeof fetch;

  class ConnectedSharedWorker {
    onerror: (() => void) | null = null;
    port: { onmessage: ((e: { data: unknown }) => void) | null; postMessage: (d: unknown) => void; close: () => void };
    constructor() {
      let workerOnMessage: ((e: { data: unknown }) => void) | null = null;
      const pagePort = {
        onmessage: null as ((e: { data: unknown }) => void) | null,
        postMessage(data: unknown) { workerOnMessage?.({ data }); },
        close() {},
      };
      const workerPort = {
        get onmessage() { return workerOnMessage; },
        set onmessage(fn: ((e: { data: unknown }) => void) | null) { workerOnMessage = fn; },
        postMessage(data: unknown) { pagePort.onmessage?.({ data }); },
        close() {},
      };
      this.port = pagePort;
      workerScope.dispatchEvent(Object.assign(new dom.window.Event("connect"), { ports: [workerPort] }));
    }
  }
  Object.defineProperty(globalThis, "SharedWorker", { configurable: true, value: ConnectedSharedWorker });

  function Page() {
    useEvents("node", () => {});
    return <I18nextProvider i18n={en.i18n}><ChangeStreamNotice /><p>Content</p></I18nextProvider>;
  }
  const copy = en.locale.consoleBanners as Record<string, string>;

  try {
    await import("../src/events/sharedWorker.ts");
    render(<Page />);
    await flush();
    assert.equal(eventFetches, 1);
    assert.equal(screen.queryByRole("status"), null);

    // At 2000 ms connect timeout fires -> state becomes "down"; at +1000 ms (3000 ms total) banner appears!
    await act(async () => { t.mock.timers.tick(2_000); await flush(); });
    assert.equal(screen.queryByRole("status"), null, "still inside 1 s notice grace");
    await act(async () => { t.mock.timers.tick(1_000); await flush(); });
    assert.ok(screen.getByRole("status").textContent?.includes(copy.liveUpdatesDown), "banner appears within 3 s bound");

    // Second fetch starts at +800 ms (3800 ms total), times out at +2000 ms (5800 ms), third succeeds at +1800 ms (7600 ms).
    await act(async () => { t.mock.timers.tick(800); await flush(); });
    assert.equal(eventFetches, 2);
    await act(async () => { t.mock.timers.tick(2_000); await flush(); });
    await act(async () => { t.mock.timers.tick(1_800); await flush(); });
    assert.equal(eventFetches, 3);
    assert.equal(server.connections.length, 1);
    assert.equal(screen.queryByRole("status"), null, "banner clears once stream recovers");
  } finally {
    cleanup();
    if (originalSelf) Object.defineProperty(globalThis, "self", originalSelf);
    else Reflect.deleteProperty(globalThis, "self");
  }
});

test("live LogStream ignores keepalive pings, reconnects after silence, and auto-recovers from transient 502/503 without Retry-After", async (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  t.mock.method(Math, "random", () => 0.5);

  const server = sseServer("/api/v1/instances/inst-1/logs", [
    { kind: "refuse", status: 503, body: "member business service is not ready" },
  ]);
  globalThis.fetch = server.fetch;

  const { container } = render(
    <I18nextProvider i18n={en.i18n}>
      <LogStream uuid="inst-1" live={true} follow={true} />
    </I18nextProvider>,
  );
  await flush();
  assert.equal(server.requests.length, 1);
  assert.ok(screen.getByText(en.i18n.t("instance.log.streamRetrying", { ns: "deployments" })), "transient 503 without Retry-After retries instead of stopping");

  // Auto-recovers after 2000 * 0.9 = 1800 ms.
  await act(async () => { t.mock.timers.tick(1_800); await flush(); });
  assert.equal(server.connections.length, 1);

  // Ping frames keep the stream watched without rendering as log lines.
  await act(async () => {
    server.latest().send("hello");
    server.latest().send("{}", "ping");
    await flush();
  });
  assert.equal(container.querySelector("pre")?.textContent, "hello");

  // After 4 s of silence following a ping, LogStream drops and reconnects immediately.
  await act(async () => { t.mock.timers.tick(CHANGE_STREAM_IDLE_MS); await flush(); });
  assert.equal(server.connections.length, 2, "silent log stream reopened at once");
});

test("openLiveStream retryNow() during a hung fetch preserves the replacement attempt's connectTimeoutMs", async (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  t.mock.method(Math, "random", () => 0.5);

  const server = sseServer("/api/v1/events");
  let attempts = 0;
  const aborted = [false, false];
  globalThis.fetch = ((input: RequestInfo | URL, init?: RequestInit) => {
    const idx = attempts++;
    if (idx < 2) {
      return new Promise<Response>((_resolve, reject) => {
        init?.signal?.addEventListener("abort", () => {
          aborted[idx] = true;
          reject(new DOMException("aborted", "AbortError"));
        });
      });
    }
    return server.fetch(input, init);
  }) as typeof fetch;

  const stream = openLiveStream({
    url: "/api/v1/events",
    connectTimeoutMs: CHANGE_STREAM_CONNECT_TIMEOUT_MS,
    onEvent: () => {},
    onState: () => {},
  });
  try {
    await flush();
    assert.equal(attempts, 1);

    // Mid-flight retryNow() aborts attempt 1 and starts attempt 2. Attempt 1's
    // catch handler runs asynchronously and must NOT cancel attempt 2's timer.
    t.mock.timers.tick(500);
    stream.retryNow();
    await flush();
    assert.equal(attempts, 2);
    assert.equal(aborted[0], true);
    assert.equal(aborted[1], false);

    // Attempt 2 must still abort at its full connectTimeoutMs (2000 ms).
    t.mock.timers.tick(CHANGE_STREAM_CONNECT_TIMEOUT_MS - 1);
    await flush();
    assert.equal(aborted[1], false);
    t.mock.timers.tick(1);
    await flush();
    assert.equal(aborted[1], true, "replacement attempt's connect timer survived stale attempt cleanup");

    // Attempt 3 opens after the network retry delay (1800 ms).
    t.mock.timers.tick(1_800);
    await flush();
    assert.equal(attempts, 3);
    assert.equal(server.connections.length, 1);
  } finally {
    stream.close();
  }
});

test("native EventSource fallback aborts a stalled CONNECTING reconnect at CHANGE_STREAM_CONNECT_TIMEOUT_MS", (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  t.mock.method(Math, "random", () => 0.5);

  class NativeEventSourceStub extends dom.window.EventTarget {
    static sources: NativeEventSourceStub[] = [];
    static CONNECTING = 0;
    static OPEN = 1;
    static CLOSED = 2;
    readyState = NativeEventSourceStub.CONNECTING;
    onopen: (() => void) | null = null;
    onerror: (() => void) | null = null;
    closeCount = 0;
    constructor(readonly url: string) {
      super();
      NativeEventSourceStub.sources.push(this);
    }
    close() { this.closeCount++; this.readyState = NativeEventSourceStub.CLOSED; }
    opened() { this.readyState = NativeEventSourceStub.OPEN; this.onopen?.(); }
    emit(topic: string, data = "{}") { this.dispatchEvent(new dom.window.MessageEvent(topic, { data })); }
  }
  Reflect.deleteProperty(globalThis, "SharedWorker");
  Object.defineProperty(globalThis, "EventSource", { configurable: true, writable: true, value: NativeEventSourceStub });

  const states: string[] = [];
  let errors = 0;
  const stream = openChangeStream(() => { errors++; }, (state) => states.push(state));
  try {
    stream.addEventListener("node", () => {});
    const first = NativeEventSourceStub.sources.at(-1)!;
    first.opened();
    first.emit("ping");

    // Silence triggers immediate reopen (source #2).
    t.mock.timers.tick(CHANGE_STREAM_IDLE_MS);
    assert.equal(NativeEventSourceStub.sources.length, 2);
    const stalled = NativeEventSourceStub.sources.at(-1)!;
    assert.equal(stalled.readyState, NativeEventSourceStub.CONNECTING);

    // Source #2 stalls in CONNECTING past CHANGE_STREAM_CONNECT_TIMEOUT_MS -> closed and retried.
    t.mock.timers.tick(CHANGE_STREAM_CONNECT_TIMEOUT_MS - 1);
    assert.equal(stalled.closeCount, 0);
    t.mock.timers.tick(1);
    assert.equal(stalled.closeCount, 1, "stalled CONNECTING EventSource is closed at connect timeout");
    assert.equal(errors, 2);
    assert.deepEqual(states, ["open", "down", "down"]);

    // Retries after network retry delay (1800 ms) and recovers.
    t.mock.timers.tick(1_800);
    assert.equal(NativeEventSourceStub.sources.length, 3);
    const recovered = NativeEventSourceStub.sources.at(-1)!;
    recovered.opened();
    assert.deepEqual(states, ["open", "down", "down", "open"]);
  } finally {
    stream.close();
  }
});
