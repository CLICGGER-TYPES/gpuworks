import { useTranslation } from "react-i18next";
import type { CommunityFit, CommunityResolvedDetail } from "../../api";
import { Badge } from "../../components/ui/badge";
import { Notice } from "../../ui-kit/Notice";

export function ClusterFitBadge({ fit }: { fit: CommunityFit }) {
  const { t } = useTranslation("inferenceTemplates");
  const state = fit?.state;
  return <Badge size="sm" status={state === "match" ? "success" : state === "mismatch" ? "warning" : "neutral"}>
    {t(state === "match" ? "catalog.match" : state === "mismatch" ? "catalog.mismatch" : "catalog.uncertain")}
  </Badge>;
}

export function ResourceChecks({ detail }: { detail: CommunityResolvedDetail }) {
  const { t } = useTranslation("inferenceTemplates");
  const { checks, display, gpu_match: gpu } = detail;
  const labels = {
    card_count: t("catalog.cards"), vram: t("catalog.memory"), image: t("catalog.image"), weights: t("catalog.weights"),
    placement: t("catalog.placement"), deployment_permission: t("catalog.permission"),
  };
  function outcome(fit: CommunityFit) {
    if (fit.state === "unknown") return t("catalog.uncertain");
    if (fit.code === "DEPLOYMENT_ALLOWED") return t("catalog.allowed");
    if (fit.state === "match") return t("catalog.enough");
    if (fit.code === "DEPLOYMENT_FORBIDDEN") return t("catalog.denied");
    if (fit.code === "COMMUNITY_RESOURCES_SPLIT") return t("catalog.split");
    if (fit.code === "IMAGE_MISSING" || fit.code === "WEIGHTS_MISSING") return t("catalog.missing");
    return t("catalog.insufficient");
  }
  return <div className="grid min-w-0 gap-4">
    <div className="flex flex-wrap items-center gap-2">
      <ClusterFitBadge fit={gpu} />
      <span className="text-body text-fg-muted">{gpu.params?.model ||
        (gpu.code === "GPU_INVENTORY_UNKNOWN" ? t("catalog.noNodes") : gpu.code === "GPU_FACTS_INCOMPLETE" ? t("catalog.missingFacts") : "")}</span>
    </div>
    {detail.resolution_source !== "release" && <p className="text-body text-fg-muted">{t("catalog.hint")}</p>}
    <dl className="grid gap-3">
      {(Object.keys(labels) as (keyof typeof labels)[]).map(key => {
        const fit = checks[key];
        return <div key={key} className="flex items-center justify-between gap-3">
          <dt className="text-body">{labels[key]}</dt>
          <dd><Badge status={fit.state === "match" ? "success" : fit.state === "unknown" ? "neutral" : "warning"}>
            {outcome(fit)}
          </Badge></dd>
        </div>;
      })}
    </dl>
    {display && (display.gpu_count != null || display.min_vram_gb != null) && <div className="grid gap-1">
      <span className="text-label text-fg-muted">{t("catalog.required")}</span>
      <span>{display.gpu_count ? t("catalog.cardValue", { count: display.gpu_count }) : t("catalog.unknown")}
        {" · "}{t("catalog.memory")} {display.min_vram_gb ? display.min_vram_gb + " GB" : t("catalog.unknown")}</span>
    </div>}
    {Object.values(checks).some(item => item.state === "unknown") && <Notice title={t("catalog.pending")} />}
    {detail.resolution_source !== "release" && <p className="text-body text-fg-muted">{t("catalog.save")}</p>}
  </div>;
}
