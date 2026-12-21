import { useCallback, useMemo, useState, type ReactNode } from "react";
import { Link, useSearchParams } from "react-router-dom";
import { useTranslation } from "react-i18next";
import { api, usePolling, type CommunityCopy, type Deployment, type InferenceTemplate } from "../../api";
import { TemplateDataTable, type TemplateColumn } from "./TemplateDataTable";
import { Badge } from "../../components/ui/badge";
import { Button } from "../../components/ui/button";
import { Popover, PopoverContent, PopoverTitle, PopoverTrigger } from "../../components/ui/popover";
import { Notice } from "../../ui-kit/Notice";
import { SideDrawer } from "../../ui-kit/SideDrawer";
import { modelsForView } from "./communityLinks";
import { LocalRelease } from "./LocalRelease";
import { templateDetailPath } from "./TemplateCatalogTable";
import { TemplateName } from "./TemplateName";

export type LibraryModel = InferenceTemplate & { original?: CommunityCopy };

function RelatedServices({ services }: { services: Deployment[] | null }) {
  const { t } = useTranslation("inferenceTemplates");
  if (!services) return <>—</>;
  if (!services.length) return <>0</>;
  const link = (service: Deployment) => (
    <Link className="block min-w-0 truncate text-fg-brand hover:underline" title={service.name}
      to={"/deployments?deployment=" + service.id}>
      {service.name}
    </Link>
  );
  const ready = (service: Deployment) => t("flow.ready", { ready: service.ready_replicas ?? 0, total: service.replicas });
  if (services.length === 1) return <>
    {link(services[0])}
    <span className="resource-table-sub">{ready(services[0])}</span>
  </>;
  return <Popover>
    <PopoverTrigger render={<Button variant="ghost" size="sm" aria-label={t("flow.serviceCount", { count: services.length })}>
      <Badge color="blue">{services.length}</Badge>
    </Button>} />
    <PopoverContent align="end">
      <PopoverTitle>{t("flow.services")}</PopoverTitle>
      <ul className="mt-2 grid max-h-[min(50dvh,20rem)] gap-2 overflow-y-auto">
        {services.map(service => <li key={service.id} className="flex min-w-0 items-center justify-between gap-4">
          {link(service)}
          <span className="shrink-0 text-label tabular-nums text-fg-muted">{ready(service)}</span>
        </li>)}
      </ul>
    </PopoverContent>
  </Popover>;
}

export function libraryModels(models: InferenceTemplate[], copies: CommunityCopy[], origin: string): LibraryModel[] {
  const created = origin === "imported" ? [] : modelsForView(models, "mine");
  if (origin === "created") return created;
  const byID = new Map(models.map(model => [model.id, model]));
  const imported = copies.flatMap(original => {
    const model = byID.get(original.template_id);
    const spec = model?.specs.find(s => s.source === "community" && s.name === original.local_spec_name);
    if (!model || model.model_id !== original.model_key || !spec) return [];
    return [{ ...model, specs: [spec], original, can_export: false, can_delete: false }];
  });
  return [...imported, ...created];
}

export function LibraryTable({ models, copies, selected, catalogQuery, onRefresh, toolbar }: {
  models: LibraryModel[]; copies: CommunityCopy[]; selected: string | null; catalogQuery: string; onRefresh: () => void;
  toolbar: ReactNode;
}) {
  const { t } = useTranslation("inferenceTemplates");
  const [, navigate] = useSearchParams();
  const [saving, setSaving] = useState(false);
  const { data, refetch } = usePolling(() => api.deployments(), 0);
  const copy = copies.find(c => c.copy_id === selected);
  const open = useCallback((id?: string) => {
    const next = new URLSearchParams(catalogQuery);
    if (id) {
      next.set("copy_id", id);
      if (!next.has("origin")) next.set("origin", "all");
    } else next.delete("copy_id");
    navigate(next, { replace: true });
  }, [catalogQuery, navigate]);
  const name = (row: LibraryModel) => row.original?.spec_name || row.display_title || row.model_id;
  const rows = useMemo(() => {
    const byTemplate = new Map<number, Deployment[]>();
    for (const service of data?.items ?? []) {
      if (service.template_id == null) continue;
      const group = byTemplate.get(service.template_id);
      if (group) group.push(service);
      else byTemplate.set(service.template_id, [service]);
    }
    return models.map(model => ({
      ...model,
      services: data && (byTemplate.get(model.id) ?? []).filter(d => model.specs.some(s =>
        d.template_spec_name === s.name && d.template_spec_source === s.source)),
    }));
  }, [models, data]);
  const columns = useMemo<TemplateColumn<typeof rows[number]>[]>(() => [
    { id: "name", role: "name", header: t("market.spec"), size: 280, accessorFn: name, cell: ({ row: { original: row } }) =>
      <TemplateName modelID={row.model_id}>
        {row.original ? <Button variant="link" className="max-w-full" labelClassName="truncate"
          title={name(row)} onClick={() => open(row.original?.copy_id)}>{name(row)}</Button> :
          <Link className="text-fg-brand" title={name(row)} to={templateDetailPath(row.model_id, catalogQuery)}>{name(row)}</Link>}
      </TemplateName> },
    { id: "source", header: t("market.source"), size: 156, accessorFn: row => row.original?.source ?? "local",
      cell: ({ row: { original: { original } } }) => original ? <>
        <Badge size="sm" color={original.source === "official" ? "blue" : "gray"}>{t(original.source === "official" ? "market.official" : "market.community")}</Badge>
        <span className="resource-table-sub">{original.publisher_id}</span>
      </> : t("flow.created") },
    { id: "version", header: t("market.version"), size: 144, accessorFn: row => row.original?.version, cell: ({ row: { original: { original } } }) =>
      original ? <>{original.version}{original.update && !original.revoked && <span className="resource-table-sub">{t("catalog.update")}</span>}
        {original.revoked && <Badge size="sm" status="danger">{t("flow.revoked")}</Badge>}</> : "—" },
    { id: "access", header: t("flow.access"), size: 104, cell: ({ row: { original: row } }) => t(row.original ? "flow.readOnly" : "flow.editable") },
    { id: "engine", header: t("columns.engine"), size: 125, cell: ({ row: { original: row } }) => [...new Set(row.specs.map(s => s.engine))].join(", ") },
    { id: "services", header: t("flow.services"), size: 176, cell: ({ row }) => <RelatedServices services={row.original.services} /> },
  ], [t, open, catalogQuery]);
  return <>
    <TemplateDataTable tableId="template-library" getRowId={row => row.original ? "original:" + row.original.copy_id : "local:" + row.id}
      toolbar={toolbar} columns={columns} data={rows} onRefresh={() => { onRefresh(); void refetch(); }}
      emptyDescription={t("flat.empty")} />
    {selected && !copy && <Notice tone="warning" title={t("market.missing")} action={<Button variant="ghost" onClick={() => open()}>{t("flat.cancel")}</Button>} />}
    {copy && <SideDrawer busy={saving} open title={copy.spec_name} subtitle={t("market.readOnly")} onClose={() => open()}>
      <LocalRelease key={copy.copy_id + ":" + copy.revision} copy={copy} setSaving={setSaving} onRemove={() => { open(); onRefresh(); }} />
    </SideDrawer>}
  </>;
}
