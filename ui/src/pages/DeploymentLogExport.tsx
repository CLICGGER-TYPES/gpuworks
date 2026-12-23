import { useRef, useState } from "react";
import type { TFunction } from "i18next";
import { useTranslation } from "react-i18next";
import { CustomRangePicker } from "../components/TimeRangePicker";
import { Button } from "../components/ui/button";
import { DropdownContent, DropdownMenu, DropdownTrigger } from "../components/ui/dropdown";
import { MenuItem } from "../components/ui/menu-item";
import { Popover, PopoverContent, PopoverTitle } from "../components/ui/popover";
import { Tooltip } from "../components/ui/tooltip";
import { useIsAdmin } from "../components/useIsAdmin";
import { PortalContainerProvider } from "../lib/portal-container-context";
import { QUICK_RANGES, type TimeRangeSelection } from "../timeRange";
import { ConsoleIcon } from "../ui-kit/consoleIcons";
import { Notice } from "../ui-kit/Notice";
import type { DeploymentLogExport } from "./useDeploymentLogExport";

// The longest time one collection covers (the server's MaxBundleWindow).
const MAX_DAYS = 7;
const EXPORT_RANGES = QUICK_RANGES.filter((range) => range.ms <= MAX_DAYS * 24 * 60 * 60 * 1000);

/** Chooses the time to export and starts it; collecting diagnostics is an administrator's action. */
export function DeploymentLogExportButton({ logExport }: { logExport: DeploymentLogExport }) {
  const { t } = useTranslation("deployments");
  const isAdmin = useIsAdmin();
  const trigger = useRef<HTMLButtonElement>(null);
  const [choosing, setChoosing] = useState(false);
  const collecting = logExport.state.phase === "collecting";
  const button = (
    <Button ref={trigger} size="sm" variant="tertiary" leadingIcon={ConsoleIcon.download} trailingIcon={ConsoleIcon.chevronDown}
      disabled={!isAdmin || collecting} loading={collecting}>
      {t("logExport.action")}
    </Button>
  );
  if (!isAdmin) return <Tooltip content={t("logExport.adminOnly")}><span>{button}</span></Tooltip>;
  return (
    <>
      <DropdownMenu>
        <DropdownTrigger render={button} />
        <DropdownContent align="end">
          <MenuItem index={0} label={t("logExport.sinceAtMost", { since: sinceName(t, logExport), days: MAX_DAYS })} onSelect={() => void logExport.start(null)} />
          {EXPORT_RANGES.map((range, index) => (
            <MenuItem key={range.key} index={index + 1} label={t("logExport.last", { range: t(range.labelKey) })}
              onSelect={() => void logExport.start({ kind: "quick", key: range.key })} />
          ))}
          <MenuItem index={EXPORT_RANGES.length + 1} label={t("logExport.custom")} onSelect={() => setChoosing(true)} />
        </DropdownContent>
      </DropdownMenu>
      <Popover open={choosing} onOpenChange={setChoosing}>
        <PopoverContent anchor={trigger} align="end" className="max-w-[min(92vw,36rem)]">
          <CustomExport onExport={(range) => { setChoosing(false); void logExport.start(range); }} />
        </PopoverContent>
      </Popover>
    </>
  );
}

function sinceName(t: TFunction<"deployments">, { since }: DeploymentLogExport) {
  return t(since === "instance" ? "logExport.sinceInstance" : "logExport.sinceDeployment");
}

/** Any other time: its start and end, then the export. */
function CustomExport({ onExport }: { onExport: (range: TimeRangeSelection) => void }) {
  const { t } = useTranslation("deployments");
  const [range, setRange] = useState<TimeRangeSelection | null>(null);
  // The calendar opens inside the panel, so that choosing a day does not count
  // as leaving the panel, which would close it.
  const [panel, setPanel] = useState<HTMLElement | null>(null);
  return (
    <div ref={setPanel} className="flex flex-col gap-2">
      <PopoverTitle>{t("logExport.customTitle", { days: MAX_DAYS })}</PopoverTitle>
      <div className="flex flex-wrap items-center gap-2">
        <PortalContainerProvider value={panel}>
          <CustomRangePicker value={range} onChange={setRange} maxDays={MAX_DAYS} />
        </PortalContainerProvider>
        <Button size="md" disabled={!range} onClick={() => { if (range) onExport(range); }}>{t("logExport.start")}</Button>
      </div>
    </div>
  );
}

/** What became of the export, in the page: a toast is not shown over a log in full screen. */
export function DeploymentLogExportStatus({ logExport }: { logExport: DeploymentLogExport }) {
  const { t } = useTranslation("deployments");
  const { state } = logExport;
  if (state.phase === "idle") return null;
  if (state.phase === "failed") return <Notice tone="danger" role="alert" className="mb-2" title={t("logExport.failed")}>{state.reason}</Notice>;
  return (
    <p role="status" className="m-0 mb-2 text-label text-fg-muted">
      {state.phase === "collecting" ? t("logExport.wait") : <>
        {t("logExport.ready")}{" "}
        {state.missing > 0 && <>{t("logExport.missing", { count: state.missing })}{" "}</>}
        {state.gap && <><span className="text-fg-warning">{state.gap.kind === "expired"
          ? t("logExport.gap.expired", { hours: state.gap.keptHours }) : t("logExport.gap.empty", { since: sinceName(t, logExport) })}</span>{" "}</>}
        <a href={state.url} download className="text-fg-brand underline underline-offset-2">{t("logExport.again")}</a>
      </>}
    </p>
  );
}
