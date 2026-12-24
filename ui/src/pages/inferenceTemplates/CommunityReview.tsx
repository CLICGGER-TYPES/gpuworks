import { Link } from "react-router-dom";
import { useTranslation } from "react-i18next";
import type { CommunityPlan, CommunityReview, CommunityRisk } from "../../api";
import { Badge } from "../../components/ui/badge";
import { Checkbox } from "../../components/ui/checkbox";
import { DetailList, DetailListSection, DetailListSectionLabel } from "../../components/ui/detail-list";
import { formatTimeSec } from "../../i18n/datetime";
import { Notice } from "../../ui-kit/Notice";
import { DetailField, Fact } from "./SpecFacts";
import { ReleaseCode } from "./ReleasePreview";

export function CopyIdentity({ plan }: { plan: CommunityPlan }) {
  const { t } = useTranslation("inferenceTemplates");
  return <DetailList aria-label={t("record.basic")}>
    <DetailListSection>
      <DetailListSectionLabel>{t("record.basic")}</DetailListSectionLabel>
      <DetailField label={t("market.spec")}>{plan.spec_name}</DetailField>
      <DetailField label={t("market.version")}>{plan.version}</DetailField>
      <DetailField label={t("market.publisher")}>{plan.publisher_id}</DetailField>
      <DetailField label={t("market.source")}>
        <Badge size="sm">{t(plan.source === "official" ? "market.official" : "market.community")}</Badge>{" "}
        {plan.hub}
      </DetailField>
      <DetailField label={t("detail.modelID")}>{plan.model_key}</DetailField>
      <DetailField label={t("market.planID")}>{plan.plan_id}</DetailField>
      <DetailField label={t("market.releaseID")}><bdi className="min-w-0 break-all">{plan.release_id}</bdi></DetailField>
    </DetailListSection>
  </DetailList>;
}

export function Fingerprints({ plan }: { plan: CommunityPlan }) {
  const { t } = useTranslation("inferenceTemplates");
  return <dl className="grid min-w-0 gap-2 text-body">
    <div><dt className="text-fg-muted">{t("market.fileHash")}</dt><dd className="break-all"><code>{plan.file_sha}</code></dd></div>
    <div><dt className="text-fg-muted">{t("market.manifestHash")}</dt><dd className="break-all"><code>{plan.manifest_sha}</code></dd></div>
  </dl>;
}

export function ReleaseFiles({ plan }: { plan: CommunityPlan & Pick<CommunityReview, "files"> }) {
  const { t } = useTranslation("inferenceTemplates");
  return (
    <details className="min-w-0 rounded-xl border border-border-subtle px-4 py-3">
      <summary className="cursor-pointer font-medium">{t("market.files", { total: plan.files.length })}</summary>
      <div className="mt-3 grid gap-3">
        {plan.files.map(item => <div key={item.path} className="break-all">
          <div>{item.path} · {t("market.bytes", { size: item.size })}</div>
          <code className="text-fg-muted">{item.sha256}</code>
        </div>)}
        <Fingerprints plan={plan} />
      </div>
    </details>
  );
}

const repair: Record<string, string> = {
  HARDWARE_INCOMPATIBLE: "/nodes", COMMUNITY_RESOURCES_SPLIT: "/nodes",
  IMAGE_MISSING: "/images", WEIGHTS_MISSING: "/models",
};

export function Requirements({ review, blockers }: { review: CommunityReview; blockers: string[] }) {
  const { t } = useTranslation("inferenceTemplates");
  return <section className="grid min-w-0 gap-3">
    <h2 className="text-base font-semibold">{t("market.requirements")}</h2>
    <DetailList className="template-model-facts grid gap-0 p-0">
      <Fact label={t("market.fields.image")}>{review.image}</Fact>
      <Fact label={t("market.fields.weights")}>{review.weights}</Fact>
      <Fact label={t("market.lastCheck")}>{review.last_verified_at ? formatTimeSec(review.last_verified_at) : t("market.unknown")}</Fact>
    </DetailList>
    {review.revocations_stale && <Notice tone="warning" title={t("market.stale")} />}
    {(!review.can_deploy || blockers.length > 0) && <Notice tone="warning" title={t("market.unavailable")}>
      <ul className="grid gap-1">{blockers.map(code => <li key={code} className="flex flex-wrap items-baseline gap-x-2">
        <span>{t(`market.blockers.${code}`, { defaultValue: code })}</span>
        {Object.prototype.hasOwnProperty.call(repair, code) && <Link className="text-fg-brand hover:underline" to={repair[code]}>{t(`market.fix.${code}`)}</Link>}
      </li>)}</ul>
    </Notice>}
  </section>;
}

export function Changes({ review }: { review: Pick<CommunityReview, "expected_local_release_id" | "release_id" | "diff"> }) {
  const { t } = useTranslation("inferenceTemplates");
  const old = review.expected_local_release_id;
  if (!old) return null;
  if (old === review.release_id) return <Notice title={t("market.same")} />;
  return <section className="grid min-w-0 gap-3">
    <h2 className="text-base font-semibold">{t("market.changes")}</h2>
    <div className="divide-y divide-border-subtle overflow-hidden rounded-xl border border-border-subtle">
      {[{ field: "release", from: old, to: review.release_id }, ...review.diff].map(({ field, from, to }) =>
        <div key={field} className="grid min-w-0 gap-2 p-3 md:grid-cols-[9rem_1fr_1fr]">
          <strong className="font-medium">{t(`market.fields.${field}`, { defaultValue: field })}</strong>
          {[from, to].map((value, i) => <div key={i} className="min-w-0">
            <div className="mb-1 text-fg-muted">{t(i ? "market.incoming" : "market.installed")}</div>
            {(field === "args" || field === "pre_start_script") && value ? <ReleaseCode field={field} text={value} /> :
              <pre className="m-0 whitespace-pre-wrap [overflow-wrap:anywhere]">{value || "—"}</pre>}
          </div>)}
        </div>)}
    </div>
  </section>;
}

export function Risks({ risks, accepted = [], onAccept, disabled }: {
  risks: CommunityRisk[]; accepted?: string[]; onAccept?: (ids: string[]) => void; disabled?: boolean;
}) {
  const { t } = useTranslation("inferenceTemplates");
  if (!risks.length) return null;
  const title = t(onAccept ? "market.risks" : "releaseReview.riskValues");
  return <DetailList aria-label={title}>
    <DetailListSection>
      <DetailListSectionLabel>{title}</DetailListSectionLabel>
      {risks.map(risk => {
        const high = risk.level === "high";
        const name = t(`market.risk.${risk.code}`, { defaultValue: risk.code });
        return <DetailField key={risk.id} stacked label={
          <div className="flex flex-wrap items-center gap-2 [overflow-wrap:anywhere]">
            <Badge size="sm" status={high ? "danger" : "info"}>{t(high ? "market.high" : "market.notice")}</Badge>
            {name}
            <code className="text-fg-muted">{risk.field_path}</code>
          </div>
        }>
          <pre className="m-0 max-h-60 overflow-auto whitespace-pre-wrap">{risk.value}</pre>
          {high && onAccept && <label className="mt-2 flex cursor-pointer items-center gap-2 text-fg-default">
            <Checkbox checked={accepted.includes(risk.id)} disabled={disabled} onCheckedChange={checked =>
              onAccept(checked ? [...accepted, risk.id] : accepted.filter(id => id !== risk.id))} />
            {t("market.acknowledge", { name })}
          </label>}
        </DetailField>;
      })}
    </DetailListSection>
  </DetailList>;
}
