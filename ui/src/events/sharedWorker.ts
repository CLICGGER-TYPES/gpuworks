import { openLiveStream, type LiveStream } from "../liveStream";
import type { MemoryScope } from "../api/memoryScope";
import {
  CHANGE_STREAM_CONNECT_TIMEOUT_MS,
  CHANGE_STREAM_IDLE_MS,
  CHANGE_STREAM_KEEPALIVE_EVENT,
} from "./keepalive";

// One cookie-authenticated change stream per origin / session generation,
// read with fetch so a refusal's Retry-After is honoured (a native
// EventSource closes on any refusal and cannot read it). Pages subscribe to
// topic names, so new server events need no registry here. Pages are told
// when the stream is down ({stream: "down"}) and open again ({stream: "open"}).
const pages = new Map<MessagePort, Set<string>>();
let source: LiveStream | null = null;
let open = false;
// The stream reported down and has not opened since.
let down = false;
// The current leader term's origin carried on the initial node connected frame.
let origin: MemoryScope | null = null;

function parseOrigin(data: string): MemoryScope | null | undefined {
  try {
    const parsed = JSON.parse(data) as { reason?: unknown; since?: unknown; since_reason?: unknown };
    if (parsed.reason !== "connected") return undefined;
    if (typeof parsed.since === "string" && parsed.since) {
      return {
        since: parsed.since,
        since_reason: typeof parsed.since_reason === "string" ? parsed.since_reason : undefined,
      };
    }
    return null;
  } catch {
    return undefined;
  }
}

// A refusal without Retry-After (a proxy's 502, a lost login) is asked again
// after a growing wait; one with Retry-After after what it says, a dropped
// connection after 2 s (liveStream.ts), and one that went silent after its
// keepalive at once (keepalive.ts).
const initialRetry = 3_000;
const refusedDelay = (refusals: number) =>
  Math.min(30_000, initialRetry * 2 ** (refusals - 1)) * (0.8 + 0.2 * Math.random());
const pendingRefresh = new Set<MessagePort>();
let checkingSession = false;

function refresh(port: MessagePort, topic: string) {
  port.postMessage({ topic, data: '{"reason":"resync"}' });
}

function tellPages(stream: "open" | "down") {
  for (const port of pages.keys()) port.postMessage({ stream });
}

function tellOrigin(next: MemoryScope | null) {
  origin = next;
  for (const port of pages.keys()) port.postMessage({ origin: next });
}

// One credential check per shared connection failure, even with many tabs.
// Only propagate the status and product error code, never account details.
async function checkSession() {
  if (checkingSession) return;
  checkingSession = true;
  try {
    const response = await fetch("/api/v1/auth/me", { credentials: "include" });
    if (response.ok) return;
    const { code } = await response.json();
    if (typeof code === "string") {
      for (const port of pages.keys()) port.postMessage({ error: true, status: response.status, code });
    }
  } catch { /* A transport failure cannot establish session expiry. */ }
  finally { checkingSession = false; }
}

function syncTopics() {
  const topics = new Set([...pages.values()].flatMap(names => [...names]));
  if (!topics.size) {
    source?.close();
    source = null;
    open = down = false;
    origin = null;
    return;
  }
  if (source) return;
  source = openLiveStream({
    url: "/api/v1/events",
    refusedDelay,
    connectTimeoutMs: CHANGE_STREAM_CONNECT_TIMEOUT_MS,
    keepalive: { event: CHANGE_STREAM_KEEPALIVE_EVENT, idleMs: CHANGE_STREAM_IDLE_MS },
    endEvent: "end",
    onOpen: () => {
      open = true;
      for (const port of pendingRefresh) {
        // The server already sends the initial node event on every connection.
        for (const topic of pages.get(port) ?? []) if (topic !== "node") refresh(port, topic);
      }
      pendingRefresh.clear();
    },
    onState: (state) => {
      if (state === "open") {
        down = false;
        tellPages("open");
        return;
      }
      const wasOpen = open;
      open = false;
      down = true;
      if (wasOpen) for (const port of pages.keys()) pendingRefresh.add(port);
      tellPages("down");
      void checkSession();
    },
    onEvent: (topic, data) => {
      if (topic === "node") {
        const nextOrigin = parseOrigin(data);
        if (nextOrigin !== undefined) tellOrigin(nextOrigin);
      }
      for (const [port, interests] of pages) {
        if (interests.has(topic)) port.postMessage({ topic, data });
      }
    },
  });
}

self.addEventListener("connect", (event: Event) => {
  const port = (event as MessageEvent).ports[0];
  let expiry: ReturnType<typeof setTimeout> | undefined;
  let expired = false;
  const forget = () => {
    pendingRefresh.delete(port);
    clearTimeout(expiry);
    if (pages.delete(port)) syncTopics();
  };
  port.onmessage = ({ data }) => {
    if (data.close) { forget(); port.close(); return; }
    if (data.retry) { source?.retryNow(); return; }
    // A crashed page cannot send close. Live pages renew every 30 seconds;
    // allow background timer throttling and reattach if a frozen page resumes.
    clearTimeout(expiry);
    const wasOpen = open;
    const known = pages.has(port);
    const hadNode = pages.get(port)?.has("node");
    const names = new Set<string>(data.topics);
    if (!names.size) { forget(); return; }
    pages.set(port, names);
    expiry = setTimeout(() => { expired = true; forget(); }, 180_000);
    const resumed = expired || data.resume;
    if (resumed && !wasOpen) pendingRefresh.add(port);
    syncTopics();
    // A page that joins while the stream is down hears it at once.
    if (!known && down) port.postMessage({ stream: "down" });
    if (!known && origin) port.postMessage({ origin });
    // A new page joining an already open stream also gets the server's initial node refresh.
    if (resumed && wasOpen) {
      for (const topic of names) refresh(port, topic);
    } else if (!hadNode && wasOpen && names.has("node")) port.postMessage({ topic: "node", data: '{"reason":"connected"}' });
    expired = false;
  };
});
export {};
