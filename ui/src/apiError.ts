import { acceleratorMessageParams, hostRequirement } from "./acceleratorMessages";
import { countLimitDimensionText } from "./countLimitText";
import { formatBytes } from "./format";
import { notifySessionExpired } from "./session";
import { CLUSTER_UPGRADE_CODE, notifyClusterUpgrade } from "./clusterUpgrade";
import { diagnosticReport, type DiagnosticReport } from "./diagnosticChecks";
import type { TFunction } from "i18next";
import { memoryContractHintNote, placementRefusalText } from "./pages/deploy/deploySchedule";
import { startupRankLabel } from "./pages/deploy/startupRank";
import { durationText } from "./pages/durationText";

export interface APIErrorPayload {
  error?: string;
  message?: string;
  code?: string;
  params?: Record<string, unknown>;
  diagnostics?: DiagnosticReport;
}

export type APIErrorTranslator = (key: string, options: Record<string, unknown>) => string;

export class APIError extends Error {
  readonly code: string;
  readonly params?: Record<string, unknown>;
  readonly fallback: string;
  readonly status: number;
  readonly diagnostics?: DiagnosticReport;
  readonly requestId?: string;
  readonly body?: Record<string, unknown>;

  constructor(code: string, params: Record<string, unknown> | undefined, fallback: string, status: number, diagnostics?: DiagnosticReport, requestId?: string, body?: Record<string, unknown>) {
    super(fallback || code);
    this.name = "APIError";
    this.code = code;
    this.params = params;
    this.fallback = fallback;
    this.status = status;
    this.diagnostics = diagnostics;
    this.requestId = requestId;
    this.body = body;
  }
}

/** The codes the server gives an error that has no code of its own: one per
 * HTTP status category (internal/server/messages/http.go, whose test keeps
 * this list equal to the server's). Such a code names only the category; the
 * English error text holds the detail. */
export const GENERIC_API_ERROR_CODES = [
  "BAD_REQUEST", "UNAUTHORIZED", "FORBIDDEN", "NOT_FOUND", "METHOD_NOT_ALLOWED", "REQUEST_TIMEOUT",
  "CONFLICT", "GONE", "REQUEST_TOO_LARGE", "UNSUPPORTED_MEDIA_TYPE", "RANGE_NOT_SATISFIABLE", "UNPROCESSABLE",
  "FAILED_DEPENDENCY", "TOO_MANY_REQUESTS", "INTERNAL_ERROR", "NOT_IMPLEMENTED", "BAD_GATEWAY",
  "SERVICE_UNAVAILABLE", "GATEWAY_TIMEOUT", "INSUFFICIENT_STORAGE",
] as const;

const genericCodes: ReadonlySet<string> = new Set(GENERIC_API_ERROR_CODES);

export function isGenericAPIErrorCode(code: string): boolean {
  return genericCodes.has(code);
}

// The command boxes whose FIELD_INVALID is the argument-text parser's
// refusal (deploy.ParseCommandDisplay names them in params.field).
// FIELD_INVALID is generic: a reason on any other field is not one of
// argument text's, even when the word is the same.
const ARGV_TEXT_FIELDS = new Set(["container_overrides.cmd_display", "container_overrides.entrypoint_display"]);

function argvTextRefusal(code: string, params: Record<string, unknown>): boolean {
  return code === "EXTRA_ARGS_INVALID" || (code === "FIELD_INVALID" && ARGV_TEXT_FIELDS.has(String(params.field ?? "")));
}

export function apiErrorText(t: APIErrorTranslator, error: unknown): string {
  if (!(error instanceof APIError)) return error instanceof Error ? error.message : String(error ?? "");
  if (isGenericAPIErrorCode(error.code)) {
    // The category in the reader's language, then the server's own detail:
    // the category alone would hide what actually went wrong.
    const category = t(`apiError.${error.code}`, { defaultValue: error.code });
    const detail = error.fallback.trim();
    if (!detail) return category;
    return t("apiErrorDetail", { category, detail, defaultValue: `${category}: ${detail}` });
  }
  const params = { ...error.params };
  if (error.code === "WAKE_INSUFFICIENT_GPU_MEMORY" && (params.held_by === "sleepers" || params.held_by === "unknown")) {
    // The server says what keeps the memory; awake occupants are the code's
    // own text, the other two answers have their own words.
    const sleepers = Array.isArray(params.sleepers) ? params.sleepers.map(String) : [];
    return t(`deployments:wakeRefusalError.${String(params.held_by)}`, {
      ...params, sleepers: sleepers.join(t("deployments:wakeRefusalError.listSeparator", { defaultValue: ", " })), defaultValue: error.fallback || error.code,
    });
  }
  if (error.code === "WAKE_YIELD_BLOCKED") {
    const names = Array.isArray(params.occupants) ? params.occupants.map(String).filter(Boolean) : [];
    const otherTenants = typeof params.other_tenants === "number" && params.other_tenants > 0 ? params.other_tenants : 0;
    if (otherTenants > 0) {
      names.push(t("deployments:sleep.otherTenantOccupants", { count: otherTenants, defaultValue: `${otherTenants} deployments of other tenants` }));
    }
    if (names.length > 0) {
      params.occupants = names.join(t("deployments:wakeRefusalError.listSeparator", { defaultValue: ", " }));
    }
  }
  if (error.code === "IMAGE_ARCHIVE_LOAD_FAILED") {
    const reason = String(params.reason ?? "load_failed");
    const fallback = t("apiError.IMAGE_ARCHIVE_LOAD_FAILED", {});
    const fileReason = t(`images:archivePreviewReason.${reason}`, { defaultValue: fallback });
    return t(`images:archiveLoadReason.${reason}`, { defaultValue: fileReason });
  }
  if (error.code === "IMAGE_ARCHIVE_PREVIEW_FAILED") {
    const fallback = t("apiError.IMAGE_ARCHIVE_PREVIEW_FAILED", {});
    return t(`images:archivePreviewReason.${String(params.reason ?? "unreadable")}`, { defaultValue: fallback });
  }
  if (error.code === "SERVER_RELEASE_TOO_OLD_FOR_DATA" && params.marker === "audit") {
    // The code's own text speaks of tenants; marker says which record needs
    // the newer release.
    return t("settings:error.releaseTooOldForAudit", { ...params, defaultValue: error.fallback || error.code });
  }
  if (error.code === "SETTING_REMOVED") {
    const target = params.setting === "default_model_source" ? "modelSource"
      : params.route === "/api/v1/pull/source-rules" ? "sourceRules"
      : params.route === "/api/v1/pull/proxies" ? "proxies"
      : params.route === "/api/v1/pull/credentials" ? "credentials" : undefined;
    if (target) return t(`removedSetting.${target}`, { ...params, defaultValue: error.fallback || error.code });
  }
  if (argvTextRefusal(error.code, params) && typeof params.reason === "string" && params.reason) {
    // Argument text the parser refused: the reason in the reader's language,
    // the server's English detail when the console does not know the reason.
    params.detail = t(`deploy:argvTextReason.${params.reason}`, { defaultValue: String(params.detail ?? params.reason) });
  }
  if ((error.code === "STORAGE_REMOUNT_PROBE_FAILED" || error.code === "STORAGE_REMOUNT_MOUNT_FAILED") && typeof params.reason === "string" && params.reason) {
    // The mount's reason in the words the storage pages use for it.
    params.reason = t(`storageReason.${params.reason}`, { ns: ["common", "storage"], defaultValue: params.reason });
  }
  if (error.code === "PULL_SETTING_INVALID") {
    const field = String(params.field ?? "");
    params.field = t(`pullSettingField.${field}`, { defaultValue: field });
    params.detail = pullSettingErrorDetail(t, error);
  }
  if (error.code === "SLURM_APPLY_FAILED") {
    const step = t(`slurmApplyStep.${String(params.step ?? "")}`, { defaultValue: String(params.step ?? "") });
    params.step = step;
    // A reason is a stable word the console may not know yet: the step says where it failed.
    const reason = String(params.reason ?? "");
    if (reason === "server_unreachable" && typeof params.url === "string" && params.url) {
      // The address the manager node could not reach, and why, when the server says.
      const kind = String(params.kind ?? "") || "other";
      params.kind = t(`slurmApplyKind.${kind}`, { defaultValue: kind });
      params.reason = t("slurmApplyReason.server_unreachable_at", { url: params.url, kind: params.kind, defaultValue: step });
    } else {
      params.reason = reason ? t(`slurmApplyReason.${reason}`, { defaultValue: step }) : t("slurmApplyReason.unknown", {});
    }
  }
  if (error.code === "CLUSTER_STALLS_EXCEED_TIER" && Array.isArray(params.steps)) {
    // The tiers to roll through, in order (ADR 0125).
    params.steps = params.steps.map(String).join(" → ");
  }
  if (error.code === "AI_CONFIRM_ACTIONS_INVALID") {
    // The reason is a stable word; too_many carries the limit.
    const reason = String(params.reason ?? "");
    params.reason = t(`ai:confirmReason.${reason}`, { ...params, defaultValue: reason });
  }
  if (error.code === "PLATFORM_TOKEN_RECOVERABLE_ONLY") {
    const scope = String(params.scope ?? "");
    params.scope = t(`apikeys:platform.scopes.${scope}`, { defaultValue: scope });
  }
  if (error.code === "SLURM_APPLY_NOT_APPLICABLE") {
    const reason = String(params.reason ?? "");
    params.reason = t(`slurmApplyNotApplicable.${reason}`, { defaultValue: reason });
  }
  if (error.code === "ACCELERATOR_FEATURE_UNSUPPORTED") {
    return t("acceleratorFeature:unsupported", { ...acceleratorMessageParams(t, params), defaultValue: error.fallback || error.code });
  }
  if (error.code === "ACCELERATOR_RUNTIME_UNSUPPORTED") params.required = hostRequirement(params);
  if (error.code === "UNIT_PLACEMENT_NONE") params.reasons = placementShortfall(t, params);
  if (error.code === "PINNED_GPUS_TOO_FEW" && Array.isArray(params.gpus)) params.gpus = params.gpus.join(", ");
  // A refused deletion lists what still uses the thing by kind, each user
  // {id, name} (ADR 0138): a text that names them reads their names.
  if (error.code === "INFERENCE_TEMPLATE_DEPLOYMENT_REFERENCE" || error.code === "INFERENCE_SPEC_DEPLOYMENT_REFERENCE") {
    params.deployments = referrerNames(params.deployments);
  }
  // The server names the resource by its code (cpu, memory); the reader gets
  // its word.
  if (error.code === "CONTAINER_LIMIT_INVALID") params.resource = t(`deploy:containerLimitName.${String(params.resource)}`, { defaultValue: String(params.resource) });
  // The server names what a count limit counts by its code; the reader
  // gets its word.
  if (error.code === "LIMIT_EXCEEDED") params.dimension = countLimitDimensionText(t, params);
  if (error.code === "DISTRIBUTED_PARALLELISM_UNAVAILABLE") params.reason = distributedRefusal(t, params);
  if (error.code === "DEPLOYMENT_RANK_NEVER_FITS") {
    params.where = startupRankLabel(((key: string, options: Record<string, unknown> = {}) => t(key, { ns: "deploy", ...options })) as unknown as TFunction<"deploy">, params);
    params.reason = distributedRefusal(t, params);
  }
  if (error.code === "BENCHMARK_DATASET_TOO_LARGE") {
    // Sizes for a reader: the same formatter every byte count on the page uses.
    if (typeof params.bytes === "number") params.bytes = formatBytes(params.bytes, { maxUnit: "MiB" });
    if (typeof params.limit === "number") params.limit = formatBytes(params.limit, { maxUnit: "MiB" });
  }
  if (error.code === "SERVER_STORAGE_FULL" && typeof params.path === "string" && typeof params.available_bytes === "number" && typeof params.total_bytes === "number") {
    return t("serverStorageFull.at", { path: params.path, available: formatBytes(params.available_bytes), total: formatBytes(params.total_bytes), defaultValue: error.fallback || error.code });
  }
  if (error.code === "MEMBER_STORAGE_LOW" || error.code === "MEMBER_STORAGE_CRITICAL") {
    if (typeof params.available_bytes === "number") params.available_bytes = formatBytes(params.available_bytes);
    if (typeof params.total_bytes === "number") params.total_bytes = formatBytes(params.total_bytes);
    if (typeof params.required_bytes === "number") params.required_bytes = formatBytes(params.required_bytes);
  }
  if (error.code === "SLEEP_WAKE_IN_FLIGHT" && (typeof params.waited_sec === "number" || typeof params.limit_sec === "number")) {
    // How long the wake has been in flight, when the server could tell, and
    // how long the server lets a wake take before it no longer holds the
    // sleep up.
    const waited = typeof params.waited_sec === "number" ? durationText(t as never, params.waited_sec, "elapsed") : "";
    const limit = typeof params.limit_sec === "number" ? durationText(t as never, params.limit_sec) : "";
    const key = waited && limit ? "waitedLimit" : waited ? "waited" : "limit";
    return t(`deployments:sleepWakeInFlight.${key}`, { waited, limit, defaultValue: error.fallback || error.code });
  }
  if (error.code === "CONTAINER_OOM_KILLED" && typeof params.exit_code !== "number") {
    // A kill for memory seen while the container was still running (a sleep
    // prewarm or a sleep order under a memory limit) has no exit code: the
    // server sends exit_code only for a process that exited, and the text
    // that names a code is used only then.
    return t("deployments:runtimeFailure.oomKilledRunningError", { defaultValue: error.fallback || error.code });
  }
  const key = `apiError.${error.code}`;
  // Deploy-scoped codes must reach this renderer. Direct common lookups in
  // instance events and schedule history still require common translations.
  const text = t(key, { ...params, defaultValue: "" })
    || t(`deploy:${key}`, { ...params, defaultValue: error.fallback || error.code });
  if (error.code === "DEPLOYMENT_NEVER_FITS") {
    // The server decides whether the estimate alone is what refused the node.
    const tDeploy = (key: string, options: Record<string, unknown> = {}) => t(key, { ns: "deploy", ...options });
    return text + memoryContractHintNote(tDeploy as unknown as TFunction<"deploy">, params);
  }
  return text;
}

/** The names of the users a refused deletion lists ({id, name} each), joined
 * for a sentence. */
export function referrerNames(list: unknown): string {
  if (!Array.isArray(list)) return "";
  return list
    .map((item) => (item && typeof item === "object" && typeof (item as { name?: unknown }).name === "string" ? (item as { name: string }).name : ""))
    .filter((name) => name !== "")
    .join(", ");
}

const placementChecks = ["unmet", "cordoned", "offline", "busy", "no_network", "ucx_netlink_hang", "image_driver_too_old"] as const;

// The first few nodes a check left out, as the server names them: those whose
// kernel hangs UCX, or whose driver is below the image's floor.
const placementCheckNames: Partial<Record<(typeof placementChecks)[number], string>> = {
  ucx_netlink_hang: "ucx_netlink_nodes",
  image_driver_too_old: "image_driver_too_old_nodes",
};

function placementNames(params: Record<string, unknown>, check: (typeof placementChecks)[number]): string {
  const key = placementCheckNames[check];
  const names = key ? params[key] : undefined;
  return Array.isArray(names) ? names.filter((name): name is string => typeof name === "string").join(", ") : "";
}

/** The node counts of a placement refusal, joined with " · ": only the checks
 * that left nodes out, then the largest group sharing a network and GPU
 * architecture. busy names the GPUs each node lacks when the server sends
 * per_rank. */
export function placementShortfall(t: APIErrorTranslator, params: Record<string, unknown>): string {
  const parts = placementChecks
    .filter((check) => Number(params[check]) > 0)
    .map((check) => t(`placementShortfall.${check === "busy" && params.per_rank != null ? "busyPerRank" : check}`, { n: params[check], per_rank: params.per_rank, names: placementNames(params, check), minimum_driver: params.minimum_driver }));
  if (params.largest != null) parts.push(t("placementShortfall.largest", { n: params.largest }));
  return parts.join(" · ");
}

/** Why the rank in params.node refused the recommended layouts: one of the
 * recommendation's own reasons, or a scheduler code worded as the deploy form
 * words a node's refusal. The reason's params travel in params.reason_params. */
function distributedRefusal(t: APIErrorTranslator, params: Record<string, unknown>): string {
  const reason = String(params.reason ?? "");
  const reasonParams = typeof params.reason_params === "object" && params.reason_params !== null
    ? params.reason_params as Record<string, unknown> : {};
  const own = t(`distributedRecommendationReason.${reason}`, { ...reasonParams, ns: "deploy", defaultValue: "" });
  if (own && own !== `distributedRecommendationReason.${reason}`) return own;
  const tDeploy = (key: string, options: Record<string, unknown> = {}) => t(key, { ns: "deploy", ...options });
  return placementRefusalText(tDeploy as unknown as TFunction<"deploy">, { code: reason, params: reasonParams });
}

const pullSettingReasons = new Set(["name_required", "name_duplicate", "max_bytes", "nonnegative", "invalid_text", "requirements_invalid"]);

/** Translate semantic validation reasons; old/new unknown reasons stay useful
 * in the current language while their raw diagnostic remains on the error. */
export function pullSettingErrorDetail(t: APIErrorTranslator, error: APIError): string {
  const fallback = t("pullSettingReason.invalid_value", { defaultValue: "Check this setting and try again" });
  const reason = String(error.params?.reason ?? "");
  if (!pullSettingReasons.has(reason)) return fallback;
  return t(`pullSettingReason.${reason}`, { ...error.params, defaultValue: fallback });
}

/** A product message an answer carries (dto.ProductMessage), in the reader's language. */
export interface ProductMessage {
  code: string;
  params?: Record<string, unknown>;
  message: string;
}

export function productMessageText(t: APIErrorTranslator, message: ProductMessage): string {
  return apiErrorText(t, new APIError(message.code, message.params, message.message, 200));
}

// ProxyErrorPage is an HTML page in place of a gpuworks JSON error: a reverse
// proxy, CDN or tunnel in front of the server answered, or replaced the
// server's own answer (Cloudflare does that to a 502 or 504), so the reason
// the server gave is gone.
export class ProxyErrorPage extends Error {
  readonly status: number;

  constructor(status: number, statusText: string) {
    super(`HTTP ${status}${statusText ? ` ${statusText}` : ""}: a reverse proxy or tunnel in front of gpuworks answered with its own error page; the server's reason is not available`);
    this.name = "ProxyErrorPage";
    this.status = status;
  }
}

function looksLikeHTML(response: Response, raw: string): boolean {
  return (response.headers.get("Content-Type") ?? "").toLowerCase().includes("text/html") || /^\s*<(!doctype|html)/i.test(raw);
}

export async function apiResponseError(response: Response, fallback: string): Promise<Error> {
  let raw = "";
  try {
    raw = await response.text();
  } catch {
    // Keep the request/status fallback when a response body cannot be read.
  }
  let payload: APIErrorPayload | undefined;
  if (raw && looksLikeHTML(response, raw)) return new ProxyErrorPage(response.status, response.statusText);
  if (raw) {
    try {
      payload = JSON.parse(raw) as APIErrorPayload;
    } catch {
      // Non-JSON responses remain raw lower-level errors.
    }
  }
  const detail = payload?.error || payload?.message || raw || fallback;
  if (response.status === 401 && payload?.code === "AUTHENTICATION_REQUIRED") notifySessionExpired();
  if (response.status === 503 && payload?.code === CLUSTER_UPGRADE_CODE) notifyClusterUpgrade();
  if (payload?.code) return new APIError(payload.code, payload.params, detail, response.status, diagnosticReport(payload.diagnostics), response.headers.get("X-Request-ID") || undefined, payload as Record<string, unknown>);
  return new Error(detail);
}
