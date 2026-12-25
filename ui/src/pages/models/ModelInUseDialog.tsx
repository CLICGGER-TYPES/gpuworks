import { useState } from "react";
import { useTranslation } from "react-i18next";
import { manifestGrants, useConsoleActions } from "../../extensions/featureAccess";
import { Link } from "react-router-dom";
import { Button } from "../../components/ui/button";
import { Dialog, DialogContent, DialogFooter, DialogHeader, DialogTitle } from "../../components/ui/dialog";
import { Notice } from "../../ui-kit/Notice";
import { deploymentReferences, type DeploymentReference } from "../../deploymentReferences";

/** A deployment that keeps a model from being deleted (MODEL_IN_USE params). */
export type ModelReference = DeploymentReference;

/** The deployments a refused deletion names, and whether they can all go with the model. */
export const modelReferences = deploymentReferences;

/**
 * Says which deployments keep a model, each linked to its page. When the
 * server says every one is stopped and runs nothing, it offers to delete them
 * together with the model; the server decides that, not this dialog (GWKS-530).
 */
export default function ModelInUseDialog({ name, deployments, deletable, onDeleteWith, onClose }: {
  name: string;
  deployments: ModelReference[];
  deletable: boolean;
  onDeleteWith: () => Promise<void>;
  onClose: () => void;
}) {
  const { t } = useTranslation("models");
  const { t: tCommon } = useTranslation("common");
  const [busy, setBusy] = useState(false);
  const remove = async () => {
    setBusy(true);
    try { await onDeleteWith(); } finally { setBusy(false); }
  };
  return (
    <Dialog open onOpenChange={(open) => { if (!open && !busy) onClose(); }}>
      <DialogContent closeButtonLabel={tCommon("actions.close")} closeButtonDisabled={busy} style={{ width: "min(640px, calc(100vw - 32px))" }} className="flex flex-col gap-4">
        <DialogHeader><DialogTitle>{t("inUse.title", { name })}</DialogTitle></DialogHeader>
        <Notice tone={deletable ? "info" : "warning"} title={t(deletable ? "inUse.idle" : "inUse.running", { count: deployments.length })} />
        <ul className="m-0 flex list-none flex-col gap-1 p-0">
          {deployments.map((d) => (
            <li key={d.id} className="flex flex-wrap items-center gap-2">
              <ModelDeploymentLink deployment={d} />
              <span className="text-fg-muted">{t("inUse.row", { state: t(`inUse.state.${d.state}`, { defaultValue: d.state }), count: d.instances })}</span>
            </li>
          ))}
        </ul>
        <DialogFooter>
          <Button variant="secondary" disabled={busy} onClick={onClose}>{tCommon("actions.close")}</Button>
          {deletable && <Button variant="destructive" loading={busy} onClick={() => void remove()}>{t("inUse.deleteWith", { count: deployments.length })}</Button>}
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

export function ModelDeploymentLink({ deployment }: { deployment: ModelReference }) {
  const { manifest } = useConsoleActions();
  const label = deployment.name || `#${deployment.id}`;
  return manifestGrants(manifest, "deployments.read")
    ? <Link to={`/deployments?deployment=${deployment.id}`}>{label}</Link>
    : <>{label}</>;
}
