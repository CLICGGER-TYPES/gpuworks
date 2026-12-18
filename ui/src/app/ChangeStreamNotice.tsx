import { useEffect, useState } from "react";
import { useTranslation } from "react-i18next";
import { leaderChangeSince, useChangeStreamState } from "../api";
import { formatClock } from "../i18n/datetime";
import { Notice } from "../ui-kit/Notice";
import { Button } from "../components/ui/button";

// A reconnect that ends within this long is not worth a notice.
const SHOW_AFTER_MS = 1_000;
const ACK_STORAGE_KEY = "gpuworks.change-stream-since-ack";

function readAcknowledgedSince(): string | null {
  try {
    return window.sessionStorage.getItem(ACK_STORAGE_KEY);
  } catch {
    return null;
  }
}

function saveAcknowledgedSince(since: string) {
  try {
    window.sessionStorage.setItem(ACK_STORAGE_KEY, since);
  } catch {
    /* Stay dismissed in memory for this visit. */
  }
}

/**
 * ChangeStreamNotice says, above every page, when the console's change
 * stream has been down for a moment: the page then shows data that no longer
 * updates by itself. The stream reconnects on its own (after the server's
 * Retry-After when it gives one); the action reconnects at once.
 *
 * On a control-plane cluster, when the stream opens on a leadership term and
 * sends its start time, the notice also marks that live updates begin at the
 * leader change until the user acknowledges that term's timestamp.
 */
export default function ChangeStreamNotice() {
  const { t } = useTranslation("consoleBanners");
  const { state, origin, retryNow } = useChangeStreamState();
  const [shown, setShown] = useState(false);
  const [ackedSince, setAckedSince] = useState<string | null>(readAcknowledgedSince);
  useEffect(() => {
    if (state === "open") {
      setShown(false);
      return;
    }
    const timer = window.setTimeout(() => setShown(true), SHOW_AFTER_MS);
    return () => window.clearTimeout(timer);
  }, [state]);
  if (shown) {
    return (
      <Notice
        className="mb-4"
        role="status"
        tone="warning"
        title={t("liveUpdatesDown")}
        action={<Button variant="ghost" size="sm" onClick={retryNow}>{t("reconnectNow")}</Button>}
      />
    );
  }
  const since = state === "open" ? leaderChangeSince(origin) : null;
  if (!since || ackedSince === since) return null;
  const acknowledge = () => {
    setAckedSince(since);
    saveAcknowledgedSince(since);
  };
  return (
    <Notice
      className="mb-4"
      role="status"
      tone="default"
      title={t("liveUpdatesSinceLeaderChange", { time: formatClock(since) })}
      action={<Button variant="ghost" size="sm" onClick={acknowledge}>{t("acknowledge")}</Button>}
    />
  );
}
