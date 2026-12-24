import type { ReactNode } from "react";
import { useTranslation } from "react-i18next";
import type { InferenceSpec } from "../../api";
import { Badge } from "../../components/ui/badge";
import { DetailListItem, DetailListLabel, DetailListValue } from "../../components/ui/detail-list";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "../../components/ui/table";
import EmptyState from "../../components/EmptyState";
import type { InferenceAPIMetrics } from "../../inferenceApi";
import { cn } from "../../lib/utils";
import { HelpTip } from "../../ui-kit/HelpTip";

export function DetailField({ label, children, stacked = false }: { label: ReactNode; children: ReactNode; stacked?: boolean }) {
  return <DetailListItem className={stacked ? "flex-col items-stretch gap-1" : undefined}>
    <DetailListLabel>{label}</DetailListLabel>
    <DetailListValue className={cn("[overflow-wrap:anywhere]", stacked && "ml-0 w-full max-w-none text-left")}>{children}</DetailListValue>
  </DetailListItem>;
}

export function Fact({ label, children, className }: { label: string; children: ReactNode; className?: string }) {
  return <DetailListItem className={cn("col-span-2 grid grid-cols-subgrid items-stretch gap-0 py-0 outline outline-border-subtle", className)}>
    <DetailListLabel className="flex items-center bg-surface-raised px-3 py-2 font-normal text-fg-muted [overflow-wrap:anywhere]">{label}</DetailListLabel>
    <DetailListValue className="col-start-2 col-end-[-1] ml-0 flex max-w-none flex-wrap items-center gap-1.5 border-l border-border-subtle px-3 py-2 text-left text-fg-default [overflow-wrap:anywhere]">{children}</DetailListValue>
  </DetailListItem>;
}

function MetricMappings({ kind, entries }: { kind: "metricMap" | "requestStats"; entries?: InferenceAPIMetrics["map"] }) {
  const { t } = useTranslation("inferenceTemplates");
  if (!entries || !Object.keys(entries).length) return null;
  const title = t(`facts.${kind}`);
  return <section>
    <div className="mb-2 flex items-center gap-1.5">
      <h3 className="text-body font-semibold">{title}</h3>
      <HelpTip label={t(`facts.${kind}HelpLabel`)} content={t(`facts.${kind}Help`)} />
    </div>
    <Table size="sm" variant="bordered" aria-label={title} className="table-fixed">
      <TableHeader><TableRow>
        {(["sourceField", "platformMetric", "scale"] as const).map(column => {
          const label = t(`facts.${column}`);
          return <TableHead key={column} scope="col" aria-label={label} className={column === "scale" ? "w-28" : undefined}>
            <span className="inline-flex items-center gap-1.5">
              {label}
              <HelpTip label={t("facts.mappingColumnHelpLabel", { table: title, column: label })}
                content={t(`facts.${kind}Columns.${column}Help`)} />
            </span>
          </TableHead>;
        })}
      </TableRow></TableHeader>
      <TableBody>{Object.entries(entries).map(([source, rule]) =>
        <TableRow key={source}>
          <TableCell className="whitespace-normal [overflow-wrap:anywhere]"><code>{source}</code></TableCell>
          <TableCell className="whitespace-normal [overflow-wrap:anywhere]"><code>{typeof rule === "string" ? rule : rule.to}</code></TableCell>
          <TableCell className="tabular-nums">{typeof rule === "string" ? 1 : rule.scale ?? 1}</TableCell>
        </TableRow>)}</TableBody>
    </Table>
  </section>;
}

export function SpecMonitoring({ spec }: { spec: InferenceSpec }) {
  const { t } = useTranslation("inferenceTemplates");
  const metrics = spec.api?.metrics;
  const requestStats = spec.api?.request_stats;
  const hasCollection = metrics && (metrics.endpoint || metrics.port || metrics.format || metrics.inherit);
  if (!hasCollection && !Object.keys(metrics?.map ?? {}).length && !Object.keys(requestStats ?? {}).length) {
    return <EmptyState compact description={t("facts.noMonitoring")} />;
  }
  const collectionLabel = t(metrics?.endpoint ? "facts.metricsEndpoint" : "facts.metricCollection");
  return <div className="grid gap-4">
    {hasCollection && <section aria-label={collectionLabel} className="flex min-w-0 flex-wrap items-center gap-2">
      <h3 className="m-0 text-base font-semibold text-fg-default">{collectionLabel}</h3>
      {metrics.endpoint && <Badge size="sm" status="info" className="h-auto! min-h-badge-sm whitespace-normal [overflow-wrap:anywhere]">{metrics.endpoint}</Badge>}
      {metrics.format && <span className="inline-flex items-center gap-1.5">
        <Badge size="sm">{metrics.format === "json" ? "JSON" : "Prometheus"}</Badge>
        <HelpTip label={t("facts.metricsFormatHelpLabel")} content={t(metrics.format === "json" ? "facts.jsonEndpointHelp" : "facts.prometheusEndpointHelp")} />
      </span>}
      {metrics.port === "separate" && <Badge size="sm">{t("facts.separatePort")}</Badge>}
      {metrics.inherit && <Badge size="sm" className="h-auto! min-h-badge-sm whitespace-normal [overflow-wrap:anywhere]">{t("facts.inherit", { engine: metrics.inherit })}</Badge>}
    </section>}
    <MetricMappings kind="metricMap" entries={metrics?.map} />
    <MetricMappings kind="requestStats" entries={requestStats} />
  </div>;
}
