import { useTranslation } from "react-i18next";
import { leaderChangeSince, type MemoryScope } from "../api/memoryScope";
import { formatClock } from "../i18n/datetime";

/** Displays the server's leader-change origin for a memory-only read (ADR 0120 decision 8). */
export function MemorySinceNote({
  scope,
  className = "m-0 text-label text-fg-muted",
  inline = false,
}: {
  scope?: MemoryScope | null;
  className?: string;
  inline?: boolean;
}) {
  const { t } = useTranslation("consoleBanners");
  const since = leaderChangeSince(scope);
  if (!since) return null;
  const text = t("sinceLeaderChange", { time: formatClock(since) });
  return inline
    ? <span data-part="memory-since" className={className}>{text}</span>
    : <p data-part="memory-since" className={className}>{text}</p>;
}
