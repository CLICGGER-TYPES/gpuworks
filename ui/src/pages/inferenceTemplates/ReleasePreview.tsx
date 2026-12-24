import { lazy, Suspense } from "react";
import { useTranslation } from "react-i18next";
import { Spinner } from "../../ui-kit/Spinner";
import { CodeViewer } from "./CodeViewer";

const GuideMarkdown = lazy(() => import("./GuideMarkdown"));

export function YamlPreview({ text }: { text: string }) {
  return <CodeViewer name="model.yaml" text={text} yaml />;
}

export function ReleaseCode({ field, text }: { field: "args" | "pre_start_script"; text: string }) {
  const { t } = useTranslation("inferenceTemplates");
  return <CodeViewer className="max-h-[min(45dvh,360px)] w-full overflow-auto rounded-none border-0 bg-transparent"
    name={field === "args" ? "args.json" : "pre_start.sh"} label={t(`market.fields.${field}`)} text={text}
    yaml={field === "args"} toolbar={false} lineNumbers={false} wrap />;
}

export function ReleaseGuide({ text }: { text: string }) {
  const { t } = useTranslation("inferenceTemplates");
  return <Suspense fallback={<Spinner label={t("flow.loading")} />}>
    <GuideMarkdown text={text} />
  </Suspense>;
}
