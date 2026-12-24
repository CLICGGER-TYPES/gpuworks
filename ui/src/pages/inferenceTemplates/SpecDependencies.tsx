import { useId, useState, type ReactNode } from "react";
import { useTranslation } from "react-i18next";
import type { InferenceSpec } from "../../api";
import { DetailList } from "../../components/ui/detail-list";
import { Button } from "../../components/ui/button";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "../../components/ui/table";
import { formatBytes } from "../../format";
import { DetailField } from "./SpecFacts";

function DependencyRow({ label, summary, children }: { label: string; summary: string; children: ReactNode }) {
  const { t } = useTranslation("inferenceTemplates");
  const [expanded, setExpanded] = useState(false);
  const id = useId();
  return <>
    <DetailField label={label}>
      <div className="flex flex-wrap items-center justify-end gap-x-2">
        <span className="min-w-0">{summary}</span>
        <Button size="xs" variant="link" aria-expanded={expanded} aria-controls={expanded ? id : undefined}
          onClick={() => setExpanded(!expanded)}>{t(expanded ? "facts.hideDetails" : "facts.showDetails")}</Button>
      </div>
    </DetailField>
    {expanded && <div role="group" id={id} className="grid min-w-0 gap-3">{children}</div>}
  </>;
}

export function SpecAssets({ assets }: { assets: InferenceSpec["assets"] }) {
  const { t } = useTranslation("inferenceTemplates");
  const headingId = useId();
  if (!assets?.length) return null;
  return <section aria-labelledby={headingId} className="grid min-w-0 gap-2">
    <h5 id={headingId} className="m-0 text-base font-semibold">{t("facts.assets")}</h5>
    <Table aria-labelledby={headingId} size="sm" variant="bordered" className="min-w-[32rem] table-fixed">
      <TableHeader><TableRow>
        <TableHead scope="col">{t("facts.file")}</TableHead>
        <TableHead scope="col" className="w-24">{t("facts.size")}</TableHead>
        <TableHead scope="col">SHA-256</TableHead>
        <TableHead scope="col">{t("facts.unpackTo")}</TableHead>
      </TableRow></TableHeader>
      <TableBody>{assets.map(asset => <TableRow key={asset.file}>
        <TableCell className="whitespace-normal [overflow-wrap:anywhere]"><code>{asset.file}</code></TableCell>
        <TableCell className="tabular-nums">{asset.size_bytes == null ? "—" : formatBytes(asset.size_bytes)}</TableCell>
        <TableCell className="whitespace-normal [overflow-wrap:anywhere]"><code>{asset.sha256}</code></TableCell>
        <TableCell className="whitespace-normal [overflow-wrap:anywhere]">{asset.unpack_to ? <code>{asset.unpack_to}</code> : "—"}</TableCell>
      </TableRow>)}</TableBody>
    </Table>
  </section>;
}

export function SpecModels({ components }: { components: InferenceSpec["components"] }) {
  const { t } = useTranslation("inferenceTemplates");
  const groups = new Map<string, NonNullable<InferenceSpec["components"]>>();
  for (const component of components ?? []) {
    if (component.role === "primary") continue;
    const group = groups.get(component.role);
    if (group) group.push(component);
    else groups.set(component.role, [component]);
  }

  return <>{Array.from(groups, ([roleKey, models]) => {
    const role = t(`facts.roles.${roleKey}`, { defaultValue: roleKey });
    const summary = models.length === 1 ? models[0].name : t("facts.modelCount", { count: models.length });
    return <DependencyRow key={roleKey} label={role} summary={summary}>
      {models.map(component => <div key={component.name} className="min-w-0">
        {models.length > 1 && <h4 className="mb-1 text-body font-medium [overflow-wrap:anywhere]">{component.name}</h4>}
        <DetailList aria-label={`${role} · ${component.name}`}>
          {component.model_id && <DetailField label={t("detail.modelID")}><code>{component.model_id}</code></DetailField>}
          <DetailField label={t("facts.mountPath")}><code>{component.mount_path}</code></DetailField>
          {component.weights.quantization && <DetailField label={t("facts.quantization")}>{component.weights.quantization}</DetailField>}
          <DetailField label={t("facts.weightSize")}>{component.weight_bytes > 0 ? formatBytes(component.weight_bytes) : "—"}</DetailField>
          {!!component.weights.sources?.length && <DetailField label={t("weightSources.title")}>
            <div className="grid gap-1">{component.weights.sources.map(source => <div key={JSON.stringify(source)}>
              {t(`weightSources.${source.provider.toLowerCase()}`, { defaultValue: source.provider })} · <code>{source.repo_id}{source.revision && `@${source.revision}`}{source.subfolder && `/${source.subfolder}`}</code>
            </div>)}</div>
          </DetailField>}
        </DetailList>
      </div>)}
    </DependencyRow>;
  })}</>;
}
