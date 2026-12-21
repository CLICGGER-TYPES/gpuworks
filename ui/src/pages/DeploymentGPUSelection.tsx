import { useTranslation } from "react-i18next";
import { Link } from "react-router-dom";
import type { Deployment } from "../api";
import { Button } from "../components/ui/button";

export function GPUSelectionText({ indexes, multi = false }: { indexes: number[]; multi?: boolean }) {
  const { t } = useTranslation("deployments");
  const label = indexes.length
    ? t(multi ? "detail.placement.gpuSelection.multiPinned" : "detail.placement.gpuSelection.pinned", { indexes: indexes.join(", ") })
    : t(multi ? "detail.placement.gpuSelection.multiAuto" : "detail.placement.gpuSelection.auto");
  return <span>{label}</span>;
}

export default function DeploymentGPUSelection({ dep }: { dep: Deployment }) {
  const { t } = useTranslation("deployments");
  const selection = dep.gpu_selection;
  if (!selection) return null;
  return <div className="inline-flex flex-wrap items-center gap-2">
    <GPUSelectionText indexes={selection.indexes ?? []} multi={(dep.nnodes ?? 1) > 1} />
    {selection.editable && (
      <Button asChild variant="tertiary" size="xs">
        <Link to={`/deploy?edit=${dep.id}&focus=gpu_indexes`} aria-label={t("detail.placement.gpuSelection.edit")}>{t("detail.edit")}</Link>
      </Button>
    )}
  </div>;
}
