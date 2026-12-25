import { lazy, Suspense, type ReactNode } from "react";
import { useTranslation } from "react-i18next";
import type { CommunityPlan, CommunityReview, CommunityRisk, CommunityResolvedDetail, CommunityCopy, InferenceSpec } from "../../api";
import { Button } from "../../components/ui/button";
import { Tabs, TabsList, TabItem, TabPanel } from "../../components/ui/tabs";
import { useCopy } from "../../components/CopyButton";
import { CopyIdentity, Fingerprints, ReleaseFiles, Risks } from "./CommunityReview";

import { DetailList } from "../../components/ui/detail-list";
import { DetailField } from "./SpecFacts";
import { Badge } from "../../components/ui/badge";
import { Properties, TemplateDetail, Preparation, type DetailSection, type DetailSectionState } from "./TemplateDetail";
import { ClusterFitBadge, ResourceCheckNotes, ResourceChecks } from "./ClusterFit";
import { ReleaseInstructions } from "./ReleaseFacts";
import { YamlPreview } from "./ReleasePreview";
import SpecRuntime from "./SpecRuntime";
import { engineDisplayName } from "../../engineLabels";
import { predicateLabel } from "../inferenceTemplateFlat";

const PublishedRuntime = lazy(() => import("./PublishedRuntime"));

export type ReleaseRecord = ({ detail: CommunityResolvedDetail; original?: never; spec?: never; services?: never; publication?: never } |
  { original: CommunityCopy; spec?: InferenceSpec; services: DetailSection; publication?: CommunityResolvedDetail; detail?: never }) & { sectionState?: DetailSectionState };
type Content = CommunityPlan & { yaml?: string; files?: CommunityReview["files"]; risks?: CommunityRisk[]; image?: string; weights?: string };

type Props = { plan: Content; actions?: ReactNode; children?: ReactNode };
export function ReleaseContent({ plan, actions, children, record }: Props & { record?: ReleaseRecord }) {
  const { t } = useTranslation("inferenceTemplates");
  const [copy, holder] = useCopy();
  const risks = plan.risks ?? [];
  if (record) return <RecordContent record={record} plan={plan} actions={actions}>{children}</RecordContent>;
  return <div className="grid min-w-0 gap-4 [overflow-wrap:anywhere]">
    {holder}
    {actions && <div className="sticky top-0 z-action flex flex-wrap items-center gap-2 bg-surface-floating py-2">{actions}</div>}
    <Tabs variant="underline" defaultValue="details" className="min-w-0">
      <TabsList aria-label={t("releaseReview.title")}>
        <TabItem value="details" label={t("flow.details")} />
        <TabItem value="yaml" label={t(plan.yaml ? "flow.yaml" : "flow.summary")} />
        <TabItem value="risks" label={t("flow.risks", { total: risks.length })} />
      </TabsList>
      <TabPanel value="details" className="grid min-w-0 gap-4 pt-3">
        <CopyIdentity plan={plan} />
        {children}
      </TabPanel>
      <TabPanel value="yaml" className="grid min-w-0 gap-3 pt-3">
        {plan.yaml ? <>
          <div className="flex items-center justify-between gap-2"><code>model.yaml</code>
            <Button variant="secondary" size="sm" onClick={() => void copy(plan.yaml ?? "", {success:t("flow.copied"),manualTitle:t("flow.copyError")})}>{t("flow.copy")}</Button></div>
          <pre className="m-0 max-h-[48vh] overflow-auto whitespace-pre-wrap break-all bg-surface-raised p-3" tabIndex={0}>{plan.yaml}</pre>
        </> : <div>{[plan.image,plan.weights].filter(Boolean).join(" · ")}</div>}
        {plan.files ? <ReleaseFiles plan={{...plan,files:plan.files}} /> : <Fingerprints plan={plan} />}
      </TabPanel>
      <TabPanel value="risks" className="min-w-0 pt-3">
        {risks.length ? <Risks risks={risks} /> : t("flow.noRisks")}
      </TabPanel>
    </Tabs>
  </div>;
}

function RecordContent({ record: { detail, original, spec, services, publication, sectionState }, plan, actions, children }: Props & { record: ReleaseRecord }) {
  const { t, i18n } = useTranslation("inferenceTemplates");
  const info = detail ?? publication;
  const catalog = info?.resolution_source !== "release" ? info : undefined;
  const title = (i18n.language.startsWith("zh") ? catalog?.title_zh : catalog?.title_en) || catalog?.title_en || catalog?.title_zh || plan.spec_name;
  const gpu = catalog?.gpus;
  const sections: DetailSection[] = [
    { key: "runtime", title: t("detail.configuration"), body: spec ?
      <SpecRuntime spec={spec} online loading={false} /> :
      <Suspense fallback={t("flow.loading")}><PublishedRuntime plan={detail ?? original} yaml={plan.yaml} /></Suspense> },
    { key: "files", title: t(plan.yaml ? "record.files" : "flow.summary"), count: plan.files?.length, body: <>
      {plan.yaml ? <YamlPreview text={plan.yaml} /> : <div>{[plan.image, plan.weights].filter(Boolean).join(" · ")}</div>}
      {plan.files ? <ReleaseFiles plan={{ ...plan, files: plan.files }} /> : <Fingerprints plan={plan} />}
    </> },
    { key: "checks", title: t("record.check"), count: plan.risks?.length, body: <>
      <div className={info ? "grid min-w-0 gap-4 lg:grid-cols-2" : "min-w-0"}>
        {info && <ResourceChecks detail={info} />}
        <CopyIdentity plan={plan} />
      </div>
      {info && <ResourceCheckNotes detail={info} />}
      {plan.risks?.length ? <Risks risks={plan.risks} /> : <DetailList>
        <DetailField label={t("releaseReview.riskValues")}>{t(plan.risks ? "flow.noRisks" : "record.unknownRisks")}</DetailField>
      </DetailList>}
    </> },
  ];
  if (services) sections.push(services);
  return <>
    <TemplateDetail sectionState={sectionState} modelID={plan.model_key} title={title} actions={actions} sections={sections}
      selection={{ release: plan, spec, quantization: catalog?.quantization, indexRevision: catalog?.index_revision }}
      description={[plan.model_key, info?.display?.publisher_name || plan.publisher_id, plan.version].join(" · ")}
      status={<>
        {original && <Badge size="sm">{t("record.signed")}</Badge>}
        {detail && <Badge size="sm">{t(detail.install_state === "update_available" ? "catalog.update" :
          detail.install_state === "not_imported" ? "catalog.absent" : detail.install_state === "imported" ? "catalog.imported" : "catalog.uncertain")}</Badge>}
        {detail && <ClusterFitBadge fit={detail.gpu_match} />}
      </>}
      properties={<Properties basic={[
        [t("market.source"), <Badge size="sm" color={plan.source === "official" ? "blue" : "gray"}>{t(plan.source === "official" ? "market.official" : "market.community")}</Badge>],
        [t("market.publisher"), info?.display?.publisher_name || plan.publisher_id],
        [t("market.version"), plan.version],
        [t("record.spec"), plan.spec_name],
      ]} resources={[
        [t("market.fields.engine"), engineDisplayName(spec?.engine || catalog?.engine || "—")],
        [t("market.fields.quantization"), (spec?.quantization || catalog?.quantization || "—").toUpperCase()],
        [t("market.fields.gpus"), spec ? predicateLabel(spec) : gpu ? [gpu.vendor, gpu.name, gpu.arch_id, gpu.cc].filter(Boolean).join(" · ") : "—"],
      ]} deployment={{ image: spec?.image || plan.image, weights: spec?.weight_sources?.length ? spec.weight_sources : plan.weights }} />}
      overview={<>
        {children}
        {info ? <ReleaseInstructions detail={info} /> : <article className="grid gap-3 text-body">
          <h2 className="text-base font-semibold">{t("record.guide")}</h2>
          <p>{t("record.originalInfo", { publisher: plan.publisher_id, model: plan.model_key, spec: plan.spec_name, version: plan.version })}</p>
          {spec ? <Preparation spec={spec} /> : <p className="text-fg-muted">{t("releaseReview.noGuide")}</p>}
        </article>}
      </>} />
  </>;
}
