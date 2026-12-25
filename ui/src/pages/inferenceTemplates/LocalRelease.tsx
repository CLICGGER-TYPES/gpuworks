import { Link } from "react-router-dom";
import { useEffect, useState } from "react";
import { useSessionUser } from "../../components/sessionUser";
import { useTemplateServices } from "./TemplateDetail";
import { ConsoleIcon } from "../../ui-kit/consoleIcons";
import { useTranslation } from "react-i18next";
import { api, usePolling, type CommunityCopy, type CommunityResolvedDetail, type InferenceSpec } from "../../api";
import { Button } from "../../components/ui/button";
import { useIsAdmin } from "../../components/useIsAdmin";
import { Notice } from "../../ui-kit/Notice";
import { Spinner } from "../../ui-kit/Spinner";
import { CopyActions } from "./CommunityCopies";
import { releaseQuery, samePlan, validResolution } from "./communityLinks";
import { ActionDialog, DeploymentStep } from "./DeploymentDialog";
import { ReleaseContent } from "./ReleaseContent";

/** onStale reloads the caller's copy after another administrator changed it. */
export function LocalRelease({ copy, setSaving, onRemove, onStale, record, spec }: {
  record?: boolean; spec?: InferenceSpec;
  copy: CommunityCopy; setSaving?: (value: boolean) => void; onRemove: () => void; onStale: () => void;
}) {
  const { t } = useTranslation("inferenceTemplates");
  const admin = useIsAdmin();
  const [open, setOpen] = useState(false);
  const [busy, setBusy] = useState(false);
  const { data, loading, error, refetch } = usePolling(() => api.community.original(copy.copy_id), 0);
  const current = data?.items.find(c => samePlan(c, copy) && c.copy_id === copy.copy_id && c.revision === copy.revision);
  const services = useTemplateServices(record ? copy.template_id : 0, [{ source: "community", name: copy.local_spec_name }]);
  const session = useSessionUser();
  const online = session?.template_market_online || session?.template_market_local;
  const [publication, setPublication] = useState<CommunityResolvedDetail>();
  useEffect(() => {
    if (!record || !online || !current || current.revoked || error) return;
    // The verified original remains authoritative, including for offline use.
    // Enrich only the matching release's display and resource checks.
    const controller = new AbortController();
    const { hub, plan_id, release_id } = current;
    void api.community.detail({ hub, plan_id, release_id }, controller.signal).then(result => {
      if (!controller.signal.aborted && validResolution(result) && samePlan(result, current)) setPublication(result);
    }).catch(() => { /* The catalog is optional for a local original. */ });
    return () => controller.abort();
  }, [record, online, current, error]);
  return <>
    <ReleaseContent record={record ? { original: current ?? copy, spec: current ? spec : undefined, services,
      publication: current && !current.revoked && !error && online ? publication : undefined } : undefined} plan={current ?? copy} actions={<>
      {admin && <CopyActions copy={copy} onRemove={onRemove} onStale={onStale} compact={record} inUse={!!services.count} setSaving={setSaving} />}
      {current?.can_deploy === true && !current.revoked && !error &&
        <Button leadingIcon={ConsoleIcon.deployments} onClick={() => setOpen(true)}>{t("detail.deploy")}</Button>}
    </>}>
      {!record && <Notice title={t("market.readOnly")} />}
      {(current ?? copy).revoked && <Notice tone="danger" title={t("flow.revoked")} />}
      {current?.update && !current.revoked && <Link className="text-fg-brand hover:underline"
        to={"/community/import?" + releaseQuery({ hub: copy.hub, plan_id: copy.plan_id, release_id: current.update.release_id })}>
        {t("flow.updateTo", { version: current.update.version })}
      </Link>}
      {loading ? <Spinner label={t("flow.loading")} /> : error || !current ?
        <Notice tone="warning" title={error?.message || t("market.changed")} action={<Button variant="secondary" onClick={() => { if (error) void refetch(); else onStale(); }}>{t("flat.retry")}</Button>} /> :
        !record && <div className="grid gap-2"><div>{t("market.fields.image")} · {current.image}</div><div>{t("market.fields.weights")} · {current.weights}</div></div>}
    </ReleaseContent>
    {open && <ActionDialog busy={busy} title={t("detail.deploy")} subtitle={copy.spec_name + " · " + copy.version} onClose={() => setOpen(false)}>
      <DeploymentStep copy={copy} setSaving={v => {setBusy(v);setSaving?.(v);}} />
    </ActionDialog>}
  </>;
}
