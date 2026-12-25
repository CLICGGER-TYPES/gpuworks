import { useEffect, useLayoutEffect, useRef } from "react";
import { Link, useLocation } from "react-router-dom";
import { useTranslation } from "react-i18next";
import { Notice } from "../ui-kit/Notice";
import { productMessageText } from "../apiError";
import { useConsoleBanners, useConsolePlatform } from "../extensions/featureAccess";
import { useBannerAck } from "../extensions/bannerAck";
import { Button } from "../components/ui/button";
import { ConsoleIcon } from "../ui-kit/consoleIcons";
import PlatformNotice, { opensPage, platformNoticeShown } from "./PlatformNotice";

const tones: Record<string, "info" | "warning" | "danger"> = { info: "info", warning: "warning", danger: "danger" };

/**
 * ConsoleBanners shows the server's banners (GET /api/v1/console/manifest)
 * above every page. Which banners exist, for whom and how severe is the
 * server's decision; this only renders them. The manifest read is the one the
 * extension entries share. While the manifest loads, when
 * it has none, or when it cannot be read, nothing is shown: banners are never
 * what a page needs to work. A banner whose link opens the page already shown
 * is left out there: that page states the matter itself. A limit on the whole
 * server (platform) is stated first, by the same rule. A banner the server
 * gives an ack_key offers an acknowledge control; once the viewer uses it, a
 * banner with that key is no longer shown to them (bannerAck.ts).
 */
export default function ConsoleBanners() {
  const { t } = useTranslation();
  const { pathname, hash } = useLocation();
  const ack = useBannerAck();
  // A banner with a key waits until the signed-in user is known: whether
  // they acknowledged it cannot be read before (bannerAck.ts).
  const banners = useConsoleBanners().filter((banner) => !slim(banner) && !opensPage(banner.link, pathname, hash) &&
    !(banner.ack_key && (!ack.ready || ack.acknowledged(banner.ack_key))));
  const { platform } = useConsolePlatform();
  // Acknowledging removes the control that had focus; focus moves on to what
  // follows it in reading order (the next banner's control, else the page),
  // never back to the document body.
  const focusNext = useRef<HTMLElement | null>(null);
  useEffect(() => {
    if (!focusNext.current) return;
    focusNext.current.focus();
    focusNext.current = null;
  });
  const acknowledge = (ackKey: string, control: HTMLElement) => {
    focusNext.current = neighbourOutside(control.closest<HTMLElement>("[data-slot=alert]") ?? control);
    ack.acknowledge(ackKey);
  };
  if (banners.length === 0 && !platformNoticeShown(platform, pathname, hash)) return null;
  return (
    <section aria-label={t("consoleBanners.region")} className="mb-4 grid gap-2">
      <PlatformNotice />
      {banners.map((banner) => (
        <Notice
          key={banner.id}
          role={banner.severity === "danger" ? "alert" : "status"}
          tone={tones[banner.severity] ?? "info"}
          title={productMessageText(t, banner.message)}
          action={banner.link || banner.ack_key ? <>
            {banner.link && <BannerLink to={banner.link} label={t("consoleBanners.details")} />}
            {banner.ack_key && <Button variant="ghost" size="sm" onClick={(event) => acknowledge(banner.ack_key!, event.currentTarget)}>{t("consoleBanners:acknowledge")}</Button>}
          </> : undefined}
        />
      ))}
    </section>
  );
}

type Banner = ReturnType<typeof useConsoleBanners>[number];

/** slim reports whether a banner only informs: it goes in the strip above the console, not above the page. */
const slim = (banner: Banner) => banner.severity === "info";

/**
 * ConsoleTopBanners shows the banners that only inform (severity info) as a
 * thin strip above the top bar, on every page: a notice to keep in mind, not
 * something the page needs. Its link is left out on the page it opens; a
 * banner with an ack_key can be closed (bannerAck.ts).
 */
export function ConsoleTopBanners() {
  const { t } = useTranslation();
  const { pathname, hash } = useLocation();
  const ack = useBannerAck();
  const banners = useConsoleBanners().filter((banner) => slim(banner) && !(banner.ack_key && (!ack.ready || ack.acknowledged(banner.ack_key))));
  // Closing removes the button that had focus; as for the page's banners,
  // focus moves on to what follows the closed line, never to the body.
  const focusNext = useRef<HTMLElement | null>(null);
  useEffect(() => {
    if (!focusNext.current) return;
    focusNext.current.focus();
    focusNext.current = null;
  });
  const close = (ackKey: string, control: HTMLElement) => {
    focusNext.current = neighbourOutside(control.closest<HTMLElement>(".console-top-banner") ?? control);
    ack.acknowledge(ackKey);
  };
  // The strip stays above the top bar, so the chrome over the page is both:
  // its height is --app-banner-height, which --app-header-height adds in
  // (styles.css), so the side menu and fitted pages keep to the window.
  const strip = useRef<HTMLElement | null>(null);
  useLayoutEffect(() => {
    const root = document.documentElement.style;
    const element = strip.current;
    if (!element) { root.removeProperty("--app-banner-height"); return; }
    const measure = () => root.setProperty("--app-banner-height", `${element.offsetHeight}px`);
    measure();
    const observer = new ResizeObserver(measure);
    observer.observe(element);
    return () => { observer.disconnect(); root.removeProperty("--app-banner-height"); };
  }, [banners.length]);
  if (banners.length === 0) return null;
  return (
    <section ref={strip} aria-label={t("consoleBanners:reminders")} className="console-top-banners">
      {banners.map((banner) => (
        <div key={banner.id} role="status" className="console-top-banner">
          <span className="console-top-banner-text">{productMessageText(t, banner.message)}</span>
          {banner.link && !opensPage(banner.link, pathname, hash) && <BannerLink to={banner.link} label={t("consoleBanners.details")} />}
          {banner.ack_key && <button type="button" className="console-top-banner-close" aria-label={t("consoleBanners:acknowledge")} title={t("consoleBanners:acknowledge")}
            onClick={(event) => close(banner.ack_key!, event.currentTarget)}><CloseIcon size={14} strokeWidth={1.5} aria-hidden /></button>}
        </div>
      ))}
    </section>
  );
}

const CloseIcon = ConsoleIcon.close;

const focusable = 'a[href], button:not([disabled]), input:not([disabled]), select:not([disabled]), textarea:not([disabled]), [tabindex]:not([tabindex="-1"])';

// neighbourOutside is the first focusable element after box in document
// order that is not inside it, else the last one before it.
export function neighbourOutside(box: HTMLElement): HTMLElement | null {
  const all = [...box.ownerDocument.querySelectorAll<HTMLElement>(focusable)].filter((el) => !box.contains(el));
  const after = all.find((el) => box.compareDocumentPosition(el) & Node.DOCUMENT_POSITION_FOLLOWING);
  const before = all.filter((el) => box.compareDocumentPosition(el) & Node.DOCUMENT_POSITION_PRECEDING);
  return after ?? before[before.length - 1] ?? null;
}

// BannerLink opens a console path in place and any other address in a new tab.
function BannerLink({ to, label }: { to: string; label: string }) {
  const className = "text-label font-medium underline underline-offset-2";
  if (to.startsWith("/") && !to.startsWith("//")) return <Link className={className} to={to}>{label}</Link>;
  return <a className={className} href={to} target="_blank" rel="noopener noreferrer">{label}</a>;
}
