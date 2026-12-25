import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { useLocation, useSearchParams } from "react-router-dom";
import { useTranslation } from "react-i18next";
import { api, type CommunityCatalogItem, type CommunityCatalogPage, type CommunityCatalogQuery } from "../../api";
import { APIError } from "../../apiError";
import { TemplateDataTable, type TemplateColumn } from "./TemplateDataTable";
import { PAGE_SIZE_OPTIONS, loadColumnPrefs } from "../../components/resourceTable/columnPrefs";
import { Badge } from "../../components/ui/badge";
import { Button } from "../../components/ui/button";
import { Checkbox } from "../../components/ui/checkbox";
import { Input } from "../../components/ui/input";
import { FilterChips } from "../../ui-kit/FilterChips";
import { Notice } from "../../ui-kit/Notice";
import { formatTimeSec } from "../../i18n/datetime";
import { ClusterFitBadge } from "./ClusterFit";
import { RecordBar } from "./TemplateDetail";
import { OnlineRelease } from "./OnlineRelease";
import { releaseQuery, requestedRelease } from "./communityLinks";
import { Spinner } from "../../ui-kit/Spinner";
import { chipDisplayLabel, chipKey, normalizeCatalogChip } from "../inferenceTemplateFlat";
import { TemplateName } from "./TemplateName";
import { TemplateFilterPanel } from "./TemplateFilterPanel";
import { TemplateHardwareFilters } from "./TemplateHardwareFilters";
import { TemplateChipPicker } from "./TemplateChipPicker";
import { useTemplateChips } from "./useTemplateChips";

const emptyRows: CommunityCatalogItem[] = [];

function readQuery(params: URLSearchParams): CommunityCatalogQuery {
  const source = params.get("source");
  const cursor = params.get("cursor");
  return {
    limit: !cursor && !params.has("limit") ? loadColumnPrefs("template-market", []).pageSize ?? 20
      : PAGE_SIZE_OPTIONS.find(size => String(size) === params.get("limit")) ?? 20,
    hub: params.get("hub") || undefined,
    model_key: params.get("model_key") || undefined,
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
  params.set("limit", String(query.limit));
  for (const key of ["hub", "model_key", "q", "source", "engine", "gpu", "compatible_only", "cursor", "index_revision"] as const) {
    if (query[key]) params.set(key, String(query[key]));
  }
  return params;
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

export default function TemplateMarket({ compact, addingChip, setAddingChip }: {
  compact: boolean;
  addingChip: boolean;
  setAddingChip: (open: boolean) => void;
}) {
  const { t, i18n } = useTranslation("inferenceTemplates");
  const [search, setSearch] = useSearchParams();
  const list = new URLSearchParams(search);
  list.delete("market_release");
  const listQuery = list.toString();
  const query = useMemo(() => readQuery(new URLSearchParams(listQuery)), [listQuery]);
  const selection = search.get("market_release");
  const { state } = useLocation();
  const [saving, setSaving] = useState(false);
  const restoreFocus = useRef<string | null>(null);
  const redirect = useRef(setSearch);
  redirect.current = setSearch;
  const [filtersOpen, setFiltersOpen] = useState(true);
  const [draft, setDraft] = useState(query.q ?? "");
  const timer = useRef<number | undefined>(undefined);
  useEffect(() => {
    setDraft(search.get("q") ?? "");
    return () => window.clearTimeout(timer.current);
  }, [search]);
  const { chips, chipsReady, savedCustomChips, catalogChips, detectedKeys, loadChips, saveChips } = useTemplateChips();
  const [chipError, setChipError] = useState(false);
  const [chipRetry, setChipRetry] = useState(0);
  const retryChips = () => {
    setChipError(false);
    setChipRetry(count => count + 1);
  };
  useEffect(() => {
    let current = true;
    loadChips(() => current).catch(() => { if (current) setChipError(true); });
    return () => { current = false; };
  }, [chipRetry]);
  const gpu = query.gpu?.toLowerCase();
  const active = gpu ? [...chips, ...savedCustomChips, ...catalogChips.map(normalizeCatalogChip)].find(chip =>
    chip.name.toLowerCase() === gpu || chipDisplayLabel(chip).toLowerCase() === gpu) : undefined;
  const visibleChips = active && !chips.includes(active) ? [...chips, active] : chips;
  const [retry, setRetry] = useState(0);
  const [changed, setChanged] = useState(false);
  const open = useCallback((plan: CommunityCatalogItem) => {
    window.clearTimeout(timer.current);
    const next = new URLSearchParams(listQuery);
    restoreFocus.current = releaseQuery(plan).toString();
    next.set("market_release", restoreFocus.current);
    setSearch(next, { replace: selection !== null, state: { fromMarket: true } });
  }, [listQuery, selection, setSearch]);
  const [result, setResult] = useState<{ key: string; data?: CommunityCatalogPage; error?: Error }>();
  const key = listQuery + "/" + retry;
  const current = result?.key === key ? result : undefined;
  const data = current?.data;
  const refresh = () => {
    if (chipError) retryChips();
    setRetry(count => count + 1);
  };
  const options = result?.data;
  const engines = new Set(options?.engines ?? options?.items.map(item => item.engine).filter(Boolean));
  const engine = query.engine?.toLowerCase() ?? "";
  if (engine) engines.add(engine);
  const apply = (patch: Partial<CommunityCatalogQuery>) => {
    window.clearTimeout(timer.current);
    setChanged(false);
    const params = searchFor({ ...query, q: draft, ...patch, cursor: undefined, index_revision: undefined });
    if (params.toString() === search.toString()) refresh();
    else setSearch(params, { replace: true });
  };
  useEffect(() => {
    const controller = new AbortController();
    const request = query;
    api.community.plans(request, controller.signal).then(data => {
      if (!controller.signal.aborted) setResult({ key, data });
    }, (error: Error) => {
      if (controller.signal.aborted) return;
      if (request.cursor && error instanceof APIError && ["COMMUNITY_CATALOG_CHANGED", "LIST_PAGE_INVALID"].includes(error.code)) {
        setChanged(true);
        redirect.current(searchFor({ ...request, cursor: undefined, index_revision: undefined }), { replace: true });
      } else setResult({ key, error });
    });
    return () => controller.abort();
  }, [key, query]);

  // A cursor page is not known until the server returns it. Resolve its
  // boundary row before opening a new session or requesting a preview.
  const boundary = selection === "" && state?.fromMarket && data?.items.length
    ? data.items[state.previous ? data.items.length - 1 : 0] : undefined;
  useEffect(() => {
    if (boundary) open(boundary);
  }, [boundary, open]);
  const expired = data?.expired;
  const columns = useMemo<TemplateColumn<CommunityCatalogItem>[]>(() => {
    const source = (plan: CommunityCatalogItem) => (
      <Badge size="sm" color={plan.source === "official" ? "blue" : "gray"}>
        {t(plan.source === "official" ? "market.official" : "market.community")}
      </Badge>
    );
    return [
      { id: "spec_name", role: "name", header: t("market.spec"), size: 255, cell: ({ row: { original: plan } }) => {
        const title = (i18n.language.startsWith("zh") ? plan.title_zh : plan.title_en)
          || plan.title_en || plan.title_zh || plan.model_key.split("/").pop();
        return <div className="grid min-w-0 grid-cols-1 justify-items-start gap-1">
          <TemplateName modelID={plan.model_key}>
            <Button variant="link" className="max-w-full" labelClassName="truncate"
              ref={restoreFocus.current === releaseQuery(plan).toString() ? node => {
                if (node && restoreFocus.current) {
                  restoreFocus.current = null;
                  node.focus({ preventScroll: true });
                  node.scrollIntoView?.({ block: "nearest" });
                }
              } : undefined}
              title={title} disabled={expired} onClick={() => open(plan)}>{title}</Button>
          </TemplateName>
          {plan.recommended && <Badge size="sm" color="blue">{t("catalog.recommended")}</Badge>}
          {compact && <>
            <div className="flex flex-wrap items-center gap-2 text-label">{source(plan)} {plan.publisher_id} · {plan.version}</div>
            <span className="text-label text-fg-muted">{plan.engine} · {plan.quantization}</span>
            <div className="flex flex-wrap gap-2"><ClusterFitBadge fit={plan.gpu_match} /><PlanState plan={plan} /></div>
          </>}
        </div>;
      } },
      { id: "publisher_id", header: t("market.publisher"), size: 176, cell: ({ row: { original: plan } }) =>
        <div className="grid justify-items-start gap-1">{plan.publisher_id}{source(plan)}</div> },
      { id: "engine", header: t("catalog.engine"), size: 125, cell: ({ row: { original: plan } }) =>
        <>{plan.engine}<span className="resource-table-sub">{plan.quantization}</span></> },
      { id: "version", header: t("market.version"), size: 86, cell: ({ row: { original: plan } }) => plan.version },
      { id: "gpu_match", header: t("catalog.fit"), size: 135, cell: ({ row: { original: plan } }) => <ClusterFitBadge fit={plan.gpu_match} /> },
      { id: "install_state", header: t("catalog.version"), size: 155, cell: ({ row: { original: plan } }) => <PlanState plan={plan} /> },
    ];
  }, [compact, expired, i18n.language, t, open]);

  if (selection !== null) {
    const items = data?.items ?? [];
    const index = items.findIndex(item => releaseQuery(item).toString() === selection);
    const selected = items[index];
    const release = selected && requestedRelease(releaseQuery(selected));
    const offset = ((data?.page ?? 1) - 1) * query.limit;
    const move = (target: number) => {
      const row = items[target - offset];
      if (row) return open(row);
      if (!data) return;
      const previous = target < offset;
      const cursor = previous ? data.previous_cursor : data.next_cursor;
      if (!cursor && !(previous && data.page === 2)) return;
      const next = searchFor({ ...query, cursor: cursor || undefined, index_revision: cursor ? data.index_revision : undefined });
      next.set("market_release", "");
      setSearch(next, { replace: true, state: { fromMarket: true, previous } });
    };
    return <div className="template-record-page">
      <RecordBar source="market" busy={saving} close={() => setSearch(listQuery, { replace: true })}
        position={state?.fromMarket && index >= 0 ? { index: offset + index, count: data?.total ?? items.length, move } : undefined} />
      {!current || boundary ? <Spinner label={t("flow.loading")} /> :
        !expired && selected && release && release !== "invalid" ?
          <OnlineRelease key={selection} release={release} expected={selected} setSaving={setSaving} /> :
          <Notice tone="warning" title={current.error?.message || t(expired ? "catalog.expired" : "market.invalidLink")}
            action={<Button variant="ghost" onClick={refresh}>{t("flat.retry")}</Button>} />}
    </div>;
  }
  return <section className="grid min-w-0 gap-3">
    <TemplateFilterPanel open={filtersOpen} onOpenChange={setFiltersOpen}
      summary={[active ? chipDisplayLabel(active) : query.gpu ?? ""]}
      onClear={() => apply({ gpu: undefined, engine: undefined })}
      engines={[...engines].sort()} engine={engine} onEngineChange={value => apply({ engine: value })}>
      {chipError ? <Notice tone="warning" title={t("catalog.chipError")}
        action={<Button variant="ghost" onClick={retryChips}>{t("catalog.retryChips")}</Button>} /> :
        <TemplateHardwareFilters chips={visibleChips} detectedKeys={detectedKeys} value={active ? chipKey(active) : ""}
          onChange={key => {
            const chip = visibleChips.find(item => chipKey(item) === key);
            apply({ gpu: chip === active ? undefined : chip?.name });
          }} />}
    </TemplateFilterPanel>
    {addingChip && chipsReady && <TemplateChipPicker catalog={catalogChips} existing={chips} customChips={savedCustomChips}
      detectedKeys={detectedKeys} onClose={() => setAddingChip(false)} onApply={(selected, migrations, custom) => {
        const retained = saveChips(selected, custom);
        if (active) {
          const key = migrations?.[chipKey(active)] ?? chipKey(active);
          if (!retained.has(key)) apply({ gpu: undefined });
          else if (key !== chipKey(active)) apply({ gpu: selected.find(chip => chipKey(chip) === key)?.name });
        }
        setAddingChip(false);
      }} />}
    {changed && <Notice title={t("catalog.changed")} />}
    {(data?.expired || data?.sync_failed) && <Notice tone="warning" title={t(data.expired ? "catalog.expired" : "catalog.failed")}
      action={<Button variant="ghost" onClick={() => apply({})}>{t("catalog.refresh")}</Button>} />}
    <TemplateDataTable tableId="template-market" getRowId={row => row.plan_id} columns={columns} compact={compact}
      market={{ pageIndex: (options?.page ?? 1) - 1, pageSize: query.limit, total: options?.total ?? 0,
        disabled: !data || draft !== (query.q ?? ""),
        onChange: ({ pageIndex, pageSize }) => {
          if (!data) return;
          if (pageSize !== query.limit) return apply({ limit: pageSize });
          const cursor = pageIndex === 0 ? undefined : pageIndex < data.page - 1 ? data.previous_cursor :
            pageIndex === data.page ? data.next_cursor : data.last_cursor;
          if (pageIndex > 0 && !cursor) return;
          setChanged(false);
          setSearch(searchFor({ ...query, cursor: cursor ?? undefined, index_revision: cursor ? data.index_revision : undefined }));
        } }}
      toolbar={<>
        <FilterChips<"all" | "official" | "community"> label={t("market.source")} value={query.source ?? "all"}
          items={[{ value: "all", label: t("catalog.all") }, { value: "official", label: t("market.official") },
            { value: "community", label: t("market.community") }]}
          onChange={value => apply({ source: value === "all" ? undefined : value })} />
        <label className="flex cursor-pointer items-center gap-2 text-body">
          <Checkbox checked={!!query.compatible_only} onCheckedChange={value => apply({ compatible_only: value || undefined })} />
          {t("catalog.compatible")}
        </label>
        <Input className="template-search w-[280px] max-w-full" aria-label={t("catalog.search")} placeholder={t("catalog.searchHint")}
          value={draft} onChange={event => {
            const q = event.target.value;
            setDraft(q);
            window.clearTimeout(timer.current);
            if (q !== (query.q ?? "")) timer.current = window.setTimeout(() => apply({ q }), 300);
          }} onKeyDown={event => { if (event.key === "Enter" && !event.nativeEvent.isComposing) apply({}); }} />
      </>}
      toolbarExtra={options && <span className="text-label text-fg-muted">
        {t("views.lastVerified")} {options.last_verified_at ? formatTimeSec(options.last_verified_at) : t("market.unknown")}
      </span>}
      data={data?.items ?? emptyRows} loading={!current} error={current?.error} onRefresh={refresh}
      emptyDescription={t(query.q || query.engine || query.gpu || query.compatible_only || query.source ? "catalog.filterEmpty" : "views.marketEmpty")} />
  </section>;
}
