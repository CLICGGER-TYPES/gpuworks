import { useEffect, useRef, useState } from "react";
import { useTranslation } from "react-i18next";
import type { Instance } from "../api";
import TimeRangePicker, { type TimeRangeValue } from "../components/TimeRangePicker";
import { Button } from "../components/ui/button";
import { PortalContainerProvider, usePortalContainer } from "../lib/portal-container-context";
import { ConsoleIcon } from "../ui-kit/consoleIcons";
import { Checkbox } from "./DeploymentControls";
import { LogStream } from "./InstanceLogStream";
import { StartupLogExportButton, StartupLogExportStatus } from "./StartupLogExport";
import type { useInstanceEvents } from "./useInstanceEvents";
import type { StartupLogExport } from "./useStartupLogExport";

/** An instance's log with its controls, which can fill the screen. */
export default function InstanceLogs({ inst, live, timeline, runtimeLine, logExport }: {
  inst: Instance; live: boolean; timeline: ReturnType<typeof useInstanceEvents>; runtimeLine?: string; logExport?: StartupLogExport;
}) {
  const { t } = useTranslation("deployments");
  const [follow, setFollow] = useState(true);
  const [wrap, setWrap] = useState(true);
  const [range, setRange] = useState<TimeRangeValue>(null);
  const section = useRef<HTMLElement>(null);
  const [fullscreen, setFullscreen] = useState<HTMLElement | null>(null);
  const outerPortal = usePortalContainer();
  useEffect(() => {
    const changed = () => setFullscreen(document.fullscreenElement === section.current ? section.current : null);
    document.addEventListener("fullscreenchange", changed);
    return () => document.removeEventListener("fullscreenchange", changed);
  }, []);
  // Escape leaves full screen and nothing else: the drawer the log is in, which
  // also closes on it, stays open.
  useEffect(() => {
    if (!fullscreen) return;
    const leave = (event: KeyboardEvent) => {
      if (event.key !== "Escape") return;
      event.stopPropagation();
      if (document.fullscreenElement) document.exitFullscreen().catch(() => {});
    };
    document.addEventListener("keydown", leave, true);
    return () => document.removeEventListener("keydown", leave, true);
  }, [fullscreen]);
  // The section itself goes full screen, so the stream stays connected and
  // the log keeps its place. A refusal leaves the page as it is.
  const toggleFullscreen = () => (fullscreen ? document.exitFullscreen() : section.current!.requestFullscreen()).catch(() => {});
  const ScreenIcon = fullscreen ? ConsoleIcon.exitFullscreen : ConsoleIcon.fullscreen;
  return (
    <PortalContainerProvider value={fullscreen ?? outerPortal}>
      <section ref={section} className="deployment-logs" aria-label={t("instance.tab.logs")}>
        <header className="deployment-log-toolbar">
          <h4 className="deployment-section-title">{t("instance.tab.logs")}</h4>
          <div className="deployment-log-controls">
            <TimeRangePicker deploymentDetail value={range} onChange={setRange} size="small" className="deployment-log-range"
              liveLabel={live ? t("timeRange.live") : t("timeRange.recent")} />
            <Checkbox checked={follow} onChange={(e) => setFollow(e.target.checked)}>
              {t("instance.followLogs")}
            </Checkbox>
            <Checkbox checked={wrap} onChange={(e) => setWrap(e.target.checked)}>
              {t("instance.wrapLogs")}
            </Checkbox>
            {logExport && <StartupLogExportButton logExport={logExport} />}
            {document.fullscreenEnabled && (
              <Button size="sm" variant="ghost" iconOnly onClick={() => void toggleFullscreen()}
                aria-label={t(fullscreen ? "instance.exitFullscreen" : "instance.fullscreen")}
                title={t(fullscreen ? "instance.exitFullscreen" : "instance.fullscreen")}>
                <ScreenIcon size={16} />
              </Button>
            )}
          </div>
        </header>
        {logExport && <StartupLogExportStatus logExport={logExport} />}
        <LogStream uuid={inst.uuid} live={live} follow={follow} wrap={wrap} range={range} timeline={timeline} runtimeLine={runtimeLine} />
      </section>
    </PortalContainerProvider>
  );
}
