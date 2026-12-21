import { useTranslation } from "react-i18next";
import type { WeightSource } from "../../api";
import CopyButton from "../../components/CopyButton";
import { DetailListItem, DetailListLabel, DetailListSection, DetailListSectionLabel, DetailListValue } from "../../components/ui/detail-list";
import { Tooltip } from "../../components/ui/tooltip";
import { ConsoleIcon } from "../../ui-kit/consoleIcons";
import { repoUrl } from "../models/discovery/hubs";

export type Resources = { image?: string; weights?: WeightSource[] | string };

export function CopyableValue({ value }: { value: string }) {
  const { t } = useTranslation("inferenceTemplates");
  return <span className="flex min-w-0 items-start justify-end gap-1">
    <code className="min-w-0 [overflow-wrap:anywhere]">{value}</code>
    <CopyButton className="-my-1 shrink-0" size="xs" label={t("runtime.copy", { field: value })} text={value} />
  </span>;
}

function WeightLink({ source }: { source: WeightSource | string }) {
  const { t } = useTranslation("inferenceTemplates");
  const raw = typeof source === "string" ? source : source.provider + ":" + source.repo_id;
  // The market may shorten revisions. Link only to recognized repository roots.
  const match = /^(huggingface|modelscope):([\w-][\w.-]*)\/([\w-][\w.-]*)(?:@[^\s|]+)?$/i.exec(raw);
  const suffix = typeof source === "string" ? "" :
    (source.revision ? "@" + source.revision : "") + (source.subfolder ? "/" + source.subfolder : "");
  const provider = match?.[1].toLowerCase();
  const local = /^local:(.+)$/i.exec(raw);
  const label = match && (provider === "modelscope" || provider === "huggingface") ?
    <Tooltip content={raw + suffix} className="max-w-[min(24rem,80vw)] [overflow-wrap:anywhere]">
      <a className="inline-flex min-w-0 items-center gap-1.5 text-fg-default underline-offset-4 hover:text-fg-brand hover:underline"
        href={repoUrl(provider, match[2] + "/" + match[3])} target="_blank" rel="noopener noreferrer">
        <img src={"/provider-logos/" + provider + ".svg"} className="size-4 shrink-0" alt="" />
        <span className="min-w-0 [overflow-wrap:anywhere]">{provider}:{match[2]}</span>
        <ConsoleIcon.external size={13} className="shrink-0 text-fg-subtle" aria-hidden />
      </a>
    </Tooltip> : <span className="min-w-0 [overflow-wrap:anywhere]">
      {local && <span className="block text-label">{t("weightSources.local")}</span>}
      <code>{local?.[1] ?? raw}{suffix}</code>
    </span>;
  return <div className="flex max-w-full items-center justify-end gap-1">
    {label}
    {typeof source !== "string" && <CopyButton size="xs" className="shrink-0" text={source.repo_id}
      label={t("runtime.copy", { field: source.repo_id })} />}
  </div>;
}

export function DeploymentResources({ image, weights }: Resources) {
  const { t } = useTranslation("inferenceTemplates");
  const sources = typeof weights === "string" ? weights.split("|").map(s => s.trim()).filter(Boolean) : weights;
  return <DetailListSection>
    <DetailListSectionLabel>{t("runtime.deploymentResources")}</DetailListSectionLabel>
    <DetailListItem className="items-start">
      <DetailListLabel>{t("runtime.image")}</DetailListLabel>
      <DetailListValue>{image ? <CopyableValue value={image} /> : "—"}</DetailListValue>
    </DetailListItem>
    <DetailListItem className="items-start">
      <DetailListLabel>{t("runtime.weights")}</DetailListLabel>
      <DetailListValue className="flex flex-col items-end gap-1">
        {sources?.length ? sources.map((source, index) => <WeightLink key={index} source={source} />) : "—"}
      </DetailListValue>
    </DetailListItem>
  </DetailListSection>;
}
