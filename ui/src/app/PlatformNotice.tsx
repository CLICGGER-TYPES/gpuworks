import { Link, useLocation } from "react-router-dom";
import { useTranslation } from "react-i18next";
import { Notice } from "../ui-kit/Notice";
import { productMessageText } from "../apiError";
import type { ConsolePlatform } from "../consoleManifest";
import { useConsolePlatform } from "../extensions/featureAccess";

/** consolePath is link when it is a path of this console, else undefined. */
export function consolePath(link: string | undefined): string | undefined {
  return link && link.startsWith("/") && !link.startsWith("//") ? link : undefined;
}

/**
 * opensPage reports whether a console link (its query aside) is the page at
 * pathname. Given the address's fragment too, a link that names a fragment
 * opens the page only at that fragment: /settings#acme is one category of
 * the settings page, not every one.
 */
export function opensPage(link: string | undefined, pathname: string, hash?: string): boolean {
  const path = consolePath(link);
  if (path === undefined || trimSlash(path.replace(/[?#].*$/, "")) !== trimSlash(pathname)) return false;
  const fragment = path.includes("#") ? path.slice(path.indexOf("#")) : "";
  return hash === undefined || fragment === "" || fragment === hash;
}

const trimSlash = (path: string) => (path.length > 1 ? path.replace(/\/+$/, "") : path);

/** platformNoticeShown reports whether the limit is stated above the page at pathname: on every page but the one that lifts it. */
export function platformNoticeShown(platform: ConsolePlatform | undefined, pathname: string, hash?: string): platform is ConsolePlatform {
  return platform !== undefined && !opensPage(platform.link, pathname, hash);
}

/**
 * PlatformNotice states the limit on the whole server (GET
 * /api/v1/console/manifest, platform) above every page but the one that
 * lifts it: what is refused, and a control that opens that page when the
 * server names one for this user. Every limit serves reads, so the pages
 * show under it; a server that refuses growth serves every feature too, and
 * answers what it refuses with its code. The server decides and enforces
 * the limit.
 */
export default function PlatformNotice() {
  const { t } = useTranslation();
  const { pathname, hash } = useLocation();
  const { platform } = useConsolePlatform();
  if (!platformNoticeShown(platform, pathname, hash)) return null;
  const path = consolePath(platform.link);
  const label = platform.action ? productMessageText(t, platform.action) : t("consoleBanners.details");
  const control = "text-label font-medium underline underline-offset-2";
  return (
    <Notice
      role={platform.access === "locked" ? "alert" : "status"}
      tone={platform.access === "locked" ? "danger" : "warning"}
      title={productMessageText(t, platform.message)}
      action={path
        ? <Link className={control} to={path}>{label}</Link>
        : platform.link ? <a className={control} href={platform.link} target="_blank" rel="noopener noreferrer">{label}</a> : undefined}
    />
  );
}
