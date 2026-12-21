import { useTranslation } from "react-i18next";
import type { CommunityResolvedDetail } from "../../api";
import { DetailList, DetailListSeparator } from "../../components/ui/detail-list";
import { ReleaseCode, ReleaseGuide } from "./ReleasePreview";
import { DetailField } from "./SpecFacts";

export function ReleaseInstructions({ detail: d }: { detail: CommunityResolvedDetail }) {
  const { t, i18n } = useTranslation("inferenceTemplates");
  const info = d.display;
  const guide = (i18n.language.startsWith("zh") ? info?.guide_zh : info?.guide_en) || info?.guide_zh || info?.guide_en;
  const instructions = <>
    {info && <div className="text-label text-fg-muted">{[info.publisher_name, info.license, info.evidence_summary].filter(Boolean).join(" · ")}</div>}
    {guide ? <ReleaseGuide text={guide} /> : <div>{t("releaseReview.noGuide")}</div>}
  </>;
  return <section className="grid min-w-0 gap-2">
    <h2 className="text-base font-semibold">{t("releaseReview.guide")}</h2>
    {instructions}
  </section>;
}

export function ReleaseRuntime({ detail: d }: { detail: CommunityResolvedDetail }) {
  const { t } = useTranslation("inferenceTemplates");
  return <DetailList aria-label={t("detail.configuration")}>
    <ReleaseFields detail={d} />
    <DetailField label={t("market.fields.image")}>{d.image}</DetailField>
    <DetailField label={t("market.fields.weights")}>{d.weights}</DetailField>
    <DetailListSeparator />
    <DetailField stacked label={t("market.fields.args")}>
      <ReleaseCode field="args" text={JSON.stringify(d.args ?? [])} />
    </DetailField>
    {d.pre_start_script && <DetailField stacked label={t("market.fields.pre_start_script")}>
      <ReleaseCode field="pre_start_script" text={d.pre_start_script} />
    </DetailField>}
  </DetailList>;
}

export function ReleaseFields({ detail: d }: { detail: CommunityResolvedDetail }) {
  const { t } = useTranslation("inferenceTemplates");
  return <>
    {d.resolution_source !== "release" && <>
      <DetailField label={t("market.fields.engine")}>{d.engine}</DetailField>
      <DetailField label={t("market.fields.quantization")}>{d.quantization || "—"}</DetailField>
    </>}
    {d.resolution_source !== "release" && <DetailField label={t("market.fields.gpus")}>{[d.gpus.vendor, d.gpus.name, d.gpus.arch_id, d.gpus.cc].filter(Boolean).join(" · ")}</DetailField>}
    {!!d.min_client_capabilities?.length && <DetailField label={t("releaseReview.capabilities")}>{d.min_client_capabilities.join(", ")}</DetailField>}
    <DetailField label={t("releaseReview.configHash")}><code>{d.config_sha}</code></DetailField>
  </>;
}
