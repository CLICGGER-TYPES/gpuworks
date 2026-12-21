import { useCallback, useEffect, useState } from "react";
import { Link, useNavigate } from "react-router-dom";
import { useTranslation } from "react-i18next";
import { api, type CommunityCatalogItem, type CommunityCopy, type CommunityPlan, type CommunityResolvedDetail, type CommunityRelease, type CommunityReview } from "../../api";
import { APIError } from "../../apiError";
import { useSessionUser } from "../../components/sessionUser";
import { Button } from "../../components/ui/button";
import { DetailList } from "../../components/ui/detail-list";
import { Confirmation } from "./CommunityConfirmation";
import { Notice } from "../../ui-kit/Notice";
import { Spinner } from "../../ui-kit/Spinner";
import { ResourceChecks } from "./ClusterFit";
import { ReleaseContent } from "./ReleaseContent";
import { ReleaseCode, ReleaseGuide } from "./ReleasePreview";
import { LocalRelease } from "./LocalRelease";
import { copiesPath, releaseQuery, sameRelease } from "./communityLinks";
import { Fact } from "./SpecFacts";

type Selection = { release: CommunityRelease; expected?: CommunityCatalogItem; setSaving?: (value: boolean) => void };

function samePlan(a: CommunityPlan, b: CommunityPlan) {
  return sameRelease(a, b) && a.publisher_id === b.publisher_id && a.source === b.source &&
    a.model_key === b.model_key && a.spec_name === b.spec_name && a.version === b.version &&
    a.manifest_sha === b.manifest_sha && a.file_sha === b.file_sha;
}

function validResolution(detail: CommunityResolvedDetail) {
  if (detail.resolution_source === "release") {
    return Number.isFinite(Date.parse(detail.last_verified_at)) &&
      !["index_revision", "title_zh", "title_en", "engine", "quantization", "gpus", "unsupported", "recommended"]
        .some(key => key in detail);
  }
  return (detail.resolution_source === "catalog" || detail.resolution_source === undefined) &&
    Number.isSafeInteger(detail.index_revision) && detail.index_revision > 0 &&
    typeof detail.title_zh === "string" && typeof detail.title_en === "string" &&
    !!detail.gpus?.vendor && !!detail.engine && !!detail.quantization && typeof detail.recommended === "boolean";
}

function sameReview(detail: CommunityResolvedDetail, review: CommunityReview) {
  if (review.resolution && review.resolution !== (detail.resolution_source ?? "catalog")) return false;
  if (detail.resolution_source === "release" && (review.resolution !== "release" || review.can_deploy || !review.blockers?.includes("REQUIREMENT_UNKNOWN") ||
    !review.last_verified_at || !Number.isFinite(Date.parse(review.last_verified_at)))) return false;
  return !!review.preview_token && !review.revocations_stale && Date.parse(review.expires_at) > Date.now() &&
    (!detail.yaml || !review.yaml || detail.yaml === review.yaml) && samePlan(detail, review) && detail.format === review.format && detail.image === review.image && detail.weights === review.weights &&
    (detail.local?.release_id ?? null) === review.expected_local_release_id &&
    (detail.local ? review.etag === '"' + detail.local.revision + '"' : !review.etag) &&
    JSON.stringify(detail.risks) === JSON.stringify(review.risks) &&
    JSON.stringify(detail.files) === JSON.stringify(review.files) && JSON.stringify(detail.diff) === JSON.stringify(review.diff);
}

// The catalog drawer and a public handoff share this boundary. Never carry
// requests, review tickets or acknowledgments across sessions or selections.
export function OnlineRelease({ release, expected, setSaving }: Selection) {
  const user = useSessionUser();
  const { i18n } = useTranslation("inferenceTemplates");
  const key = [i18n.language, user?.tenant?.id, user?.id, user?.role, releaseQuery(release), expected?.manifest_sha].join("|");
  return <ReleaseSession key={key} release={release} expected={expected} setSaving={setSaving} admin={user?.role === "admin"} />;
}

function ReleaseSession({ release, expected, admin, setSaving }: Selection & { admin: boolean }) {
  const { t } = useTranslation("inferenceTemplates");
  const { hub, plan_id, release_id } = release;
  const [detail, setDetail] = useState<CommunityResolvedDetail>();
  const [error, setError] = useState<string>();
  const [retry, setRetry] = useState(0);
  const [review, setReview] = useState<CommunityReview>();
  const [copy, setCopy] = useState<CommunityCopy>();
  const navigate = useNavigate();
  const failureMessage = useCallback((reason: unknown) => {
    if (reason instanceof APIError) {
      if (reason.status === 503) return t("releaseReview.unreachable");
      if (reason.code === "COMMUNITY_UNTRUSTED") return t("releaseReview.untrusted");
      if (reason.code === "COMMUNITY_RELEASE_CONFLICT") return t("releaseReview.changed");
      return reason.message;
    }
    return t("catalog.detailsFailed");
  }, [t]);

  useEffect(() => {
    const controller = new AbortController();
    const ref = { hub, plan_id, release_id };
    async function read() {
      const copies = await api.community.copies(controller.signal).catch(() => undefined);
      if (controller.signal.aborted) return;
      const installed = copies?.items.find(c => sameRelease(ref, c));
      if (installed && (!expected || samePlan(installed, expected))) {
        setCopy(installed);
        return;
      }
      const result = await api.community.detail(ref, controller.signal);
      if (controller.signal.aborted) return;
      if (!validResolution(result) || !sameRelease(ref, result) || (expected && !samePlan(expected, result))) {
        setError(t("catalog.detailsFailed"));
        return;
      }
      setDetail(result);
      if (!admin) return;
      if (result.install_state === "imported" && result.local) {
        const rows = await api.community.original(result.local.copy_id, controller.signal);
        if (controller.signal.aborted) return;
        const local = rows.items.find(c => sameRelease(c, ref) && samePlan(c, result));
        if (local) setCopy(local);
        else setError(t("releaseReview.changed"));
        return;
      }
      const preview = await api.community.preview(ref, controller.signal);
      if (controller.signal.aborted) return;
      if (!sameReview(result, preview)) setError(t("releaseReview.changed"));
      else setReview({ ...preview, resolution: preview.resolution ?? result.resolution_source });
    }
    void read().catch(reason => { if (!controller.signal.aborted) setError(failureMessage(reason)); });
    return () => controller.abort();
  }, [hub, plan_id, release_id, expected, admin, retry, t, failureMessage]);

  const local = admin && <Link className="text-fg-brand hover:underline" state={{ localFile: true }}
    to={"/community/import?" + releaseQuery(release)}>{t("market.local")}</Link>;
  function reloadDetail() {
    setReview(undefined);
    setCopy(undefined);
    setError(undefined);
    setDetail(undefined);
    setRetry(value => value + 1);
  }

  if (error) return <div className="grid gap-4">
    <Notice role="alert" tone="danger" title={error} action={<Button variant="secondary" onClick={reloadDetail}>{t("flat.retry")}</Button>} />
    <div className="flex flex-wrap gap-4">
      <Link className="text-fg-brand hover:underline" to="/inference-templates?view=market">{t("views.market")}</Link>
      {local}
    </div>
  </div>;
  if (copy) return <LocalRelease copy={copy} setSaving={setSaving} onRemove={() => navigate(copiesPath,{ replace: true })} />;
  if (!detail) return <Spinner label={t("flow.loading")} />;
  const details = <>
    {detail.resolution_source === "release" && <Notice title={t("releaseReview.verified")} />}
    <ReleaseFacts detail={detail} />
    <section className="grid min-w-0 gap-3">
      <h2 className="text-base font-semibold">{t("catalog.panel")}</h2>
      <ResourceChecks detail={detail} />
    </section>
    {local}
  </>;
  return review ? <Confirmation key={review.preview_token} review={review} yaml={detail.yaml} setSaving={setSaving}
    recheck={reloadDetail}>{details}</Confirmation> :
    <ReleaseContent plan={detail} actions={admin ? <Spinner label={t("flow.loading")} /> : <Notice title={t("market.permissions")} />}>
      {details}
    </ReleaseContent>;
}

const codeRow = "max-sm:flex max-sm:flex-col max-sm:[&>[data-slot=detail-list-value]]:border-l-0";

function ReleaseFacts({ detail: d }: { detail: CommunityResolvedDetail }) {
  const { t, i18n } = useTranslation("inferenceTemplates");
  const info = d.display;
  const guide = (i18n.language.startsWith("zh") ? info?.guide_zh : info?.guide_en) || info?.guide_zh || info?.guide_en;
  const instructions = <>
    {info && <div className="text-label text-fg-muted">{[info.publisher_name, info.license, info.evidence_summary].filter(Boolean).join(" · ")}</div>}
    {guide ? <ReleaseGuide text={guide} /> : <div>{t("releaseReview.noGuide")}</div>}
  </>;
  return <>
    <section className="grid min-w-0 gap-3">
      <h2 className="text-base font-semibold">{t("releaseReview.configuration")}</h2>
      <DetailList className="template-model-facts grid gap-0 p-0">
        {d.resolution_source !== "release" && <>
          <Fact label={t("market.fields.engine")}>{d.engine}</Fact>
          <Fact label={t("market.fields.quantization")}>{d.quantization || "—"}</Fact>
        </>}
        <>
          <Fact label={t("market.fields.image")}>{d.image}</Fact>
          <Fact label={t("market.fields.weights")}>{d.weights}</Fact>
        </>
        {d.resolution_source !== "release" && <Fact label={t("market.fields.gpus")}>{[d.gpus.vendor, d.gpus.name, d.gpus.arch_id, d.gpus.cc].filter(Boolean).join(" · ")}</Fact>}
        <Fact label={t("market.fields.args")} className={codeRow}>
          <ReleaseCode field="args" text={JSON.stringify(d.args ?? [])} />
        </Fact>
        {d.pre_start_script && <Fact label={t("market.fields.pre_start_script")} className={codeRow}>
          <ReleaseCode field="pre_start_script" text={d.pre_start_script} />
        </Fact>}
        {!!d.min_client_capabilities?.length && <Fact label={t("releaseReview.capabilities")}>{d.min_client_capabilities.join(", ")}</Fact>}
        <Fact label={t("releaseReview.configHash")}><code className="break-all">{d.config_sha}</code></Fact>
      </DetailList>
    </section>
    <section className="grid min-w-0 gap-2">
      <h2 className="text-base font-semibold">{t("releaseReview.guide")}</h2>
      {instructions}
    </section>
  </>;
}
