import { useEffect, useState } from "react";
import { useTranslation } from "react-i18next";
import { useChangeStreamState } from "../api";
import { Notice } from "../ui-kit/Notice";
import { Button } from "../components/ui/button";

// A reconnect that ends within this long is not worth a notice.
const SHOW_AFTER_MS = 1_000;

/**
 * ChangeStreamNotice says, above every page, when the console's change
 * stream has been down for a moment: the page then shows data that no longer
 * updates by itself. The stream reconnects on its own (after the server's
 * Retry-After when it gives one); the action reconnects at once. A leader
 * change is LeaderChangeNotice's.
 */
export default function ChangeStreamNotice() {
  const { t } = useTranslation("consoleBanners");
  const { state, retryNow } = useChangeStreamState();
  const [shown, setShown] = useState(false);
  useEffect(() => {
    if (state === "open") {
      setShown(false);
      return;
    }
    const timer = window.setTimeout(() => setShown(true), SHOW_AFTER_MS);
    return () => window.clearTimeout(timer);
  }, [state]);
  if (!shown) return null;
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
