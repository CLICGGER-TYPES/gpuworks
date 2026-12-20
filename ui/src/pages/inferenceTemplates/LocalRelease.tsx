import { Link } from "react-router-dom";
import { useState } from "react";
import { useTranslation } from "react-i18next";
import { api, usePolling, type CommunityCopy } from "../../api";
import { Button } from "../../components/ui/button";
import { useIsAdmin } from "../../components/useIsAdmin";
import { Notice } from "../../ui-kit/Notice";
import { Spinner } from "../../ui-kit/Spinner";
import { CopyActions } from "./CommunityCopies";
import { releaseQuery, sameRelease } from "./communityLinks";
import { ActionDialog, DeploymentStep } from "./DeploymentDialog";
import { ReleaseContent } from "./ReleaseContent";

export function LocalRelease({ copy, setSaving, onRemove }: {
  copy: CommunityCopy; setSaving?: (value: boolean) => void; onRemove: () => void;
}) {
  const { t } = useTranslation("inferenceTemplates");
  const admin = useIsAdmin();
  const [open, setOpen] = useState(false);
  const [busy, setBusy] = useState(false);
  const { data, loading, error, refetch } = usePolling(() => api.community.original(copy.copy_id), 0);
  const current = data?.items.find(c => sameRelease(c, copy) && c.copy_id === copy.copy_id && c.revision === copy.revision &&
    c.manifest_sha === copy.manifest_sha && c.file_sha === copy.file_sha && c.publisher_id === copy.publisher_id);
  return <>
    <ReleaseContent plan={current ?? copy} actions={<>
      {current?.can_deploy === true && !current.revoked && !error && <Button onClick={() => setOpen(true)}>{t("detail.deploy")}</Button>}
      {admin && <CopyActions copy={copy} onRemove={onRemove} />}
    </>}>
      <Notice title={t("market.readOnly")} />
      {(current ?? copy).revoked && <Notice tone="danger" title={t("flow.revoked")} />}
      {current?.update && !current.revoked && <Link className="text-fg-brand hover:underline"
        to={"/community/import?" + releaseQuery({ hub: copy.hub, plan_id: copy.plan_id, release_id: current.update.release_id })}>
        {t("flow.updateTo", { version: current.update.version })}
      </Link>}
      {loading ? <Spinner label={t("flow.loading")} /> : error || !current ?
        <Notice tone="warning" title={error?.message || t("market.changed")} action={<Button variant="secondary" onClick={() => void refetch()}>{t("flat.retry")}</Button>} /> :
        <div className="grid gap-2"><div>{t("market.fields.image")} · {current.image}</div><div>{t("market.fields.weights")} · {current.weights}</div></div>}
    </ReleaseContent>
    {open && <ActionDialog busy={busy} title={t("detail.deploy")} subtitle={copy.spec_name + " · " + copy.version} onClose={() => setOpen(false)}>
      <DeploymentStep copy={copy} setSaving={v => {setBusy(v);setSaving?.(v);}} />
    </ActionDialog>}
  </>;
}
