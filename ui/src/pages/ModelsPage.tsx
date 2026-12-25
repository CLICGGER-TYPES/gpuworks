import { Button as ZeronButton } from "../components/ui/button";
import { ConsoleIcon } from "../ui-kit/consoleIcons";
import { createHugeIcon } from "../lib/huge-icon";
import GridViewIcon from "@hugeicons/core-free-icons/GridViewIcon";
import ListViewIcon from "@hugeicons/core-free-icons/ListViewIcon";
import OnlineCatalog from "./models/discovery/OnlineCatalog";
import type { Provider } from "./models/discovery/hubs";
import { useSearchParams } from "react-router-dom";
import { Tabs, TabsList, TabItem } from "../components/ui/tabs";
import { useEffect, useMemo, useRef, useState } from "react";
import { Alert, Button, Card, Dropdown, Input, Modal, Pagination, Select, Space, Tooltip, Typography, message } from "antd";
import { FilterChips } from "../ui-kit/FilterChips";
import {
  CloudDownloadOutlined,
  CopyOutlined,
  DeleteOutlined,
  FolderAddOutlined,
  MoreOutlined,
  SearchOutlined,
} from "@ant-design/icons";
import { useTranslation } from "react-i18next";
import { api, useEvents, useEventPayload, usePolling, type Model, type ModelCore, type ModelListItem, type ModelPage, type ModelPresenceSummary as PresenceCounts } from "../api";
import { usePagedList } from "../pagedList";
import AIAssistant from "../components/AIAssistant";
import ResourceTable, { storedPageSize, type ResourceColumn, type ServerSort } from "../components/resourceTable/ResourceTable";
import { PAGE_SIZE_OPTIONS, saveStoredPageSize } from "../components/resourceTable/columnPrefs";
import CellTags from "../components/resourceTable/CellTags";
import EmptyState from "../components/EmptyState";
import PageHeader from "../components/PageHeader";
import {
  DownloadModal,
  Modalities,
  ModelLogo,
  ModelDetailModal,
	ModelSourceTag,
  ModelTile,
  modelDate,
  modelPublishedAt,
  RegisterPathModal,
} from "./ModelsPageParts";
import { ModelCopyModal } from "./models/ModelCopyModal";
import ModelInUseDialog, { modelReferences, type ModelReference } from "./models/ModelInUseDialog";
import ModelBatchDelete from "./models/ModelBatchDelete";
import { manifestGrants, useConsoleActions } from "../extensions/featureAccess";
import { useOptionalAssistant } from "../assistant/AssistantContext";
import { APIError } from "../apiError";
import { ModelPresenceSummary } from "./models/ModelPresenceSummary";
import { RegisterModal } from "./models/RegisterModelModal";
import { allOperationsLabelKey, operationLabelKey, operationTypes, operationTypesOf } from "../modelInference";
import type { OperationType } from "../inferenceApi";

const modelOperationOptions: Array<{ value: "all" | OperationType; labelKey: string }> = [
  { value: "all", labelKey: allOperationsLabelKey },
  ...operationTypes.map((value) => ({ value, labelKey: operationLabelKey[value] })),
];

const registeredViews = [
  { value: "grid", labelKey: "view.grid", icon: createHugeIcon(GridViewIcon) },
  { value: "list", labelKey: "view.list", icon: createHugeIcon(ListViewIcon) },
] as const;

const MODEL_TABLE_ID = "models";

export default function ModelsPage() {
  const { manifest } = useConsoleActions();
  return manifestGrants(manifest, "models.read") ? <Models /> : null;
}

function Models() {
  const { actions, manifest } = useConsoleActions();
  const canCreate = actions.has("models.create");
  const canDistribute = actions.has("models.distribute");
  const canDelete = actions.has("models.delete");
  const canReadSources = manifestGrants(manifest, "pull.read");
  const assistant = useOptionalAssistant();
  const canAsk = actions.has("ai.ask") && !!assistant;
  const { t } = useTranslation("models");
  const { t: tCommon } = useTranslation("common");
  const [searchParams, setSearchParams] = useSearchParams();
  const [query, setQuery] = useState("");
  const [search, setSearch] = useState("");
  const [source, setSource] = useState("all");
  const [modelOperation, setModelOperation] = useState<"all" | OperationType>("all");
  const [sort, setSort] = useState<ServerSort | null>(null);
  // The search follows typing, settled for a moment before the server is asked.
  useEffect(() => {
    const timer = setTimeout(() => setSearch(query.trim()), 300);
    return () => clearTimeout(timer);
  }, [query]);
  // The server pages, searches, filters and sorts; a row carries the presence
  // summary, and GET /models/{id} the per-location detail.
  const { data, refetch, refresh, loading, error, pagination } = usePagedList(api.modelsPage, {
    filters: {
      q: search,
      extra: { source: source === "all" ? [] : [source], operation: modelOperation === "all" ? [] : [modelOperation] },
      ...(sort ? { sort: `${sort.order === "desc" ? "-" : ""}${sort.key}` } : {}),
    },
    pageSize: storedPageSize(MODEL_TABLE_ID, 20),
    intervalMs: 30000,
  });
  const detailID = Number(searchParams.get("detail"));
  const openID = Number.isInteger(detailID) && detailID > 0 ? detailID : 0;
  const detail = usePolling<Model | null>(() => (openID ? api.model(openID) : Promise.resolve(null)), openID ? 15000 : 0, [openID]);
  const modelfileRefreshTimer = useRef<ReturnType<typeof setTimeout> | null>(null);
  const presenceRequest = useRef(false);
  const presenceVersion = useRef(0);
  const presenceAlive = useRef(true);
  const currentPage = useRef(data);
  currentPage.current = data;
  const [livePresence, setLivePresence] = useState<{ page: ModelPage | null; values: Record<number, PresenceCounts> }>({ page: null, values: {} });
  const refreshModelState = () => {
    presenceVersion.current += 1;
    if (modelfileRefreshTimer.current != null) clearTimeout(modelfileRefreshTimer.current);
    modelfileRefreshTimer.current = null;
    void refresh();
    if (openID) void detail.refresh();
  };
  const scheduleModelfileRefresh = () => {
    // Progress changes counters, not list membership/order. Read only the
    // visible presence, keeping list metadata and the editor's draft intact.
    if (modelfileRefreshTimer.current != null || presenceRequest.current) return;
    modelfileRefreshTimer.current = setTimeout(async () => {
      modelfileRefreshTimer.current = null;
      if (openID) void detail.refresh();
      const page = currentPage.current;
      if (!page?.items.length) return;
      const version = presenceVersion.current;
      presenceRequest.current = true;
      try {
        const values = await api.modelPresence(page.items.map((m) => m.id));
        if (presenceAlive.current && currentPage.current === page && presenceVersion.current === version) setLivePresence({ page, values });
      } catch {
        // Preserve the last counters on a transient failure. Another event
        // retries; ordinary list polling remains the fallback.
      } finally {
        presenceRequest.current = false;
      }
    }, 500);
  };
  useEventPayload("modelfile", (event) => {
    if (event.reason === "progress") scheduleModelfileRefresh();
    else refreshModelState();
  });
  useEvents("model", refreshModelState);
  useEffect(() => {
    presenceAlive.current = true;
    return () => {
      presenceAlive.current = false;
      if (modelfileRefreshTimer.current != null) clearTimeout(modelfileRefreshTimer.current);
    };
  }, []);
  useEvents("node", refreshModelState);

  const [onlineTab, setOnlineTab] = useState(false);
  const [bases, setBases] = useState<Partial<Record<Provider, string[]>>>({});
  useEffect(() => {
    if (!canReadSources) return;
    let current = true;
    const load = () => {
      for (const source of ["modelscope", "huggingface"] as const) {
        api.metadataSources(source).then(({bases}) => {
          if (current) setBases(prev => ({...prev, [source]: bases}));
        }).catch(() => {});
      }
    };
    load();
    window.addEventListener("focus", load);
    return () => { current = false; window.removeEventListener("focus", load); };
  }, [canReadSources]);
  const offline = canReadSources && bases.modelscope?.length === 0 && bases.huggingface?.length === 0;
  const browsing = onlineTab && !offline && !openID;
  const [hub, setHub] = useState<Provider>(() => localStorage.getItem("model-catalog-source") === "huggingface" ? "huggingface" : "modelscope");
  const [onlineModelId, setOnlineModelId] = useState("");
  const [manualSeed, setManualSeed] = useState<{source: string; id: string; offline: boolean; revision?: string}>({source: hub, id: "", offline: false});
  function openManual(source: string, id: string, offline: boolean, revision?: string) {
    if (!canCreate) return;
    setManualSeed({source, id, offline, revision});
    setRegisterOpen(true);
  }
  const [registerOpen, setRegisterOpen] = useState(false);
  const [downloadFor, setDownloadFor] = useState<Model | null>(null);
  const [pathFor, setPathFor] = useState<Model | null>(null);
  const [deleting, setDeleting] = useState<ModelCore | null>(null);
  const [focusFiles, setFocusFiles] = useState(false);
  const [copyFor, setCopyFor] = useState<Model | null>(null);
  const [view, setView] = useState<"grid" | "list">(() => localStorage.getItem("gpuworks-model-view") === "list" ? "list" : "grid");
	const [inUse, setInUse] = useState<{ model: ModelCore; deployments: ModelReference[]; deletable: boolean } | null>(null);
	const removeModel = async (model: ModelCore, withStoppedDeployments = false) => {
		if (!canDelete) return;
		try {
			await api.deleteModel(model.id, { withStoppedDeployments });
			setInUse(null);
			message.success(t("message.deleted"));
			// A page this empties steps back in the list's own read (usePagedList).
			refetch();
		} catch (e) {
			// The deployments that keep it are named, with the deletion of both
			// offered when the server says they are all stopped (GWKS-530).
			if (e instanceof APIError && e.code === "MODEL_IN_USE") {
				const refs = modelReferences(e.params);
				if (refs.deployments.length > 0) { setInUse({ model, ...refs }); return; }
			}
			message.error(t("message.deleteFailed", { detail: (e as Error).message }));
		}
	};
  // A list row has no per-location presence; the download, copy and
  // register-path dialogs choose among locations, so they open on the full model.
  const withModel = (row: ModelCore, open: (model: Model) => void) => {
    if (!canDistribute) return;
    api.model(row.id).then(open).catch((e: Error) => message.error(e.message));
  };

  const rows = useMemo(() => (data?.items ?? []).map((m) => livePresence.page === data && livePresence.values[m.id]
    ? { ...m, presence: livePresence.values[m.id] } : m), [data, livePresence]);
  const summary = data?.summary;
  const filtering = search !== "" || source !== "all" || modelOperation !== "all";
  const openDetail = (model: ModelCore) => {
    const next = new URLSearchParams(searchParams);
    next.set("detail", String(model.id));
    setSearchParams(next);
  };
  const closeDetail = () => {
    setFocusFiles(false);
    const next = new URLSearchParams(searchParams);
    next.delete("detail");
    setSearchParams(next, { replace: true });
  };

  // The batch scope is this page's checked rows or the whole filter results
  // (the list view's only); another page, order, filter or view starts it again.
  const [selectedIDs, setSelectedIDs] = useState<number[]>([]);
  const [allFiltered, setAllFiltered] = useState(false);
  useEffect(() => { setSelectedIDs([]); setAllFiltered(false); }, [search, source, modelOperation, sort, view, pagination.current, pagination.pageSize, canDelete]);
  useEffect(() => {
    if (!canCreate) setRegisterOpen(false);
    if (!canDistribute) {
      setDownloadFor(null);
      setCopyFor(null);
      setPathFor(null);
    }
    if (!canDelete) {
      setDeleting(null);
      setInUse(null);
    }
  }, [canCreate, canDistribute, canDelete]);

  const changeView = (value: string | number) => {
    const next = value === "list" ? "list" : "grid";
    setView(next);
    localStorage.setItem("gpuworks-model-view", next);
  };

  const openFiles = (model: ModelCore) => {
    setFocusFiles(true);
    openDetail(model);
  };
  const columns: ResourceColumn<ModelListItem>[] = [
    {
      key: "name",
      role: "name",
      title: t("column.name"),
      width: 240,
      serverSort: true,
      render: (_: unknown, model: ModelListItem) => <span className="model-name-cell"><ModelLogo model={model} size="small" /><Button type="link" className="model-name-link" onClick={() => openDetail(model)}>{model.name || model.source_id || "—"}</Button></span>,
    },
    { key: "source", title: t("column.source"), width: 130, serverSort: true, render: (_: unknown, model: ModelListItem) => <ModelSourceTag source={model.source} badge /> },
    {
      key: "presence",
      title: t("column.nodePresence"),
      width: 260,
      serverSort: true,
      render: (_: unknown, m: ModelListItem) => <ModelPresenceSummary presence={m.presence} onOpen={() => openFiles(m)} />,
    },
    { key: "weight", title: t("column.weight"), width: 110, serverSort: true, render: (_: unknown, m: ModelListItem) => (m.weight_gib ? `${m.weight_gib.toFixed(1)} GiB` : "—") },
    { key: "source_id", title: t("column.sourceID"), width: 240, serverSort: true, render: (_: unknown, model: ModelListItem) => model.source_id },
    {
      key: "published_at",
      title: t("column.publishedAt"),
      width: 140,
      serverSort: true,
      render: (_: unknown, model: ModelListItem) => <Tooltip title={<>{t("detail.originCreatedAt")}: {modelDate(modelPublishedAt(model))}<br />{t("detail.originUpdatedAt")}: {modelDate(model.origin_updated_at)}</>}><span>{modelDate(modelPublishedAt(model))}</span></Tooltip>,
    },
    { key: "created_at", title: t("column.addedAt"), width: 140, serverSort: true, render: (_: unknown, model: ModelListItem) => modelDate(model.created_at) },
    {
      key: "operations",
      title: t("column.operations"),
      width: 200,
      render: (_: unknown, m: ModelListItem) => <CellTags badgeColor="blue" tags={operationTypesOf(m.operations).map((type) => ({ key: type, text: t(operationLabelKey[type]) }))} />,
    },
    {
      key: "input_modalities",
      title: t("column.inputModalities"),
      width: 160,
      defaultHidden: true,
      render: (_: unknown, m: ModelListItem) => <Modalities values={m.input_modalities} badge />,
    },
  ];
  if (canDistribute || canDelete || canAsk) {
    columns.push({
      key: "action",
      role: "actions",
      title: t("column.actions"),
      width: 150,
      render: (_: unknown, m: ModelListItem) => (
        <Space size={2} className="model-row-actions">
          {canDistribute && m.source !== "local" && (
            <Tooltip title={t("action.downloadFromSource")}>
              <Button type="text" size="small" icon={<CloudDownloadOutlined />} onClick={() => withModel(m, setDownloadFor)} aria-label={t("action.downloadToNode")} />
            </Tooltip>
          )}
          {canDistribute && <Tooltip title={t("action.copyTo")}>
            <Button type="text" size="small" icon={<CopyOutlined />} onClick={() => withModel(m, setCopyFor)} aria-label={t("action.copyTo")} />
          </Tooltip>}
          {canAsk && <AIAssistant
            task="model.fit"
            subject={{ kind: "model", id: m.id, label: m.name || m.source_id }}
            buttonText=""
            buttonType="link"
            buttonSize="small"
          />}
          {(canDistribute || canDelete) && <Dropdown
            trigger={["click"]}
            menu={{
              items: [
                canDistribute ? { key: "path", icon: <FolderAddOutlined />, label: t("action.registerExistingPath") } : null,
                canDistribute && canDelete ? { type: "divider" } : null,
                canDelete ? { key: "delete", icon: <DeleteOutlined />, danger: true, label: t("action.deleteModel") } : null,
              ],
              onClick: ({ key }) => {
                if (key === "path") withModel(m, setPathFor);
                if (canDelete && key === "delete") setDeleting(m);
              },
            }}
          >
            <Tooltip title={t("action.more")}>
              <Button type="text" size="small" icon={<MoreOutlined />} aria-label={t("action.more")} />
            </Tooltip>
          </Dropdown>}
        </Space>
      ),
    });
  }
  const warehouseSummary = (
    <div className="model-summary-strip model-summary-inline" role="group" aria-label={t("summary.aria")}>
      <div className="model-summary-item"><span>{t("summary.registered")}</span><strong>{summary?.registered ?? "—"}</strong></div>
      <div className="model-summary-item"><span>{t("files.count")}</span><strong>{summary?.ready_files ?? "—"}</strong></div>
      <div className="model-summary-item"><span>{t("summary.sources")}</span><strong>{summary?.sources ?? "—"}</strong></div>
      <div className="model-summary-item"><span>{t("summary.totalWeight")}</span><strong>{summary?.weight_gib ? `${summary.weight_gib.toFixed(1)} GiB` : "—"}</strong></div>
    </div>
  );
  const refreshButton = (
    <ZeronButton variant="tertiary" iconOnly loading={loading}
      aria-label={t("action.refresh")} title={t("action.refresh")}
      onClick={refetch}>
      <ConsoleIcon.refresh aria-hidden />
    </ZeronButton>
  );
  // Search and source sit above the rows, where every list keeps them; the
  // card view has the same bar without the column settings.
  const filterBar = (
    <>
      <div className="model-resource-filters" role="search" aria-label={t("filter.aria")}>
        <Input
          id="model-search"
          name="model-search"
          allowClear
          prefix={<SearchOutlined />}
          value={query}
          onChange={(event) => setQuery(event.target.value)}
          placeholder={t("filter.searchPlaceholder")}
          aria-label={t("filter.searchAria")}
        />
        <Select
          value={source}
          onChange={setSource}
          aria-label={t("filter.sourceAria")}
          options={[
            { value: "all", label: t("filter.allSources") },
            { value: "huggingface", label: "HuggingFace" },
            { value: "modelscope", label: "ModelScope" },
            { value: "url", label: t("source.url") },
            { value: "local", label: t("source.local") },
          ]}
        />
      </div>
      {filtering && data && (
        <Typography.Text type="secondary" className="model-filter-result">{t("summary.filteredCount", { count: data.total })}</Typography.Text>
      )}
    </>
  );

  return (
    <div>
      <PageHeader
        title={t("page.title")}
        description={t("page.description")}
        extra={canCreate && <ZeronButton variant="primary" leadingIcon={ConsoleIcon.add} onClick={() => openManual(browsing ? hub : "", browsing ? onlineModelId : "", offline)}>{t("action.register")}</ZeronButton>}
      />
      <div className="repository-tab-row">
        <Tabs variant="underline" value={browsing ? "online" : "registered"} onValueChange={v => setOnlineTab(v === "online")}>
        <TabsList aria-label={t("catalog.tablist")}><TabItem value="registered" label={t("catalog.registeredTab")} />
          {!offline && <TabItem value="online" label={t("catalog.onlineTab")} />}</TabsList>
        </Tabs>
        {!browsing && warehouseSummary}
      </div>
      {!offline && <section className="repository-discovery" hidden={!browsing}>
        <OnlineCatalog active={browsing && !registerOpen} provider={hub} onProvider={setHub}
          onManual={openManual} onQuery={setOnlineModelId} />
      </section>}
      <section hidden={browsing}>
      <Card className="model-resource-card mt-3">
        <div className="flex items-start justify-between gap-4 px-4 pt-4">
          <FilterChips label={t("filter.operationAria")} value={modelOperation} onChange={setModelOperation}
            items={modelOperationOptions.map((option) => ({ value: option.value, label: t(option.labelKey) }))} />
          <Tabs variant="segment" value={view} onValueChange={changeView} className="shrink-0">
            <TabsList aria-label={t("view.aria")}>
              {registeredViews.map(({ value, labelKey, icon }) => (
                <TabItem key={value} value={value} icon={icon} label=""
                  aria-label={t(labelKey)} title={t(labelKey)}
                  className="w-control-md justify-center gap-0 px-0" />
              ))}
            </TabsList>
          </Tabs>
        </div>
        {error ? (
          <Alert type="error" showIcon message={t("error.loadFailed")} description={error.message} action={<Button onClick={refetch}>{t("action.retry")}</Button>} />
        ) : view === "grid" ? (
          <div className="model-grid-region" aria-live="polite">
            <div className="resource-table-toolbar">
              <div className="resource-table-toolbar-left">{filterBar}</div>
              <div className="resource-table-toolbar-right">{refreshButton}</div>
            </div>
            {rows.length > 0 ? (
              <>
                <div className="model-tile-grid">
                  {rows.map((model) => (
                    <ModelTile
                      key={model.id}
                      model={model}
                      canDistribute={canDistribute}
                      canDelete={canDelete}
                      canDeploy={actions.has("deployments.create")}
                      canAsk={canAsk}
                      onOpen={() => openDetail(model)}
                      onDownload={() => withModel(model, setDownloadFor)}
                      onCopy={() => withModel(model, setCopyFor)}
                      onRegisterPath={() => withModel(model, setPathFor)}
                      onDelete={() => removeModel(model)}
                    />
                  ))}
                </div>
                <Pagination
                  className="model-grid-pagination"
                  {...pagination}
                  pageSizeOptions={PAGE_SIZE_OPTIONS}
                  onChange={(page, size) => {
                    // The views share one page size, remembered as the table's.
                    if (size !== pagination.pageSize) saveStoredPageSize(MODEL_TABLE_ID, size);
                    pagination.onChange(page, size);
                  }}
                  showTotal={(total) => tCommon("resourceTable.total", { count: total })}
                />
              </>
            ) : loading && !data ? null : (
              <EmptyState
                kind="models"
                description={t(filtering ? "empty.filtered" : "empty.all")}
                action={filtering || !canCreate ? undefined : <ZeronButton variant="primary" leadingIcon={ConsoleIcon.add} onClick={() => openManual("", "", offline)}>{t("action.register")}</ZeronButton>}
              />
            )}
          </div>
        ) : (
          <ResourceTable<ModelListItem>
            tableId={MODEL_TABLE_ID}
            rowKey="id"
            columns={columns}
            data={rows}
            loading={loading}
            error={error}
            pagination={pagination}
            sort={sort}
            onSortChange={setSort}
            toolbar={filterBar}
            toolbarExtra={<>
              {canDelete && <ModelBatchDelete selectedIDs={selectedIDs} pageRows={rows.length} total={data?.total ?? 0} limit={data?.batch_delete_limit ?? 0} filterSelectable={data?.batch_delete_filter_selectable ?? false}
                filter={{ q: search, source: source === "all" ? [] : [source], operation: modelOperation === "all" ? [] : [modelOperation] }}
                allFiltered={allFiltered} onSelectAllFiltered={() => setAllFiltered(true)} onClear={() => { setSelectedIDs([]); setAllFiltered(false); }}
                onDone={() => {
                  setSelectedIDs([]); setAllFiltered(false);
                  // A page the deletion emptied steps back in the list's own read.
                  refetch();
                }} />}
              {refreshButton}
            </>}
            rowSelection={canDelete ? {
              selectedRowKeys: selectedIDs,
              onChange: (keys) => { setSelectedIDs(keys.map(Number)); setAllFiltered(false); },
              getCheckboxProps: (m) => ({ "aria-label": t("batch.selectModel", { name: m.name || m.source_id }) }),
            } : undefined}
            emptyDescription={t(filtering ? "empty.filtered" : "empty.all")}
            emptyKind="models"
            emptyAction={filtering || !canCreate ? undefined : <ZeronButton variant="primary" leadingIcon={ConsoleIcon.add} onClick={() => openManual("", "", offline)}>{t("action.register")}</ZeronButton>}
          />
        )}
      </Card>
      </section>
        <ModelDetailModal
          model={openID ? detail.data : null}
          onClose={closeDetail}
          focusFiles={focusFiles}
          onDownload={(model) => { closeDetail(); setDownloadFor(model); }}
          onCopy={(model) => { closeDetail(); setCopyFor(model); }}
          onRegisterPath={(model) => { closeDetail(); setPathFor(model); }}
          onChanged={() => {
            refetch();
            void detail.refresh();
          }}
        />
        {canCreate && <RegisterModal
          key={String(registerOpen)}
          manualSeed={manualSeed}
			open={registerOpen}
			onClose={() => setRegisterOpen(false)}
			onDone={() => {
			  setRegisterOpen(false);
			  refetch();
			}}
		  />}
	      {canDistribute && <DownloadModal
        model={downloadFor}
        onClose={() => setDownloadFor(null)}
        onDone={() => {
          setDownloadFor(null);
          refetch();
        }}
	      />}
			{canDistribute && <ModelCopyModal
				model={copyFor}
				onClose={() => setCopyFor(null)}
				onDone={() => {
					setCopyFor(null);
					refetch();
				}}
			/>}
        {canDelete && <Modal
          open={!!deleting}
          title={t("delete.confirm", { name: deleting?.name || deleting?.source_id || "" })}
          okText={t("action.delete")}
          cancelText={t("action.cancel")}
          okButtonProps={{ danger: true }}
          onOk={() => deleting && removeModel(deleting).finally(() => setDeleting(null))}
          onCancel={() => setDeleting(null)}
        >
          {t("delete.listDescription")}
        </Modal>}
        {canDelete && inUse && <ModelInUseDialog name={inUse.model.name || inUse.model.source_id} deployments={inUse.deployments} deletable={inUse.deletable}
          onDeleteWith={() => removeModel(inUse.model, true)} onClose={() => setInUse(null)} />}
        {canDistribute && <RegisterPathModal
        model={pathFor}
        onClose={() => setPathFor(null)}
        onDone={() => {
          setPathFor(null);
          refetch();
        }}
      />}
    </div>
  );
}
