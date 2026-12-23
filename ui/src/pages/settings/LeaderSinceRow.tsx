import { useTranslation } from "react-i18next";
import { leaderChangeSince, useChangeStreamState, useEvents } from "../../api";
import { formatTime } from "../../i18n/datetime";
import { leaderChangeReason } from "../../leaderChange";
import { HelpTip } from "../../ui-kit/HelpTip";

/** The change stream is open only while something listens; the row needs its first frame, not its events. */
const ignoreEvents = () => {};

/**
 * LeaderSinceRow says when the control plane's current leader took over and
 * why, planned or not: a label and value for a <dl>. Both are what the server
 * sends on the change stream's first frame (ADR 0120 decision 8), so they
 * follow the next leader change. The time is that of the change the reason is
 * about; the server's term can begin later under the same leadership, and is
 * the time only when no other member led before. Without a term the row is
 * absent.
 */
export default function LeaderSinceRow() {
  const { t } = useTranslation("settings");
  useEvents("node", ignoreEvents);
  const { origin } = useChangeStreamState();
  const since = leaderChangeSince(origin);
  if (!since) return null;
  const change = origin?.leader_change;
  return <>
    <dt><span className="inline-flex items-center gap-1">{t("updates.buildFields.leaderSince")} <HelpTip content={t("updates.buildFields.leaderSinceHelp")} /></span></dt>
    <dd>
      {formatTime(change?.at ?? since)}
      {change && <div className="first-letter:uppercase">{leaderChangeReason(t, change)}</div>}
    </dd>
  </>;
}
