import { useTranslation } from "react-i18next";
import { Button } from "../components/ui/button";
import { Tooltip } from "../components/ui/tooltip";
import { useIsAdmin } from "../components/useIsAdmin";
import { ConsoleIcon } from "../ui-kit/consoleIcons";
import { Notice } from "../ui-kit/Notice";
import type { StartupLogExport } from "./useStartupLogExport";

/** Starts the export; collecting diagnostics is an administrator's action. */
export function StartupLogExportButton({ logExport }: { logExport: StartupLogExport }) {
  const { t } = useTranslation("deployments");
  const isAdmin = useIsAdmin();
  const collecting = logExport.state.phase === "collecting";
  return (
    <Tooltip content={t(isAdmin ? "logExport.contents" : "logExport.adminOnly")}>
      <span>
        <Button size="sm" variant="tertiary" leadingIcon={ConsoleIcon.download} disabled={!isAdmin || collecting} loading={collecting}
          onClick={() => void logExport.start()}>
          {t("logExport.action")}
        </Button>
      </span>
    </Tooltip>
  );
}

/** What became of the export, in the page: a toast is not shown over a log in full screen. */
export function StartupLogExportStatus({ logExport: { state } }: { logExport: StartupLogExport }) {
  const { t } = useTranslation("deployments");
  if (state.phase === "idle") return null;
  if (state.phase === "failed") return <Notice tone="danger" role="alert" className="mb-2" title={t("logExport.failed")}>{state.reason}</Notice>;
  return (
    <p role="status" className="m-0 mb-2 text-label text-fg-muted">
      {state.phase === "collecting" ? t("logExport.wait") : <>
        {t("logExport.ready")}{" "}
        {state.missing > 0 && <>{t("logExport.missing", { count: state.missing })}{" "}</>}
        <a href={state.url} download className="text-fg-brand underline underline-offset-2">{t("logExport.again")}</a>
      </>}
    </p>
  );
}
