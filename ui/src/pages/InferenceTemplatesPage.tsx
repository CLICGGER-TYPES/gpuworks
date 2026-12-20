import { useEffect, useMemo, useRef, useState } from "react";
import { Alert, AlertTitle, AlertAction } from "../components/ui/alert";
import { Button } from "../components/ui/button";
import { Accordion, AccordionItem, AccordionTrigger, AccordionContent } from "../components/ui/accordion";
import { Input } from "../components/ui/input";
import { Spinner } from "../ui-kit/Spinner";
import EmptyState from "../components/EmptyState";
import { message, confirm } from "../ui-kit/feedback";
import { ConsoleIcon } from "../ui-kit/consoleIcons";
import { engineDisplayName } from "../engineLabels";
import { FilterChips } from "../ui-kit/FilterChips";
import { APIError } from "../apiError";
import { useNavigate, useSearchParams } from "react-router-dom";
import { LibraryTable, libraryModels, type LibraryModel } from "./inferenceTemplates/LibraryTable";
import { CommunityImportMenu, LinkDialog } from "./inferenceTemplates/CommunityImportMenu";
import { catalogView, modelsForView, templateView, type TemplateView } from "./inferenceTemplates/communityLinks";
import TemplateMarket from "./inferenceTemplates/TemplateMarket";
import { useSessionUser } from "../components/sessionUser";
import { Tabs, TabsList, TabItem, TabPanel } from "../components/ui/tabs";
import { useIsAdmin } from "../components/useIsAdmin";
import { useTranslation } from "react-i18next";

import { api, inferenceCatalogFileAccept, type CommunityCopy, type DetectedTemplateChip, type InferenceTemplate, type InferenceTemplateChip, type InferenceTemplateIssue } from "../api";
import TemplateWarnings from "../components/TemplateWarnings";
import { fetchAllPages } from "../pagedList";
import PageHeader from "../components/PageHeader";
import { TemplateCatalogTable } from "./inferenceTemplates/TemplateCatalogTable";
import { TemplateHardwareFilters } from "./inferenceTemplates/TemplateHardwareFilters";
import { Tooltip } from "../components/ui/tooltip";
import { DropdownContent, DropdownMenu, DropdownTrigger } from "../components/ui/dropdown";
import { MenuItem } from "../components/ui/menu-item";
import OnlineTemplatePicker from "./inferenceTemplates/OnlineTemplatePicker";
import { TemplateChipPicker } from "./inferenceTemplates/TemplateChipPicker";
import { chipDisplayLabel, chipKey, normalizeCatalogChip, reconcileWatchedChips, resolveChipURLParam } from "./inferenceTemplateFlat.ts";
import { operationLabelKey, operationTypes } from "../modelInference";
import type { OperationType } from "../inferenceApi";
import { modelOrganizationColor, modelOrganizationIcon, modelOrganizationKey, modelOrganizationName } from "./inferenceTemplatePresentation.ts";

const hypotheticalKey = "gpuworks.inferenceTemplates.hypotheticalChips";
const customChipsKey = "gpuworks.inferenceTemplates.customChips";
const pageSize = 200;

function saveChipList(storageKey: string, chips: DetectedTemplateChip[]) {
  try {
    localStorage.setItem(storageKey, JSON.stringify(chips));
  } catch {
    // Ignore storage quota or private-mode errors so catalog browsing never breaks.
  }
}

function loadChipList(storageKey: string): DetectedTemplateChip[] {
  try {
    const parsed = JSON.parse(localStorage.getItem(storageKey) || "[]") as DetectedTemplateChip[];
    return Array.isArray(parsed) ? parsed.filter((item) => item?.vendor && item?.name) : [];
  } catch {
    return [];
  }
}

function saveHypotheticalChips(chips: DetectedTemplateChip[]) {
  saveChipList(hypotheticalKey, chips);
}

export function loadHypotheticalChips(): DetectedTemplateChip[] {
  return loadChipList(hypotheticalKey);
}

function saveCustomChips(chips: DetectedTemplateChip[]) {
  saveChipList(customChipsKey, chips);
}

export function loadCustomChips(): DetectedTemplateChip[] {
  return loadChipList(customChipsKey);
}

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

function initials(value: string) {
  const words = value.split(/[^a-zA-Z0-9]+/).filter(Boolean);
  return (words.length > 1 ? `${words[0][0]}${words[1][0]}` : words[0]?.slice(0, 2) || "AI").toUpperCase();
}

function OrganizationAvatar({ group, size }: { group: { key: string; organization: string; label: string }; size: number }) {
  const [failed, setFailed] = useState(false);
  const icon = group.key === "my-templates" ? undefined : modelOrganizationIcon(`${group.organization}/model`);
  if (icon && !failed) return <img className="template-organization-logo" width={size} height={size} src={icon} alt="" onError={() => setFailed(true)} />;
  return <span className="template-organization-fallback" data-color={modelOrganizationColor(group.key)} style={{ width: size, height: size, background: modelOrganizationColor(group.key) }}>{initials(group.label)}</span>;
}

interface OrganizationGroup { key: string; organization: string; label: string; items: InferenceTemplate[] }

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
  const view = templateView(search, online);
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
    if (next === view || (next === "market" && !online)) return;
    if (local || view === "market") previous.current[view] = search.toString();
    setSearch(previous.current[next] || { view: next });
  };

  const imported = () => setGeneration(value => value + 1);
  const importCatalog = async (file: File, overwrite = false) => {
    try {
      const result = await api.importInferenceTemplates(file, overwrite);
      setImportWarnings(result?.warnings ?? []);
      message.success(overwrite ? t("flat.overwritten") : t("flat.imported"));
      imported();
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

  const controls = local ? <div className="flex flex-wrap items-center gap-2">
    <input ref={fileRef} aria-label={t("flat.importTemplates")} hidden type="file" accept={inferenceCatalogFileAccept}
      onChange={(event) => { const file = event.target.files?.[0]; if (file) void importCatalog(file); event.target.value = ""; }} />
    <Button variant="tertiary" onClick={() => setAddingChip(true)}>{t("chips.edit")}</Button>
    {admin && <DropdownMenu>
      <Tooltip content={t("online.importHint")}>
        <DropdownTrigger render={<Button variant="primary" leadingIcon={ConsoleIcon.add} trailingIcon={ConsoleIcon.chevronDown}>{t("flat.importTemplates")}</Button>} />
      </Tooltip>
      <DropdownContent align="end">
        <MenuItem index={0} label={t("views.custom")} title={t("flat.importHint")} onSelect={() => fileRef.current?.click()} />
        <MenuItem index={1} label={t("views.file")} onSelect={() => navigate("/community/import")} />
        {online && <MenuItem index={2} label={t("importLink.title")} onSelect={() => setShowLink(true)} />}
        <MenuItem index={online ? 3 : 2} label={t("online.browse")} onSelect={() => setShowOnline(true)} />
      </DropdownContent>
    </DropdownMenu>}
  </div> : admin && (online
    ? <CommunityImportMenu key={[session?.tenant?.id, session?.id, view].join("|")} />
    : <Button variant="primary" leadingIcon={ConsoleIcon.upload} onClick={() => navigate("/community/import")}>{t("views.file")}</Button>);

  return <Tabs className="resource-page inference-template-page inference-templates-page" variant="underline"
    value={view} onValueChange={value => changeView(value as TemplateView)}>
    <PageHeader title={t("page.title")} description={t(view === "mine" ? "views.mineHint" : view === "market" ? "views.marketHint"
      : "views.builtinHint")} extra={controls}
      toolbar={<div className="template-view-nav">
        <TabsList className="w-full" aria-label={t("views.navigation")} activationMode="manual">
          <TabItem value="mine" aria-label={t("flat.myTemplates")} label={t(compact ? "views.mineShort" : "flat.myTemplates")} />
          {online && <TabItem value="market" aria-label={t("views.market")} label={t(compact ? "views.marketShort" : "views.market")} />}
          <TabItem value="builtin" aria-label={t("views.builtin")} label={t(compact ? "views.builtinShort" : "views.builtin")} className="ml-auto" />
        </TabsList>
      </div>} />
    <TemplateWarnings warnings={importWarnings} onClose={() => setImportWarnings([])} />
    <TabPanel key={view} value={view} className="min-w-0">
      {local ? <TemplateCatalog key={[generation, session?.tenant?.id, session?.id, session?.role].join("|")} view={view} addingChip={addingChip} setAddingChip={setAddingChip} /> :
        <TemplateMarket compact={compact} />}
    </TabPanel>
    {showLink && admin && online && <LinkDialog onClose={() => setShowLink(false)} />}
    {showOnline && <OnlineTemplatePicker onClose={() => setShowOnline(false)} onImported={imported} />}
  </Tabs>;
}

function TemplateCatalog({ view, addingChip, setAddingChip }: {
  view: "mine" | "builtin";
  addingChip: boolean;
  setAddingChip: (open: boolean) => void;
}) {
  const { t } = useTranslation("inferenceTemplates");
  const [urlSearch, setURLSearch] = useSearchParams();
  const [copies, setCopies] = useState<CommunityCopy[]>([]);
  const [offlineFallback] = useState(() => view === "mine" && urlSearch.get("view") === "market");
  const selected = view === "mine" ? urlSearch.get("copy_id") : null;
  const [origin, setOrigin] = useState(() => urlSearch.get("view") === "community" || urlSearch.get("view") === "market" || urlSearch.get("origin") === "imported" || (selected && !urlSearch.has("origin")) ? "imported" : urlSearch.get("origin") === "created" ? "created" : "all");
  const [models, setModels] = useState<InferenceTemplate[]>([]);
  const [chips, setChips] = useState<DetectedTemplateChip[]>([]);
  const [savedCustomChips, setSavedCustomChips] = useState<DetectedTemplateChip[]>([]);
  const [catalogChips, setCatalogChips] = useState<InferenceTemplateChip[]>([]);
  const [selectedChip, setSelectedChip] = useState(() => urlSearch.get("chip") || "");
  const selectedChipRef = useRef(selectedChip);
  selectedChipRef.current = selectedChip;
  const [sharedChipMissing, setSharedChipMissing] = useState(false);
  const [filtersOpen, setFiltersOpen] = useState(() => urlSearch.has("filters") ? urlSearch.get("filters") === "open" : view === "builtin");
  const [detectedKeys, setDetectedKeys] = useState<Set<string>>(new Set());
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
      const [catalog, detected, available, originals] = await Promise.all([
        loadAllInferenceTemplates(api.inferenceTemplates, undefined, view === "mine"), api.detectedInferenceTemplateChips(), api.inferenceTemplateChips(),
        view === "mine" ? api.community.copies() : undefined,
      ]);
      if (!mountedRef.current || reloadSeqRef.current !== seq) return;
      setModels(catalog);
      setCopies(originals?.items ?? []);
      setCatalogChips(available.items);
      const nextDetectedKeys = new Set(detected.items.map(chipKey));
      setDetectedKeys(nextDetectedKeys);
      const stored = loadHypotheticalChips();
      const { watched, keyMigrations, changed } = await reconcileWatchedChips(stored, available.items, api.resolveInferenceTemplateChip);
      if (!mountedRef.current || reloadSeqRef.current !== seq) return;
      if (changed) {
        saveHypotheticalChips(watched);
      }
      const catalogKeySet = new Set(available.items.map((item) => chipKey(normalizeCatalogChip(item))));
      const storedCustom = loadCustomChips();
      // Backfill any previously watched custom models into the standalone custom library.
      const customSeedMap = new Map<string, DetectedTemplateChip>();
      for (const item of storedCustom) {
        customSeedMap.set(chipKey(item), { ...item, source: "custom" });
      }
      let seededFromWatched = false;
      for (const item of watched) {
        const key = chipKey(item);
        if (item.source === "custom" && !catalogKeySet.has(key) && !customSeedMap.has(key)) {
          customSeedMap.set(key, { ...item, source: "custom" });
          seededFromWatched = true;
        }
      }
      const customRecon = await reconcileWatchedChips([...customSeedMap.values()], available.items, api.resolveInferenceTemplateChip);
      if (!mountedRef.current || reloadSeqRef.current !== seq) return;
      const nextCustom = customRecon.watched
        .filter((item) => !catalogKeySet.has(chipKey(item)))
        .map((item) => ({ ...item, source: "custom" as const }));
      if (customRecon.changed || seededFromWatched || nextCustom.length !== storedCustom.length) {
        saveCustomChips(nextCustom);
      }
      setSavedCustomChips(nextCustom);
      const combined = [...watched, ...detected.items];
      const unique = new Map(combined.map((chip) => [chipKey(chip), chip]));
      const nextChips = [...unique.values()];
      setChips(nextChips);
      const currentSelected = selectedChipRef.current;
      if (currentSelected) {
        const migrated = keyMigrations[currentSelected] ?? customRecon.keyMigrations[currentSelected] ?? currentSelected;
        const catalogPool = [...nextChips, ...nextCustom, ...available.items.map(normalizeCatalogChip)];
        const matched = await resolveChipURLParam(migrated, catalogPool, api.resolveInferenceTemplateChip);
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
    if (filtersOpen !== (view === "builtin")) next.set("filters", filtersOpen ? "open" : "closed");
    if (query) next.set("query", query);
    if (selectedChip) next.set("chip", selectedChip);
    if (engine) next.set("engine", engine);
    if (operation) next.set("operation", operation);
    return next.toString();
  }, [view, origin, selected, activeOrganization, filtersOpen, query, selectedChip, engine, operation]);
  useEffect(() => {
    if (catalogQuery !== urlSearch.toString()) setURLSearch(catalogQuery, { replace: true });
  }, [catalogQuery, urlSearch, setURLSearch]);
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
      organization: key,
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
    const next = selected.filter(chip => !detectedKeys.has(chipKey(chip)));
    saveHypotheticalChips(next);
    if (nextCustom) {
      const catalogKeySet = new Set(catalogChips.map((item) => chipKey(normalizeCatalogChip(item))));
      const cleanedCustom = nextCustom
        .filter((chip) => !catalogKeySet.has(chipKey(chip)))
        .map((chip) => ({ ...chip, source: "custom" as const }));
      saveCustomChips(cleanedCustom);
      setSavedCustomChips(cleanedCustom);
    }
    setChips(current => [...next, ...current.filter(chip => detectedKeys.has(chipKey(chip)))]);
    const retainedKeys = new Set([...detectedKeys, ...next.map(chipKey)]);
    setSelectedChip((current) => {
      const target = (keyMigrations && keyMigrations[current]) || current;
      return retainedKeys.has(target) ? target : "";
    });
    setAddingChip(false);
  };
  return <>
    {offlineFallback && <Alert status="info"><AlertTitle>{t("views.offline")}</AlertTitle></Alert>}
    {sharedChipMissing && <Alert status="info" className="mb-3"><AlertTitle>{t("chips.sharedChipMissing")}</AlertTitle><AlertAction><Button variant="ghost" size="sm" onClick={() => setSharedChipMissing(false)}>{t("actions.close", { ns: "common" })}</Button></AlertAction></Alert>}

    <Accordion className="template-filter-panel" value={filtersOpen ? "filters" : ""} onValueChange={(value: string) => setFiltersOpen(value === "filters")}>
      <AccordionItem value="filters" className="[&>div.pointer-events-none]:hidden">
        <div className="template-filter-heading">
          <div className="min-w-0 w-full">
            <AccordionTrigger className="px-3 py-2 [&>span]:min-w-0 [&>span:first-child]:pr-28">
              <span>{t("filters.title")}</span>
              <span className="ml-3 break-words text-label font-normal text-fg-muted">{[activeChip && chipDisplayLabel(activeChip), operation && t(operationLabelKey[operation]), engine && engineDisplayName(engine)].filter(Boolean).join(" · ")}</span>
            </AccordionTrigger>
          </div>
          <Button className="template-filter-clear z-action disabled:pointer-events-auto" variant="ghost" size="sm" disabled={!selectedChip && !operation && !engine}
            onClick={() => { setSelectedChip(""); setOperation(""); setEngine(""); }}>{t("filters.clear")}</Button>
        </div>
        <AccordionContent className="relative bg-surface-floating">
          <TemplateHardwareFilters chips={filterChips} detectedKeys={detectedKeys} value={selectedChip}
            onChange={key => setSelectedChip(current => current === key ? "" : key)} />
          <div className="template-filter-row template-task-filter">
            <span className="template-filter-label">{t("filters.modelType")}</span>
            <FilterChips label={t("filters.operationAria")} value={operation} onChange={(value) => setOperation((current) => current === value ? "" : value)}
              items={operationTypes.map((value) => ({ value, label: t(operationLabelKey[value]), count: operationCounts[value] }))} />
          </div>
          <div className="template-filter-row">
            <span className="template-filter-label">{t("columns.engine")}</span>
            <FilterChips label={t("columns.engine")} value={engine || "all"} onChange={(value) => setEngine(value === "all" || value === engine ? "" : value)}
              items={[{ value: "all", label: t("filters.all") }, ...availableEngines.map(value => ({ value, label: engineDisplayName(value) }))]} />
          </div>
        </AccordionContent>
      </AccordionItem>
    </Accordion>

    <section className="template-catalog-card">
      <div className="template-filter-band">
        {view === "mine" && <FilterChips label={t("market.source")} value={origin} onChange={setOrigin} items={[
          { value: "all", label: t("filters.all") }, { value: "created", label: t("flow.created") }, { value: "imported", label: t("views.community") },
        ]} />}
        <Input className="template-search" aria-label={t("flat.search")} value={query} onChange={(event) => setQuery(event.target.value)} placeholder={t("flat.search")} />
        <span className="text-label text-fg-muted">{t(view === "mine" ? "flow.count" : "flat.modelCount", { count: visible.length })}</span>
      </div>
      {catalogLoading && <div className="template-loading"><Spinner label={t("page.loading")} /></div>}
      {!catalogLoading && catalogError && <Alert status="danger"><AlertTitle>{t("page.loadFailed", { detail: catalogError })}</AlertTitle><AlertAction><Button onClick={() => void reload()}>{t("flat.retry")}</Button></AlertAction></Alert>}
      {!catalogLoading && !catalogError && view === "builtin" && !groups.length && <EmptyState description={t("flat.empty")} />}
      {!catalogLoading && !catalogError && view === "mine" &&
        <LibraryTable models={visible} copies={copies} selected={selected} catalogQuery={catalogQuery} onRefresh={() => void reload()} />}
      {!catalogLoading && !catalogError && view === "builtin" && groups.length > 0 && <div className="template-organization-browser">
        <aside className="template-organization-sidebar"><header><strong>{t("organization.title")}</strong><span>{groups.length}</span></header><nav aria-label={t("organization.aria")}>
          {groups.map((group) => <button type="button" key={group.key} className={group.key === activeOrganization ? "is-active" : ""} onClick={() => setActiveOrganization(group.key)}>
            <OrganizationAvatar group={group} size={30} />
            <span><strong>{group.label}</strong><small>{t("models.count", { count: group.items.length })}</small></span><ConsoleIcon.chevronRight size={16} />
          </button>)}
        </nav></aside>
        <main className="template-organization-main">{activeGroup && <>
          <header className="template-organization-heading"><OrganizationAvatar key={activeGroup.key} group={activeGroup} size={42} /><div><h3>{activeGroup.label}</h3><span className="text-label text-fg-muted">{t("models.count", { count: activeGroup.items.length })}</span></div></header>
          <TemplateCatalogTable key={activeGroup.key} models={activeGroup.items} catalogQuery={catalogQuery} onRefresh={() => void reload()} />
        </>}</main>
      </div>}
    </section>
    {addingChip && <TemplateChipPicker catalog={catalogChips} existing={chips} customChips={savedCustomChips} detectedKeys={detectedKeys} onClose={() => setAddingChip(false)} onApply={applyHypothetical} />}

  </>;
}
