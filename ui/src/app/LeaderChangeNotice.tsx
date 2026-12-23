import { useTranslation } from "react-i18next";
import { leaderChangeSince, useChangeStreamState, useEvents } from "../api";
import { Button } from "../components/ui/button";
import { useBannerAck } from "../extensions/bannerAck";
import { useLeaderChangeRaised } from "../extensions/featureAccess";
import { formatClock } from "../i18n/datetime";
import { leaderChangeCheck, leaderChangeReason } from "../leaderChange";
import { Notice } from "../ui-kit/Notice";
import { neighbourOutside } from "./ConsoleBanners";

/** The notice needs the change stream open and its first frame, not its events. */
const ignoreEvents = () => {};

/**
 * LeaderChangeNotice says, above every page, that the control plane's leader
 * changed without anyone asking for it: when, from which member to which, why,
 * what it means and what to check. The server decides which changes are worth
 * it, and for how long, in the console manifest, and sends the latest on the
 * change stream's first frame (ADR 0120 decision 8). Acknowledging hides that
 * one change for the viewer; the next one shows again. Settings keep the
 * latest change (LeaderSinceRow). Without a change to raise, and so always on
 * a single server, it opens no stream.
 */
export default function LeaderChangeNotice() {
  return useLeaderChangeRaised() ? <RaisedLeaderChange /> : null;
}

/**
 * RaisedLeaderChange keeps the stream open itself: some pages listen to
 * nothing, and moving between pages must not take the notice away and bring
 * it back.
 */
function RaisedLeaderChange() {
  const { t } = useTranslation("leaderChange");
  useEvents("node", ignoreEvents);
  const { origin } = useChangeStreamState();
  const ack = useBannerAck();
  const change = leaderChangeSince(origin) ? origin?.leader_change : undefined;
  const ackKey = `leader-change.${change?.at}`;
  if (!change?.notice || !ack.ready || ack.acknowledged(ackKey)) return null;
  const acknowledge = (control: HTMLElement) => {
    // The control goes with the notice; focus moves on to what follows it.
    neighbourOutside(control.closest<HTMLElement>("[data-slot=alert]") ?? control)?.focus();
    ack.acknowledge(ackKey);
  };
  return (
    <Notice
      className="mb-4"
      role="status"
      tone="warning"
      title={t("notice", { time: formatClock(change.at), reason: leaderChangeReason(t, change) })}
      action={<Button variant="ghost" size="sm" onClick={(event) => acknowledge(event.currentTarget)}>{t("consoleBanners:acknowledge")}</Button>}
    >
      <div>{t("meaning")}</div>
      <div>{leaderChangeCheck(t, change)}</div>
    </Notice>
  );
}
