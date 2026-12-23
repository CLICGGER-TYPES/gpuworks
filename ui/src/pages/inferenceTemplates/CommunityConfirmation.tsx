import { useEffect, useRef, useState, type ReactNode } from "react";
import { useNavigate } from "react-router-dom";
import { useTranslation } from "react-i18next";
import { api, type CommunityCopy, type CommunityImport, type CommunityReview, type CommunityRisk } from "../../api";
import { APIError } from "../../apiError";
import { Button } from "../../components/ui/button";
import { Checkbox } from "../../components/ui/checkbox";
import { formatTimeSec } from "../../i18n/datetime";
import { Notice } from "../../ui-kit/Notice";
import { message } from "../../ui-kit/feedback";
import { Changes, Requirements, Risks } from "./CommunityReview";
import { copyPath } from "./communityLinks";
import { ActionDialog, DeploymentStep } from "./DeploymentDialog";
import { ReleaseContent, type ReleaseRecord } from "./ReleaseContent";

type Intent = CommunityImport["intent"];
type Attempt = { key: string; metadata: CommunityImport };

// The high risks a refused confirmation lists, when the review did not show
// all of them: a source that serves no template text leaves some to be found
// in the downloaded original.
function revealedRisks(failure: APIError, shown: CommunityRisk[]): CommunityRisk[] | undefined {
  const risks = failure.code === "RISK_ACK_REQUIRED" ? failure.params?.risks : undefined;
  if (!Array.isArray(risks) || !risks.every(risk => typeof risk?.id === "string")) return undefined;
  return risks.some(risk => !shown.some(known => known.id === risk.id)) ? risks : undefined;
}

export function Confirmation({ file, review, setSaving, recheck, onCancel, children, yaml, record }: {
  record?: ReleaseRecord;
  file?: File; review: CommunityReview; setSaving?: (value: boolean) => void; recheck: () => void;
  onCancel?: () => void; children?: ReactNode; yaml?: string;
}) {
  const { t } = useTranslation("inferenceTemplates");
  const navigate = useNavigate();
  const [intent, choose] = useState<Intent>();
  const [target, setTarget] = useState<CommunityCopy>();
  const [stage, setStage] = useState("");
  const [launching, setLaunching] = useState(false);
  const [accepted, setAccepted] = useState<string[]>([]);
  const [revealed, setRevealed] = useState<CommunityRisk[]>();
  const [replace, setReplace] = useState(false);
  const [busy, setBusy] = useState<Intent>();
  const [retry, setRetry] = useState<Attempt>();
  const [error, setError] = useState("");
  const [blockers, setBlockers] = useState(review.blockers ?? []);
  const [invalid, setInvalid] = useState(false);
  const [blocked, setBlocked] = useState(!review.can_deploy);
  const active = useRef(true);
  const pending = useRef(false);
  // Without a deadline the server alone decides whether the ticket still holds.
  const deadline = review.deadline ?? Infinity;
  useEffect(() => {
    active.current = true;
    const timer = deadline === Infinity ? undefined : window.setTimeout(() => setInvalid(true), Math.max(0, deadline - performance.now()));
    return () => { active.current = false; window.clearTimeout(timer); };
  }, [deadline]);

  const upgrade = review.expected_local_release_id !== null && review.expected_local_release_id !== review.release_id;
  const risks = revealed ? [...review.risks.filter(risk => risk.level !== "high"), ...revealed] : review.risks;
  const acknowledged = risks.every(risk => risk.level !== "high" || accepted.includes(risk.id));
  const allowed = review.can_import && acknowledged && (!upgrade || intent === "deploy_only" || replace);
  const frozen = Boolean(busy || retry);
  const disabled = !allowed || Boolean(busy) || invalid || Boolean(retry);

  async function submit(intent: Intent) {
    if (pending.current || !allowed || (intent !== "import_only" && blocked)) return;
    if (!retry && (invalid || deadline <= performance.now())) {
      setInvalid(true);
      return;
    }
    // Give the user a fresh review, never carry consent into a new ticket.
    if (!retry && deadline - performance.now() < 10000) {
      recheck();
      return;
    }
    // After an ambiguous failure only the exact request can be retried.
    // Keep the file, key and ticket together, solely in this mounted form.
    const attempt: Attempt = retry ?? {
      key: Array.from(crypto.getRandomValues(new Uint8Array(16)), b => b.toString(16).padStart(2, "0")).join(""),
      metadata: { preview_token: review.preview_token, expected_local_release_id: review.expected_local_release_id,
        accepted_risk_ids: [...accepted].sort(), intent },
    };
    pending.current = true;
    setBusy(intent);
    setSaving?.(true);
    setError("");
    try {
      const result = await api.community.confirm(attempt.metadata, attempt.key, file, review.etag);
      if (!active.current) return;
      if (result.release_id !== review.release_id || !result.copy_id || result.next !== (intent === "import_only" ? "copies" : intent) ||
          (intent === "deploy_only" && (!result.template_id || !result.local_spec_name ||
            (result.reused ? !!result.stage_id : !result.stage_id)))) {
        setInvalid(true);
        setRetry(undefined);
        setError(t("market.checkResult"));
        return;
      }
      setRetry(undefined);
      if (intent === "import_only") {
        message.success(t(result.reused ? "market.reused" : "market.saved"));
        navigate(copyPath(result.copy_id), { replace: true });
      } else if (intent === "deploy_only" && result.template_id && result.local_spec_name) {
        setStage(result.stage_id ?? "");
        setTarget({ ...review, copy_id: result.copy_id, template_id: result.template_id, local_spec_name: result.local_spec_name, revision: 0 });
      } else {
        const { items } = await api.community.copies();
        const copy = items.find(c => c.copy_id === result.copy_id && c.release_id === result.release_id && c.manifest_sha === review.manifest_sha);
        if (!active.current) return;
        if (copy) setTarget(copy);
        else { setInvalid(true); setError(t("market.changed")); }
      }
    } catch (failure) {
      if (!active.current) return;
      if (!(failure instanceof APIError) || failure.status >= 500) {
        setRetry(attempt);
        setError(t("market.uncertain"));
      } else {
        setRetry(undefined);
        const found = revealedRisks(failure, risks);
        setError(found ? t("market.revealedRisks") : failure.message);
        if (found) {
          // The ticket still holds. Only what was already accepted stays so.
          setRevealed(found);
          setAccepted(ids => ids.filter(id => found.some(risk => risk.id === id)));
        } else if (failure.code === "DEPLOYMENT_BLOCKED") {
          setBlocked(true);
          const reasons = failure.params?.blockers;
          if (Array.isArray(reasons)) setBlockers(reasons.filter(reason => typeof reason === "string"));
        } else {
          setInvalid(true);
          setAccepted([]);
          setReplace(false);
        }
      }
    } finally {
      pending.current = false;
      if (active.current) { setSaving?.(false); setBusy(undefined); }
    }
  }


  function close() {
    if (busy || launching) return;
    if (stage) void api.community.cancelStage(stage).catch(() => message.error(t("flow.cleanup")));
    if (target?.copy_id && intent === "configure") {
      navigate(copyPath(target.copy_id), { replace: true });
      return;
    }
    choose(undefined);
    // An uncertain request can only be replayed with its original consent and key.
    if (retry) return;
    setAccepted([]);
    setReplace(false);
    if (target) recheck();
  }

  const only = t(upgrade ? "flow.update" : "market.only");
  const both = t(upgrade ? "flow.updateDeploy" : "market.configure");
  const deploy = t("flow.deployOnly");
  const available = review.can_import && !blocked && review.resolution !== "release";
  const selected = intent === "deploy_only" ? deploy : intent === "configure" ? both : only;
  const saving = !!busy || launching;
  const checkAgain = <Button variant="secondary" disabled={frozen} onClick={recheck}>{t("market.recheck")}</Button>;
  return <>
    <ReleaseContent record={record} plan={{...review, yaml: yaml ?? review.yaml}} actions={retry ? <Button onClick={() => choose(retry.metadata.intent)}>{t("flat.retry")}</Button> :
      invalid ? checkAgain : <>
        <Button variant={available ? "primary" : "secondary"} disabled={!available} onClick={() => choose("configure")}>{both}</Button>
        <Button variant="secondary" disabled={!available} onClick={() => choose("deploy_only")}>{deploy}</Button>
        <Button variant={available ? "secondary" : "primary"} disabled={!review.can_import} onClick={() => choose("import_only")}>{only}</Button>
        {blocked && checkAgain}
        {onCancel && <Button variant="ghost" onClick={onCancel}>{t("flat.cancel")}</Button>}
      </>}>
      {invalid && <Notice tone="warning" title={t(file ? "market.expired" : "releaseReview.expired")} />}
      {!review.can_import && <Notice tone="warning" title={t("market.cannotSave")} />}
      <Changes review={review} />
      {blocked && <Requirements review={review} blockers={blockers} />}
      {children}
      {file && !blocked && <Requirements review={review} blockers={blockers} />}
    </ReleaseContent>
    {intent && <ActionDialog title={selected} busy={saving} subtitle={review.spec_name + " · " + review.version} onClose={close}>
      {target ? <DeploymentStep copy={target} stageID={stage} saved={intent === "configure"} setSaving={v => { setLaunching(v); setSaving?.(v); }} /> : <>
        <Notice title={t(intent === "deploy_only" ? "flow.stageHint" : intent === "configure" ? "flow.bothHint" : "flow.onlyHint")} />
        <Requirements review={review} blockers={blockers} />
        <Risks risks={risks} accepted={accepted} onAccept={setAccepted} disabled={frozen || invalid} />
        {upgrade && intent !== "deploy_only" && <label className="flex items-center gap-2">
          <Checkbox checked={replace} disabled={frozen || invalid} onCheckedChange={value => setReplace(Boolean(value))} />
          {t("market.replace", { version: review.version, publisher: review.publisher_id })}
        </label>}
        {error && <Notice role="alert" tone="danger" title={error} />}
        <span role="status">{invalid && !retry ? t(file ? "market.expired" : "releaseReview.expired") : t("market.expires", { time: formatTimeSec(review.expires_at) })}</span>
        <div className="flex flex-wrap items-center justify-end gap-2">
          <Button variant="tertiary" disabled={saving} onClick={close}>{t("flat.cancel")}</Button>
          {retry ? <Button disabled={saving} loading={saving} onClick={() => void submit(retry.metadata.intent)}>{t("flat.retry")}</Button> :
            invalid ? checkAgain : blocked && intent !== "import_only" ?
              <Button onClick={() => { setAccepted([]);setReplace(false);choose("import_only"); }}>{only}</Button> :
              <Button disabled={disabled} loading={saving} onClick={() => void submit(intent)}>
                {t(intent === "deploy_only" ? "flow.prepare" : intent === "configure" ? "flow.saveNext" : upgrade ? "flow.confirmUpdate" : "flow.confirm")}
              </Button>}
        </div>
      </>}
    </ActionDialog>}
  </>;
}
