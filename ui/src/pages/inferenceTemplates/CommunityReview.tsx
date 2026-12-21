import { Link } from "react-router-dom";
import { useTranslation } from "react-i18next";
import type { CommunityPlan, CommunityReview, CommunityRisk } from "../../api";
import { Badge } from "../../components/ui/badge";
import { Checkbox } from "../../components/ui/checkbox";
import { DetailList } from "../../components/ui/detail-list";
import { formatTimeSec } from "../../i18n/datetime";
import { Notice } from "../../ui-kit/Notice";
import { Fact } from "./SpecFacts";
import { ReleaseCode } from "./ReleasePreview";

export function CopyIdentity({ plan }: { plan: CommunityPlan }) {
  const { t } = useTranslation("inferenceTemplates");
  return <DetailList className="template-model-facts grid gap-0 p-0 sm:[--fact-columns:2]">
    <Fact label={t("market.spec")}>{plan.spec_name}</Fact>
    <Fact label={t("market.version")}>{plan.version}</Fact>
    <Fact label={t("market.publisher")}>{plan.publisher_id}</Fact>
    <Fact label={t("market.source")}>
      <Badge size="sm">{t(plan.source === "official" ? "market.official" : "market.community")}</Badge>
      {plan.hub}
    </Fact>
    <Fact label={t("detail.modelID")}>{plan.model_key}</Fact>
    <Fact label={t("market.planID")}>{plan.plan_id}</Fact>
    <Fact label={t("market.releaseID")} className="col-span-full"><bdi className="min-w-0 break-all">{plan.release_id}</bdi></Fact>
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
  return <section className="grid min-w-0 gap-3">
    <h2 className="text-base font-semibold">{t(onAccept ? "market.risks" : "releaseReview.riskValues")}</h2>
    <div className="divide-y divide-border-subtle rounded-xl border border-border-subtle">
      {risks.map(risk => {
        const high = risk.level === "high";
        const name = t(`market.risk.${risk.code}`, { defaultValue: risk.code });
        return <div key={risk.id} className="grid min-w-0 gap-2 p-4">
          <div className="flex flex-wrap items-center gap-2">
            <Badge size="sm" status={high ? "danger" : "info"}>{t(high ? "market.high" : "market.notice")}</Badge>
            <strong className="font-semibold">{name}</strong>
            <code className="break-all text-fg-muted">{risk.field_path}</code>
          </div>
          <pre className="m-0 max-h-60 overflow-auto whitespace-pre-wrap rounded-lg bg-surface-raised p-3 [overflow-wrap:anywhere]">{risk.value}</pre>
          {high && onAccept && <label className="flex cursor-pointer items-center gap-2">
            <Checkbox checked={accepted.includes(risk.id)} disabled={disabled} onCheckedChange={checked =>
              onAccept(checked ? [...accepted, risk.id] : accepted.filter(id => id !== risk.id))} />
            {t("market.acknowledge", { name })}
          </label>}
        </div>;
      })}
    </div>
  </section>;
}
