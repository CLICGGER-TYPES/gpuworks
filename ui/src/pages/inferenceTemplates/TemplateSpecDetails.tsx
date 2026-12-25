import { useTranslation } from "react-i18next";
import type { EvaluateResponse, InferenceSpec, InferenceTemplate } from "../../api";
import EmptyState from "../../components/EmptyState";
import MarkdownContent from "../../components/MarkdownContent";
import { Tabs, TabsList, TabItem, TabPanel } from "../../components/ui/tabs";
import { SpecMonitoring } from "./SpecFacts";
import SpecRuntime from "./SpecRuntime";
import SpecUsage from "./SpecUsage";

export default function TemplateSpecDetails({ model, spec, preview, loading = false, online = false }: {
  model: InferenceTemplate;
  spec: InferenceSpec;
  preview?: EvaluateResponse;
  loading?: boolean;
  online?: boolean;
}) {
  const { t, i18n } = useTranslation("inferenceTemplates");
  const readme = i18n.language.startsWith("zh") ? model.readme_zh_cn_content : model.readme_en_content;
  return <Tabs defaultValue="details" variant="underline">
    <TabsList aria-label={t("flat.details")} className="mx-0 mb-4 gap-6 px-0">
      <TabItem value="details" label={t("detail.configuration")} className="px-0" />
      <TabItem value="usage" label={t("detail.usage")} className="px-0" />
      <TabItem value="monitoring" label={t("facts.monitoring")} className="px-0" />
      <TabItem value="readme" label={t("detail.instructions")} className="px-0" />
    </TabsList>
    <TabPanel value="details" keepMounted><SpecRuntime key={spec.id} spec={spec} preview={preview} loading={loading} online={online} /></TabPanel>
    <TabPanel value="usage" keepMounted><SpecUsage spec={spec} templateID={online ? undefined : model.id} /></TabPanel>
    <TabPanel value="monitoring"><SpecMonitoring spec={spec} /></TabPanel>
    <TabPanel value="readme">{readme ? <MarkdownContent content={readme} /> : <EmptyState compact description={t("detail.noInstructions")} />}</TabPanel>
  </Tabs>;
}
