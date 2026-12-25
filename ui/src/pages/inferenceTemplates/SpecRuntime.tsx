import { useTranslation } from "react-i18next";
import type { EvaluateResponse, InferenceSpec } from "../../api";
import { Spinner } from "../../ui-kit/Spinner";
import { CopyableValue } from "./DeploymentResources";
import { RuntimeDetails } from "./RuntimeDetails";
import { predicateLabel } from "../inferenceTemplateFlat";
import { SpecAssets, SpecModels } from "./SpecDependencies";
import { DetailField } from "./SpecFacts";

export default function SpecRuntime({ spec, preview, loading, online }: {
  spec: InferenceSpec; preview?: EvaluateResponse; loading: boolean; online?: boolean;
}) {
  const { t } = useTranslation("inferenceTemplates");
  const commandTitle = t("flat.commandPreview");
  return <div className="flex min-w-0 flex-col gap-4">
    <RuntimeDetails resources={{ image: spec.image, weights: spec.weight_sources }} startup={spec}
      dependencies={<SpecModels components={spec.components} />}
      preview={!online && (loading || preview) && <div className="grid min-w-0 gap-1">
        <span className="text-label text-fg-muted">{commandTitle}</span>
        {loading ? <span className="[&_[role=status]>span:last-child]:sr-only"><Spinner label={t("runtime.previewLoading")} /></span> :
          <pre className="template-command-preview" aria-label={commandTitle}>{JSON.stringify(preview?.command || [...(preview?.entrypoint || []), ...(preview?.argv || [])], null, 2)}</pre>}
      </div>}>
      {spec.catalog_version && <DetailField label={t("detail.source")}>{spec.catalog_channel} · {spec.catalog_version}</DetailField>}
      <DetailField label={t("detail.engine")}>{spec.engine} · {spec.quantization}</DetailField>
      {spec.multi_node && <DetailField label={t("runtime.layout")}>
        {t("runtime.multiLayout", { ...spec.multi_node })}
      </DetailField>}
      {spec.pd_mode && <DetailField label={t("runtime.layout")}>
        <div>{spec.pd_mode}</div>
        {Object.entries(spec.pd_roles || {}).map(([role, shape]) => (
          <div key={role}>{role} · {t("runtime.pdLayout", { ...shape })}</div>
        ))}
      </DetailField>}
      <DetailField label={t("flat.specID")}><CopyableValue value={spec.name} /></DetailField>
      <DetailField label={t("flat.gpus")}><code className="rounded-sm border border-border bg-surface-raised px-1 text-label">{predicateLabel(spec)}</code></DetailField>
      {spec.api?.health_endpoint && <DetailField label={t("facts.health")}><code>{spec.api.health_endpoint}</code></DetailField>}
      {!!spec.image_sources?.length && <DetailField label={t("flat.imageSources")}>
        <div className="flex flex-col gap-1">{spec.image_sources.map(source => <CopyableValue key={source} value={source} />)}</div>
      </DetailField>}
    </RuntimeDetails>
    <SpecAssets assets={spec.assets} />
  </div>;
}
