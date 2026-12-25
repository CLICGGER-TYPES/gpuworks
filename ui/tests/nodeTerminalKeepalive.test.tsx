import assert from "node:assert/strict";
import { register } from "node:module";
import { afterEach, test } from "node:test";
import React from "react";
import { I18nextProvider } from "react-i18next";
import { createI18n, dom } from "./helpers/dom.ts";

register(new URL("./deploySleepableCssHook.mjs", import.meta.url));
register("data:text/javascript," + encodeURIComponent(`
  export async function load(url, context, next) {
    const name = url.endsWith("/@xterm/xterm/lib/xterm.js") ? "Terminal"
      : url.endsWith("/@xterm/addon-fit/lib/addon-fit.js") ? "FitAddon" : null;
    if (name) return { format: "module", shortCircuit: true,
      source: 'import implementation from ' + JSON.stringify(url + "?commonjs")
        + '; export const ' + name + ' = implementation.' + name + ';' };
    return next(url, context);
  }
`));
Object.defineProperty(globalThis, "self", { value: dom.window, configurable: true });
Object.defineProperty(globalThis, "requestAnimationFrame", { value: (callback: () => void) => setTimeout(callback, 0), configurable: true });
Object.defineProperty(globalThis, "cancelAnimationFrame", { value: clearTimeout, configurable: true });
Object.defineProperty(dom.window, "requestAnimationFrame", { value: globalThis.requestAnimationFrame, configurable: true });
Object.defineProperty(dom.window, "cancelAnimationFrame", { value: globalThis.cancelAnimationFrame, configurable: true });
const context = new Proxy({}, { get: (_target, key) => key === "measureText" ? () => ({ width: 8 }) : () => undefined });
dom.window.HTMLCanvasElement.prototype.getContext = () => context as CanvasRenderingContext2D;

const { act, cleanup, render, screen, within } = await import("@testing-library/react");
const userEvent = (await import("@testing-library/user-event")).default;
const NodeTerminal = (await import("../src/components/NodeTerminal.tsx")).default;
const {
  openTerminalSocket,
  TERMINAL_KEEPALIVE_IDLE_MS,
  TERMINAL_KEEPALIVE_INTERVAL_MS,
  TERMINAL_KEEPALIVE_PONG_MS,
} = await import("../src/terminal.ts");

const originalFetch = globalThis.fetch;
const originalWebSocket = globalThis.WebSocket;

const allowedPreflight = {
  enabled: true, idle_timeout_min: 15, max_per_node: 4, max_global: 32,
  active_total: 0, active_node: 0, can_open: true, reason: "",
  container_supported: true, container_reason: "", container_runtime: "docker",
  container_capability: "webterm.container",
};

// ManualSocket lets each test control handshake completion, ping/pong replies,
// silent/half-open stalls (readyState stays OPEN with no onclose), CLOSING
// stalls, and binary input assertions deterministically.
class ManualSocket {
  static CONNECTING = 0;
  static OPEN = 1;
  static CLOSING = 2;
  static CLOSED = 3;
  static all: ManualSocket[] = [];
  readyState = ManualSocket.CONNECTING;
  binaryType = "blob";
  onopen: (() => void) | null = null;
  onmessage: ((event: { data: unknown }) => void) | null = null;
  onerror: (() => void) | null = null;
  onclose: ((event: { wasClean: boolean }) => void) | null = null;
  pings = 0;
  binaryInputs: Uint8Array[] = [];
  closeCalls = 0;
  replyToPings = false;
  constructor(readonly url: string) {
    ManualSocket.all.push(this);
  }
  open() {
    this.readyState = ManualSocket.OPEN;
    this.onopen?.();
  }
  send(data: unknown) {
    if (typeof data === "string") {
      const parsed = JSON.parse(data) as { type?: string };
      if (parsed.type === "ping") {
        this.pings++;
        if (this.replyToPings && this.readyState === ManualSocket.OPEN) {
          this.onmessage?.({ data: JSON.stringify({ type: "pong" }) });
        }
      }
      return;
    }
    if (data instanceof Uint8Array) {
      this.binaryInputs.push(data);
    }
  }
  deliverData(text: string) {
    this.onmessage?.({ data: new TextEncoder().encode(text).buffer });
  }
  deliverPong() {
    this.onmessage?.({ data: JSON.stringify({ type: "pong" }) });
  }
  failHandshake() {
    this.readyState = ManualSocket.CLOSED;
    this.onerror?.();
    this.onclose?.({ wasClean: false });
  }
  // Real browsers leave readyState in CLOSING while awaiting the close frame
  // on a dead TCP path; close() does not synchronously invoke onclose here.
  close() {
    this.closeCalls++;
    this.readyState = ManualSocket.CLOSING;
  }
  deliverLateClose() {
    this.readyState = ManualSocket.CLOSED;
    this.onclose?.({ wasClean: false });
  }
}

function setupHarness() {
  Object.defineProperty(dom.window.document, "hidden", { value: false, configurable: true });
  ManualSocket.all = [];
  let authChecks = 0;
  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const url = String(input);
    if (url.endsWith("/terminal/settings")) {
      return new Response(JSON.stringify(allowedPreflight), {
        status: 200,
        headers: { "Content-Type": "application/json" },
      });
    }
    assert.equal(url, "/api/v1/auth/me", `unexpected fetch: ${url}`);
    authChecks++;
    return new Response(JSON.stringify({ username: "admin", role: "admin" }), {
      status: 200,
      headers: { "Content-Type": "application/json" },
    });
  }) as typeof fetch;
  globalThis.WebSocket = ManualSocket as unknown as typeof WebSocket;
  return { authChecks: () => authChecks };
}

async function flushMicrotasks() {
  for (let i = 0; i < 6; i++) {
    await Promise.resolve();
  }
}

function setDocumentHidden(hidden: boolean) {
  Object.defineProperty(dom.window.document, "hidden", { value: hidden, configurable: true });
  dom.window.document.dispatchEvent(new dom.window.Event("visibilitychange"));
}

afterEach(() => {
  cleanup();
  Object.defineProperty(dom.window.document, "hidden", { value: false, configurable: true });
  globalThis.fetch = originalFetch;
  globalThis.WebSocket = originalWebSocket;
  ManualSocket.all = [];
});

test("terminal keepalive constants enforce <= 3 s silent-disconnect detection", () => {
  assert.ok(TERMINAL_KEEPALIVE_INTERVAL_MS > 0, "keepalive interval must be positive");
  assert.ok(TERMINAL_KEEPALIVE_PONG_MS > 0, "pong wait must be positive");
  assert.equal(
    TERMINAL_KEEPALIVE_INTERVAL_MS + TERMINAL_KEEPALIVE_PONG_MS,
    TERMINAL_KEEPALIVE_IDLE_MS,
    "idle budget equals interval + pong wait",
  );
  assert.ok(
    TERMINAL_KEEPALIVE_IDLE_MS <= 3_000,
    `silence timeout ${TERMINAL_KEEPALIVE_IDLE_MS}ms exceeds 3 s budget`,
  );
});

for (const language of ["en", "zh"] as const) {
  test(`${language}: a silent half-open terminal shows connectionLost within <= 3 s, locks input, and reconnects on click`, async (t) => {
    t.mock.timers.enable({ apis: ["setTimeout"] });
    const { i18n, locale } = await createI18n(["nodes", "common"], language);
    const view = locale.nodes.terminalView;
    const harness = setupHarness();

    render(<I18nextProvider i18n={i18n}><NodeTerminal nodeUUID="node-leader" /></I18nextProvider>);
    await act(async () => { await flushMicrotasks(); });

    assert.equal(ManualSocket.all.length, 1);
    const first = ManualSocket.all[0];
    // Before ws.onopen fires, the UI stays in "connecting" instead of claiming "open".
    assert.ok(screen.getByText(view.status.connecting, { exact: true }));
    assert.equal(screen.queryByText(view.status.open, { exact: true }), null);

    // Server supports ping/pong; opening immediately probes and arms the watchdog.
    first.replyToPings = true;
    act(() => first.open());
    assert.ok(screen.getByText(view.status.open, { exact: true }));
    assert.equal(first.pings, 1, "initial keepalive ping sent on open");

    // Repeated ping/pong cycles and binary output keep the session alive.
    for (let i = 0; i < 5; i++) {
      act(() => t.mock.timers.tick(TERMINAL_KEEPALIVE_INTERVAL_MS));
    }
    assert.equal(first.pings, 6);
    assert.ok(screen.getByText(view.status.open, { exact: true }));
    assert.equal(screen.queryByRole("alert"), null);

    // Leader is killed silently: next ping at +interval arms the pong deadline,
    // which fires at interval + pongMs (= TERMINAL_KEEPALIVE_IDLE_MS <= 3 s).
    first.replyToPings = false;
    act(() => t.mock.timers.tick(TERMINAL_KEEPALIVE_INTERVAL_MS));
    assert.equal(first.pings, 7, "ping transmitted after interval");
    act(() => t.mock.timers.tick(TERMINAL_KEEPALIVE_INTERVAL_MS));
    assert.equal(first.pings, 8, "one additional ping arrived during pong wait");
    const remBeforeDeadline = TERMINAL_KEEPALIVE_PONG_MS - TERMINAL_KEEPALIVE_INTERVAL_MS;
    act(() => t.mock.timers.tick(remBeforeDeadline - 1));
    assert.ok(screen.getByText(view.status.open, { exact: true }));
    assert.equal(screen.queryByRole("alert"), null);

    // Binary output before the deadline clears the outstanding pong deadline.
    act(() => first.deliverData("ok"));
    // Advance to the next ping tick, then just before its pong deadline expires.
    const nextPingAt = TERMINAL_KEEPALIVE_INTERVAL_MS - (remBeforeDeadline - 1);
    act(() => t.mock.timers.tick(nextPingAt));
    assert.equal(first.pings, 9, "next ping armed a fresh pong deadline");
    act(() => t.mock.timers.tick(TERMINAL_KEEPALIVE_INTERVAL_MS));
    act(() => t.mock.timers.tick(remBeforeDeadline - 1));
    assert.equal(screen.queryByRole("alert"), null);

    // Once the unanswered ping's pong deadline elapses, the UI shows the
    // disconnect banner immediately without waiting for TCP/ws.onclose.
    await act(async () => {
      t.mock.timers.tick(1);
      await flushMicrotasks();
    });
    const alert = screen.getByRole("alert");
    assert.equal(alert.textContent?.includes(view.connectionLost), true, `alert: ${alert.textContent}`);
    assert.ok(screen.getByText(view.status.exited, { exact: true }));
    assert.equal(first.closeCalls, 1, "silent socket is closed");
    assert.equal(harness.authChecks(), 1, "auth/me checked once on disconnect");
    assert.equal(ManualSocket.all.length, 1, "must not auto-reconnect");

    // Typing after disconnect does not send bytes to the closed socket.
    const textarea = dom.window.document.querySelector(".xterm-helper-textarea") as HTMLTextAreaElement | null;
    assert.ok(textarea, "xterm input textarea exists");
    textarea.focus();
    const sentBefore = first.binaryInputs.length;
    textarea.dispatchEvent(new dom.window.KeyboardEvent("keydown", { key: "a", bubbles: true }));
    assert.equal(first.binaryInputs.length, sentBefore, "disconnected terminal must not send input");

    // A late browser TCP onclose 35 s later must not duplicate notifications or auth checks.
    act(() => t.mock.timers.tick(35_000));
    await act(async () => {
      first.deliverLateClose();
      await flushMicrotasks();
    });
    assert.equal(harness.authChecks(), 1, "late onclose must not re-fire auth check");
    assert.equal(ManualSocket.all.length, 1, "still no auto-reconnect");

    // One click on Reconnect opens a fresh session.
    const reconnect = within(alert).getByRole("button", { name: view.reconnect });
    t.mock.timers.reset();
    await userEvent.click(reconnect);
    await act(async () => { await flushMicrotasks(); });
    assert.equal(ManualSocket.all.length, 2);
    const second = ManualSocket.all[1];
    second.replyToPings = true;
    act(() => second.open());
    assert.ok(screen.getByText(view.status.open, { exact: true }));
    assert.equal(screen.queryByRole("alert"), null);
  });

  test(`${language}: a socket stuck in CLOSING without onclose is reported disconnected within one ping tick`, async (t) => {
    t.mock.timers.enable({ apis: ["setTimeout"] });
    const { i18n, locale } = await createI18n(["nodes", "common"], language);
    const view = locale.nodes.terminalView;
    setupHarness();

    render(<I18nextProvider i18n={i18n}><NodeTerminal nodeUUID="node-closing" /></I18nextProvider>);
    await act(async () => { await flushMicrotasks(); });
    const sock = ManualSocket.all[0];
    // Even against an older server that never sends pong:
    sock.replyToPings = false;
    act(() => sock.open());
    assert.ok(screen.getByText(view.status.open, { exact: true }));

    // Socket enters CLOSING (2) without dispatching onclose yet.
    sock.readyState = ManualSocket.CLOSING;
    await act(async () => {
      t.mock.timers.tick(TERMINAL_KEEPALIVE_INTERVAL_MS);
      await flushMicrotasks();
    });
    const alert = screen.getByRole("alert");
    assert.equal(alert.textContent?.includes(view.connectionLost), true, `alert: ${alert.textContent}`);
    assert.ok(screen.getByText(view.status.exited, { exact: true }));
    assert.ok(within(alert).getByRole("button", { name: view.reconnect }));
  });

  test(`${language}: a handshake failure before onopen shows localized connectionLost, not untranslated English`, async () => {
    const { i18n, locale } = await createI18n(["nodes", "common"], language);
    const view = locale.nodes.terminalView;
    setupHarness();

    render(<I18nextProvider i18n={i18n}><NodeTerminal nodeUUID="node-handshake-fail" /></I18nextProvider>);
    await act(async () => { await flushMicrotasks(); });
    const sock = ManualSocket.all[0];
    assert.ok(screen.getByText(view.status.connecting, { exact: true }));

    await act(async () => {
      sock.failHandshake();
      await flushMicrotasks();
    });
    const alert = screen.getByRole("alert");
    assert.equal(alert.textContent?.includes(view.connectionLost), true, `alert: ${alert.textContent}`);
    assert.equal(screen.queryByText("Connection interrupted"), null, "no untranslated transport text");
    assert.ok(within(alert).getByRole("button", { name: view.reconnect }));
  });
}

test("an older server that never sends pong stays open while readyState remains OPEN", async (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  const { i18n, locale } = await createI18n(["nodes", "common"], "en");
  const view = locale.nodes.terminalView;
  setupHarness();

  render(<I18nextProvider i18n={i18n}><NodeTerminal nodeUUID="node-legacy" /></I18nextProvider>);
  await act(async () => { await flushMicrotasks(); });
  const sock = ManualSocket.all[0];
  sock.replyToPings = false;
  act(() => sock.open());
  assert.ok(screen.getByText(view.status.open, { exact: true }));

  act(() => t.mock.timers.tick(TERMINAL_KEEPALIVE_IDLE_MS * 10));
  assert.ok(screen.getByText(view.status.open, { exact: true }));
  assert.equal(screen.queryByRole("alert"), null);
});

test("background tab throttling pauses the silence watchdog and probes promptly when visible again", async (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  const { i18n, locale } = await createI18n(["nodes", "common"], "en");
  const view = locale.nodes.terminalView;
  setupHarness();

  render(<I18nextProvider i18n={i18n}><NodeTerminal nodeUUID="node-hidden" /></I18nextProvider>);
  await act(async () => { await flushMicrotasks(); });
  const sock = ManualSocket.all[0];
  sock.replyToPings = true;
  act(() => sock.open());
  assert.ok(screen.getByText(view.status.open, { exact: true }));

  // Switch tab to background; even if pings go unanswered for 60 s while hidden
  // (e.g. browser timer throttling), the terminal must not falsely disconnect.
  sock.replyToPings = false;
  act(() => setDocumentHidden(true));
  const pingsWhileVisible = sock.pings;
  act(() => t.mock.timers.tick(60_000));
  assert.equal(sock.pings, pingsWhileVisible, "no pings sent while tab is hidden");
  assert.ok(screen.getByText(view.status.open, { exact: true }));
  assert.equal(screen.queryByRole("alert"), null);

  // Returning to visible while the server is alive probes immediately and stays open.
  sock.replyToPings = true;
  act(() => setDocumentHidden(false));
  assert.equal(sock.pings, pingsWhileVisible + 1, "immediate probe on returning visible");
  act(() => t.mock.timers.tick(TERMINAL_KEEPALIVE_PONG_MS));
  assert.ok(screen.getByText(view.status.open, { exact: true }));
  assert.equal(screen.queryByRole("alert"), null);

  // Hide again, kill the server silently, then return visible: disconnects within pongMs (<= 1.5 s).
  sock.replyToPings = false;
  act(() => setDocumentHidden(true));
  act(() => t.mock.timers.tick(10_000));
  assert.equal(screen.queryByRole("alert"), null);

  const pingsBeforeReturn = sock.pings;
  act(() => setDocumentHidden(false));
  assert.equal(sock.pings, pingsBeforeReturn + 1, "probed immediately on visibility restore");
  act(() => t.mock.timers.tick(TERMINAL_KEEPALIVE_PONG_MS - 1));
  assert.equal(screen.queryByRole("alert"), null);

  await act(async () => {
    t.mock.timers.tick(1);
    await flushMicrotasks();
  });
  const alert = screen.getByRole("alert");
  assert.equal(alert.textContent?.includes(view.connectionLost), true, `alert: ${alert.textContent}`);
  assert.ok(screen.getByText(view.status.exited, { exact: true }));
});

test("a foreground main-thread stall without an unanswered ping does not disconnect prematurely", (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  setupHarness();

  let closed = 0;
  // Large interval simulates a long main-thread pause before the next ping fires:
  // with no ping in flight, no silence timer is armed, so a stall never drops the socket.
  const client = openTerminalSocket({
    nodeUUID: "node-stall",
    rows: 24,
    cols: 80,
    onData: () => {},
    onClose: () => { closed++; },
    keepalive: { intervalMs: 10_000, pongMs: TERMINAL_KEEPALIVE_PONG_MS },
  });
  const ws = ManualSocket.all[0];
  ws.replyToPings = true;
  ws.open();
  assert.equal(ws.pings, 1);

  // Even 9 s of silence without a ping transmitted (e.g. delayed interval) does not drop.
  ws.replyToPings = false;
  t.mock.timers.tick(9_999);
  assert.equal(closed, 0, "must not drop before a ping is actually sent");

  // At 10 s, a ping is sent and answered within pongMs: connection survives.
  t.mock.timers.tick(1);
  assert.equal(ws.pings, 2);
  t.mock.timers.tick(TERMINAL_KEEPALIVE_PONG_MS - 1);
  ws.deliverPong();
  t.mock.timers.tick(5_000);
  assert.equal(closed, 0, "answering the ping cancels the deadline");
  client.close();
});

test("close(), exit, and error permanently stop keepalive without re-arming timers", (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  setupHarness();

  // Case 1: explicit close() stops keepalive while preserving ws.onclose -> auth/me behavior.
  let closed1 = 0;
  const c1 = openTerminalSocket({
    nodeUUID: "node-stop-close",
    rows: 24,
    cols: 80,
    onData: () => {},
    onClose: () => { closed1++; },
  });
  const ws1 = ManualSocket.all[0];
  ws1.replyToPings = true;
  ws1.open();
  c1.close();
  // Late messages or visibility transitions before onclose must not re-arm keepalive.
  ws1.deliverPong();
  setDocumentHidden(true);
  setDocumentHidden(false);
  const pingsAfterClose = ws1.pings;
  t.mock.timers.tick(TERMINAL_KEEPALIVE_IDLE_MS * 4);
  assert.equal(ws1.pings, pingsAfterClose, "no pings after close()");
  assert.equal(closed1, 0, "close() alone did not fire watchdog onClose");
  ws1.deliverLateClose();
  assert.equal(closed1, 1, "ws.onclose still runs once after close()");

  // Case 2: server exit frame stops keepalive permanently.
  let closed2 = 0;
  openTerminalSocket({
    nodeUUID: "node-stop-exit",
    rows: 24,
    cols: 80,
    onData: () => {},
    onClose: () => { closed2++; },
  });
  const ws2 = ManualSocket.all[1];
  ws2.replyToPings = true;
  ws2.open();
  ws2.replyToPings = false;
  ws2.onmessage?.({ data: JSON.stringify({ type: "exit", code: 0 }) });
  const pingsAfterExit = ws2.pings;
  setDocumentHidden(true);
  setDocumentHidden(false);
  t.mock.timers.tick(TERMINAL_KEEPALIVE_IDLE_MS * 4);
  assert.equal(ws2.pings, pingsAfterExit, "no pings after exit");
  assert.equal(closed2, 0, "watchdog must not fire after exit");
});
