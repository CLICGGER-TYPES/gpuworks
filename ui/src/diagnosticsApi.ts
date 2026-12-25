// Wire types of diagnostics (dto/diagnostics.go): the debug session at
// /api/v1/diagnostics/debug-session and the collections at
// /api/v1/diagnostics/bundles.

export interface DebugSessionLimits {
  default_duration_seconds: number;
  min_duration_seconds: number;
  max_duration_seconds: number;
  default_max_bytes: number;
  max_max_bytes: number;
  node_max_bytes: number;
  request_max_bytes: number;
  keep_days: number;
}

export interface DebugSessionNode {
  uuid: string;
  name: string;
  // collecting, skipped (reason offline / unsupported) or failed.
  state: string;
  reason?: string;
}

export interface DebugSession {
  id: string;
  started_by: string;
  started_at: string;
  until: string;
  max_bytes: number;
  deployment_ids: number[];
  nodes: DebugSessionNode[];
  open: boolean;
  // deadline, size_limit, stopped, leader_change or server_stopped.
  ended?: string;
  ended_at?: string;
  server_log_bytes: number;
  request_bytes: number;
  requests: number;
}

export interface DebugSessionState {
  session: DebugSession | null;
  limits: DebugSessionLimits;
}

export interface DebugSessionStart {
  duration_seconds?: number;
  max_bytes?: number;
  deployment_ids?: number[];
  node_uuids?: string[];
}

/** One part of a collection, as a check: pass (collected whole), warn (cut at
 * its size bound), skip (not read; code says why) or fail. */
export interface DiagnosticsBundleItem {
  id: string;
  path: string;
  status: string;
  code?: string;
  params?: Record<string, unknown>;
  message?: string;
  /** The failed read's own error text. */
  evidence?: string;
  bytes: number;
}

export interface DiagnosticsBundle {
  id: string;
  requested_by: string;
  created_at: string;
  finished_at?: string;
  from: string;
  to: string;
  deployment_ids: number[];
  instance_uuids: string[];
  node_uuids: string[];
  doctor: boolean;
  // running, ready or failed.
  state: string;
  // Why a failed collection failed, when the server knows; error is then
  // its English fallback.
  code?: string;
  params?: Record<string, unknown>;
  error?: string;
  size_bytes: number;
  items: DiagnosticsBundleItem[];
  /** The control-plane member that keeps the collection; absent on a single server. */
  member?: string;
  /** The member left the items out of the list to fit its answer; the archive holds them all. */
  items_omitted?: boolean;
}

export interface DiagnosticsBundlesLimits {
  default_window_seconds: number;
  max_window_seconds: number;
  max_nodes: number;
  max_instances: number;
  keep_days: number;
}

export interface DiagnosticsSuggestedScope {
  window_seconds: number;
  deployment_ids: number[];
  failed_deployment_ids: number[];
  node_uuids: string[];
}

export interface DiagnosticsBundles {
  bundles: DiagnosticsBundle[];
  /** Control-plane members that did not answer; their collections are not listed. */
  unavailable_members?: string[];
  limits: DiagnosticsBundlesLimits;
  /** Server-computed default selection covering recent failures or active deployments; only when asked for. */
  suggested_scope?: DiagnosticsSuggestedScope;
}

export interface DiagnosticsBundleStart {
  from?: string;
  to?: string;
  deployment_ids?: number[];
  instance_uuids?: string[];
  node_uuids?: string[];
  /** The server chooses the window, instances and nodes that cover the deployments' startup. */
  startup?: boolean;
  doctor?: boolean;
}

/** diagnosticsBundleDownloadURL is where a ready collection downloads from. */
export function diagnosticsBundleDownloadURL(id: string): string {
  return `/api/v1/diagnostics/bundles/${encodeURIComponent(id)}/download`;
}
