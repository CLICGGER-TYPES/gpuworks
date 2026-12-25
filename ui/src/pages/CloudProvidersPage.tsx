import { useEffect, useMemo, useState } from "react";
import {
  api,
  usePolling,
  type CloudProvider,
  type KindResource,
  type KubeCluster,
  type List,
  type ProviderCategoryInfo,
  type ProviderList,
  type ProviderKindInfo,
} from "../api";
import PageHeader from "../components/PageHeader";
import ResourceTable, { type ResourceColumn } from "../components/resourceTable/ResourceTable";
import ProviderConfigModal from "../components/ProviderConfigModal";
import ProviderTestDialog, { NOOP_TEST_RUN, type ProviderTestRun } from "../components/ProviderTestDialog";
import { Badge } from "../components/ui/badge";
import { Button } from "../components/ui/button";
import { Container } from "../components/ui/container";
import { Tooltip } from "../components/ui/tooltip";
import { useIsAdmin } from "../components/useIsAdmin";
import { ConsoleIcon } from "../ui-kit/consoleIcons";
import { confirm, message } from "../ui-kit/feedback";
import { Notice } from "../ui-kit/Notice";
import { formatTime } from "../i18n/datetime";
import { useTranslation } from "react-i18next";
import { Link, useSearchParams } from "react-router-dom";
import type { TFunction } from "i18next";
import type { LocalizedText } from "../i18n/localizedText";
import { localizedText } from "../i18n/localizedText";
import { kubeClusterNodesPath, platformNodesPath } from "../nodeSources";
import { clusterCategoryOf } from "../platformClusters";
import { listParamValues, withListParams } from "../listParams";
import type { SlurmCluster } from "../slurmApi";
import KubeEntryActions from "./kubernetes/KubeEntryActions";
import KubeEntryStatus from "./kubernetes/KubeEntryStatus";
import KubeNamespaceShared from "./kubernetes/KubeNamespaceShared";
import SlurmEntryActions from "./slurm/SlurmEntryActions";
import SlurmEntryStatus from "./slurm/SlurmEntryStatus";
import { PlatformResourceBadges, resourceTypeLabel } from "./platforms/PlatformResourceBadge";
import ProviderKindLogo from "./platforms/ProviderKindLogo";
import ProviderResources from "./platforms/ProviderResources";
import RowActions from "./platforms/RowActions";
import StandaloneClusterDetail from "./platforms/StandaloneClusterDetail";
import StandaloneSlurmDetail from "./platforms/StandaloneSlurmDetail";
import {
  platformRows, providerRowKey, rowCategory, rowClusterUUID, rowKind, rowName, rowNodeCount, rowResources, rowUpdatedAt,
  type PlatformRow,
} from "./platforms/platformRows";

const PROVIDER_STATES: Record<string, "success" | "danger"> = { valid: "success", invalid: "danger" };

// One list for everything that hands machines over: the accounts of cloud
// vendors, each row carrying the category and resources the server derives
// from its kind, and the Kubernetes and Slurm clusters connected on their own.
// A cluster connected from an account is listed under that account.
// ?category=, ?state= and ?resource= (comma separated, named as the list
// APIs' parameters) open the list filtered, as the overview's counts and the
// old /zstack and /kubernetes addresses do, and a filter changed on the list
// is written back; a value no row has lists nothing, never everything;
// ?open=<row> opens one row, with &cluster=<entry> bringing that cluster of
// the account into view, as a compute node's source does.
export default function CloudProvidersPage() {
  const { t, i18n } = useTranslation("providers");
  const isAdmin = useIsAdmin();
  const [searchParams, setSearchParams] = useSearchParams();
  const openedCategories = listParamValues(searchParams, "category");
  const openedStates = listParamValues(searchParams, "state");
  const openedResources = listParamValues(searchParams, "resource");
  const openedRow = searchParams.get("open");
  const openedCluster = searchParams.get("cluster");
  const language = i18n.resolvedLanguage || i18n.language;
  // The state filter is the server's: /providers keeps an account in one of the states or with a cluster entry that
  // is, and names the entries connected on their own it keeps. The entry lists are read whole, for each account's
  // clusters and the delete confirmation. The page adds no rule of its own: its rows are the ones the server kept.
  const stateKey = openedStates.join(",");
  const { data: providers, refetch, loading, error } = usePolling<ProviderList>(() => api.providers(openedStates), 15000, [stateKey]);
  const clusters = usePolling<List<KubeCluster>>(api.kubeClusters, 15000);
  const slurm = usePolling<List<SlurmCluster>>(api.slurmClusters, 15000);
  const data = providers?.items ?? [];
  const rows = useMemo(() => {
    const kept = providers?.standalone_entries && new Set(providers.standalone_entries);
    const own = <T extends { uuid: string; source?: unknown }>(items: T[] = []) => kept ? items.filter((entry) => entry.source || kept.has(entry.uuid)) : items;
    return platformRows(providers?.items ?? [], own(clusters.data?.items), own(slurm.data?.items));
  }, [providers, clusters.data, slurm.data]);
  const entries = useMemo(() => Object.fromEntries((clusters.data?.items ?? []).map((cluster) => [cluster.uuid, cluster])), [clusters.data]);
  const refetchAll = () => { void refetch(); void clusters.refetch(); void slurm.refetch(); };
  const [modalOpen, setModalOpen] = useState(false);
  const [defaultKind, setDefaultKind] = useState<string | null>(null);
  const [editingProvider, setEditingProvider] = useState<CloudProvider | null>(null);
  const [syncing, setSyncing] = useState<number | null>(null);
  const [syncingAll, setSyncingAll] = useState(false);
  const [instanceRefreshVersion, setInstanceRefreshVersion] = useState(0);
  const [kindInfos, setKindInfos] = useState<ProviderKindInfo[]>([]);
  const [categories, setCategories] = useState<ProviderCategoryInfo[]>([]);
  const [listStates, setListStates] = useState<string[]>([]);
  const [testJob, setTestJob] = useState<{ run: ProviderTestRun } | null>(null);
  // The platform types a cluster connected on its own is added as, as the server offers them.
  const clusterCategory = clusterCategoryOf(categories, "kubernetes");
  const slurmCategory = clusterCategoryOf(categories, "slurm");

  useEffect(() => {
    api
      .providerKinds()
      .then((infos) => { setKindInfos(infos.items); setCategories(infos.categories ?? []); setListStates(infos.states ?? []); })
      .catch(() => { setKindInfos([]); setCategories([]); setListStates([]); });
  }, []);
  const kindInfoOf = (kind: string) => kindInfos.find((info) => info.kind === kind);
  // An account is synced when its kind lists instances; a kind the server does not say otherwise of can be.
  const canSync = (kind: string) => kindInfoOf(kind)?.capabilities.can_list_instances !== false;

  const openAdd = (kind?: string) => {
    setEditingProvider(null);
    setDefaultKind(kind ?? null);
    setModalOpen(true);
  };

  const openEdit = (provider: CloudProvider) => {
    setDefaultKind(null);
    setEditingProvider(provider);
    setModalOpen(true);
  };

  const closeModal = () => {
    setModalOpen(false);
    setDefaultKind(null);
    setEditingProvider(null);
  };

  const doSync = async (id: number) => {
    setSyncing(id);
    try {
      const res = await api.syncProvider(id);
      message.success(t("message.syncDone", { count: res.count }));
      await refetch();
      setInstanceRefreshVersion((version) => version + 1);
    } catch (e) {
      message.error(t("message.syncFailed", { detail: (e as Error).message }));
    } finally {
      setSyncing(null);
    }
  };

  const doSyncAll = async () => {
    const providers = data.filter((provider) => canSync(provider.kind));
    if (providers.length === 0) return;
    setSyncingAll(true);
    try {
      let ok = 0;
      let failed = 0;
      for (const provider of providers) {
        try {
          await api.syncProvider(provider.id);
          ok += 1;
        } catch {
          failed += 1;
        }
      }
      await refetch();
      setInstanceRefreshVersion((version) => version + 1);
      if (failed === 0) {
        message.success(t("message.syncAllDone", { count: ok }));
      } else {
        message.warning(t("message.syncAllPartial", { ok, failed }));
      }
    } finally {
      setSyncingAll(false);
    }
  };

  const summary = {
    total: rows.length,
    invalid: data.filter((p) => p.state === "invalid").length,
    nodes: rows.reduce((sum, row) => sum + rowNodeCount(row), 0),
  };
  // The latest of the accounts' syncs, beside the button that syncs them all.
  const lastSynced = data.reduce<string | undefined>((latest, provider) => provider.synced_at && (!latest || provider.synced_at > latest) ? provider.synced_at : latest, undefined);
  const syncableCount = data.filter((provider) => canSync(provider.kind)).length;

  const kindLabel = (kind: string) => providerKindLabel(t, kind, kindInfoOf(kind)?.label, language);
  // No rows, no choices: a filter appears with the first platform. A filter the address opened is offered even before a row has it.
  const present = (values: string[], opened: string[]) => [...new Set([...values.filter(Boolean), ...opened])];
  const kindsPresent = present(rows.map(rowKind), []);
  const categoriesPresent = present(rows.map(rowCategory), openedCategories);
  const resourcesPresent = present(rows.flatMap((row) => rowResources(row).map((resource) => resource.type)), openedResources);
  // The status choices are the states GET /providers filters by, as the server lists them, once there is a platform:
  // the server filters the rows, so the choices cannot be read off the rows it returned.
  const statesPresent = rows.length || openedStates.length ? present(listStates, openedStates) : [];
  const deleteProvider = async (provider: CloudProvider) => {
    try {
      await api.deleteProvider(provider.id);
      message.success(t("message.deleted"));
      refetchAll();
    } catch (e) {
      message.error(t("message.deleteFailed", { detail: (e as Error).message }));
    }
  };
  // Deleting an account says what becomes of what came through it: nothing in the cloud is released, and the
  // Kubernetes and Slurm clusters connected from it stay as entries made by hand (the server keeps them so, see
  // DELETE /providers/{id}).
  const confirmDelete = (provider: CloudProvider) => {
    const fromIt = (clusters.data?.items ?? []).filter((cluster) => cluster.source?.provider_id === provider.id).length;
    const slurmFromIt = (slurm.data?.items ?? []).filter((entry) => entry.source?.provider_id === provider.id).length;
    confirm({
      title: t("table.deleteConfirm", { name: provider.name }),
      okText: t("table.delete"),
      cancelText: t("table.cancel"),
      okButtonProps: { danger: true },
      content: (
        <div className="flex flex-col gap-2">
          <p className="m-0 text-fg-muted">{t("table.deleteConsequence")}</p>
          {fromIt > 0 && <p className="m-0 text-fg-muted">{t("table.deleteClusterConsequence", { count: fromIt })}</p>}
          {slurmFromIt > 0 && <p className="m-0 text-fg-muted">{t("table.deleteSlurmConsequence", { count: slurmFromIt })}</p>}
        </div>
      ),
      onOk: () => deleteProvider(provider),
    });
  };
  const columns: ResourceColumn<PlatformRow>[] = [
    // The name is the row's name and nothing else: editing is the pencil in the row's actions. A local cluster that may
    // share its namespace with another entry of the same cluster says so beside its name.
    {
      key: "name", role: "name", title: t("table.column.name"), width: 110, sortValue: rowName,
      render: (_: unknown, row: PlatformRow) => row.type === "cluster" && row.cluster.namespace_shared_with?.length
        ? <span className="flex min-w-0 items-center gap-1"><span className="truncate">{row.cluster.name}</span><KubeNamespaceShared cluster={row.cluster} /></span>
        : rowName(row) || "—",
    },
    {
      key: "kind",
      title: t("table.column.type"),
      width: 112,
      filters: kindsPresent.length ? kindsPresent.map((kind) => ({ value: kind, text: kindLabel(kind) })) : undefined,
      onFilter: (value, row) => rowKind(row) === value,
      // A cluster connected on its own is no vendor's; the vendor filter is the accounts'.
      render: (_: unknown, row: PlatformRow) => rowKind(row) ? <Badge color="blue">{kindLabel(rowKind(row))}</Badge> : "—",
    },
    {
      key: "category",
      title: t("table.column.category"),
      width: 104,
      filters: categoriesPresent.length ? categoriesPresent.map((category) => ({ value: category, text: t(`category.${category}`, { defaultValue: category }) })) : undefined,
      filteredValue: openedCategories,
      onFilter: (value, row) => rowCategory(row) === value,
      render: (_: unknown, row: PlatformRow) => rowCategory(row) ? t(`category.${rowCategory(row)}`, { defaultValue: rowCategory(row) }) : "—",
    },
    {
      // What the platform can hand over, by type; how much it has is under the row.
      key: "resources",
      title: <Tooltip content={t("table.help.resources")}><span className="header-help">{t("table.column.resources")}</span></Tooltip>,
      label: t("table.column.resources"),
      width: 152,
      filters: resourcesPresent.length ? resourcesPresent.map((resource) => ({ value: resource, text: resourceTypeLabel(t, resource) })) : undefined,
      filteredValue: openedResources,
      onFilter: (value, row) => rowResources(row).some((resource) => resource.type === value),
      render: (_: unknown, row: PlatformRow) => {
        const resources = rowResources(row);
        return resources.length ? <PlatformResourceBadges resources={resources} /> : "—";
      },
    },
    {
      // The compute nodes that joined through the platform; the count opens the node list on them.
      key: "nodes",
      title: <Tooltip content={t("table.help.nodes")}><span className="header-help">{t("table.column.nodes")}</span></Tooltip>,
      label: t("table.column.nodes"),
      width: 96,
      render: (_: unknown, row: PlatformRow) => {
        const count = rowNodeCount(row);
        if (count === 0) return "0";
        // A count that can be clicked reads as a number until the pointer is on it (ui-guidelines 7.2b).
        return <Link className="text-inherit hover:text-fg-brand hover:underline" to={row.type === "provider" ? platformNodesPath(row.provider.id) : kubeClusterNodesPath(rowClusterUUID(row))}>{count}</Link>;
      },
    },
    { key: "updated_at", title: t("table.column.updatedAt"), width: 156, defaultHidden: true, sortValue: rowUpdatedAt, render: (_: unknown, row: PlatformRow) => formatTime(rowUpdatedAt(row)) },
    {
      key: "state",
      title: t("table.column.status"),
      width: 118,
      filters: statesPresent.length ? statesPresent.map((state) => ({ value: state, text: t(`table.state.${state}`, { defaultValue: state }) })) : undefined,
      filteredValue: openedStates,
      // The server filtered the rows by state (an account also stands for its entries' states), so the choice is
      // the filter in use, not a second, local test of it.
      onFilter: () => true,
      render: (_: unknown, row: PlatformRow) => {
        if (row.type === "cluster") return <KubeEntryStatus cluster={row.cluster} />;
        if (row.type === "slurm") return <SlurmEntryStatus cluster={row.slurm} />;
        const state = row.provider.state;
        const alerts = row.provider.alerts ?? [];
        const stateBadge = state ? <Badge status={PROVIDER_STATES[state] ?? "neutral"}>{t(`table.state.${state}`, { defaultValue: state })}</Badge> : "—";
        if (alerts.length === 0) return stateBadge;
        return (
          <span className="flex flex-wrap items-center gap-1 whitespace-normal">
            {stateBadge}
            {alerts.map((alert) => {
              const label = t(`table.alert.${alert.code}`, { count: alert.count, defaultValue: alert.code });
              return (
                <Badge key={alert.code} size="sm" status={alert.severity === "danger" ? "danger" : "warning"} className="max-w-full truncate">
                  {label}
                </Badge>
              );
            })}
          </span>
        );
      },
    },
    {
      key: "action",
      role: "actions",
      // Three icon buttons at most: a row with more folds the rest into a menu.
      width: 120,
      render: (_: unknown, row: PlatformRow) => {
        if (row.type === "cluster") return isAdmin ? <KubeEntryActions cluster={row.cluster} onChanged={() => void clusters.refetch()} /> : null;
        if (row.type === "slurm") return isAdmin ? <SlurmEntryActions cluster={row.slurm} onChanged={() => void slurm.refetch()} /> : null;
        const p = row.provider;
        const syncable = canSync(p.kind);
        return (
          <RowActions label={p.name} actions={[
            { key: "edit", label: t("table.edit"), icon: ConsoleIcon.edit, common: true, onSelect: () => openEdit(p) },
            { key: "sync", label: t("table.sync"), icon: ConsoleIcon.refresh, common: true, disabled: !syncable, hint: syncable ? undefined : t("table.comingSoon"), loading: syncing === p.id, onSelect: () => void doSync(p.id) },
            // The row keeps its three buttons; the connection test folds into the menu.
            { key: "delete", label: t("table.delete"), icon: ConsoleIcon.delete, common: true, danger: true, onSelect: () => confirmDelete(p) },
            { key: "test", label: t("test.run"), icon: ConsoleIcon.networks, onSelect: () => setTestJob({ run: (onCheck, signal) => api.testSavedProviderConnection(p.id, onCheck, undefined, signal) }) },
          ]} />
        );
      },
    },
  ];

  // The quick-connect cards: every vendor the server knows, then a cluster connected on its own. The whole card
  // adds the platform; the vendor's site is the small mark beside its name.
  const kindCard = (kind: string, label: string, resources: KindResource[], onAdd: () => void, homepage?: string) => {
    const site = homepage?.replace(/^https?:\/\//, "").replace(/\/$/, "");
    return (
      <div key={kind} className="provider-kind-card">
        <div className="provider-kind-name">
          <button type="button" onClick={onAdd} className="provider-kind-add" aria-label={t("page.addKind", { kind: label })}>
            <ProviderKindLogo kind={kind} />
            <strong className="truncate text-body font-semibold text-fg-default">{label}</strong>
          </button>
          {homepage && (
            <Tooltip content={t("page.homepageOf", { site })}>
              <a href={homepage} target="_blank" rel="noopener noreferrer" className="provider-kind-homepage" aria-label={t("page.homepageOf", { site })}>
                <ConsoleIcon.external size={14} aria-hidden />
              </a>
            </Tooltip>
          )}
        </div>
        {resources.length > 0 && <PlatformResourceBadges resources={resources} />}
      </div>
    );
  };

  return (
    <>
      <PageHeader
        title={t("platforms.title")}
        description={t("platforms.description")}
        // The connected table below already counts them; the header only acts.
        extra={<Button variant="primary" onClick={() => openAdd()}>{t("page.add")}</Button>}
      />

      <section className="platform-block">
        <h2 className="platform-block-title">{t("page.supportedTypes")}</h2>
        {error && <div className="mb-3"><Notice tone="warning" title={t("page.listFailed")} children={error.message} /></div>}
        {kindInfos.length === 0 && !error && (
          <div className="mb-3"><Notice tone="info" title={t("page.schemaMissing")} children={t("page.schemaMissingDescription")} /></div>
        )}
        {(kindInfos.length > 0 || (isAdmin && (clusterCategory || slurmCategory))) && (
          <Container className="rounded-2xl">
            <div className="provider-kind-grid">
              {kindInfos.map((kind) => kindCard(kind.kind, providerKindLabel(t, kind.kind, kind.label, language), kind.resources ?? [], () => openAdd(kind.kind), kind.homepage))}
              {/* Connecting a cluster makes an enrollment token, which only an administrator may. */}
              {isAdmin && clusterCategory && kindCard(clusterCategory.id, t("page.otherKubernetes"), clusterCategory.resources ?? [], () => openAdd(clusterCategory.id))}
              {isAdmin && slurmCategory && kindCard(slurmCategory.id, t("page.otherSlurm"), slurmCategory.resources ?? [], () => openAdd(slurmCategory.id))}
            </div>
          </Container>
        )}
      </section>

      <section className="platform-block">
        <div className="platform-block-head">
          <h2 className="platform-block-title">{t("page.connected")}</h2>
          {summary.total > 0 && (
            <span className="text-body text-fg-muted">
              {t("page.summary", { count: summary.total, nodes: summary.nodes })}
              {summary.invalid > 0 && <>{" · "}<span className="text-fg-danger">{t("page.summaryInvalid", { count: summary.invalid })}</span></>}
            </span>
          )}
        </div>
        {/* The list sits in a bordered panel like the other list pages. */}
        <div className="rounded-xl border border-border-subtle bg-surface-floating p-4">
          {summary.invalid > 0 && (
            <div className="mb-3"><Notice tone="warning" title={t("page.invalidMessage")} children={t("page.invalidDescription")} /></div>
          )}
          {/* The accounts are still listed; what is missing is the clusters connected on their own and where each cluster stands. */}
          {clusters.error && (
            <div className="mb-3">
              <Notice tone="warning" title={t("page.clustersFailed")} children={clusters.error.message}
                action={<Button variant="secondary" size="sm" onClick={() => void clusters.refetch()}>{t("instances.retry")}</Button>} />
            </div>
          )}
          {slurm.error && (
            <div className="mb-3">
              <Notice tone="warning" title={t("page.slurmClustersFailed")} children={slurm.error.message}
                action={<Button variant="secondary" size="sm" onClick={() => void slurm.refetch()}>{t("instances.retry")}</Button>} />
            </div>
          )}
          <ResourceTable<PlatformRow>
            // A different row in the address opens the list anew with it; the filters follow the address as they change.
            key={`${openedRow ?? ""}|${openedCluster ?? ""}`}
            tableId="providers"
            rowKey="key"
            error={error}
            loading={loading}
            columns={columns}
            data={rows}
            // The list keeps itself current; syncing is what brings the vendors' side in. A failed read can still be retried.
            onRefresh={error ? refetchAll : undefined}
            emptyDescription={t("platforms.empty")}
            filteredEmptyDescription={t("platforms.filteredEmpty")}
            emptyKind="data"
            onFilterStateChange={(filters) => {
              // The Connects column is keyed resources; its address parameter stays the singular ?resource= links use.
              const params = withListParams(searchParams, ["category", "state", "resource"], { ...filters, resource: filters.resources });
              if (params.toString() !== searchParams.toString()) setSearchParams(params, { replace: true });
            }}
            toolbar={
              <div className="flex flex-wrap items-center gap-2 text-body text-fg-muted">
                <Button variant="secondary" leadingIcon={ConsoleIcon.refresh} onClick={() => void doSyncAll()} loading={syncingAll} disabled={syncableCount === 0}>{t("page.syncAll")}</Button>
                {lastSynced && <span>{t("page.lastSynced", { time: formatTime(lastSynced) })}</span>}
              </div>
            }
            expandable={{
              defaultExpandedRowKeys: openedRow ? [openedRow] : undefined,
              expandedRowRender: (row) => row.type === "cluster"
                ? <StandaloneClusterDetail cluster={row.cluster} />
                : row.type === "slurm"
                ? <StandaloneSlurmDetail cluster={row.slurm} admin={isAdmin} onChanged={() => void slurm.refetch()} />
                : (
                  <ProviderResources
                    provider={row.provider}
                    kindInfo={kindInfoOf(row.provider.kind)}
                    refreshKey={`${row.provider.updated_at}:${instanceRefreshVersion}`}
                    entries={entries}
                    slurmEntries={slurm.data?.items ?? []}
                    onEntriesChanged={refetchAll}
                    admin={isAdmin}
                    focusCluster={row.key === openedRow ? openedCluster : null}
                    onSync={canSync(row.provider.kind) ? () => void doSync(row.provider.id) : undefined}
                    syncing={syncing === row.provider.id}
                  />
                ),
            }}
          />
        </div>
      </section>

      <ProviderConfigModal
        open={modalOpen}
        provider={editingProvider}
        defaultKind={defaultKind}
        kindInfos={kindInfos}
        categories={categories}
        providerLabel={t("platforms.label")}
        onClose={closeModal}
        onSaved={(added) => {
          closeModal();
          refetchAll();
          if (!added) return;
          // A new account opens on what it holds: its row is expanded, and its instances are listed by a first sync
          // (its clusters are read when the row opens). Everything is then connected from there, one by one.
          setSearchParams({ open: providerRowKey(added.id) }, { replace: true });
          if (canSync(added.kind)) void doSync(added.id);
        }}
        // Clusters are offered among the platforms to whoever may make an enrollment token.
        canConnectCluster={isAdmin}
        onClusterCreated={() => { void clusters.refetch(); void slurm.refetch(); }}
      />
      <ProviderTestDialog open={testJob !== null} run={testJob?.run ?? NOOP_TEST_RUN} onClose={() => setTestJob(null)} />
    </>
  );
}

function providerKindLabel(t: TFunction, kind: string, fallback: LocalizedText | undefined, language: string): string {
  return t(`kind.${kind}`, { defaultValue: localizedText(fallback, language) || kind });
}
