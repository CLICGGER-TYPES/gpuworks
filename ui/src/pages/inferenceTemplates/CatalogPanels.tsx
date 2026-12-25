import { useTranslation } from "react-i18next";
import { api, usePolling, type InferenceSpec, type InferenceTemplate } from "../../api";
import { Spinner } from "../../ui-kit/Spinner";
import { Notice } from "../../ui-kit/Notice";
import { Button } from "../../components/ui/button";
import { YamlPreview } from "./ReleasePreview";
import SpecRuntime from "./SpecRuntime";
import { SpecAssets } from "./SpecDependencies";
import TemplateExportButton from "./TemplateExportButton";

export function CatalogRuntime({ id, spec }: { id: number; spec: InferenceSpec }) {
  // The server picks a preview node after checking placement and compatibility.
  const { data, error } = usePolling(() => api.evaluate({ template_id: id, template_spec_source: spec.source,
    template_spec_name: spec.name, placement_mode: "auto", engine: spec.engine, quick_params: {}, placement: {} }), 0, [id, spec.source, spec.name]);
  return <>
    {error && <Notice tone="warning" title={error.message} />}
    <SpecRuntime spec={spec} preview={data ?? undefined} loading={!data && !error} />
  </>;
}

export function CatalogFiles({ model, spec }: { model: InferenceTemplate; spec: InferenceSpec }) {
  const { t } = useTranslation("inferenceTemplates");
  const { data, error, refetch } = usePolling(() => api.inferenceTemplateYAML(model.model_id, spec.source, spec.name), 0, [model.id, spec.source, spec.name]);
  return <>
    {model.can_export && <div className="flex flex-wrap items-center justify-between gap-2">
      <code className="min-w-0 text-fg-muted [overflow-wrap:anywhere]">{spec.name}</code>
      <TemplateExportButton model={model} spec={spec} />
    </div>}
    {error ? <Notice tone="warning" title={error.message} action={<Button variant="ghost" onClick={() => void refetch()}>{t("flat.retry")}</Button>} /> :
      data == null ? <Spinner label={t("page.loading")} /> : <YamlPreview text={data} />}
    <SpecAssets assets={spec.assets} />
  </>;
}
