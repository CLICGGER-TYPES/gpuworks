import { useEffect, useLayoutEffect, useRef, useState } from "react";
import { useTranslation } from "react-i18next";
import type { Instance } from "../api";
import TimeRangePicker, { type TimeRangeValue } from "../components/TimeRangePicker";
import { Button } from "../components/ui/button";
import { Switch } from "../components/ui/switch";
import { PortalContainerProvider, usePortalContainer } from "../lib/portal-container-context";
import { ConsoleIcon } from "../ui-kit/consoleIcons";
import { Checkbox } from "./DeploymentControls";
import { LogStream } from "./InstanceLogStream";
import { DeploymentLogExportButton, DeploymentLogExportStatus } from "./DeploymentLogExport";
import type { useInstanceEvents } from "./useInstanceEvents";
import type { DeploymentLogExport } from "./useDeploymentLogExport";

// Wrapping is a per-browser preference, like the collapsed menu, so that it holds
// for the next instance too.
const wrapLogsKey = "gpuworks.wrapLogs";

function readWrapLogs() {
  try {
    return localStorage.getItem(wrapLogsKey) !== "0";
  } catch {
    return true;
  }
}

function writeWrapLogs(wrap: boolean) {
  try {
    localStorage.setItem(wrapLogsKey, wrap ? "1" : "0");
  } catch {
    // Storage blocked: the choice lasts until another instance is opened.
  }
}

/** An instance's log with its controls, which can fill the page. */
export default function InstanceLogs({ inst, live, timeline, runtimeLine, logExport }: {
  inst: Instance; live: boolean; timeline: ReturnType<typeof useInstanceEvents>; runtimeLine?: string; logExport?: DeploymentLogExport;
}) {
  const { t } = useTranslation("deployments");
  const [follow, setFollow] = useState(true);
  const [wrap, setWrap] = useState(readWrapLogs);
  const [range, setRange] = useState<TimeRangeValue>(null);
  const section = useRef<HTMLElement>(null);
  const [fullscreen, setFullscreen] = useState<HTMLElement | null>(null);
  const outerPortal = usePortalContainer();
  // The section itself is shown above the page, as a popover, so the stream
  // stays connected and the log keeps its place. The desktop is left alone.
  useLayoutEffect(() => { fullscreen?.showPopover(); }, [fullscreen]);
  // Escape leaves full screen and nothing else: the drawer the log is in, which
  // also closes on it, stays open. An open menu or panel closes first.
  useEffect(() => {
    if (!fullscreen) return;
    const leave = (event: KeyboardEvent) => {
      if (event.key !== "Escape" || fullscreen.querySelector('[aria-haspopup][aria-expanded="true"], [role="dialog"]')) return;
      event.stopPropagation();
      setFullscreen(null);
    };
    document.addEventListener("keydown", leave, true);
    return () => document.removeEventListener("keydown", leave, true);
  }, [fullscreen]);
  const ScreenIcon = fullscreen ? ConsoleIcon.exitFullscreen : ConsoleIcon.fullscreen;
  return (
    <PortalContainerProvider value={fullscreen ?? outerPortal}>
      <section ref={section} popover={fullscreen ? "manual" : undefined} className="deployment-logs" aria-label={t("instance.tab.logs")}>
        <header className="deployment-log-toolbar">
          <h4 className="deployment-section-title">{t("instance.tab.logs")}</h4>
          <div className="deployment-log-controls">
            <TimeRangePicker deploymentDetail value={range} onChange={setRange} size="small" className="deployment-log-range"
              liveLabel={live ? t("timeRange.live") : t("timeRange.recent")} />
            <Checkbox checked={follow} onChange={(e) => setFollow(e.target.checked)}>
              {t("instance.followLogs")}
            </Checkbox>
            <Switch className="p-0" label={t("instance.wrapLogs")} checked={wrap}
              onCheckedChange={(on) => { setWrap(on); writeWrapLogs(on); }} />
            {logExport && <DeploymentLogExportButton logExport={logExport} />}
            {"showPopover" in HTMLElement.prototype && (
              <Button size="sm" variant="ghost" iconOnly onClick={() => setFullscreen(fullscreen ? null : section.current)}
                aria-label={t(fullscreen ? "instance.exitFullscreen" : "instance.fullscreen")}
                title={t(fullscreen ? "instance.exitFullscreen" : "instance.fullscreen")}>
                <ScreenIcon size={16} />
              </Button>
            )}
          </div>
        </header>
        {logExport && <DeploymentLogExportStatus logExport={logExport} />}
        <LogStream uuid={inst.uuid} live={live} follow={follow} wrap={wrap} range={range} timeline={timeline} runtimeLine={runtimeLine} />
      </section>
    </PortalContainerProvider>
  );
}
