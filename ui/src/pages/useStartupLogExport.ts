import { useEffect, useRef, useState } from "react";
import type { TFunction } from "i18next";
import { useTranslation } from "react-i18next";
import { api } from "../api";
import { APIError, apiErrorText, productMessageText } from "../apiError";
import { diagnosticsBundleDownloadURL, type DiagnosticsBundle } from "../diagnosticsApi";
import { startDownload } from "./storage/storageBrowse";

export type StartupLogExportState =
  | { phase: "idle" }
  | { phase: "collecting" }
  // missing is how many parts of the collection could not be read (an offline node's log).
  | { phase: "ready"; url: string; missing: number }
  | { phase: "failed"; reason: string };

export interface StartupLogExport {
  state: StartupLogExportState;
  start: () => Promise<void>;
}

const POLL_MS = 2000;

/**
 * useStartupLogExport collects what a deployment's startup left behind (the
 * server chooses the time range, instances and nodes) and downloads the
 * archive once it is ready. The collection runs on the server: leaving the
 * page ends only the wait, and the archive stays in Settings › Diagnostics.
 */
export function useStartupLogExport(deploymentID: number): StartupLogExport {
  const { t: tCommon } = useTranslation("common");
  const [state, setState] = useState<StartupLogExportState>({ phase: "idle" });
  const mounted = useRef(true);
  useEffect(() => {
    mounted.current = true;
    return () => { mounted.current = false; };
  }, []);

  const start = async () => {
    setState({ phase: "collecting" });
    try {
      const { id } = await api.startDiagnosticsBundle({ deployment_ids: [deploymentID], startup: true });
      const bundle = await finished(id, () => mounted.current);
      if (!bundle) return;
      if (bundle.state !== "ready") {
        setState({ phase: "failed", reason: failureText(tCommon, bundle) });
        return;
      }
      const url = diagnosticsBundleDownloadURL(id);
      startDownload(url);
      setState({ phase: "ready", url, missing: bundle.items.filter((item) => item.status === "skip" || item.status === "fail").length });
    } catch (error) {
      if (mounted.current) setState({ phase: "failed", reason: apiErrorText(tCommon, error) });
    }
  };
  return { state, start };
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
