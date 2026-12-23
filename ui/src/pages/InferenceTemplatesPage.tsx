import { useEffect, useMemo, useRef, useState } from "react";
import { Alert, AlertTitle, AlertAction } from "../components/ui/alert";
import { Button } from "../components/ui/button";
import { TemplateFilterPanel } from "./inferenceTemplates/TemplateFilterPanel";
import { Input } from "../components/ui/input";
import { Spinner } from "../ui-kit/Spinner";
import EmptyState from "../components/EmptyState";
import { message, confirm } from "../ui-kit/feedback";
import { ConsoleIcon } from "../ui-kit/consoleIcons";
import { useTemplateChips } from "./inferenceTemplates/useTemplateChips";
import { FilterChips } from "../ui-kit/FilterChips";
import { APIError } from "../apiError";
import { useLocation, useNavigate, useSearchParams } from "react-router-dom";
import { LocalRelease } from "./inferenceTemplates/LocalRelease";
import { LocalRecordBar } from "./inferenceTemplates/LocalRecordBar";
import { Notice } from "../ui-kit/Notice";
import { LibraryTable, libraryModels, type LibraryModel } from "./inferenceTemplates/LibraryTable";
import { CommunityImportMenu, LinkDialog } from "./inferenceTemplates/CommunityImportMenu";
import { catalogView, modelsForView, templateView, type TemplateView } from "./inferenceTemplates/communityLinks";
import { MarketSourceButton } from "./inferenceTemplates/MarketSourceButton";
import OnlineTemplatePicker from "./inferenceTemplates/OnlineTemplatePicker";
import TemplateMarket from "./inferenceTemplates/TemplateMarket";
import { useSessionUser } from "../components/sessionUser";
import { Tabs, TabsList, TabItem, TabPanel } from "../components/ui/tabs";
import { useIsAdmin } from "../components/useIsAdmin";
import { useTranslation } from "react-i18next";

import { api, inferenceCatalogFileAccept, type CommunityCopy, type DetectedTemplateChip, type InferenceTemplate, type InferenceTemplateIssue } from "../api";
import TemplateWarnings from "../components/TemplateWarnings";
import { fetchAllPages } from "../pagedList";
import PageHeader from "../components/PageHeader";
import { TemplateCatalogTable } from "./inferenceTemplates/TemplateCatalogTable";
import { TemplateHardwareFilters } from "./inferenceTemplates/TemplateHardwareFilters";
import { DropdownContent, DropdownMenu, DropdownTrigger } from "../components/ui/dropdown";
import { MenuItem } from "../components/ui/menu-item";
import { TemplateChipPicker } from "./inferenceTemplates/TemplateChipPicker";
import { chipDisplayLabel, chipKey, normalizeCatalogChip, resolveChipURLParam } from "./inferenceTemplateFlat.ts";
import { operationLabelKey, operationTypes } from "../modelInference";
import type { OperationType } from "../inferenceApi";
import { modelOrganizationKey, modelOrganizationName } from "./inferenceTemplatePresentation.ts";
import { OrganizationAvatar } from "./inferenceTemplates/TemplateName";

export { loadCustomChips, loadHypotheticalChips } from "./inferenceTemplates/useTemplateChips";

const pageSize = 200;

// The catalog is small enough to hold whole; it is read page by page all the
// same, the way every paged list is.
export function loadAllInferenceTemplates(fetchPage = api.inferenceTemplates, chip?: DetectedTemplateChip, includeCopies = false): Promise<InferenceTemplate[]> {
  const extra = chip ? {
    gpu: [chip.name], vendor: [chip.vendor],
    ...(chip.cc ? { cc: [chip.cc] } : {}),
    ...(chip.arch_id ? { arch_id: [chip.arch_id] } : {}),
  } : undefined;
  return fetchAllPages(fetchPage, { extra }, pageSize).then(models => includeCopies ? models : models.map(catalogView));
}

interface OrganizationGroup { key: string; label: string; items: InferenceTemplate[] }

export function compareModelsByReleaseDateDesc(a: InferenceTemplate, b: InferenceTemplate) {
  const dateOrder = (b.release_date || "").localeCompare(a.release_date || "");
  return dateOrder || a.model_id.localeCompare(b.model_id);
}

export default function InferenceTemplatesPage() {
  const { t } = useTranslation("inferenceTemplates");
  const [search, setSearch] = useSearchParams();
  const navigate = useNavigate();
  const session = useSessionUser();
  const online = session?.template_market_online === true;
  const admin = useIsAdmin();
  const available = online || session?.template_market_local === true;
  const view = templateView(search, available);
  const [compact, setCompact] = useState(false);
  useEffect(() => {
    const media = window.matchMedia("(max-width: 520px)");
    const update = () => setCompact(media.matches);
    update();
    media.addEventListener("change", update);
    return () => media.removeEventListener("change", update);
  }, []);
  const previous = useRef<Partial<Record<TemplateView, string>>>({});
  const fileRef = useRef<HTMLInputElement>(null);
  const [showLink, setShowLink] = useState(false);
  const [showOnline, setShowOnline] = useState(false);
  const [addingChip, setAddingChip] = useState(false);
  const [importWarnings, setImportWarnings] = useState<InferenceTemplateIssue[]>([]);
  const [generation, setGeneration] = useState(0);
  const local = view === "mine" || view === "builtin";

  const changeView = (next: TemplateView) => {
    if (next === view || (next === "market" && !available)) return;
    if (local || view === "market") previous.current[view] = search.toString();
    setSearch(previous.current[next] || { view: next });
  };

  const importCatalog = async (file: File, overwrite = false) => {
    try {
      const result = await api.importInferenceTemplates(file, overwrite);
      setImportWarnings(result?.warnings ?? []);
      message.success(overwrite ? t("flat.overwritten") : t("flat.imported"));
      setGeneration(value => value + 1);
      if (view === "builtin") changeView("mine");
    } catch (reason) {
      if (reason instanceof APIError && reason.code === "COMMUNITY_PREVIEW_REQUIRED") {
        message.info(reason.message);
        navigate("/community/import");
        return;
      }
      const errorMessage = (reason as Error).message;
      // Only a same-named user spec collision is worth an overwrite prompt;
      // parse and validation errors must surface as errors instead.
      if (!overwrite && /already exists/i.test(errorMessage)) {
        confirm({
          title: t("flat.overwriteTitle"),
          content: t("flat.overwritePrompt", { detail: errorMessage }),
          okText: t("flat.overwriteOk"),
          okButtonProps: { danger: true },
          cancelText: t("flat.cancel"),
          onOk: () => importCatalog(file, true),
        });
        return;
      }
      message.error(errorMessage);
    }
  };

  const controls = <div className="flex flex-wrap items-center gap-2">
    <Button variant="tertiary" onClick={() => setAddingChip(true)}>{t("chips.edit")}</Button>
    {admin && view === "market" && !online && <MarketSourceButton />}
    {local ? <>
      <input ref={fileRef} aria-label={t("flat.importTemplates")} hidden type="file" accept={inferenceCatalogFileAccept}
        onChange={(event) => { const file = event.target.files?.[0]; if (file) void importCatalog(file); event.target.value = ""; }} />
      {admin && <DropdownMenu>
        <DropdownTrigger render={<Button variant="primary" leadingIcon={ConsoleIcon.add} trailingIcon={ConsoleIcon.chevronDown}>{t("flat.importTemplates")}</Button>} />
        <DropdownContent align="end">
          <MenuItem index={0} label={t("views.custom")} title={t("flat.importHint")} onSelect={() => fileRef.current?.click()} />
          <MenuItem index={1} label={t("views.file")} onSelect={() => navigate("/community/import")} />
          {online && <MenuItem index={2} label={t("importLink.title")} onSelect={() => setShowLink(true)} />}
          <MenuItem index={online ? 3 : 2} label={t("online.browse")} onSelect={() => setShowOnline(true)} />
        </DropdownContent>
      </DropdownMenu>}
    </> : admin && <CommunityImportMenu allowLinks={online} key={[session?.tenant?.id, session?.id, view].join("|")} />}
  </div>;

  const detail = view === "mine" ? !!search.get("copy_id") : view === "market" && search.has("market_release");
  return <Tabs className="resource-page inference-template-page inference-templates-page" variant="underline"
    value={view} onValueChange={value => changeView(value as TemplateView)}>
    {!detail && <><PageHeader title={t("page.title")} description={t(view === "mine" ? "views.mineHint" : view === "market" ? "views.marketHint"
      : "views.builtinHint")} extra={controls}
      toolbar={<div className="template-view-nav">
        <TabsList className="w-full" aria-label={t("views.navigation")} activationMode="manual">
          <TabItem value="mine" aria-label={t("flat.myTemplates")} label={t(compact ? "views.mineShort" : "flat.myTemplates")} />
          {available && <TabItem value="market" aria-label={t("views.market")} label={t(compact ? "views.marketShort" : "views.market")} />}
          <TabItem value="builtin" aria-label={t("views.builtin")} label={t(compact ? "views.builtinShort" : "views.builtin")} />
        </TabsList>
      </div>} />
    <TemplateWarnings warnings={importWarnings} onClose={() => setImportWarnings([])} /></>}
    <TabPanel key={[view, generation, online, session?.tenant?.id, session?.id, session?.role].join("|")} value={view} className="min-w-0">
      {local ? <TemplateCatalog view={view} addingChip={addingChip} setAddingChip={setAddingChip} /> :
        <TemplateMarket compact={compact} addingChip={addingChip} setAddingChip={setAddingChip} />}
    </TabPanel>
    {showLink && admin && online && <LinkDialog onClose={() => setShowLink(false)} />}
    {showOnline && admin && <OnlineTemplatePicker onClose={() => setShowOnline(false)} onImported={() => setGeneration(value => value + 1)} />}
  </Tabs>;
}

function TemplateCatalog({ view, addingChip, setAddingChip }: {
  view: "mine" | "builtin";
  addingChip: boolean;
  setAddingChip: (open: boolean) => void;
}) {
  const { t } = useTranslation("inferenceTemplates");
  const [urlSearch, setURLSearch] = useSearchParams();
  const { state } = useLocation();
  const [saving, setSaving] = useState(false);
  const [copies, setCopies] = useState<CommunityCopy[]>([]);
  const [offlineFallback] = useState(() => view === "mine" && urlSearch.get("view") === "market");
  const selected = view === "mine" ? urlSearch.get("copy_id") : null;
  const [origin, setOrigin] = useState(() => urlSearch.get("view") === "community" || urlSearch.get("view") === "market" || urlSearch.get("origin") === "imported" || (selected && !urlSearch.has("origin")) ? "imported" : urlSearch.get("origin") === "created" ? "created" : "all");
  const [models, setModels] = useState<InferenceTemplate[]>([]);
  const { chips, chipsReady, savedCustomChips, catalogChips, detectedKeys, loadChips, saveChips } = useTemplateChips();
  const [selectedChip, setSelectedChip] = useState(() => urlSearch.get("chip") || "");
  const selectedChipRef = useRef(selectedChip);
  selectedChipRef.current = selectedChip;
  const [sharedChipMissing, setSharedChipMissing] = useState(false);
  const [filtersOpen, setFiltersOpen] = useState(() => urlSearch.get("filters") !== "closed");
  const [query, setQuery] = useState(() => urlSearch.get("query") || "");
  const [engine, setEngine] = useState(() => urlSearch.get("engine") || "");
  const [operation, setOperation] = useState<OperationType | "">(() => {
    const value = urlSearch.get("operation") as OperationType | null;
    return value && operationTypes.includes(value) ? value : "";
  });
  const [activeOrganization, setActiveOrganization] = useState(() => urlSearch.get("organization") || "");
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState("");
  const mountedRef = useRef(true);
  const reloadSeqRef = useRef(0);

  const reload = async () => {
    const seq = ++reloadSeqRef.current;
    setLoading(true);
    setError("");
    try {
      const isCurrent = () => mountedRef.current && reloadSeqRef.current === seq;
      const [catalog, hardware, originals] = await Promise.all([
        loadAllInferenceTemplates(api.inferenceTemplates, undefined, view === "mine"), loadChips(isCurrent),
        view === "mine" ? api.community.copies() : undefined,
      ]);
      if (!isCurrent() || !hardware) return;
      setModels(catalog);
      setCopies(originals?.items ?? []);
      const currentSelected = selectedChipRef.current;
      if (currentSelected) {
        const migrated = hardware.migrations[currentSelected] ?? currentSelected;
        const matched = await resolveChipURLParam(migrated, hardware.pool, api.resolveInferenceTemplateChip);
        if (!mountedRef.current || reloadSeqRef.current !== seq) return;
        if (selectedChipRef.current === currentSelected) {
          if (matched) {
            setSharedChipMissing(false);
            setSelectedChip(chipKey(matched));
          } else {
            setSharedChipMissing(true);
            setSelectedChip("");
          }
        }
      }
    } catch (reason) {
      if (mountedRef.current && reloadSeqRef.current === seq) {
        setError((reason as Error).message);
      }
    } finally {
      if (mountedRef.current && reloadSeqRef.current === seq) {
        setLoading(false);
      }
    }
  };

  useEffect(() => {
    mountedRef.current = true;
    void reload();
    return () => { mountedRef.current = false; };
  }, []);
  const catalogQuery = useMemo(() => {
    const next = new URLSearchParams({ view });
    if (view === "mine" && (origin !== "all" || selected)) next.set("origin", origin);
    if (selected) next.set("copy_id", selected);
    if (view === "builtin" && activeOrganization) next.set("organization", activeOrganization);
    if (!filtersOpen) next.set("filters", "closed");
    if (query) next.set("query", query);
    if (selectedChip) next.set("chip", selectedChip);
    if (engine) next.set("engine", engine);
    if (operation) next.set("operation", operation);
    return next.toString();
  }, [view, origin, selected, activeOrganization, filtersOpen, query, selectedChip, engine, operation]);
  useEffect(() => {
    if (catalogQuery !== urlSearch.toString()) setURLSearch(catalogQuery, { replace: true, state });
  }, [catalogQuery, urlSearch, setURLSearch, state]);
  const activeChip = useMemo(() => {
    const direct = chips.find((chip) => chipKey(chip) === selectedChip);
    if (direct) return direct;
    const fromCustom = savedCustomChips.find((chip) => chipKey(chip) === selectedChip);
    if (fromCustom) return fromCustom;
    const fromCatalog = catalogChips.map(normalizeCatalogChip).find((chip) => chipKey(chip) === selectedChip);
    return fromCatalog;
  }, [chips, savedCustomChips, catalogChips, selectedChip]);
  // Include a shared-link catalog chip transiently in the filter pills without
  // writing it to localStorage watched chips.
  const filterChips = useMemo(
    () => (activeChip && !chips.some((chip) => chipKey(chip) === chipKey(activeChip)) ? [...chips, activeChip] : chips),
    [chips, activeChip],
  );
  const [hardwareCatalog, setHardwareCatalog] = useState<{ key: string; models?: InferenceTemplate[]; error?: string }>();
  useEffect(() => {
    if (!activeChip) { setHardwareCatalog(undefined); return; }
    let active = true;
    const key = chipKey(activeChip);
    setHardwareCatalog({ key });
    void loadAllInferenceTemplates(api.inferenceTemplates, activeChip, view === "mine").then(
      (models) => { if (active) setHardwareCatalog({ key, models }); },
      (reason) => { if (active) setHardwareCatalog({ key, error: (reason as Error).message }); },
    );
    return () => { active = false; };
  }, [activeChip, models]);
  const currentHardwareCatalog = activeChip && hardwareCatalog?.key === chipKey(activeChip) ? hardwareCatalog : undefined;
  const catalogModels = useMemo<LibraryModel[]>(() => {
    const rows = activeChip ? currentHardwareCatalog?.models || [] : models;
    return view === "mine" ? libraryModels(rows, copies, origin) : modelsForView(rows, view);
  }, [activeChip, currentHardwareCatalog, models, view, copies, origin]);
  const catalogLoading = loading || Boolean(activeChip && !currentHardwareCatalog?.models && !currentHardwareCatalog?.error);
  const catalogError = error || currentHardwareCatalog?.error;
  const operationFacetModels = useMemo(() => catalogModels.filter((model) => {
    const needle = query.trim().toLowerCase();
    const inSearch = !needle || `${model.model_id} ${model.original?.spec_name ?? ""} ${model.original?.publisher_id ?? ""} ${model.display_title || ""} ${model.specs.flatMap((spec) => spec.weight_sources.map((source) => source.repo_id)).join(" ")}`.toLowerCase().includes(needle);
    return inSearch && model.specs.some((spec) => !engine || spec.engine === engine);
  }), [catalogModels, query, engine]);
  const operationCounts = useMemo(() => Object.fromEntries(operationTypes.map((item) => [item, operationFacetModels.filter((model) => model.specs.some((spec) => (!engine || spec.engine === engine)
    && (spec.api?.operations || []).some((candidate) => candidate.type === item))).length])) as Record<OperationType, number>, [engine, operationFacetModels]);
  const visible = useMemo(() => operation ? operationFacetModels.filter((model) => model.specs.some((spec) => (!engine || spec.engine === engine)
    && (spec.api?.operations || []).some((candidate) => candidate.type === operation))) : operationFacetModels, [engine, operation, operationFacetModels]);
  const groups = useMemo<OrganizationGroup[]>(() => {
    const grouped = new Map<string, InferenceTemplate[]>();
    for (const model of visible) {
      const key = view === "mine" ? "my-templates" : modelOrganizationKey(model.model_id);
      grouped.set(key, [...(grouped.get(key) || []), model]);
    }
    return [...grouped.entries()].map(([key, items]) => ({
      key,
      label: key === "my-templates" ? t("flat.myTemplates") : modelOrganizationName(key, t),
      items: [...items].sort(compareModelsByReleaseDateDesc),
    })).sort((a, b) => a.key === "my-templates" ? -1 : b.key === "my-templates" ? 1 : a.label.localeCompare(b.label));
  }, [visible, t, view]);

  useEffect(() => {
    if (catalogLoading) return;
    if (!groups.some((group) => group.key === activeOrganization)) setActiveOrganization(groups[0]?.key || "");
  }, [groups, activeOrganization, catalogLoading]);

  const activeGroup = groups.find((group) => group.key === activeOrganization);
  const availableEngines = useMemo(() => {
    const seen = new Set<string>();
    for (const source of [modelsForView(models, view), catalogModels]) {
      for (const model of source) {
        for (const spec of model.specs) {
          if (spec.engine) seen.add(spec.engine);
        }
      }
    }
    if (engine) seen.add(engine);
    return [...seen].sort();
  }, [models, catalogModels, engine, view]);

  const applyHypothetical = (
    selected: DetectedTemplateChip[],
    keyMigrations?: Record<string, string>,
    nextCustom?: DetectedTemplateChip[],
  ) => {
    reloadSeqRef.current++;
    const retainedKeys = saveChips(selected, nextCustom);
    setSelectedChip((current) => {
      const target = (keyMigrations && keyMigrations[current]) || current;
      return retainedKeys.has(target) ? target : "";
    });
    setAddingChip(false);
  };
  if (selected) {
    const copy = copies.find(item => item.copy_id === selected);
    const spec = copy && models.find(item => item.id === copy.template_id && item.model_id === copy.model_key)
      ?.specs.find(item => item.source === "community" && item.name === copy.local_spec_name);
    return <div className="template-record-page">
      <LocalRecordBar source="mine" query={catalogQuery} copy={selected} busy={saving} />
      {loading ? <Spinner label={t("flow.loading")} /> : error || !copy ?
        <Notice tone="warning" title={error || t("market.missing")} action={<Button variant="ghost" onClick={() => void reload()}>{t("flat.retry")}</Button>} /> :
        <LocalRelease record key={copy.copy_id + ":" + copy.revision} copy={copy} spec={spec} setSaving={setSaving} onStale={() => void reload()} onRemove={() => {
          const next = new URLSearchParams(catalogQuery);
          next.delete("copy_id");
          setURLSearch(next, { replace: true });
          void reload();
        }} />}
    </div>;
  }

  const searchInput = <Input className="template-search w-[280px] max-w-full" aria-label={t("flat.search")} value={query}
    onChange={(event) => setQuery(event.target.value)} placeholder={t("flat.search")} />;
  return <>
    {offlineFallback && <Alert status="info"><AlertTitle>{t("views.offline")}</AlertTitle></Alert>}
    {sharedChipMissing && <Alert status="info" className="mb-3"><AlertTitle>{t("chips.sharedChipMissing")}</AlertTitle><AlertAction><Button variant="ghost" size="sm" onClick={() => setSharedChipMissing(false)}>{t("actions.close", { ns: "common" })}</Button></AlertAction></Alert>}

    <TemplateFilterPanel open={filtersOpen} onOpenChange={setFiltersOpen}
      summary={[activeChip ? chipDisplayLabel(activeChip) : "", operation && t(operationLabelKey[operation])]}
      onClear={() => { setSelectedChip(""); setOperation(""); setEngine(""); }}
      engines={availableEngines} engine={engine} onEngineChange={setEngine}>
      <TemplateHardwareFilters chips={filterChips} detectedKeys={detectedKeys} value={selectedChip}
        onChange={key => setSelectedChip(current => current === key ? "" : key)} />
      <div className="template-filter-row template-task-filter">
        <span className="template-filter-label">{t("filters.modelType")}</span>
        <FilterChips label={t("filters.operationAria")} value={operation} onChange={(value) => setOperation((current) => current === value ? "" : value)}
          items={operationTypes.map((value) => ({ value, label: t(operationLabelKey[value]), count: operationCounts[value] }))} />
      </div>
    </TemplateFilterPanel>

    <section className={view === "mine" ? "template-catalog-card pt-3" : "template-catalog-card"}>
      {view === "builtin" && <div className="template-filter-band">
        {searchInput}
        <span className="text-label text-fg-muted">{t("flat.modelCount", { count: visible.length })}</span>
      </div>}
      {catalogLoading && <div className="template-loading"><Spinner label={t("page.loading")} /></div>}
      {!catalogLoading && catalogError && <Alert status="danger"><AlertTitle>{t("page.loadFailed", { detail: catalogError })}</AlertTitle><AlertAction><Button onClick={() => void reload()}>{t("flat.retry")}</Button></AlertAction></Alert>}
      {!catalogLoading && !catalogError && view === "builtin" && !groups.length && <EmptyState description={t("flat.empty")} />}
      {!catalogLoading && !catalogError && view === "mine" &&
        <LibraryTable models={visible} catalogQuery={catalogQuery} onRefresh={() => void reload()}
          toolbar={<>
            <FilterChips label={t("market.source")} value={origin} onChange={setOrigin} items={[
              { value: "all", label: t("filters.all") }, { value: "created", label: t("flow.created") }, { value: "imported", label: t("views.community") },
            ]} />
            {searchInput}
          </>} />}
      {!catalogLoading && !catalogError && view === "builtin" && groups.length > 0 && <div className="template-organization-browser">
        <aside className="template-organization-sidebar"><header><strong>{t("organization.title")}</strong><span>{groups.length}</span></header><nav aria-label={t("organization.aria")}>
          {groups.map((group) => <button type="button" key={group.key} className={group.key === activeOrganization ? "is-active" : ""} onClick={() => setActiveOrganization(group.key)}>
            <OrganizationAvatar modelID={group.items[0].model_id} size={30} />
            <span><strong>{group.label}</strong><small>{t("models.count", { count: group.items.length })}</small></span><ConsoleIcon.chevronRight size={16} />
          </button>)}
        </nav></aside>
        <main className="template-organization-main">{activeGroup && <>
          <header className="template-organization-heading"><OrganizationAvatar modelID={activeGroup.items[0].model_id} size={42} /><div><h3>{activeGroup.label}</h3><span className="text-label text-fg-muted">{t("models.count", { count: activeGroup.items.length })}</span></div></header>
          <TemplateCatalogTable key={activeGroup.key} models={activeGroup.items} catalogQuery={catalogQuery} onRefresh={() => void reload()} />
        </>}</main>
      </div>}
    </section>
    {addingChip && chipsReady && <TemplateChipPicker catalog={catalogChips} existing={chips} customChips={savedCustomChips} detectedKeys={detectedKeys} onClose={() => setAddingChip(false)} onApply={applyHypothetical} />}

  </>;
}
