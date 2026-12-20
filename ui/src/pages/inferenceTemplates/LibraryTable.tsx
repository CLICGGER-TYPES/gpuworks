import { useState } from "react";
import { Link, useSearchParams } from "react-router-dom";
import { useTranslation } from "react-i18next";
import { api, usePolling, type CommunityCopy, type InferenceTemplate } from "../../api";
import ResourceTable, { type ResourceColumn } from "../../components/resourceTable/ResourceTable";
import { Badge } from "../../components/ui/badge";
import { Button } from "../../components/ui/button";
import { Notice } from "../../ui-kit/Notice";
import { SideDrawer } from "../../ui-kit/SideDrawer";
import { modelsForView } from "./communityLinks";
import { LocalRelease } from "./LocalRelease";
import { templateDetailPath } from "./TemplateCatalogTable";
import TemplateExportButton from "./TemplateExportButton";

export type LibraryModel = InferenceTemplate & { original?: CommunityCopy };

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

export function LibraryTable({ models, copies, selected, catalogQuery, onRefresh }: {
  models: LibraryModel[]; copies: CommunityCopy[]; selected: string | null; catalogQuery: string; onRefresh: () => void;
}) {
  const { t } = useTranslation("inferenceTemplates");
  const [, navigate] = useSearchParams();
  const [saving, setSaving] = useState(false);
  const { data, refetch } = usePolling(() => api.deployments(), 0);
  const copy = copies.find(c => c.copy_id === selected);
  function open(id?: string) {
    const next = new URLSearchParams(catalogQuery);
    if (id) {
      next.set("copy_id", id);
      if (!next.has("origin")) next.set("origin", "all");
    } else next.delete("copy_id");
    navigate(next, { replace: true });
  }
  const name = (row: LibraryModel) => row.original?.spec_name || row.display_title || row.model_id;
  const columns: ResourceColumn<LibraryModel>[] = [
    { key: "name", role: "name", title: t("market.spec"), width: 280, sortValue: name, render: (_, row) => <>
      {row.original ? <Button variant="link" onClick={() => open(row.original?.copy_id)}>{name(row)}</Button> :
        <Link className="text-fg-brand" to={templateDetailPath(row.model_id, catalogQuery)}>{name(row)}</Link>}
      <span className="resource-table-sub" title={row.model_id}>{row.model_id}</span>
    </> },
    { key: "source", title: t("market.source"), width: 156, sortValue: row => row.original?.source ?? "local",
      render: (_, { original }) => original ? <>
        <Badge size="sm" color={original.source === "official" ? "blue" : "gray"}>{t(original.source === "official" ? "market.official" : "market.community")}</Badge>
        <span className="resource-table-sub">{original.publisher_id}</span>
      </> : t("flow.created") },
    { key: "version", title: t("market.version"), width: 144, sortValue: row => row.original?.version, render: (_, { original }) =>
      original ? <>{original.version}{original.update && <Link className="resource-table-sub text-fg-brand" to={"/community/import?" + new URLSearchParams({hub:original.hub,plan_id:original.plan_id,release_id:original.update.release_id})}>{t("flow.updateTo", {version:original.update.version})}</Link>}
        {original.revoked && <Badge size="sm" status="danger">{t("flow.revoked")}</Badge>}</> : "—" },
    { key: "access", title: t("flow.access"), width: 104, render: (_, row) => t(row.original ? "flow.readOnly" : "flow.editable") },
    { key: "engine", title: t("columns.engine"), width: 125, render: (_, row) => [...new Set(row.specs.map(s => s.engine))].join(", ") },
    { key: "services", title: t("flow.services"), width: 126, render: (_, row) => {
      const refs = data?.items.filter(d => d.template_id === row.id && row.specs.some(s => d.template_spec_name === s.name && d.template_spec_source === s.source));
      if (!refs?.length) return refs ? "0" : "—";
      return <details><summary className="cursor-pointer">{refs.length}</summary>{refs.map(d =>
        <Link key={d.id} className="block break-all text-fg-brand" title={d.name} to={"/deployments?deployment=" + d.id}>
          {d.name} · {t("flow.ready", { ready: d.ready_replicas ?? 0, total: d.replicas })}
        </Link>)}</details>;
    } },
    { key: "actions", role: "actions", title: t("export.actions"), width: 100, render: (_, row) => row.original ?
      <Button variant="ghost" size="sm" onClick={() => open(row.original?.copy_id)}>{t("flat.details")}</Button> :
      row.can_export && <TemplateExportButton model={row} compact /> },
  ];
  return <>
    <ResourceTable tableId="template-library" rowKey={row => row.original ? "original:" + row.original.copy_id : "local:" + row.id}
      columns={columns} data={models} onRefresh={() => { onRefresh(); void refetch(); }}
      emptyDescription={t("flat.empty")} filteredEmptyDescription={t("flat.empty")} />
    {selected && !copy && <Notice tone="warning" title={t("market.missing")} action={<Button variant="ghost" onClick={() => open()}>{t("flat.cancel")}</Button>} />}
    {copy && <SideDrawer busy={saving} open title={copy.spec_name} subtitle={t("market.readOnly")} onClose={() => open()}>
      <LocalRelease key={copy.copy_id + ":" + copy.revision} copy={copy} setSaving={setSaving} onRemove={() => { open(); onRefresh(); }} />
    </SideDrawer>}
  </>;
}
