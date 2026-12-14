import { useCallback, useEffect, useState } from "react";
import { useTranslation } from "react-i18next";
import PageHeader from "../components/PageHeader";
import ResourceTable, { type ResourceColumn } from "../components/resourceTable/ResourceTable";
import { Button } from "../components/ui/button";
import { ConfirmPopover } from "../ui-kit/ConfirmPopover";
import { ConsoleIcon } from "../ui-kit/consoleIcons";
import { message } from "../ui-kit/feedback";
import { Notice } from "../ui-kit/Notice";
import { Spinner } from "../ui-kit/Spinner";
import { api, type Tenant, type TenantPage } from "../api";
import { apiErrorText, productMessageText } from "../apiError";
import { useConsoleActions } from "../extensions/featureAccess";
import { formatTime } from "../i18n/datetime";
import NotFoundPage from "./NotFoundPage";
import { CreateTenantDialog, DisableTenantDialog, RenameTenantDialog } from "./tenants/TenantDialogs";

const PAGE_SIZE = 20;

/**
 * TenantsPage lists the tenants and creates, renames, disables and enables
 * them, for whoever the console manifest offers the page to
 * (tenants_available, which it gives only with tenants.manage): a platform
 * administrator, while a tenant can be created or one besides the default
 * exists (ADR 0136 decision 11.7, ADR 0100 decision 5). To anyone else the
 * address is not found, as any page not offered. Whether a tenant can be
 * created, why not, its state, and what may be done to each tenant all come
 * from the server's answer.
 */
export default function TenantsPage() {
  const { t } = useTranslation("tenants");
  const { actions, settled, manifest } = useConsoleActions();
  if (!settled) return <Spinner label={t("title")} />;
  const offered = manifest.state === "answered" && manifest.offers?.has("tenants") === true;
  if (!actions.has("tenants.manage") || !offered) return <NotFoundPage />;
  return <TenantList />;
}

function TenantList() {
  const { t } = useTranslation("tenants");
  const { t: tCommon } = useTranslation("common");
  const [page, setPage] = useState(1);
  const [pageSize, setPageSize] = useState(PAGE_SIZE);
  const [data, setData] = useState<TenantPage>();
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<Error | null>(null);
  const [reads, setReads] = useState(0);
  const [creating, setCreating] = useState(false);
  const [renaming, setRenaming] = useState<Tenant | null>(null);
  const [disabling, setDisabling] = useState<Tenant | null>(null);
  const refresh = useCallback(() => setReads((n) => n + 1), []);

  useEffect(() => {
    const controller = new AbortController();
    setLoading(true);
    api.tenantPage(page, pageSize, controller.signal)
      .then((answer) => { setData(answer); setError(null); })
      .catch((err: unknown) => { if (!controller.signal.aborted) setError(err instanceof Error ? err : new Error(String(err))); })
      .finally(() => { if (!controller.signal.aborted) setLoading(false); });
    return () => controller.abort();
  }, [page, pageSize, reads]);

  const columns: ResourceColumn<Tenant>[] = [
    { key: "name", role: "name", title: t("column.name"), width: 220, render: (_, tenant) => tenant.name },
    { key: "slug", title: t("column.slug"), width: 160, render: (_, tenant) => <code>{tenant.slug}</code> },
    { key: "sign_in_path", title: t("column.signInPage"), width: 220, render: (_, tenant) => <code>{tenant.sign_in_path}</code> },
    { key: "state", title: t("column.state"), width: 200, render: (_, tenant) => <TenantState tenant={tenant} /> },
    { key: "created_at", title: t("column.created"), width: 180, render: (_, tenant) => formatTime(tenant.created_at) },
    { key: "actions", role: "actions", title: t("column.actions"), width: 240, render: (_, tenant) => (
      <div className="flex gap-1">
        {tenant.actions.can_rename && <Button variant="ghost" size="sm" leadingIcon={ConsoleIcon.edit} aria-label={t("renameTenant", { name: tenant.name })} onClick={() => setRenaming(tenant)}>{t("rename")}</Button>}
        {tenant.actions.can_disable && <Button variant="ghost" size="sm" aria-label={t("disableTenant", { name: tenant.name })} onClick={() => setDisabling(tenant)}>{t("disable")}</Button>}
        {tenant.actions.can_enable && (
          <ConfirmPopover
            trigger={<Button variant="ghost" size="sm" aria-label={t("enableTenant", { name: tenant.name })}>{t("enable")}</Button>}
            title={t("enableConfirm.title", { name: tenant.name })}
            confirmText={t("enable")}
            onConfirm={async () => {
              try { await api.enableTenant(tenant.id); } catch (err) { refresh(); throw new Error(apiErrorText(tCommon, err)); }
              message.success(t("enabled", { name: tenant.name }));
              refresh();
            }}
          >
            <p className="m-0 text-body text-fg-muted">{t("enableConfirm.effect")}</p>
          </ConfirmPopover>
        )}
      </div>
    ) },
  ];

  const refusal = data?.create_refusal;
  return (
    <div>
      <PageHeader
        title={t("title")}
        description={t("description")}
        extra={<Button variant="primary" leadingIcon={ConsoleIcon.add} disabled={!data?.actions.can_create} onClick={() => setCreating(true)}>{t("create")}</Button>}
      />
      {refusal && <Notice tone="warning" className="mb-4" title={productMessageText(tCommon, refusal)} />}
      <ResourceTable<Tenant>
        tableId="tenants"
        rowKey="id"
        columns={columns}
        data={data?.items}
        loading={loading}
        error={error}
        errorContent={error ? <Notice tone="danger" title={t("loadFailed")} action={<Button variant="secondary" size="sm" onClick={refresh}>{tCommon("actions.retry")}</Button>}>{error.message}</Notice> : undefined}
        onRefresh={refresh}
        pagination={{ current: page, pageSize, total: data?.total ?? 0, onChange: (next, size) => { setPage(next); setPageSize(size); } }}
      />
      <CreateTenantDialog
        open={creating}
        onClose={() => setCreating(false)}
        onRefused={refresh}
        onCreated={(tenant) => {
          setCreating(false);
          message.success(t("created", { name: tenant.name, path: tenant.sign_in_path }));
          refresh();
        }}
      />
      <DisableTenantDialog
        tenant={disabling}
        onClose={() => setDisabling(null)}
        onDisabled={(tenant) => {
          setDisabling(null);
          message.success(t("disabled", { name: tenant.name }));
          refresh();
        }}
      />
      <RenameTenantDialog
        tenant={renaming}
        onClose={() => setRenaming(null)}
        onRenamed={() => {
          setRenaming(null);
          message.success(t("renamed"));
          refresh();
        }}
      />
    </div>
  );
}

/** A tenant's state as the server answers it: disabled ones say why and since when. */
function TenantState({ tenant }: { tenant: Tenant }) {
  const { t } = useTranslation("tenants");
  const state = t(`state.${tenant.state}`, { defaultValue: tenant.state });
  if (!tenant.disable) return <>{state}</>;
  return (
    <span className="flex flex-col">
      <span>{state}</span>
      <span className="text-label text-fg-muted">
        {t("disabledSince", { reason: t(`reason.${tenant.disable.reason}`, { defaultValue: tenant.disable.reason }), time: formatTime(tenant.disable.disabled_at) })}
      </span>
    </span>
  );
}
