import assert from "node:assert/strict";
import fs from "node:fs";
import { afterEach, test } from "node:test";
import { JSDOM } from "jsdom";
import React from "react";
import { createInstance } from "i18next";
import { I18nextProvider, initReactI18next } from "react-i18next";
import type { InstanceEvent } from "../src/api";
import type { EventTimelineState } from "../src/pages/useInstanceEvents";
import type { SSEAnswer } from "./helpers/sseServer.ts";

const dom = new JSDOM("<!doctype html><html><body></body></html>", { url: "http://localhost/" });
for (const name of ["window", "document", "navigator", "HTMLElement", "SVGElement", "Element", "Node", "MutationObserver", "ShadowRoot"] as const) {
  Object.defineProperty(globalThis, name, { value: dom.window[name], configurable: true });
}
Object.defineProperty(globalThis, "getComputedStyle", { value: (element: Element) => dom.window.getComputedStyle(element), configurable: true });
Object.defineProperty(dom.window, "matchMedia", { configurable: true, value: () => ({ matches: false, addListener() {}, removeListener() {}, addEventListener() {}, removeEventListener() {}, dispatchEvent: () => false }) });
const resized = new Map<Element, () => void>();
class ResizeObserverStub {
  constructor(private readonly notify: () => void) {}
  observe(element: Element) { resized.set(element, this.notify); }
  unobserve() {}
  disconnect() {}
}
Object.defineProperty(globalThis, "ResizeObserver", { value: ResizeObserverStub, configurable: true });

// The live tail is read with fetch, like the server answers it (helpers/sseServer.ts).
const { sseServer, agentAwayRefusal } = await import("./helpers/sseServer.ts");
const LIVE = "/api/v1/instances/inst-1/logs";
function serveLive(...script: SSEAnswer[]) {
  const server = sseServer(LIVE, script);
  globalThis.fetch = server.fetch;
  return server;
}

const i18n = createInstance();
await i18n.use(initReactI18next).init({
  lng: "en",
  fallbackLng: "en",
  resources: { en: { deployments: JSON.parse(fs.readFileSync(new URL("../src/i18n/locales/en/deployments.json", import.meta.url), "utf8")) } },
  defaultNS: "deployments",
  interpolation: { escapeValue: false },
});

const { act, cleanup, fireEvent, render, screen, waitFor } = await import("@testing-library/react");
const userEvent = (await import("@testing-library/user-event")).default;
const { LogStream } = await import("../src/pages/InstanceLogStream.tsx");

const originalFetch = globalThis.fetch;

afterEach(() => {
  cleanup();
  globalThis.fetch = originalFetch;
});

function stubPersistedLogs(entries: Array<{ time_ms: number; line: string }>) {
  globalThis.fetch = (async () => new Response(
    JSON.stringify({ items: entries.map((e, i) => ({ id: i + 1, instance: "inst-1", node: "node-1", level: "", source: "instance", time_ms: e.time_ms, line: e.line })) }),
    { status: 200, headers: { "Content-Type": "application/json" } },
  )) as typeof fetch;
}

function stateChangedEvent(id: number, timeMS: number, state: string): InstanceEvent {
  return { id, kind: "state", code: "INSTANCE_STATE_CHANGED", params: { state }, created_at: new Date(timeMS).toISOString() };
}

function timelineOf(events: InstanceEvent[], overrides: Partial<EventTimelineState> = {}): EventTimelineState {
  return { events, error: false, hasMore: false, reload: () => {}, ...overrides };
}

function linesOf(container: HTMLElement): string[] {
  return (container.querySelector("pre")?.textContent ?? "").split("\n");
}

test("an instance event merges into the non-live log stream in time order, tagged as a system line", async () => {
  stubPersistedLogs([{ time_ms: 3000, line: "line b" }, { time_ms: 1000, line: "line a" }]);
  const timeline = timelineOf([stateChangedEvent(1, 2000, "running")]);

  const { container } = render(
    <I18nextProvider i18n={i18n}><LogStream uuid="inst-1" live={false} follow={true} timeline={timeline} /></I18nextProvider>,
  );
  await waitFor(() => assert.equal(linesOf(container).length, 3));

  const lines = linesOf(container);
  // Persisted lines carry a server-arrival ts prefix (timezone-dependent), so
  // assert its shape rather than a rendered clock value.
  assert.ok(/^\[\d\d-\d\d \d\d:\d\d:\d\d\] line a$/.test(lines[0]), `the earliest log line stays first: ${lines[0]}`);
  assert.ok(/^\[\d\d-\d\d \d\d:\d\d:\d\d\] line b$/.test(lines[2]), `the latest log line stays last: ${lines[2]}`);
  assert.ok(lines[1].includes("[System]"), "the event line carries the system tag");
  const eventLine = [...container.querySelectorAll<HTMLSpanElement>("pre span")].find(el => el.textContent?.includes("State changed to running") && el.style.background);
  assert.ok(eventLine);
  assert.equal(eventLine.style.color, "rgb(161, 210, 254)", "platform events use readable information blue");
  assert.equal(container.querySelector("pre")?.style.fontSize, "var(--font-size-body)");
  assert.ok(lines[1].includes("State changed to running"), "the event line renders the instance event's own text");
});

test("with no timeline passed, the log stream renders exactly the log lines (no system tag noise)", async () => {
  stubPersistedLogs([{ time_ms: 1000, line: "only line" }]);
  const { container } = render(
    <I18nextProvider i18n={i18n}><LogStream uuid="inst-1" live={false} follow={true} /></I18nextProvider>,
  );
  await waitFor(() => assert.ok(/^\[\d\d-\d\d \d\d:\d\d:\d\d\] only line$/.test(linesOf(container).join("\n"))));
});

test("a folded milestone's phase-cost summary is appended to its system line", async () => {
  stubPersistedLogs([]);
  const milestone: InstanceEvent = {
    id: 9, kind: "state", code: "INSTANCE_STATUS_UPDATED",
    params: {
      state: "starting", phase: "container_start",
      prev_phase: "image_pull", prev_duration_ms: 42_000, prev_bytes_done: 1_073_741_824, prev_rate_bps: 26_214_400,
    },
    created_at: new Date(1000).toISOString(),
  };
  const { container } = render(
    <I18nextProvider i18n={i18n}><LogStream uuid="inst-1" live={false} follow={true} timeline={timelineOf([milestone])} /></I18nextProvider>,
  );
  await waitFor(() => assert.ok(linesOf(container)[0]?.includes("[System]")));
  assert.ok(
    linesOf(container)[0].includes("Downloading Image took 42 s · 1.0 GiB at 25 MiB/s"),
    `expected the phase summary in: ${linesOf(container)[0]}`,
  );
});

test("startup output appears once in recent logs and never leaks into a selected historical window", async () => {
  stubPersistedLogs([{ time_ms: 1000, line: "stored line" }]);
  const renderLogs = (line: string, history: boolean) => (
    <I18nextProvider i18n={i18n}><LogStream uuid="inst-1" live={false} follow={true}
      runtimeLine={line} range={history ? { kind: "custom", startMS: 0, endMS: 2000 } : null} /></I18nextProvider>
  );
  const view = render(renderLogs("stored line", false));
  await waitFor(() => assert.match(linesOf(view.container)[0], /^\[.+\] stored line$/));
  assert.equal(linesOf(view.container).length, 1);
  view.rerender(renderLogs("extracting layer", false));
  assert.equal(linesOf(view.container).at(-1), "extracting layer");
  view.rerender(renderLogs("extracting layer", true));
  await waitFor(() => assert.match(linesOf(view.container)[0], /stored line/));
  assert.equal(linesOf(view.container).length, 1);
});

test("an events-fetch error renders a muted retry line instead of silently dropping history", async () => {
  stubPersistedLogs([{ time_ms: 1000, line: "line" }]);
  let reloaded = false;
  const timeline = timelineOf([], { error: true, reload: () => { reloaded = true; } });
  const { container, getByRole } = render(
    <I18nextProvider i18n={i18n}><LogStream uuid="inst-1" live={false} follow={true} timeline={timeline} /></I18nextProvider>,
  );
  await waitFor(() => assert.ok(container.textContent?.includes("Event history unavailable")));
  getByRole("button", { name: "Retry" }).click();
  assert.ok(reloaded, "the retry action must call the timeline's reload");
});

test("hasMore renders a muted 'earlier events not shown' line", async () => {
  stubPersistedLogs([{ time_ms: 1000, line: "line" }]);
  const timeline = timelineOf([], { hasMore: true });
  const { container } = render(
    <I18nextProvider i18n={i18n}><LogStream uuid="inst-1" live={false} follow={true} timeline={timeline} /></I18nextProvider>,
  );
  await waitFor(() => assert.ok(container.textContent?.includes("Earlier events are not shown")));
});

// --- Live mode: one clock (the receive clock); SSE onmessage/onerror paths ---

test("live: a line from the stream appends, and a dropped stream keeps what is shown while it reconnects", async () => {
  const server = serveLive();
  const { container } = render(
    <I18nextProvider i18n={i18n}><LogStream uuid="inst-1" live={true} follow={true} /></I18nextProvider>,
  );
  await waitFor(() => assert.equal(server.connections.length, 1));
  assert.deepEqual(server.requests.map(({ url, accept, credentials }) => ({ url, accept, credentials })),
    [{ url: LIVE, accept: "text/event-stream", credentials: "include" }]);

  server.latest().send("hello live");
  await waitFor(() => assert.equal(linesOf(container).join("\n"), "hello live"));

  server.latest().reset();
  const retrying = await screen.findByText(i18n.t("instance.log.streamRetrying"));
  assert.ok(retrying);
  assert.ok(linesOf(container).includes("hello live"), "a dropped stream must not clear what is already shown");
  assert.equal(screen.queryByRole("button", { name: i18n.t("instance.log.retry") }), null, "a stream that reconnects by itself offers no Retry");
  await waitFor(() => assert.equal(server.connections.length, 2), { timeout: 4000 });
  await waitFor(() => assert.equal(screen.queryByText(i18n.t("instance.log.streamRetrying")), null));
});

test("live: a new line leaves a reader who does not follow where they are", async () => {
  const server = serveLive();
  const { container } = render(
    <I18nextProvider i18n={i18n}><LogStream uuid="inst-1" live={true} follow={false} /></I18nextProvider>,
  );
  await waitFor(() => assert.equal(server.connections.length, 1));
  server.latest().send("line 1");
  await waitFor(() => assert.deepEqual(linesOf(container), ["line 1"]));
  const pre = container.querySelector("pre")!;
  let height = 1000;
  Object.defineProperty(pre, "scrollHeight", { configurable: true, get: () => height });
  pre.scrollTop = 1000;
  fireEvent.scroll(pre);

  height = 1024;
  server.latest().send("line 2");
  await waitFor(() => assert.deepEqual(linesOf(container), ["line 1", "line 2"]));
  resized.get(pre)!();
  assert.equal(pre.scrollTop, 1000, "the end they were at is no longer the end");
});

test("live: a line that leaves a full log does not rewrite the others", async () => {
  let live!: ReadableStreamDefaultController<Uint8Array>;
  globalThis.fetch = (async () => new Response(
    new ReadableStream<Uint8Array>({ start(controller) { live = controller; } }),
    { status: 200, headers: { "Content-Type": "text/event-stream" } },
  )) as typeof fetch;
  const send = (first: number, last: number) => live.enqueue(new TextEncoder().encode(
    Array.from({ length: last - first + 1 }, (_, i) => `data: line ${first + i}\n\n`).join(""),
  ));
  const { container } = render(
    <I18nextProvider i18n={i18n}><LogStream uuid="inst-1" live={true} follow={true} /></I18nextProvider>,
  );
  await waitFor(() => assert.ok(live));
  send(1, 2000);
  await waitFor(() => assert.equal(linesOf(container).length, 2000));
  const line = container.querySelector("pre")!.children[499];
  assert.equal(line.textContent, "line 500");

  send(2001, 2001);
  await waitFor(() => assert.equal(linesOf(container)[1999], "line 2001"));
  assert.equal(linesOf(container)[0], "line 2");
  assert.ok(container.querySelector("pre")!.children[498] === line, "the line keeps its element");
  assert.equal(line.textContent, "line 500");
});

test("live: a backlog of lines plus pre-stream milestones render as one history block, then the backlog", async () => {
  const before = Date.now();
  const history = [
    stateChangedEvent(2, before - 2000, "starting"),
    stateChangedEvent(1, before - 5000, "pulling"),
  ];
  const timeline = timelineOf(history);
  const server = serveLive();
  const { container } = render(
    <I18nextProvider i18n={i18n}><LogStream uuid="inst-1" live={true} follow={true} timeline={timeline} /></I18nextProvider>,
  );
  await waitFor(() => assert.equal(server.connections.length, 1));
  // The docker --tail backlog: several lines delivered right after connect.
  server.latest().send("backlog 1");
  server.latest().send("backlog 2");

  await waitFor(() => assert.equal(linesOf(container).length, 4));
  const lines = linesOf(container);
  assert.ok(lines[0].includes("[System]") && lines[0].includes("State changed to pulling"), `unexpected first line: ${lines[0]}`);
  assert.ok(lines[1].includes("[System]") && lines[1].includes("State changed to starting"), "the older milestone (pulling) sorts before the newer one (starting)");
  assert.equal(lines[2], "backlog 1", "history sorts entirely before the backlog");
  assert.equal(lines[3], "backlog 2");
});

test("live: a milestone arriving mid-stream lands after the newest live line despite server clock skew", async () => {
  // A baseline history event is present from the very first render, so the
  // stream's "first merge decides history" identity check is unambiguous:
  // the milestone introduced later is definitely new, definitely live.
  const baseline = stateChangedEvent(1, Date.now() - 60_000, "pulling");
  const server = serveLive();
  const { container, rerender } = render(
    <I18nextProvider i18n={i18n}><LogStream uuid="inst-1" live={true} follow={true} timeline={timelineOf([baseline])} /></I18nextProvider>,
  );
  await waitFor(() => assert.equal(server.connections.length, 1));
  server.latest().send("line 1");
  await waitFor(() => assert.ok(linesOf(container).some((line) => line === "line 1")));
  server.latest().send("line 2");
  await waitFor(() => assert.ok(linesOf(container).some((line) => line === "line 2")));

  // The milestone is observed live (its own created_at is far in the future -
  // a +30s-skewed server clock), well after the stream opened. timeline.events
  // always carries the full accumulated list, so the baseline stays present.
  const skewed = stateChangedEvent(9, Date.now() + 30_000, "running");
  rerender(
    <I18nextProvider i18n={i18n}><LogStream uuid="inst-1" live={true} follow={true} timeline={timelineOf([baseline, skewed])} /></I18nextProvider>,
  );

  await waitFor(() => {
    const lines = linesOf(container);
    assert.equal(lines.length, 4);
    assert.ok(lines[0].includes("[System]"), "the baseline history event renders first");
    assert.equal(lines[1], "line 1");
    assert.equal(lines[2], "line 2");
    assert.ok(lines[3].includes("[System]"), "the skewed milestone must land after both live lines, not above them");
  });
});

test("live: a milestone arriving mid-stream lands after the newest live line despite a lagging server clock", async () => {
  const baseline = stateChangedEvent(1, Date.now() - 60_000, "pulling");
  const server = serveLive();
  const { container, rerender } = render(
    <I18nextProvider i18n={i18n}><LogStream uuid="inst-1" live={true} follow={true} timeline={timelineOf([baseline])} /></I18nextProvider>,
  );
  await waitFor(() => assert.equal(server.connections.length, 1));
  server.latest().send("line 1");
  await waitFor(() => assert.ok(linesOf(container).some((line) => line === "line 1")));

  // The server's clock lags by 30s: created_at claims a time before the
  // baseline history event above, which a naive comparison would misfile.
  const lagging = stateChangedEvent(8, Date.now() - 90_000, "running");
  rerender(
    <I18nextProvider i18n={i18n}><LogStream uuid="inst-1" live={true} follow={true} timeline={timelineOf([baseline, lagging])} /></I18nextProvider>,
  );

  await waitFor(() => {
    const lines = linesOf(container);
    assert.equal(lines.length, 3);
    assert.ok(lines[0].includes("[System]"));
    assert.equal(lines[1], "line 1");
    assert.ok(lines[2].includes("[System]"), "the lagging milestone must land after the live line, not be misfiled as history above it");
  });
});

test("the truncated banner clears once a historical range is cleared back to a live tail, not just when truncated itself resets", async () => {
  // A realistic truncated:true response: exactly LOG_TAIL_LIMIT (2000)
  // entries, newest-first, not an empty page - the store only ever sets
  // Truncated when it actually filled the requested limit.
  const entries = Array.from({ length: 2000 }, (_, i) => ({ id: 2000 - i, instance: "inst-1", node: "node-1", level: "", source: "instance", time_ms: 3000 - i, line: `line ${i}` }));
  globalThis.fetch = (async () => new Response(
    JSON.stringify({ items: entries, truncated: true }),
    { status: 200, headers: { "Content-Type": "application/json" } },
  )) as typeof fetch;

  const view = render(
    <I18nextProvider i18n={i18n}>
      <LogStream uuid="inst-1" live={true} follow={true} range={{ kind: "quick", key: "1h" }} />
    </I18nextProvider>,
  );
  await waitFor(() => assert.ok(view.container.textContent?.includes("More than")));

  // Clearing the range (range: undefined) on a still-live instance switches
  // the view back to the live tail (historical becomes false); the
  // historical-path effect that set truncated=true never fires again to
  // reset it, so the banner must be derived from historical too, not
  // truncated alone.
  view.rerender(
    <I18nextProvider i18n={i18n}>
      <LogStream uuid="inst-1" live={true} follow={true} />
    </I18nextProvider>,
  );
  await waitFor(() => assert.equal(view.container.textContent?.includes("More than"), false));
});

// --- Live mode: refusals and reconnects (GWKS-769) ---

test("live: while the agent is away the stream waits the server's Retry-After and comes back by itself", async () => {
  const server = serveLive(agentAwayRefusal());
  const { container } = render(
    <I18nextProvider i18n={i18n}><LogStream uuid="inst-1" live={true} follow={true} /></I18nextProvider>,
  );
  assert.ok(await screen.findByText(i18n.t("instance.log.streamRetrying")));
  assert.equal(screen.queryByText(i18n.t("instance.log.streamFailed")), null, "a refusal that passes by itself is not a failure");
  assert.equal(server.requests.length, 1);
  await waitFor(() => assert.equal(server.connections.length, 1), { timeout: 4000 });
  const waited = server.requests[1].at - server.requests[0].at;
  assert.ok(waited >= 2000, `asked again after ${waited} ms, before the server's Retry-After of 2 s`);
  server.latest().send("back again");
  await waitFor(() => assert.equal(linesOf(container).join("\n"), "back again"));
  assert.equal(screen.queryByText(i18n.t("instance.log.streamRetrying")), null);
});

test("live: a refusal without Retry-After ends the stream, and Retry by keyboard opens it again", async () => {
  const server = serveLive({ kind: "refuse", status: 404, headers: { "Content-Type": "application/json" }, body: JSON.stringify({ error: "record not found", code: "NOT_FOUND" }) });
  render(<I18nextProvider i18n={i18n}><LogStream uuid="inst-1" live={true} follow={true} /></I18nextProvider>);
  assert.ok(await screen.findByText(i18n.t("instance.log.streamFailed"), { exact: false }));
  const retry = screen.getByRole("button", { name: i18n.t("instance.log.retry") });
  await new Promise((resolve) => setTimeout(resolve, 2500));
  assert.equal(server.requests.length, 1, "a failed stream is not asked again by itself");
  retry.focus();
  await userEvent.keyboard("{Enter}");
  await waitFor(() => assert.equal(server.connections.length, 1));
  await waitFor(() => assert.equal(screen.queryByText(i18n.t("instance.log.streamFailed"), { exact: false }), null));
});

// The console's change stream, as the page's EventSource sees the server's
// /api/v1/events: opening it gets the priming node event the server sends
// first, then whatever the test emits.
class ChangeStreamFixture extends EventTarget {
  static sources: ChangeStreamFixture[] = [];
  static OPEN = 1;
  static CLOSED = 2;
  readyState = 1;
  onopen: (() => void) | null = null;
  onerror: (() => void) | null = null;
  closed = false;
  constructor(readonly url: string) {
    super();
    ChangeStreamFixture.sources.push(this);
    queueMicrotask(() => { this.onopen?.(); this.emit("node", { reason: "connected" }); });
  }
  close() { this.closed = true; }
  emit(topic: string, payload: unknown) {
    if (!this.closed) this.dispatchEvent(new MessageEvent(topic, { data: JSON.stringify(payload) }));
  }
}

const nodeOfflineRefusal: SSEAnswer = {
  kind: "refuse", status: 409, headers: { "Content-Type": "application/json" },
  body: JSON.stringify({ error: "node gpu1 is offline", code: "NODE_OFFLINE", params: { node: "gpu1" } }),
};

function useChangeStreamFixture(t: { after: (fn: () => void) => void }) {
  ChangeStreamFixture.sources = [];
  const hadEventSource = Object.getOwnPropertyDescriptor(globalThis, "EventSource");
  Object.defineProperty(globalThis, "EventSource", { configurable: true, writable: true, value: ChangeStreamFixture });
  t.after(() => { if (hadEventSource) Object.defineProperty(globalThis, "EventSource", hadEventSource); else delete (globalThis as { EventSource?: unknown }).EventSource; });
}

// settled lets what an event set off (a coalesced request, its answer) run.
const settled = () => new Promise((resolve) => setTimeout(resolve, 50));

test("live: a node offline for long stops the stream with the server's reason, and it resumes by itself when a node comes back", async (t) => {
  withCommonMessages(t);
  useChangeStreamFixture(t);
  const server = serveLive(nodeOfflineRefusal);
  const { container } = render(<I18nextProvider i18n={i18n}><LogStream uuid="inst-1" live={true} follow={true} /></I18nextProvider>);
  const stopped = i18n.t("instance.log.streamEnded", { reason: i18n.t("apiError.NODE_OFFLINE", { ns: "common" }) });
  assert.ok(await screen.findByText(stopped, { exact: false }));
  assert.equal(screen.queryByText(i18n.t("instance.log.streamRetrying")), null, "a node that is not coming back is not shown as reconnecting");
  assert.ok(screen.getByRole("button", { name: i18n.t("instance.log.retry") }));
  await waitFor(() => assert.equal(ChangeStreamFixture.sources.length, 1));
  const changes = ChangeStreamFixture.sources[0];

  // Only a node's change of state asks again: not the stream's priming
  // event, a status report, a change of scheduling or labels, an event
  // without a reason (what other tenants get), or another topic.
  for (const event of [{ key: "", reason: "status" }, { reason: "scheduling" }, { reason: "labels" }, { reason: "recovery:started" }, {}]) {
    act(() => changes.emit("node", event));
  }
  act(() => changes.emit("deployment", { key: "7" }));
  await settled();
  assert.equal(server.requests.length, 1, "only a node's change of state asks for the log again");

  // The node is back: the stream resumes without a click.
  act(() => changes.emit("node", { reason: "state:online" }));
  await waitFor(() => assert.equal(server.connections.length, 1));
  assert.equal(server.requests.length, 2);
  server.latest().send("back again");
  await waitFor(() => assert.equal(linesOf(container).join("\n"), "back again"));
  assert.equal(screen.queryByText(stopped, { exact: false }), null);
  await waitFor(() => assert.equal(changes.closed, true, "the page stops listening once the log is back"));
});

test("live: signing back in asks for the stopped log once, without waiting for a node to change state", async (t) => {
  withCommonMessages(t);
  useChangeStreamFixture(t);
  const { notifySessionExpired, notifySessionAuthenticated } = await import("../src/session.ts");
  t.after(() => notifySessionAuthenticated());
  const server = serveLive(nodeOfflineRefusal);
  const { container } = render(<I18nextProvider i18n={i18n}><LogStream uuid="inst-1" live={true} follow={true} /></I18nextProvider>);
  assert.ok(await screen.findByText(i18n.t("instance.log.streamEnded", { reason: i18n.t("apiError.NODE_OFFLINE", { ns: "common" }) }), { exact: false }));
  await waitFor(() => assert.equal(ChangeStreamFixture.sources.length, 1));

  // The sign-in lapses: the change stream is closed, and whatever the node
  // did meanwhile is not heard.
  act(() => notifySessionExpired());
  await waitFor(() => assert.equal(ChangeStreamFixture.sources[0].closed, true));
  await settled();
  assert.equal(server.requests.length, 1);

  // Signed in again: the log is asked for, once.
  act(() => notifySessionAuthenticated());
  await waitFor(() => assert.equal(server.connections.length, 1));
  assert.equal(server.requests.length, 2);
  server.latest().send("back again");
  await waitFor(() => assert.equal(linesOf(container).join("\n"), "back again"));
});

test("live: a burst of node state changes asks for the stopped log once, and never cuts the attempt in flight", async (t) => {
  withCommonMessages(t);
  useChangeStreamFixture(t);
  // Still offline at the first re-ask, whose answer is held back; then online.
  let release!: () => void;
  const held = new Promise<void>((resolve) => { release = resolve; });
  const server = serveLive(nodeOfflineRefusal);
  const answer = server.fetch;
  let asked = 0;
  globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    if (String(input).startsWith(LIVE) && ++asked === 2) {
      await held;
      if (init?.signal?.aborted) throw new DOMException("aborted", "AbortError");
      server.requests.push({ url: String(input), at: Date.now(), accept: null });
      return new Response(nodeOfflineRefusal.kind === "refuse" ? nodeOfflineRefusal.body : "", { status: 409, headers: { "Content-Type": "application/json" } });
    }
    return answer(input, init);
  }) as typeof fetch;
  render(<I18nextProvider i18n={i18n}><LogStream uuid="inst-1" live={true} follow={true} /></I18nextProvider>);
  const stopped = i18n.t("instance.log.streamEnded", { reason: i18n.t("apiError.NODE_OFFLINE", { ns: "common" }) });
  assert.ok(await screen.findByText(stopped, { exact: false }));
  await waitFor(() => assert.equal(ChangeStreamFixture.sources.length, 1));
  const changes = ChangeStreamFixture.sources[0];

  // A leader change: every node of the fleet changes state within seconds.
  for (let i = 0; i < 50; i++) act(() => changes.emit("node", { key: `n${i}`, reason: i % 2 ? "state:online" : "state:offline" }));
  await waitFor(() => assert.equal(asked, 2));
  for (let i = 0; i < 50; i++) act(() => changes.emit("node", { key: `m${i}`, reason: "state:online" }));
  await settled();
  assert.equal(asked, 2, "100 node events while one attempt is in flight ask nothing more");
  release();
  // The held attempt was not cut: its answer arrives (recorded on arrival).
  await waitFor(() => assert.equal(server.requests.length, 2));
  // The events that came meanwhile are one more request, a quiet interval later.
  await waitFor(() => assert.equal(server.connections.length, 1), { timeout: 4000 });
  assert.equal(asked, 3, "the whole burst cost two requests");
});

test("live: once the stopped log is refused for another reason, node events ask nothing more", async (t) => {
  withCommonMessages(t);
  useChangeStreamFixture(t);
  // The node is deleted while the panel is stopped: the instance is gone.
  const gone: SSEAnswer = { kind: "refuse", status: 404, headers: { "Content-Type": "application/json" }, body: JSON.stringify({ error: "record not found", code: "NOT_FOUND" }) };
  const server = serveLive(nodeOfflineRefusal, gone, gone, gone);
  render(<I18nextProvider i18n={i18n}><LogStream uuid="inst-1" live={true} follow={true} /></I18nextProvider>);
  assert.ok(await screen.findByText(i18n.t("instance.log.streamEnded", { reason: i18n.t("apiError.NODE_OFFLINE", { ns: "common" }) }), { exact: false }));
  await waitFor(() => assert.equal(ChangeStreamFixture.sources.length, 1));
  const changes = ChangeStreamFixture.sources[0];
  act(() => changes.emit("node", { key: "gpu1", reason: "state:offline" }));
  await waitFor(() => assert.equal(server.requests.length, 2));
  assert.ok(await screen.findByText(i18n.t("instance.log.streamFailed"), { exact: false }));
  await waitFor(() => assert.equal(changes.closed, true, "the page stops listening to node changes"));
  for (let i = 0; i < 4; i++) act(() => changes.emit("node", { key: `other-${i}`, reason: "state:online" }));
  await new Promise((resolve) => setTimeout(resolve, 1200)); // past the coalescer's quiet interval
  assert.equal(server.requests.length, 2, "node events after another refusal ask nothing");
});

// The reasons of an ended stream are product codes in the common namespace;
// the other tests read instance events without it (their English fallbacks).
function withCommonMessages(t: { after: (fn: () => void) => void }) {
  i18n.addResourceBundle("en", "common", JSON.parse(fs.readFileSync(new URL("../src/i18n/locales/en/common.json", import.meta.url), "utf8")));
  t.after(() => i18n.removeResourceBundle("en", "common"));
}

test("live: an end the server says not to follow again shows its reason and a Retry, and is not asked again by itself", async (t) => {
  withCommonMessages(t);
  const server = serveLive();
  const { container } = render(<I18nextProvider i18n={i18n}><LogStream uuid="inst-1" live={true} follow={true} /></I18nextProvider>);
  await waitFor(() => assert.equal(server.connections.length, 1));
  server.latest().send("last line");
  server.latest().send(JSON.stringify({ code: "LOG_FOLLOW_BROKEN", error: "fallback", params: { runtime: "docker", restarts: 3 }, retry: false }), "end");
  server.latest().end();
  const reason = i18n.t("apiError.LOG_FOLLOW_BROKEN", { ns: "common", runtime: "docker", restarts: 3 });
  assert.ok(reason.includes("docker") && reason.includes("3"), reason);
  assert.ok(await screen.findByText(i18n.t("instance.log.streamEnded", { reason }), { exact: false }));
  assert.ok(linesOf(container).includes("last line"), "what was shown stays");
  const retry = screen.getByRole("button", { name: i18n.t("instance.log.retry") });
  await new Promise((resolve) => setTimeout(resolve, 2500));
  assert.equal(server.requests.length, 1, "an ended stream is not asked again by itself");
  retry.focus();
  await userEvent.keyboard("{Enter}");
  await waitFor(() => assert.equal(server.connections.length, 2));
});

test("live: an end the server says to follow again shows its reason while it reconnects", async (t) => {
  withCommonMessages(t);
  const server = serveLive();
  render(<I18nextProvider i18n={i18n}><LogStream uuid="inst-1" live={true} follow={true} /></I18nextProvider>);
  await waitFor(() => assert.equal(server.connections.length, 1));
  server.latest().send(JSON.stringify({ code: "LOG_STREAM_ENDED", error: "fallback", retry: true }), "end");
  server.latest().end();
  const reason = i18n.t("apiError.LOG_STREAM_ENDED", { ns: "common" });
  assert.ok(await screen.findByText(i18n.t("instance.log.streamRetryingBecause", { reason }), { exact: false }));
  assert.equal(screen.queryByRole("button", { name: i18n.t("instance.log.retry") }), null, "it follows again by itself");
  await waitFor(() => assert.equal(server.connections.length, 2), { timeout: 4000 });
  await waitFor(() => assert.equal(screen.queryByText(reason, { exact: false }), null));
});

test("live: after a reconnect the replayed tail is not shown twice, and new lines still are", async () => {
  const server = serveLive();
  const { container } = render(
    <I18nextProvider i18n={i18n}><LogStream uuid="inst-1" live={true} follow={true} /></I18nextProvider>,
  );
  await waitFor(() => assert.equal(server.connections.length, 1));
  for (const line of ["a", "b", "c"]) server.latest().send(line);
  await waitFor(() => assert.deepEqual(linesOf(container), ["a", "b", "c"]));
  server.latest().end();
  await waitFor(() => assert.equal(server.connections.length, 2), { timeout: 4000 });
  // The agent's tail on the new stream: what was shown, then what came while away.
  for (const line of ["a", "b", "c", "d"]) server.latest().send(line);
  await waitFor(() => assert.deepEqual(linesOf(container), ["a", "b", "c", "d"]));
  server.latest().send("e");
  await waitFor(() => assert.deepEqual(linesOf(container), ["a", "b", "c", "d", "e"]));
});

test("live: a replay that does not repeat what is shown (a new container) is shown at once", async () => {
  const server = serveLive();
  const { container } = render(
    <I18nextProvider i18n={i18n}><LogStream uuid="inst-1" live={true} follow={true} /></I18nextProvider>,
  );
  await waitFor(() => assert.equal(server.connections.length, 1));
  for (const line of ["x", "y"]) server.latest().send(line);
  await waitFor(() => assert.deepEqual(linesOf(container), ["x", "y"]));
  server.latest().reset();
  await waitFor(() => assert.equal(server.connections.length, 2), { timeout: 4000 });
  server.latest().send("started again");
  await waitFor(() => assert.deepEqual(linesOf(container), ["x", "y", "started again"]));
});

test("live: a replay that may still be the overlap is held only until the burst goes quiet", async () => {
  const server = serveLive();
  const { container } = render(
    <I18nextProvider i18n={i18n}><LogStream uuid="inst-1" live={true} follow={true} /></I18nextProvider>,
  );
  await waitFor(() => assert.equal(server.connections.length, 1));
  for (const line of ["x", "y", "x"]) server.latest().send(line);
  await waitFor(() => assert.deepEqual(linesOf(container), ["x", "y", "x"]));
  server.latest().reset();
  await waitFor(() => assert.equal(server.connections.length, 2), { timeout: 4000 });
  // "x", "y" could still become "x", "y", "x" (the whole of what is shown):
  // held while that is possible. When the burst goes quiet instead, only "x"
  // repeated the end of what is shown, and "y" is new.
  server.latest().send("x");
  server.latest().send("y");
  await new Promise((resolve) => setTimeout(resolve, 100));
  assert.deepEqual(linesOf(container), ["x", "y", "x"], "held while it may still be the replay");
  await waitFor(() => assert.deepEqual(linesOf(container), ["x", "y", "x", "y"]));
  server.latest().send("z");
  await waitFor(() => assert.deepEqual(linesOf(container), ["x", "y", "x", "y", "z"]));
});

test("live: a lost login on reconnect signs the console out instead of retrying", async () => {
  const { subscribeSessionChanges } = await import("../src/session.ts");
  const changes: string[] = [];
  const unsubscribe = subscribeSessionChanges((change) => changes.push(change));
  try {
    const server = serveLive({ kind: "refuse", status: 401, headers: { "Content-Type": "application/json" }, body: JSON.stringify({ error: "authentication required", code: "AUTHENTICATION_REQUIRED" }) });
    render(<I18nextProvider i18n={i18n}><LogStream uuid="inst-1" live={true} follow={true} /></I18nextProvider>);
    assert.ok(await screen.findByText(i18n.t("instance.log.streamFailed"), { exact: false }));
    await waitFor(() => assert.ok(changes.includes("expired"), `session changes ${changes}`));
    assert.equal(server.requests.length, 1);
  } finally {
    unsubscribe();
    const { notifySessionAuthenticated } = await import("../src/session.ts");
    notifySessionAuthenticated();
  }
});
