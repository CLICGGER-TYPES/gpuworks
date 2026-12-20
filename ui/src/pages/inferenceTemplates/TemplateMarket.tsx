import { useEffect, useState } from "react";
import { useLocation, useSearchParams } from "react-router-dom";
import { useTranslation } from "react-i18next";
import { api, type CommunityCatalogItem, type CommunityCatalogPage, type CommunityCatalogQuery } from "../../api";
import { APIError } from "../../apiError";
import ResourceTable, { type ResourceColumn } from "../../components/resourceTable/ResourceTable";
import { Badge } from "../../components/ui/badge";
import { Button } from "../../components/ui/button";
import { Checkbox } from "../../components/ui/checkbox";
import { Input } from "../../components/ui/input";
import { FilterChips } from "../../ui-kit/FilterChips";
import { Notice } from "../../ui-kit/Notice";
import { formatTimeSec } from "../../i18n/datetime";
import { ClusterFitBadge } from "./ClusterFit";
import { ClusterFitDrawer } from "./ClusterFitDrawer";

function readQuery(params: URLSearchParams): CommunityCatalogQuery {
  const source = params.get("source");
  const cursor = params.get("cursor");
  return {
    limit: 20,
    hub: params.get("hub") || undefined,
    q: params.get("q") || undefined,
    source: source === "community" || source === "official" ? source : undefined,
    engine: params.get("engine") || undefined,
    gpu: params.get("gpu") || undefined,
    compatible_only: params.get("compatible_only") === "true" || undefined,
    cursor: cursor || undefined,
    index_revision: cursor ? Number(params.get("index_revision")) : undefined,
  };
}

function searchFor(query: CommunityCatalogQuery) {
  const params = new URLSearchParams({ view: "market" });
  for (const key of ["hub", "q", "source", "engine", "gpu", "compatible_only", "cursor", "index_revision"] as const) {
    if (query[key]) params.set(key, String(query[key]));
  }
  return params;
}

function CatalogFilters({ query, apply }: { query: CommunityCatalogQuery; apply: (query: CommunityCatalogQuery) => void }) {
  const { t } = useTranslation("inferenceTemplates");
  const [draft, setDraft] = useState(query);
  const reset = { limit: query.limit, hub: query.hub };
  return <form className="grid min-w-0 gap-3" onSubmit={event => { event.preventDefault(); apply(draft); }}>
    <div className="template-market-filters">
      <Input aria-label={t("catalog.search")} placeholder={t("catalog.searchHint")} value={draft.q ?? ""}
        onChange={event => setDraft({ ...draft, q: event.target.value })} />
      <Input aria-label={t("catalog.engine")} placeholder={t("catalog.engine")} value={draft.engine ?? ""}
        onChange={event => setDraft({ ...draft, engine: event.target.value })} />
      <Input aria-label={t("catalog.gpu")} placeholder={t("catalog.gpu")} value={draft.gpu ?? ""}
        onChange={event => setDraft({ ...draft, gpu: event.target.value })} />
      <div className="flex items-center gap-2">
        <Button type="submit" variant="secondary">{t("catalog.apply")}</Button>
        <Button type="button" variant="ghost" onClick={() => { setDraft(reset); apply(reset); }}>{t("catalog.reset")}</Button>
      </div>
    </div>
    <div className="flex flex-wrap items-center gap-x-5 gap-y-2">
      <FilterChips<"all" | "official" | "community"> label={t("market.source")} value={query.source ?? "all"}
        items={[{ value: "all", label: t("catalog.all") }, { value: "official", label: t("market.official") },
          { value: "community", label: t("market.community") }]}
        onChange={value => apply({ ...draft, source: value === "all" ? undefined : value })} />
      <label className="flex cursor-pointer items-center gap-2 text-body">
        <Checkbox checked={!!query.compatible_only} onCheckedChange={value => apply({ ...draft, compatible_only: value || undefined })} />
        {t("catalog.compatible")}
      </label>
    </div>
  </form>;
}

function PlanState({ plan }: { plan: CommunityCatalogItem }) {
  const { t } = useTranslation("inferenceTemplates");
  const state = plan.install_state;
  return <div className="grid justify-items-start gap-1">
    <Badge size="sm" status={state === "imported" ? "success" : state === "update_available" ? "info" : "neutral"}>
      {t(state === "imported" ? "catalog.imported" : state === "update_available" ? "catalog.update" :
        state === "not_imported" ? "catalog.absent" : "catalog.uncertain")}
    </Badge>
    {plan.local && state !== "imported" &&
      <span className="text-label text-fg-muted">{t("catalog.installedVersion", { version: plan.local.version })}</span>}
  </div>;
}

export default function TemplateMarket({ compact }: { compact: boolean }) {
  const { t, i18n } = useTranslation("inferenceTemplates");
  const [search, setSearch] = useSearchParams();
  const query = readQuery(search);
  const previous: string[] = useLocation().state?.marketPages ?? [];
  const [retry, setRetry] = useState(0);
  const [changed, setChanged] = useState(false);
  const [selected, setSelected] = useState<CommunityCatalogItem>();
  const [result, setResult] = useState<{ key: string; data?: CommunityCatalogPage; error?: Error }>();
  const key = search.toString() + "/" + retry;
  const current = result?.key === key ? result : undefined;
  const data = current?.data;
  const refresh = () => { setSelected(undefined); setRetry(count => count + 1); };
  const apply = (next: CommunityCatalogQuery) => {
    setChanged(false);
    setSelected(undefined);
    const params = searchFor({ ...next, cursor: undefined, index_revision: undefined });
    if (params.toString() === search.toString()) refresh();
    else setSearch(params, { replace: true });
  };
  useEffect(() => {
    const controller = new AbortController();
    const request = readQuery(search);
    api.community.plans(request, controller.signal).then(data => {
      if (!controller.signal.aborted) setResult({ key, data });
    }, (error: Error) => {
      if (controller.signal.aborted) return;
      if (request.cursor && error instanceof APIError && ["COMMUNITY_CATALOG_CHANGED", "LIST_PAGE_INVALID"].includes(error.code)) {
        setChanged(true);
        setSearch(searchFor({ ...request, cursor: undefined, index_revision: undefined }), { replace: true });
      } else setResult({ key, error });
    });
    return () => controller.abort();
  }, [key, search, setSearch]);

  const source = (plan: CommunityCatalogItem) => (
    <Badge size="sm" color={plan.source === "official" ? "blue" : "gray"}>
      {t(plan.source === "official" ? "market.official" : "market.community")}
    </Badge>
  );
  const columns: ResourceColumn<CommunityCatalogItem>[] = [
    { key: "spec_name", role: "name", title: t("market.spec"), width: 255, render: (_, plan) => {
      const title = (i18n.language.startsWith("zh") ? plan.title_zh : plan.title_en) || plan.spec_name;
      return <div className="grid min-w-0 justify-items-start gap-1">
        <Button variant="link" disabled={data?.expired} onClick={() => setSelected(plan)}>{title}</Button>
        <span className="resource-table-sub">{plan.model_key}</span>
        {plan.spec_name !== title && <span className="resource-table-sub">{plan.spec_name}</span>}
        {plan.recommended && <Badge size="sm" color="blue">{t("catalog.recommended")}</Badge>}
        {compact && <>
          <div className="flex flex-wrap items-center gap-2 text-label">{source(plan)} {plan.publisher_id} · {plan.version}</div>
          <span className="text-label text-fg-muted">{plan.engine} · {plan.quantization}</span>
          <div className="flex flex-wrap gap-2"><ClusterFitBadge fit={plan.gpu_match} /><PlanState plan={plan} /></div>
        </>}
      </div>;
    } },
    { key: "publisher_id", title: t("market.publisher"), width: 176, render: (_, plan) =>
      <div className="grid justify-items-start gap-1">{plan.publisher_id}{source(plan)}</div> },
    { key: "engine", title: t("catalog.engine"), width: 125, render: (_, plan) =>
      <>{plan.engine}<span className="resource-table-sub">{plan.quantization}</span></> },
    { key: "version", title: t("market.version"), width: 86, render: (_, plan) => plan.version },
    { key: "gpu_match", title: t("catalog.fit"), width: 135, render: (_, plan) => <ClusterFitBadge fit={plan.gpu_match} /> },
    { key: "install_state", title: t("catalog.version"), width: 155, render: (_, plan) => <PlanState plan={plan} /> },
  ];
  return <section className="grid min-w-0 gap-3">
    <CatalogFilters key={search.toString()} query={query} apply={apply} />
    {changed && <Notice title={t("catalog.changed")} />}
    {(data?.expired || data?.sync_failed) && <Notice tone="warning" title={t(data.expired ? "catalog.expired" : "catalog.failed")}
      action={<Button variant="ghost" onClick={() => apply(query)}>{t("catalog.refresh")}</Button>} />}
    <ResourceTable tableId="template-market" rowKey="plan_id" columns={compact ? columns.slice(0, 1) : columns}
      toolbar={data && <div className="flex flex-wrap items-center gap-x-4 gap-y-1 text-label text-fg-muted">
        <span>{t("catalog.count", { count: data.total })}</span>
        <span>{t("views.lastVerified")} {data.last_verified_at ? formatTimeSec(data.last_verified_at) : t("market.unknown")}</span>
      </div>}
      data={data?.items ?? []} loading={!current} error={current?.error ?? null} onRefresh={refresh} pagination={false}
      emptyDescription={t(query.q || query.engine || query.gpu || query.compatible_only || query.source ? "catalog.filterEmpty" : "views.marketEmpty")}
      filteredEmptyDescription={t("catalog.filterEmpty")} />
    {data && (query.cursor || data.next_cursor) && <div className="flex justify-end gap-2">
      <Button variant="secondary" disabled={!query.cursor} onClick={() => {
        setChanged(false);
        setSearch(previous[previous.length - 1] || searchFor({ ...query, cursor: undefined, index_revision: undefined }),
          { state: { marketPages: previous.slice(0, -1) } });
      }}>{t(previous.length ? "catalog.previous" : "catalog.first")}</Button>
      <Button variant="secondary" disabled={!data.next_cursor} onClick={() => {
        if (!data.next_cursor) return;
        setChanged(false);
        setSearch(searchFor({ ...query, cursor: data.next_cursor, index_revision: data.index_revision }),
          { state: { marketPages: [...previous, search.toString()] } });
      }}>{t("catalog.next")}</Button>
    </div>}
    {selected && data?.items.includes(selected) &&
      <ClusterFitDrawer key={[selected.hub, selected.plan_id, selected.release_id].join("|")} plan={selected} close={() => setSelected(undefined)} />}
  </section>;
}
