import { useEffect, useRef, useState } from "react";
import type { TFunction } from "i18next";
import { useTranslation } from "react-i18next";
import { api, type Deployment } from "../api";
import { APIError, apiErrorText, productMessageText } from "../apiError";
import type { TimeRangeValue } from "../components/TimeRangePicker";
import { diagnosticsBundleDownloadURL, type DiagnosticsBundle } from "../diagnosticsApi";
import { resolveRange } from "../timeRange";
import { startDownload } from "./storage/storageBrowse";

// Why instance logs the reader may look for are not in the archive: they are
// older than the server keeps them, or the chosen time has none.
export type LogGap = { kind: "expired"; keptHours: number } | { kind: "empty" };

export type DeploymentLogExportState =
  | { phase: "idle" }
  | { phase: "collecting" }
  // missing is how many parts of the collection could not be read (an offline node's log).
  | { phase: "ready"; url: string; missing: number; gap?: LogGap }
  | { phase: "failed"; reason: string };

export interface DeploymentLogExport {
  state: DeploymentLogExportState;
  /** What the export without a given time begins with: the instances, or the deployment while it has none. */
  since: "instance" | "deployment";
  /** Exports the given time; null is since the startup, which the server dates. */
  start: (range: TimeRangeValue) => Promise<void>;
}

const POLL_MS = 2000;

/**
 * useDeploymentLogExport collects a deployment's logs with the related records
 * (the server chooses the instances, removed ones included, and the nodes) and
 * downloads the archive once it is ready. The collection runs on the server:
 * leaving the page ends only the wait, and the archive stays in Settings ›
 * Diagnostics.
 */
export function useDeploymentLogExport(dep: Pick<Deployment, "id" | "created_at" | "instances">): DeploymentLogExport {
  const { t: tCommon } = useTranslation("common");
  const [state, setState] = useState<DeploymentLogExportState>({ phase: "idle" });
  const mounted = useRef(true);
  useEffect(() => {
    mounted.current = true;
    return () => { mounted.current = false; };
  }, []);

  const start = async (range: TimeRangeValue) => {
    setState({ phase: "collecting" });
    try {
      const { id } = await api.startDiagnosticsBundle({ deployment_ids: [dep.id], startup: true, ...bounds(range) });
      const bundle = await finished(id, () => mounted.current);
      if (!bundle) return;
      if (bundle.state !== "ready") {
        setState({ phase: "failed", reason: failureText(tCommon, bundle) });
        return;
      }
      const url = diagnosticsBundleDownloadURL(id);
      startDownload(url);
      const missing = bundle.items.filter((item) => item.status === "skip" || item.status === "fail").length;
      const gap = await logGap(bundle, range, dep.created_at);
      if (mounted.current) setState({ phase: "ready", url, missing, gap });
    } catch (error) {
      if (mounted.current) setState({ phase: "failed", reason: apiErrorText(tCommon, error) });
    }
  };
  return { state, since: dep.instances?.length ? "instance" : "deployment", start };
}

function bounds(range: TimeRangeValue) {
  if (!range) return {};
  const { startMS, endMS } = resolveRange(range, Date.now());
  return { from: new Date(startMS).toISOString(), to: new Date(endMS).toISOString() };
}

/** What the reader of a finished collection may miss in its instance logs. */
export async function logGap(bundle: Pick<DiagnosticsBundle, "created_at" | "from" | "items">, range: TimeRangeValue, createdAt: string): Promise<LogGap | undefined> {
  const logs = bundle.items.filter((item) => item.path.startsWith("instances/"));
  if (logs.length === 0) return undefined;
  // Without a known retention, say nothing of it rather than guess.
  const keptHours = await api.dataRetention().then((view) => view.value.logs_hours, () => undefined);
  const began = Math.max(Date.parse(bundle.from), Date.parse(createdAt));
  if (keptHours && began < Date.parse(bundle.created_at) - keptHours * 3_600_000) return { kind: "expired", keptHours };
  return range && logs.every((item) => item.status === "pass" && !item.bytes) ? { kind: "empty" } : undefined;
}

/** Waits for the collection to end; undefined once nobody waits for it. */
async function finished(id: string, waiting: () => boolean): Promise<DiagnosticsBundle | undefined> {
  for (;;) {
    await new Promise((resolve) => setTimeout(resolve, POLL_MS));
    if (!waiting()) return undefined;
    try {
      const bundle = await api.diagnosticsBundle(id);
      if (!waiting()) return undefined;
      if (bundle.state !== "running") return bundle;
    } catch (error) {
      // A read that did not reach the server, or that it could not answer
      // now, says nothing about the collection: ask again.
      if (error instanceof APIError && error.status >= 400 && error.status < 500) throw error;
    }
  }
}

function failureText(tCommon: TFunction<"common">, bundle: DiagnosticsBundle): string {
  return bundle.code ? productMessageText(tCommon, { code: bundle.code, params: bundle.params, message: bundle.error ?? "" }) : bundle.error ?? "";
}
