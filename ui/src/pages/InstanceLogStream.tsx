import { logColors, logSurfaceStyle, logEventStyle } from "../theme/terminalTheme";
import { Fragment, useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from "react";
import { Typography } from "antd";
import { useTranslation } from "react-i18next";
import type { TFunction } from "i18next";
import { api, useEventPayload, type InstanceEvent, type LogEntry } from "../api";
import { ansiToSegments, decodeLogEvent, ReplayOverlap } from "./logStream";
import { LIVE_STREAM_NETWORK_RETRY_MS, openLiveStream, type LiveStreamEnd, type LiveStreamState } from "../liveStream";
import { CHANGE_STREAM_IDLE_MS, CHANGE_STREAM_KEEPALIVE_EVENT } from "../events/keepalive";
import { APIError, apiErrorText, apiResponseError, isGenericAPIErrorCode, productMessageText } from "../apiError";
import { formatTimeShort } from "../i18n/datetime";
import { instanceEventText, phaseSummaryText } from "./instanceEvents";
import { mergeLiveSystemLines, mergeSystemLines, type TimelineLine, type TimelineLogInput } from "./instanceTimeline";
import type { EventTimelineState } from "./useInstanceEvents";
import type { TimeRangeValue } from "../components/TimeRangePicker";
import { quickRange } from "../timeRange";
import { createRefreshCoalescer } from "./evaluations/evaluationRefresh";
import { useLogPlace } from "./useLogPlace";

// The persisted viewer's window: 2000 lines matches the upstream tail the
// instance drawer reads (upstream behavior kept through the console rewrite).
const LOG_TAIL_LIMIT = 2000;
// The replay arrives as one burst; this long without a line ends it.
const REPLAY_QUIET_MS = 300;

/**
 * LogStream renders the live (or persisted, once the container has exited -
 * or a history `range` is explicitly selected) log tail for one instance.
 * Instance events - state changes, schedule outcomes, errors - are merged in
 * as system lines rather than living on a separate tab, so the timeline reads
 * as one story instead of two competing ones.
 *
 * Live and non-live merge on different clocks (see instanceTimeline.ts):
 * non-live log lines and events both carry a server/agent timestamp, but a
 * live log line is stamped at receipt while an event is stamped by the
 * server, so the two are never compared directly in live mode. A `range`
 * always means "historical", even on a live instance: history replaces the
 * stream rather than merging with it, matching the deployment metrics chart's
 * own time-range control.
 */
export function LogStream({
  uuid,
  live,
  follow,
  wrap,
  range,
  timeline,
  runtimeLine,
}: {
  uuid: string;
  live: boolean;
  follow: boolean;
  // wrap folds a long line into rows; without it the log scrolls sideways.
  wrap?: boolean;
  range?: TimeRangeValue;
  timeline?: EventTimelineState;
  runtimeLine?: string;
}) {
  const { t } = useTranslation("deployments");
  const { t: tCommon } = useTranslation("common");
  const [lines, setLines] = useState<TimelineLogInput[]>([]);
  const [truncated, setTruncated] = useState(false);
  // A dropped stream and one the server refused for a while are retried
  // (the server's Retry-After decides which refusals pass); any other refusal
  // ends it, and so does an end the server says not to follow again from
  // (the container stopped, or its runtime log reader keeps ending). Each is
  // shown, with the server's reason when it gave one, so a closed stream
  // never looks like an idle one.
  const [streamState, setStreamState] = useState<LiveStreamState>("open");
  const [streamEnd, setStreamEnd] = useState<LiveStreamEnd | undefined>();
  // The server's own reason for refusing the stream, when it named one.
  const [streamRefusal, setStreamRefusal] = useState<APIError | undefined>();
  // The server stopped the stream because the instance's node is offline;
  // held until the stream opens again, across the attempts in between, so
  // the listener for node changes is subscribed once.
  const [nodeOffline, setNodeOffline] = useState(false);
  useEffect(() => setNodeOffline(false), [uuid]);
  // Called once the attempt a node change asked for has its answer.
  const attemptAnswered = useRef<(() => void) | undefined>(undefined);
  const askAgain = useCallback(() => new Promise<void>((resolve) => {
    attemptAnswered.current?.();
    attemptAnswered.current = resolve;
    setStreamAttempt((attempt) => attempt + 1);
  }), []);
  const [streamAttempt, setStreamAttempt] = useState(0);
  const preRef = useRef<HTMLPreElement>(null);
  const recordPlace = useLogPlace(preRef, wrap);
  const uuidRef = useRef(uuid);
  const linesRef = useRef<TimelineLogInput[]>([]);
  linesRef.current = lines;
  const nextLineRef = useRef(0);
  // historical is true whenever the view is not showing the live tail: an
  // explicit range always wins over a live instance (history replaces the
  // stream), and an instance that is not live has nothing else to show.
  const historical = !!range || !live;
  // receivedAt classifies instance events by identity, not by comparing
  // clocks: whichever ids are already known the first time a stream merges
  // are history, and everything first seen after that is live, placed at the
  // moment this component observed it (see mergeLiveSystemLines). Resetting
  // it on each new live stream re-runs that "first merge decides history"
  // rule from scratch for the new session.
  const receivedAtRef = useRef(new Map<number, number>());

  // Persisted path: a selected window (even on a live instance - history
  // replaces the stream), or the recent tail of an exited container.
  useEffect(() => {
    if (!historical) return;
    if (uuidRef.current !== uuid) {
      uuidRef.current = uuid;
      setLines([]);
    }
    let alive = true;
    let retryTimer: number | undefined;
    const toLines = (entries: LogEntry[]): TimelineLogInput[] => {
      // The search API is newest-first; the viewer reads top-to-bottom, so
      // flip to chronological order.
      return entries.slice().reverse().map((entry) => ({ timeMS: entry.time_ms, text: entry.line, level: entry.level }));
    };
    if (range) {
      // A quick range is snapshotted at query time.
      const endMS = range.kind === "custom" ? range.endMS : Date.now();
      const startMS = range.kind === "custom" ? range.startMS : endMS - quickRange(range.key).ms;
      setLines([]);
      setTruncated(false);
      api.logsSearch({ instance: uuid, from: startMS, to: endMS, limit: LOG_TAIL_LIMIT }).then((page) => {
        if (!alive) return;
        setTruncated(!!page.truncated);
        if (page.items.length > 0) setLines(toLines(page.items));
      }).catch(() => {});
      return () => { alive = false; };
    }
    // Once a container exits there is no live tunnel to open. The agent has
    // already shipped its buffered lines to the server log store, so load the
    // chronological tail and keep it visible for post-mortem inspection.
    let retries = 0;
    const loadPersisted = () => {
      api.logsSearch({ instance: uuid, limit: LOG_TAIL_LIMIT }).then((page) => {
        // Preserve lines already received over SSE until the asynchronous
        // log shipper has committed at least one persisted entry.
        if (alive && page.items.length > 0) {
          setTruncated(!!page.truncated);
          setLines(toLines(page.items));
        }
      }).catch(() => {});
      // Log shipping flushes asynchronously as the container exits. Retry
      // briefly so a state update cannot race the final persisted batch.
      if (alive && retries++ < 4) retryTimer = window.setTimeout(loadPersisted, 2000);
    };
    loadPersisted();
    return () => {
      alive = false;
      if (retryTimer !== undefined) window.clearTimeout(retryTimer);
    };
  }, [historical, uuid, range]);

  // Live path: the SSE stream never touches the log store.
  useEffect(() => {
    if (historical) return;
    if (uuidRef.current !== uuid) {
      uuidRef.current = uuid;
      setLines([]);
      linesRef.current = [];
    }
    receivedAtRef.current = new Map();
    let overlap: ReplayOverlap | null = null;
    let quiet: number | undefined;
    // The live SSE frame carries no timestamp of its own; it is stamped at
    // the moment it is received, which is also the clock used for events
    // that arrive during this same session (see mergeLiveSystemLines). It
    // also carries no structured level - only the agent's later
    // classification of the persisted copy does.
    const append = (texts: string[]) => {
      if (!texts.length) return;
      const now = Date.now();
      const added = texts.map((text) => ({ timeMS: now, text, id: nextLineRef.current++ }));
      setLines((prev) => [...prev, ...added].slice(-LOG_TAIL_LIMIT));
    };
    const endReplay = () => {
      window.clearTimeout(quiet);
      quiet = undefined;
      if (overlap) append(overlap.flush());
      overlap = null;
    };
    const stream = openLiveStream({
      url: `/api/v1/instances/${uuid}/logs`,
      connectTimeoutMs: 10_000,
      keepalive: { event: CHANGE_STREAM_KEEPALIVE_EVENT, idleMs: CHANGE_STREAM_IDLE_MS },
      refusedDelay: (refusals, response) => {
        if (!response || (response.status !== 502 && response.status !== 503 && response.status !== 504)) return null;
        return Math.min(6_000, LIVE_STREAM_NETWORK_RETRY_MS * 2 ** (refusals - 1)) * (0.8 + 0.2 * Math.random());
      },
      onOpen: () => {
        endReplay();
        // Every open replays the container's last lines (the agent decides
        // how many); compare them with what is already shown so a reconnect
        // does not repeat them.
        overlap = new ReplayOverlap(linesRef.current.map((line) => line.text));
      },
      onEvent: (event, data) => {
        if (event === CHANGE_STREAM_KEEPALIVE_EVENT) return;
        const text = decodeLogEvent(data);
        if (!overlap?.comparing) {
          append([text]);
          return;
        }
        append(overlap.push(text));
        window.clearTimeout(quiet);
        quiet = overlap.comparing ? window.setTimeout(endReplay, REPLAY_QUIET_MS) : undefined;
      },
      endEvent: "end",
      onState: (state, refusal, end) => {
        setStreamState(state);
        if (state !== "open") setStreamEnd(end);
        setStreamRefusal(undefined);
        const answered = (offline: boolean) => {
          // Only the server saying the node is offline keeps the panel
          // listening for node changes; any other answer ends that.
          setNodeOffline(offline);
          attemptAnswered.current?.();
          attemptAnswered.current = undefined;
        };
        if (!refusal || state !== "failed") {
          answered(false);
          // A refusal for a lost login signs the console out like any other answer.
          if (refusal) void apiResponseError(refusal, "");
          return;
        }
        // A refusal the server gave a reason of its own for is shown with it.
        void apiResponseError(refusal, "").then((err) => {
          const named = refusal.status !== 401 && err instanceof APIError && !isGenericAPIErrorCode(err.code) ? err : undefined;
          setStreamRefusal(named);
          answered(named?.code === "NODE_OFFLINE");
        });
      },
    });
    return () => {
      window.clearTimeout(quiet);
      stream.close();
    };
  }, [historical, uuid, streamAttempt]);

  const events = timeline?.events ?? [];
  const currentOutput = !runtimeLine || range ||
    events.some(event => event.params?.detail === runtimeLine || event.message === runtimeLine) ||
    lines.some(line => line.text === runtimeLine) ? undefined : runtimeLine;
  // receivedAtRef is mutated by the effect above rather than read from state,
  // so recomputing on [lines, events, historical] is sufficient.
  const merged = useMemo(() => {
    if (historical) return mergeSystemLines(lines, events);
    return mergeLiveSystemLines(lines, events, receivedAtRef.current);
  }, [lines, events, historical]);

  useLayoutEffect(() => {
    // When follow is re-enabled, this also snaps the view forward to the
    // newest line instead of waiting for the next log event.
    if (follow && preRef.current) preRef.current.scrollTop = preRef.current.scrollHeight;
    recordPlace();
  }, [merged, follow, currentOutput, recordPlace]);

  const showEventsUnavailable = !!timeline?.error;
  const showEarlierHidden = !!timeline?.hasMore && !showEventsUnavailable;
  const showHistoryHint = !!range && !truncated;
  // truncated is only ever reset inside the historical-path effect above
  // (never by the live path), so a stale true from a previously selected
  // range must not keep the banner up once the view is no longer historical
  // (range cleared back to a still-live instance's tail).
  const showTruncated = historical && truncated;

  return (
    <div className="deployment-log-stream">
      {showHistoryHint && (
        <Typography.Text type="secondary" style={{ display: "block", fontSize: "var(--font-size-body)", margin: "4px 0" }}>
          {t("instance.logsHistoryHint")}
        </Typography.Text>
      )}
      {showTruncated && (
        <Typography.Text type="warning" style={{ display: "block", fontSize: "var(--font-size-body)", margin: "4px 0" }}>
          {t("instance.logsTruncated", { count: LOG_TAIL_LIMIT })}
        </Typography.Text>
      )}
      <pre
        ref={preRef}
        data-wrap={wrap || undefined}
        style={{
          ...logSurfaceStyle,
          padding: 12,
          borderRadius: "var(--radius-md)",
          margin: 0,
          // Full screen gives the log the height that is left (styles.css).
          height: "var(--log-height, max(320px, 60vh))",
          overflowY: "auto",
          fontFamily: "var(--font-mono, ui-monospace, monospace)",
          fontSize: "var(--font-size-body)",
          tabSize: 4,
        }}
      >
        {showEventsUnavailable && (
          <>
            <SystemLine>
              {t("instance.log.eventsUnavailable")}{" "}
              <button
                type="button"
                onClick={timeline?.reload}
                style={{ background: "none", border: "none", color: logColors.info, textDecoration: "underline", cursor: "pointer", font: "inherit", padding: 0 }}
              >
                {t("instance.log.retry")}
              </button>
            </SystemLine>
            {"\n"}
          </>
        )}
        {showEarlierHidden && (
          <>
            <SystemLine>{t("instance.log.earlierEventsHidden")}</SystemLine>
            {"\n"}
          </>
        )}
        {!historical && nodeOffline && (
          <ResumeOnNodeChange ask={askAgain} />
        )}
        {!historical && streamState !== "open" && (
          <>
            <SystemLine>
              {streamStatusText(t, tCommon, streamState, streamEnd, streamRefusal)}
              {(streamState === "failed" || streamState === "ended") && (
                <>
                  {" "}
                  <button
                    type="button"
                    onClick={() => setStreamAttempt((attempt) => attempt + 1)}
                    style={{ background: "none", border: "none", color: logColors.info, textDecoration: "underline", cursor: "pointer", font: "inherit", padding: 0 }}
                  >
                    {t("instance.log.retry")}
                  </button>
                </>
              )}
            </SystemLine>
            {"\n"}
          </>
        )}
        {merged.length ? merged.map((entry, index) => (
          <Fragment key={lineKey(entry, index)}>
            {entry.kind === "log" ? (
              <span style={levelStyle(entry.level)}>
                {historical ? <span style={{ color: logColors.muted }}>[{formatTimeShort(entry.timeMS)}] </span> : null}
                {ansiToSegments(entry.text).map((segment, segmentIndex) => (
                  <span key={segmentIndex} style={segment.style}>{segment.text}</span>
                ))}
              </span>
            ) : (
              <SystemLine>
                [{formatTimeShort(entry.event.created_at)}] [{t("instance.log.systemTag")}] {systemLineText(entry.event, t, tCommon)}
              </SystemLine>
            )}
            {index < merged.length - 1 ? "\n" : null}
          </Fragment>
        )) : !showEventsUnavailable && !showEarlierHidden && !currentOutput ? t(range ? "instance.noLogsInRange" : live ? "instance.waitingLogs" : "instance.noLogs") : null}
        {currentOutput && <>
          {merged.length > 0 && "\n"}
          <span aria-label={t("instance.currentLineAria")}>{currentOutput}</span>
        </>}
      </pre>
    </div>
  );
}

// lineKey keeps a live line's element while the lines before it leave a full
// log, so that a new line does not rewrite every other one.
function lineKey(entry: TimelineLine, index: number): string {
  if (entry.kind === "system") return `system-${entry.event.id}`;
  return entry.id === undefined ? `log-${index}` : `live-${entry.id}`;
}

// levelStyle mutes a persisted line by its classified severity - warn/error
// stand out from ordinary output without needing a legend. Undefined/unknown
// levels (including every live SSE line, which carries none) render with the
// pre's own default color.
function levelStyle(level: string | undefined): React.CSSProperties | undefined {
  switch (level) {
    case "warn": return { color: logColors.warning };
    case "error": return { color: logColors.error };
    default: return undefined;
  }
}

// systemLineText appends what the phase before this milestone cost, when the
// event carries one - the one thing the old events-tab timeline said that a
// bare instanceEventText does not.
function systemLineText(event: InstanceEvent, t: TFunction<"deployments">, tCommon: TFunction<"common">): string {
  const text = instanceEventText(t, tCommon, event);
  const summary = phaseSummaryText(event, t);
  return summary ? `${text} · ${summary}` : text;
}

// NODE_STATE_CHANGE starts the reason of a node event that says a node went
// online or offline (the server's "state:<state>").
const NODE_STATE_CHANGE = "state:";
// SESSION_RESTORED is the reason of the event the console hands a listener
// when it has signed in again (useEventPayload): the changes of the time in
// between were not heard, so the log is asked for once.
const SESSION_RESTORED = "session-restored";
// How long node changes are gathered into one request for the log.
const NODE_CHANGE_QUIET_MS = 1000;

// ResumeOnNodeChange is mounted while the live log is stopped because the
// server said the instance's node is offline. The console's change stream
// says when a node went online or offline (not which node, for every
// account); the log is then asked for once more, and the server answers as
// before if it was another node. A fleet can change state all at once (a
// leader change), so the changes of a quiet interval are one request, and
// those that arrive while a request has no answer yet are one more after it:
// an attempt in flight is never cut for a newer event.
function ResumeOnNodeChange({ ask }: { ask: () => Promise<void> }) {
  const askRef = useRef(ask);
  askRef.current = ask;
  const coalesced = useMemo(() => createRefreshCoalescer(() => askRef.current(), NODE_CHANGE_QUIET_MS), []);
  useEffect(() => () => coalesced.dispose(), [coalesced]);
  useEventPayload("node", (event) => {
    if (event.reason?.startsWith(NODE_STATE_CHANGE) || event.reason === SESSION_RESTORED) coalesced.trigger();
  });
  return null;
}

function SystemLine({ children }: { children: React.ReactNode }) {
  return (
    <span style={logEventStyle}>
      {children}
    </span>
  );
}

// streamStatusText says what the live stream is doing, with the reason the
// server gave for ending it when there is one.
function streamStatusText(t: TFunction<"deployments">, tCommon: TFunction<"common">, state: LiveStreamState, end: LiveStreamEnd | undefined, refusal: APIError | undefined): string {
  if (state === "failed") return refusal ? t("instance.log.streamEnded", { reason: apiErrorText(tCommon, refusal) }) : t("instance.log.streamFailed");
  if (!end) return t("instance.log.streamRetrying");
  const reason = productMessageText(tCommon, { code: end.code, params: end.params, message: end.error });
  return t(state === "ended" ? "instance.log.streamEnded" : "instance.log.streamRetryingBecause", { reason });
}
