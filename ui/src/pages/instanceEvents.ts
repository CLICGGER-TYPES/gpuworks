import type { TFunction } from "i18next";

import type { InstanceEvent, ScheduleMessage } from "../api";
import { isNodeReplacementEvent, nodeReplacementEventText } from "./nodeReplacementEvents.ts";
import { automationEventText, isAutomationEvent, type DeploymentLabel } from "./automationEvents.ts";
import { isOperatorEvent, operatorEventText } from "./operatorEvents.ts";
import { stateLabel } from "./state.ts";
import { formatBytes as formatSize } from "../format";
import { storageStateLabel } from "../storageDisplay";
import { attemptFailureText, isProductMessage, runtimeFailureText } from "../runtimeFailure";
import { reasonWithFirst, scheduleText } from "./deploy/deploySchedule";
import { productMessageText } from "../apiError";

export const instanceEventCodes = [
  "INSTANCE_CREATED",
  "INSTANCE_STATE_CHANGED",
  "INSTANCE_STATUS_UPDATED",
  "INSTANCE_SLEEP_RESULT",
  "INSTANCE_REMOVED",
  "INSTANCE_EARLIER_ATTEMPT_ENDED",
] as const;

const knownInstanceEventCodes = new Set<string>(instanceEventCodes);

/**
 * Deployment lifecycle timeline entries: the server's own PD handoff check on
 * a prefill instance (ADR 0028), an operator's restart of the deployment or
 * of one replica, an edit of its configuration, the server storing its
 * priority scheduling off where the launch never ran with it, a change of its dGPU memory
 * limit, a template component the create downloads into a shared storage
 * (ADR 0062), a replica giving up
 * after its retry budget or being retried (ADR 0029) or rebuilt within it, and a rolling restart waiting on a replica that gave
 * up, and the shared storage the deployment reads its weights from becoming
 * unavailable on an instance's node or recovering, and a replica placed below
 * the driver floor of a user's CUDA image because no node met it, and an
 * operator taking the template's current image sources. PD_GROUP_RESTARTED is
 * what restarts wrote before they covered every deployment shape.
 */
export const lifecycleEventCodes = [
  "PD_HANDOFF_VERIFIED",
  "PD_HANDOFF_NOT_RDMA",
  "PD_HANDOFF_FAILED",
  "PD_GROUP_RESTARTED",
  "DEPLOYMENT_RESTARTED",
  "DEPLOYMENT_ROLLING_RESTARTED",
  "DEPLOYMENT_ROLLING_STALLED",
  "DEPLOYMENT_DGPU_QUOTA_CHANGED",
  "DEPLOYMENT_EDITED",
  "DEPLOYMENT_PRIORITY_SCHEDULING_OFF",
  "DEPLOYMENT_COMPONENT_DOWNLOAD",
  "REPLICA_RESTARTED",
  "UNIT_RETRY_EXHAUSTED",
  "PLANNING_MANUAL_GPU_STARTUP",
  "UNIT_RETRIED",
  "REPLICA_REBUILT",
  "STORAGE_UNAVAILABLE",
  "STORAGE_RECOVERED",
  "DEPLOYMENT_DRIVER_BELOW_FLOOR",
  "DEPLOYMENT_IMAGE_SOURCES_REFRESHED",
] as const;

const knownLifecycleEventCodes = new Set<string>(lifecycleEventCodes);

function lifecycleEventText(t: TFunction<"deployments">, tCommon: TFunction<"common">, event: InstanceEvent, code: string): string {
  const bytes = numberParam(event, "bytes");
  const rdmaBytes = numberParam(event, "rdma_bytes");
  const fromBytes = numberParam(event, "from_bytes");
  const toBytes = numberParam(event, "to_bytes");
  const transport = paramText(event, "transport");
  // A rebuild or give-up entry's reason: its failed attempt's coded reason
  // when the entry carries one, else the English message it recorded.
  const reason = attemptFailureText(tCommon, event.params?.failure, paramText(event, "reason"));
  const text = t(`instance.event.${code}`, {
    required_gib: paramText(event, "required_gib"),
    available_gib: paramText(event, "available_gib"),
    transport: transport ? t(`instance.pdTransport.${transport}`, { defaultValue: transport }) : "",
    bytes: bytes != null ? formatSize(bytes, { compact: true }) : "",
    rdmaBytes: rdmaBytes != null ? formatSize(rdmaBytes, { compact: true }) : "",
    from: fromBytes != null ? formatSize(fromBytes, { compact: true }) : "",
    to: toBytes != null ? formatSize(toBytes, { compact: true }) : "",
    reason,
    what: paramText(event, "what"),
    instances: numberParam(event, "instances") ?? "",
    live: numberParam(event, "live") ?? "",
    pending: numberParam(event, "pending") ?? "",
    replicas: numberParam(event, "replicas") ?? "",
    replica: replicaLabel(t, event),
    instance: paramText(event, "instance").slice(0, 8),
    attempts: numberParam(event, "attempts") ?? "",
    attempt: numberParam(event, "attempt") ?? "",
    reasonNote: reason ? t("instance.reasonNote", { reason }) : "",
    storage: paramText(event, "storage"),
    node: paramText(event, "node"),
    image: paramText(event, "image"),
    driver: paramText(event, "driver"),
    minimum_driver: numberParam(event, "minimum_driver") ?? "",
    component: paramText(event, "component"),
    model: paramText(event, "model"),
    fields: paramText(event, "fields"),
    // An entry's own count, else its failed attempts: what a text that names
    // them takes its number form by (one failed attempt, three failed attempts).
    count: numberParam(event, "count") ?? numberParam(event, "attempts") ?? "",
    apply: paramText(event, "apply") ? t(`instance.editApply.${paramText(event, "apply")}`, { defaultValue: paramText(event, "apply") }) : "",
    state: storageStateLabel(t as unknown as TFunction, paramText(event, "state")),
    priorityReason: priorityReasonText(tCommon, event),
    before: paramText(event, "before") || t("instance.imageSourcesNone"),
    after: paramText(event, "after") || t("instance.imageSourcesNone"),
    defaultValue: "",
  });
  return text || event.message?.trim() || code;
}

// priorityReasonText is why the server turned a deployment's priority switch
// off (DEPLOYMENT_PRIORITY_SCHEDULING_OFF): the refusal's own product text,
// from its code and params, as the deploy form shows it.
function priorityReasonText(tCommon: TFunction<"common">, event: InstanceEvent): string {
  const reason = paramText(event, "reason");
  if (!reason) return "";
  const raw = event.params?.reason_params;
  const params = raw && typeof raw === "object" && !Array.isArray(raw) ? (raw as Record<string, unknown>) : {};
  return tCommon(`apiError.${reason}`, { ...params, defaultValue: reason });
}

// replicaLabel names the replica an event is about: its number, and on a PD
// deployment its role too, since prefill and decode each count from 1.
function replicaLabel(t: TFunction<"deployments">, event: InstanceEvent): string | number {
  const replica = numberParam(event, "replica");
  if (replica == null) return "";
  const role = paramText(event, "role");
  return role ? `${t(`detail.pd.role.${role}`, { defaultValue: role })} ${replica}` : replica;
}

function paramText(event: InstanceEvent, name: string): string {
  const value = event.params?.[name];
  return typeof value === "string" ? value.trim() : "";
}

function numberParam(event: InstanceEvent, name: string): number | undefined {
  const value = event.params?.[name];
  return typeof value === "number" && Number.isFinite(value) ? value : undefined;
}

export function phaseDurationText(event: InstanceEvent, t: TFunction): string {
  const ms = numberParam(event, "prev_duration_ms");
  if (ms == null) return "";
  if (ms < 1000) return t("instance.duration.ms", { value: Math.max(0, Math.round(ms)) });
  const seconds = ms / 1000;
  if (seconds < 90) return t("instance.duration.seconds", { value: seconds < 10 ? seconds.toFixed(1) : Math.round(seconds) });
  const minutes = Math.floor(seconds / 60);
  return t("instance.duration.minutes", { minutes, seconds: Math.round(seconds - minutes * 60) });
}

export function phaseTransferSize(event: InstanceEvent): string {
  const bytes = numberParam(event, "prev_bytes_done");
  return bytes && bytes > 0 ? formatSize(bytes, { compact: true }) : "";
}

/**
 * phaseSummaryText renders what the phase this entry ended actually achieved.
 *
 * A milestone row carries the counters and the elapsed time of the phase before
 * it, because once the instance moves on to the next phase nothing else
 * remembers them. Moved here (formerly InstanceEventTimeline.tsx, deleted
 * alongside the events tab) so the merged log stream's system lines can still
 * say what a folded phase cost, not just that it changed.
 */
export function phaseSummaryText(event: InstanceEvent, t: TFunction): string {
  const phase = paramText(event, "prev_phase");
  const duration = phaseDurationText(event, t);
  if (!phase && !duration) return "";
  const label = phase && t(`instance.phase.${phase}`, { defaultValue: phase });
  const summary = label && duration ? t("instance.phaseSummary.done", { phase: label, duration }) : label || duration;
  const size = phaseTransferSize(event);
  const rate = numberParam(event, "prev_rate_bps");
  const transfer = size && rate && rate > 0
    ? t("instance.phaseSummary.transfer", { bytes: size, rate: formatSize(rate, { compact: true }) })
    : size;
  return [summary, transfer].filter(Boolean).join(" · ");
}

function translatedState(tCommon: TFunction<"common">, state: string): string {
  return stateLabel(state, (key) => tCommon(key, { defaultValue: state })).text;
}

function translatedPhase(t: TFunction<"deployments">, phase: string): string {
  if (!phase) return "";
  return t(`instance.phase.${phase}`, { defaultValue: phase });
}

/**
 * Render new code/params events while preserving every historical message.
 * An operator's order names the user who gave it, unless the caller shows the
 * actor in a column of its own (withActor false).
 */
export function instanceEventText(
  t: TFunction<"deployments">,
  tCommon: TFunction<"common">,
  event: InstanceEvent,
  options: { withActor?: boolean; deploymentLabel?: DeploymentLabel } = {},
): string {
  const text = eventBodyText(t, tCommon, event, options.deploymentLabel);
  const actor = paramText(event, "actor");
  return actor && options.withActor !== false ? text + t("instance.actorNote", { actor }) : text;
}

// unschedulableEventText words the scheduler's refusal to place a
// deployment with the reason it gave (params.scheduler, a code and params,
// rendered as the placement status renders it: the refusal a pool_no_fit
// names is rendered into it); "" when the entry carries no reason.
function unschedulableEventText(t: TFunction<"deployments">, event: InstanceEvent): string {
  const reason = event.params?.scheduler;
  if (!reason || typeof reason !== "object") return "";
  const tDeploy = ((key: string, options: Record<string, unknown> = {}) => t(key, { ns: "deploy", ...options })) as unknown as TFunction<"deploy">;
  const render = (value: ScheduleMessage) => scheduleText(tDeploy, value);
  const why = render(reasonWithFirst(reason as ScheduleMessage, (first) => render(first).replace(/[。.]$/, "")));
  return why ? t("instance.event.DEPLOYMENT_UNSCHEDULABLE", { reason: why }) : "";
}

// scheduleActionText words a timeline code this file has no sentence for -
// a schedule entry such as DEPLOYMENT_UNSCHEDULABLE - by the name the
// scheduling history gives the same code, so a timeline never shows a bare
// code where a name exists; "" when there is none.
function scheduleActionText(t: TFunction<"deployments">, code: string): string {
  if (!code) return "";
  return t(`history.action.${code}`, { ns: "scheduling", defaultValue: "" });
}

function eventBodyText(
  t: TFunction<"deployments">,
  tCommon: TFunction<"common">,
  event: InstanceEvent,
  deploymentLabel?: DeploymentLabel,
): string {
  const code = event.code?.trim() ?? "";
  if (isOperatorEvent(code)) return operatorEventText(t, event, code);
  if (knownLifecycleEventCodes.has(code)) return lifecycleEventText(t, tCommon, event, code);
  if (isNodeReplacementEvent(code)) return nodeReplacementEventText(t, event, code);
  if (isAutomationEvent(code)) return automationEventText(t, event, code, deploymentLabel);
  if (code === "DEPLOYMENT_UNSCHEDULABLE") return unschedulableEventText(t, event) || scheduleActionText(t, code);
  // A notice about the collection of the instance's log carries the code and
  // parameters of the live log's end, and reads the same.
  if (event.kind === "log") return productMessageText(tCommon, { code, params: event.params, message: event.message?.trim() || code });
  if (!knownInstanceEventCodes.has(code)) return scheduleActionText(t, code) || event.message?.trim() || code;

  const rawState = paramText(event, "state");
  const state = translatedState(tCommon, rawState);
  const key = `instance.event.${code}`;
  const level = numberParam(event, "level") ?? numberParam(event, "actual") ?? numberParam(event, "target");
  const result = paramText(event, "result");
  // A container is named by the short form of its ID, as docker ps shows it.
  const container = paramText(event, "container_id").slice(0, 12);
  let text = t(key, { state, result, level: level ?? "", container, defaultValue: "" });
  if (!text || text === key) text = event.message?.trim() || code;

  if (code === "INSTANCE_STATUS_UPDATED") {
    const phase = translatedPhase(t, paramText(event, "phase"));
    if (phase) text += ` [${phase}]`;
  }
  // A failed transition carries its reason as a product message; older
  // events and other transitions have only the English detail.
  const failure = event.params?.failure;
  const detail = isProductMessage(failure) ? runtimeFailureText(tCommon, failure) : paramText(event, "detail");
  if (detail) text += `: ${detail}`;
  return text;
}

export function instanceEventStage(event: InstanceEvent): { phase: string; message: string } | undefined {
  const phase = paramText(event, "phase");
  if (phase) return { phase, message: paramText(event, "detail") };
  if (!event.data) return undefined;
  try {
    const data = JSON.parse(event.data) as { phase?: unknown };
    if (typeof data.phase === "string" && data.phase) {
      return { phase: data.phase, message: event.message?.trim() ?? "" };
    }
  } catch {
    // Historical Data was not required to contain JSON.
  }
  return undefined;
}

/** Return the newest sleep failure after an event-id watermark.
 * A successful result closes older failures, so a stale timeline entry cannot
 * remain visible forever after a later successful order.
 */
export function latestSleepFailure(events: InstanceEvent[], afterID = 0): string | undefined {
  for (const event of events) {
    if (event.id <= afterID) continue;
    if (event.code === "INSTANCE_SLEEP_RESULT") {
      const result = paramText(event, "result");
      if (result === "applied") return undefined;
      if (result === "failed_rollback") return paramText(event, "detail") || event.message?.trim() || undefined;
    }
    const phase = paramText(event, "phase");
    const detail = paramText(event, "detail") || event.message?.trim() || "";
    if (phase === "sleep" && detail) return detail;
  }
  return undefined;
}
