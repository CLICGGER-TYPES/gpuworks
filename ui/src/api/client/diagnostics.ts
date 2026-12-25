import type { DebugSessionStart, DebugSessionState, DiagnosticsBundle, DiagnosticsBundleStart, DiagnosticsBundles } from "../../diagnosticsApi";
import { getJSON, sendJSON } from "../http";

export const diagnosticsApi = {
  debugSession: () => getJSON<DebugSessionState>("/api/v1/diagnostics/debug-session"),
  startDebugSession: (body: DebugSessionStart) => sendJSON<DebugSessionState>("POST", "/api/v1/diagnostics/debug-session", body),
  stopDebugSession: () => sendJSON<DebugSessionState>("DELETE", "/api/v1/diagnostics/debug-session"),
  diagnosticsBundles: () => getJSON<DiagnosticsBundles>("/api/v1/diagnostics/bundles"),
  /** The server's default selection for a new collection; asked once, not with the polled list. */
  diagnosticsSuggestedScope: () => getJSON<DiagnosticsBundles>("/api/v1/diagnostics/bundles?include=suggested_scope").then((v) => v.suggested_scope),
  diagnosticsBundle: (id: string) => getJSON<DiagnosticsBundle>(`/api/v1/diagnostics/bundles/${encodeURIComponent(id)}`),
  startDiagnosticsBundle: (body: DiagnosticsBundleStart) => sendJSON<DiagnosticsBundle>("POST", "/api/v1/diagnostics/bundles", body),
};
