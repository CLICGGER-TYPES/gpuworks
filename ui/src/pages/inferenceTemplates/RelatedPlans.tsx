import { useEffect, useRef } from "react";
import { Link, useLocation, useNavigate } from "react-router-dom";
import { useTranslation } from "react-i18next";
import { Badge } from "../../components/ui/badge";
import { Button } from "../../components/ui/button";
import { Card, CardFooter, CardHeader, CardTitle } from "../../components/ui/card";
import { Notice } from "../../ui-kit/Notice";
import { Spinner } from "../../ui-kit/Spinner";
import { ConsoleIcon } from "../../ui-kit/consoleIcons";
import { engineDisplayName } from "../../engineLabels";
import { predicateLabel, specDisplayName } from "../inferenceTemplateFlat";
import { OrganizationAvatar } from "./TemplateName";
import { relatedGroups, type PlanCard, type useRelatedPlans } from "./relatedPlanData";

function formatContext(value: number) {
  if (value % 1048576 === 0) return value / 1048576 + "M";
  if (value % 1024 === 0) return value / 1024 + "K";
  return String(value);
}

function RelatedCard({ card }: { card: PlanCard }) {
  const { t, i18n } = useTranslation("inferenceTemplates");
  const { profile, release, path, modelID } = card;
  const source = release ? t(release.source === "official" ? "market.official" : "market.community")
    : t(profile.source === "user" ? "flat.myTemplates" : "flat.builtInSource");
  const title = specDisplayName(profile, i18n.language);
  const attribution = release ? [release.publisher_id, release.version].join(" · ")
    : [card.template || modelID, profile.name !== title && profile.name].filter(Boolean).join(" · ");
  // Model matchers may be regular expressions. Keep the full rules in
  // the runtime details and use readable hardware labels on cards.
  const { gpus } = profile;
  const gpu = predicateLabel({ gpus: { ...gpus, name: /^[\p{L}\p{N} ._-]+$/u.test(gpus.name ?? "") ? gpus.name : undefined } })
    .replace("CC >=", "CC ≥ ");
  const engine = engineDisplayName(profile.engine);
  const location = useLocation();
  const navigate = useNavigate();
  const link = useRef<HTMLAnchorElement>(null);
  useEffect(() => {
    if (location.state?.focusPlan === path) {
      link.current?.focus({ preventScroll: true });
      link.current?.scrollIntoView?.({ block: "nearest" });
    }
  }, [location.key, location.state, path]);
  return <Link ref={link} to={path} state={{ fromRelated: true }}
    onClick={event => {
      if (!event.ctrlKey && !event.metaKey && !event.shiftKey && !event.altKey && event.button === 0) {
        navigate(location, { replace: true, state: { ...location.state, focusPlan: path } });
      }
    }}
    aria-label={[title, gpu, engine, source, attribution].join(" · ")}
    className="group min-w-0 rounded-xl outline-none focus-visible:ring-2 focus-visible:ring-focus-ring">
    <Card className="h-full gap-3 border border-border bg-surface-floating p-4 transition-colors group-hover:border-input-hover">
      <CardHeader className="min-w-0 gap-3 p-0">
        <div className="flex min-w-0 items-center gap-2.5">
          <OrganizationAvatar modelID={modelID} size={28} />
          <CardTitle className="min-w-0 flex-1"><span className="font-semibold group-hover:text-fg-brand">{title}</span></CardTitle>
          {profile.detected_compatible && <Badge size="sm" status="success">{t("catalog.match")}</Badge>}
        </div>
        <div className="flex min-w-0 flex-wrap items-center gap-x-3 gap-y-1 text-label text-fg-muted">
          <span className="inline-flex min-w-0 items-center gap-1.5"><ConsoleIcon.gpus size={15} className="shrink-0" />{gpu}</span>
          <span>{engine}</span>
        </div>
        <div className="flex flex-wrap items-center gap-1.5">
          {profile.quantization && profile.quantization.toUpperCase() !== "UNKNOWN" && <Badge size="sm">{profile.quantization.toUpperCase()}</Badge>}
          {!!profile.context_length && <Badge size="sm">{t("flat.context")} {formatContext(profile.context_length)}</Badge>}
          {card.installed && <Badge size="sm" color="blue">{t("catalog.imported")}</Badge>}
          {card.recommended && <Badge size="sm" status="success">{t("catalog.recommended")}</Badge>}
        </div>
      </CardHeader>
      <CardFooter className="mt-auto flex items-center gap-2 border-t border-border-subtle p-0 pt-2.5 text-label text-fg-muted">
        <Badge size="sm" color={profile.source === "user" ? "purple" : release?.source === "official" ? "blue" : "gray"}>{source}</Badge>
        <span className="min-w-0 flex-1 truncate" title={attribution}>{attribution}</span>
        <ConsoleIcon.chevronRight size={14} className="shrink-0" />
      </CardFooter>
    </Card>
  </Link>;
}

export function RelatedPlans({ result }: { result: ReturnType<typeof useRelatedPlans> }) {
  const { t } = useTranslation("inferenceTemplates");
  const groups = relatedGroups(result.cards, result.current);
  return <div className="grid min-w-0 grid-cols-1 gap-8">
    {result.failed && <Notice tone="warning" title={t("related.failed")}
      action={<Button variant="ghost" onClick={result.retry}>{t("flat.retry")}</Button>} />}
    {!result.loading && !result.failed && !groups.length && <p className="text-body text-fg-muted">{t("related.empty")}</p>}
    {groups.map(group => {
      const { version, cards } = group;
      const label = group.precision || t("related.unknownPrecision");
      const repo = group.name || t("related.unknownWeights");
      return <section key={group.key} aria-label={[label, repo, version].filter(Boolean).join(" · ")} className="grid min-w-0 gap-3">
        <div className="flex flex-wrap items-center gap-2">
          <h2 className="flex min-w-0 flex-wrap items-baseline gap-x-2 text-body" title={group.sourceTitle}>
            <span className="font-semibold">{label}</span>
            <span className="font-medium">{repo}</span>
            {version && <span className="text-label text-fg-muted">{version}</span>}
          </h2>
          <Badge size="sm">{t("related.count", { count: cards.length })}</Badge>
          {group.rank === 0 && <span className="text-label text-fg-muted">{t("related.sameWeights")}</span>}
        </div>
        <div className="grid min-w-0 grid-cols-1 gap-4 sm:grid-cols-2">
          {cards.map(card => <RelatedCard key={card.path} card={card} />)}
        </div>
      </section>;
    })}
    {result.loading && <Spinner label={t("page.loading")} />}
  </div>;
}
