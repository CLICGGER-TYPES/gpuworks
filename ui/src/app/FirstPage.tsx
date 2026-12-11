import { useEffect, useRef } from "react";
import { Navigate, useLocation, useNavigate } from "react-router-dom";
import { useTranslation } from "react-i18next";
import { useConsoleActions } from "../extensions/featureAccess";
import { useConsoleNavGroups } from "../extensions/shell";
import { Spinner } from "../ui-kit/Spinner";

/**
 * FirstPage is where the console opens, at / and after signing in: the
 * first entry of the side menu, which shows only what the console manifest
 * lets the viewer use (navGroupsFor), so a viewer the server lets read
 * little opens on a page they can read instead of a refusal. Only the core
 * entries count, those that name what they read: an extension's entry
 * filed first in a group is never where the console opens. Choosing the
 * first entry is presentation; what is shown is the server's answer. It
 * waits for the manifest, and opens the dashboard when no core entry
 * shows. A start page chosen without the manifest's answer (it could not
 * be read, or missed its deadline) is provisional: LandingCorrection moves
 * it once an answer comes.
 */
export default function FirstPage() {
  const { t } = useTranslation();
  const { settled, manifest } = useConsoleActions();
  const groups = useConsoleNavGroups();
  // The start page is chosen once: while the chosen page is still loading
  // this stays mounted, and a later answer must not send the viewer
  // anywhere from here (LandingCorrection alone moves a provisional one).
  const chosen = useRef<{ to: string; provisional: boolean }>(undefined);
  if (!settled) return <Spinner label={t("consoleExtension.loading")} />;
  chosen.current ??= { to: firstPageOf(groups) ?? "/dashboard", provisional: manifest.state !== "answered" };
  return <Navigate to={chosen.current.to} replace state={chosen.current.provisional ? PROVISIONAL : undefined} />;
}

const PROVISIONAL = { provisionalLanding: true } as const;

export function firstPageOf(groups: ReturnType<typeof useConsoleNavGroups>): string | undefined {
  return groups.flatMap((group) => group.items).find((item) => item.reads && !item.locked)?.key;
}

/**
 * LandingCorrection moves a provisional start page (FirstPage) to the one
 * the manifest's answer gives, when that answer comes late, as long as the
 * viewer is still on it: following any link leaves the provisional entry
 * of the history behind, and nothing is moved.
 */
export function LandingCorrection() {
  const location = useLocation();
  const navigate = useNavigate();
  const { manifest } = useConsoleActions();
  const groups = useConsoleNavGroups();
  const provisional = (location.state as { provisionalLanding?: boolean } | null)?.provisionalLanding === true;
  useEffect(() => {
    if (provisional && manifest.state === "answered") navigate(firstPageOf(groups) ?? "/dashboard", { replace: true });
  }, [provisional, manifest, groups, navigate]);
  return null;
}
