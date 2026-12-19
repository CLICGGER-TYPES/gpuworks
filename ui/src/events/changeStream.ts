import type { MemoryScope } from "../api/memoryScope";
import { lastSessionChange, subscribeSessionChanges } from "../session";
import { LIVE_STREAM_NETWORK_RETRY_MS } from "../liveStream";
import { CHANGE_STREAM_CONNECT_TIMEOUT_MS, CHANGE_STREAM_IDLE_MS, CHANGE_STREAM_KEEPALIVE_EVENT } from "./keepalive";

function parseConnectedOrigin(data: string): MemoryScope | null | undefined {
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

type ChangeStream = {
  addEventListener(topic: string, listener: EventListener): void;
  removeEventListener(topic: string, listener: EventListener): void;
  /** Ask the shared stream to reconnect now instead of at its scheduled time. */
  retryNow(): void;
  close(): void;
};

/** Whether the change stream delivers ("open") or is reconnecting ("down"). */
export type ChangeStreamState = "open" | "down";

/**
 * Without a shared worker the page keeps its own EventSource. It reconnects
 * by itself after a dropped connection; one a refusal closed is opened again
 * after a growing wait, or at once on retryNow. One that went silent after
 * its keepalive (keepalive.ts) is closed and opened again at once.
 */
function nativeStream(
  onError: (response?: Response) => void,
  onState: (state: ChangeStreamState) => void,
  onOrigin: (origin: MemoryScope | null) => void,
): ChangeStream {
  const listeners = new Map<string, Set<EventListener>>();
  let source: EventSource | null = null;
  let timer: ReturnType<typeof setTimeout> | undefined;
  let delay = 3_000;
  let closed = false;
  // The silence watchdog: armed by a ping on the current connection and
  // pushed back by every frame after it. Once a ping has been seen on this
  // stream, subsequent opens also bound how long EventSource may stay stuck
  // in CONNECTING before being closed and retried.
  let seenKeepalive = false;
  let watched = false;
  let idle: ReturnType<typeof setTimeout> | undefined;
  let connectTimer: ReturnType<typeof setTimeout> | undefined;
  const clearConnectTimer = () => { clearTimeout(connectTimer); connectTimer = undefined; };
  const stopWatching = () => { watched = false; clearTimeout(idle); idle = undefined; };
  const nodeOrigin: EventListener = (event) => {
    if (event.currentTarget !== source) return;
    const raw = (event as MessageEvent<string>).data;
    if (typeof raw !== "string") return;
    const next = parseConnectedOrigin(raw);
    if (next !== undefined) onOrigin(next);
  };
  const frame: EventListener = (event) => {
    if (event.currentTarget !== source) return;
    if (event.type === CHANGE_STREAM_KEEPALIVE_EVENT) {
      seenKeepalive = true;
      watched = true;
    }
    if (!watched) return;
    clearTimeout(idle);
    idle = setTimeout(() => {
      // Reported as a break is; reopened without the refusal backoff.
      onState("down");
      onError();
      open();
    }, CHANGE_STREAM_IDLE_MS);
  };
  function open() {
    clearTimeout(timer);
    timer = undefined;
    clearConnectTimer();
    stopWatching();
    source?.close();
    if (closed) return;
    const current = new EventSource("/api/v1/events");
    source = current;
    current.addEventListener(CHANGE_STREAM_KEEPALIVE_EVENT, frame);
    current.addEventListener("node", nodeOrigin);
    for (const [topic, handlers] of listeners) {
      current.addEventListener(topic, frame);
      for (const handler of handlers) current.addEventListener(topic, handler);
    }
    if (seenKeepalive) {
      connectTimer = setTimeout(() => {
        connectTimer = undefined;
        if (source !== current || closed || current.readyState === EventSource.OPEN) return;
        current.close();
        onState("down");
        onError();
        timer = setTimeout(open, LIVE_STREAM_NETWORK_RETRY_MS * (0.8 + 0.2 * Math.random()));
      }, CHANGE_STREAM_CONNECT_TIMEOUT_MS);
    }
    current.onopen = () => {
      if (source !== current) return;
      clearConnectTimer();
      delay = 3_000;
      onState("open");
    };
    current.onerror = () => {
      if (source !== current) return;
      // A break or a refusal takes its own way back; the next connection
      // arms the watchdog again with its first ping.
      clearConnectTimer();
      stopWatching();
      onState("down");
      onError();
      if (current.readyState === EventSource.CLOSED) {
        timer = setTimeout(open, delay * (0.8 + 0.2 * Math.random()));
        delay = Math.min(30_000, delay * 2);
      }
    };
  }
  open();
  return {
    addEventListener(topic, handler) {
      const set = listeners.get(topic) ?? new Set();
      set.add(handler);
      listeners.set(topic, set);
      source?.addEventListener(topic, frame);
      source?.addEventListener(topic, handler);
    },
    removeEventListener(topic, handler) {
      const set = listeners.get(topic);
      set?.delete(handler);
      if (set?.size === 0) {
        listeners.delete(topic);
        if (topic !== CHANGE_STREAM_KEEPALIVE_EVENT) source?.removeEventListener(topic, frame);
      }
      source?.removeEventListener(topic, handler);
    },
    retryNow() { if (source?.readyState !== EventSource.OPEN) open(); },
    close() {
      closed = true;
      clearTimeout(timer);
      clearConnectTimer();
      stopWatching();
      source?.close();
      source = null;
    },
  };
}

/** Fall back to one native stream per page when the browser cannot run a shared worker. */
export function openChangeStream(
  onError: (response?: Response) => void,
  onState: (state: ChangeStreamState) => void = () => {},
  onOrigin: (origin: MemoryScope | null) => void = () => {},
): ChangeStream {
  if (typeof SharedWorker === "undefined") return nativeStream(onError, onState, onOrigin);

  const listeners = new Map<string, Set<EventListener>>();
  const events = new EventTarget();
  let fallback: ChangeStream | null = null;
  let port: MessagePort | null = null;
  let closed = false;
  let heartbeat: number | undefined;
  let resuming = false;
  function sendTopics() {
    port?.postMessage({ topics: [...listeners.keys()], ...(resuming && { resume: true }) });
    resuming = false;
  }
  function onVisibilityChange() {
    if (document.visibilityState === "visible") sendTopics();
  }
  function disconnect() {
    window.clearInterval(heartbeat);
    if (port) { port.postMessage({ close: true }); port.close(); port = null; }
    fallback?.close();
    fallback = null;
  }
  function useNative() {
    disconnect();
    if (closed) return;
    fallback = nativeStream(onError, onState, onOrigin);
    for (const [topic, handlers] of listeners) for (const handler of handlers) fallback.addEventListener(topic, handler);
  }
  function connect() {
    if (closed || port || fallback) return;
    try {
      const worker = new SharedWorker(new URL("./sharedWorker.ts", import.meta.url), {
        name: "gpuworks-changes:" + (lastSessionChange() ?? ""),
      });
      port = worker.port;
      worker.onerror = () => { if (port === worker.port) useNative(); };
      port.onmessage = ({ data }) => {
        if (port !== worker.port) return;
        if (data.error) {
          onError(Response.json({ code: data.code }, { status: data.status }));
          return;
        }
        if (data.stream) {
          onState(data.stream === "open" ? "open" : "down");
          return;
        }
        if ("origin" in data) {
          onOrigin((data.origin as MemoryScope | null) ?? null);
          return;
        }
        const event = new MessageEvent<string>(data.topic, { data: data.data });
        events.dispatchEvent(event);
      };
      if (listeners.size) sendTopics();
      heartbeat = window.setInterval(sendTopics, 30_000);
    } catch { useNative(); }
  }
  function pageShow(event: PageTransitionEvent) {
    resuming = event.persisted;
    connect();
  }
  connect();
  const unsubscribe = subscribeSessionChanges(change => {
    if (change === "authenticated") { disconnect(); connect(); }
  });
  document.addEventListener("visibilitychange", onVisibilityChange);
  window.addEventListener("pagehide", disconnect);
  window.addEventListener("pageshow", pageShow);
  return {
    addEventListener(topic: string, handler: EventListener) {
      const existing = listeners.get(topic);
      if (!existing) listeners.set(topic, new Set([handler]));
      else existing.add(handler);
      if (!existing) sendTopics();
      events.addEventListener(topic, handler);
      fallback?.addEventListener(topic, handler);
    },
    removeEventListener(topic: string, handler: EventListener) {
      const existing = listeners.get(topic);
      existing?.delete(handler);
      if (existing?.size === 0) {
        listeners.delete(topic);
        sendTopics();
      }
      events.removeEventListener(topic, handler);
      fallback?.removeEventListener(topic, handler);
    },
    retryNow() {
      if (port) port.postMessage({ retry: true });
      else fallback?.retryNow();
    },
    close() {
      closed = true;
      unsubscribe();
      disconnect();
      document.removeEventListener("visibilitychange", onVisibilityChange);
      window.removeEventListener("pagehide", disconnect);
      window.removeEventListener("pageshow", pageShow);
      listeners.clear();
    },
  };
}
