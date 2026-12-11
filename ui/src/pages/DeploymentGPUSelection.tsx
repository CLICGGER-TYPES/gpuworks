import { useTranslation } from "react-i18next";
import { Link } from "react-router-dom";
import { api, useEventPayload, usePolling, type Deployment } from "../api";
import { apiErrorText } from "../apiError";
import { Button } from "../components/ui/button";
import { draftGPUSelection } from "./deploy/deployDraftValues";

export function GPUSelectionText({ indexes, multi = false }: { indexes: number[]; multi?: boolean }) {
  const { t } = useTranslation("deployments");
  const label = indexes.length
    ? t(multi ? "detail.placement.gpuSelection.multiPinned" : "detail.placement.gpuSelection.pinned", { indexes: indexes.join(", ") })
    : t(multi ? "detail.placement.gpuSelection.multiAuto" : "detail.placement.gpuSelection.auto");
  return <span>{label}</span>;
}

export default function DeploymentGPUSelection({ dep }: { dep: Deployment }) {
  const multi = (dep.nnodes ?? 1) > 1;
  if (multi && dep.placement_mode !== "manual") return <GPUSelectionText indexes={[]} multi />;
  return <DraftGPUSelection key={dep.id} dep={dep} multi={multi} />;
}

function DraftGPUSelection({ dep, multi }: { dep: Deployment; multi: boolean }) {
  const { t } = useTranslation("deployments");
  const { t: tc } = useTranslation("common");
  const draft = usePolling(() => api.deploymentDraft(dep.id), 0);
  useEventPayload("deployment", event => {
    const placementChanged = event.reason === "edit" || event.reason === "requirements";
    if (event.reason === "session-restored" || (event.key === String(dep.id) && placementChanged)) {
      void draft.refresh();
    }
  });
  if (draft.error) return <>
    <span role="alert">{apiErrorText(tc, draft.error)}</span>
    <Button variant="tertiary" size="xs" onClick={() => void draft.refetch()}>{tc("actions.retry")}</Button>
  </>;
  if (!draft.data) return <span role="status">{tc("picker.loading")}</span>;
  const { deployment } = draft.data;
  if (!multi && deployment.placement_mode !== "manual") return <GPUSelectionText indexes={[]} />;
  const selection = draftGPUSelection(deployment.placement);
  return <div className="inline-flex flex-wrap items-center gap-2">
    <GPUSelectionText indexes={selection?.indexes ?? []} multi={multi} />
    {dep.desired_state !== "deleting" && !draft.data.locked.includes("placement") && (
      <Button asChild variant="tertiary" size="xs">
        <Link to={`/deploy?edit=${dep.id}&focus=gpu_indexes`} aria-label={t("detail.placement.gpuSelection.edit")}>{t("detail.edit")}</Link>
      </Button>
    )}
  </div>;
}
