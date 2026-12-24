import { useRef, useState } from "react";
import { Link, useNavigate, useSearchParams } from "react-router-dom";
import { useTranslation } from "react-i18next";
import { api, usePolling, type CommunityCopy } from "../../api";
import { APIError } from "../../apiError";
import { ConfirmPopover } from "../../ui-kit/ConfirmPopover";
import { message } from "../../ui-kit/feedback";
import ResourceTable, { type ResourceColumn } from "../../components/resourceTable/ResourceTable";
import { Button } from "../../components/ui/button";
import { Badge } from "../../components/ui/badge";
import { useIsAdmin } from "../../components/useIsAdmin";
import { MoreActions } from "./TemplateDetail";
import { ConsoleIcon } from "../../ui-kit/consoleIcons";
import { Notice } from "../../ui-kit/Notice";
import { SideDrawer } from "../../ui-kit/SideDrawer";
import { CopyIdentity, Fingerprints } from "./CommunityReview";
import { configurePath, copiesPath, copyPath } from "./communityLinks";

export function CommunityCopies({ modelKey }: { modelKey?: string }) {
  const { t } = useTranslation("inferenceTemplates");
  const [search] = useSearchParams();
  const navigate = useNavigate();
  const admin = useIsAdmin();
  const { data, loading, refetch, error } = usePolling(api.community.copies, 0);
  const copies = (data?.items ?? []).filter(item => !modelKey || item.model_key === modelKey);
  const selected = modelKey ? null : search.get("copy_id");
  const copy = copies.find(item => item.copy_id === selected);
  const open = (id?: string) => navigate(id ? copyPath(id) : copiesPath, { replace: !modelKey });
  const columns: ResourceColumn<CommunityCopy>[] = [
    { key: "spec", role: "name", title: t("market.spec"), width: 220, render: (_, item) =>
      <Button variant="link" onClick={() => open(item.copy_id)}>{item.spec_name}</Button> },
    { key: "publisher", title: t("market.publisher"), width: 180, render: (_, item) => item.publisher_id },
    { key: "version", title: t("market.version"), width: 110, render: (_, item) => item.version },
    { key: "source", title: t("market.source"), width: 190, render: (_, item) =>
      <div className="flex flex-wrap items-center gap-2">
        <Badge size="sm" color={item.source === "official" ? "blue" : "gray"}>{t(item.source === "official" ? "market.official" : "market.community")}</Badge>
        {item.hub}
      </div> },
  ];
  if (!modelKey) columns.push({ key: "model", title: t("detail.modelID"), width: 200, render: (_, item) =>
    <Link to={"/inference-templates/" + item.model_key.split("/").map(encodeURIComponent).join("/") + "?from=view%3Dcommunity"}>{item.model_key}</Link> });
  return <section className="grid min-w-0 gap-3">
    {modelKey && <h2 className="text-base font-semibold">{t("market.copies")}</h2>}
    {selected && !copy && !loading && !error && <Notice tone="warning" title={t("market.missing")}
      action={<Button variant="ghost" onClick={() => open()}>{t("actions.close", { ns: "common" })}</Button>} />}
    <ResourceTable tableId={modelKey ? "community-model-copies" : "community-copies"} rowKey="copy_id"
      columns={columns} data={copies} loading={loading} error={error} onRefresh={() => void refetch()}
      pagination={false} emptyDescription={t("market.empty")} filteredEmptyDescription={t("market.empty")} />
    {copy && <SideDrawer open title={copy.spec_name} subtitle={t("market.readOnly")} onClose={() => open()}>
      <div className="grid min-w-0 gap-4">
        <CopyIdentity plan={copy} />
        <Fingerprints plan={copy} />
        <Button onClick={() => navigate(configurePath(copy))}>{t("market.draft")}</Button>
        {admin && <CopyActions key={copy.copy_id + ":" + copy.revision} copy={copy}
          onRemove={() => { open(); void refetch(); }} onStale={() => void refetch()} />}
      </div>
    </SideDrawer>}
  </section>;
}

// The copy on screen is no longer the server's: repeating the request with
// its revision can only fail again.
function isStale(cause: unknown) {
  return cause instanceof APIError && (cause.status === 412 || cause.code === "COMMUNITY_RELEASE_CONFLICT");
}

export function CopyActions({ copy, onRemove, onStale, compact, inUse, setSaving }: {
  copy: CommunityCopy; onRemove: () => void; onStale: () => void; compact?: boolean; inUse?: boolean; setSaving?: (value: boolean) => void;
}) {
  const { t } = useTranslation("inferenceTemplates");
  const navigate = useNavigate();
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const keys = useRef<Partial<Record<"clone" | "remove", string>>>({});

  async function run(action: "clone" | "remove" | "export") {
    if (busy) return;
    setBusy(true);
    setSaving?.(true);
    setError("");
    try {
      if (action === "export") {
        await api.exportInferenceTemplate(copy.model_key, { source: "community", name: copy.local_spec_name });
        return;
      }
      // A lost response must not create another derivative on retry.
      const key = keys.current[action] ??= Array.from(crypto.getRandomValues(new Uint8Array(16)), b => b.toString(16).padStart(2, "0")).join("");
      if (action === "remove") {
        await api.community.remove(copy.copy_id, copy.revision, key);
        message.success(t("market.removed"));
        onRemove();
      } else {
        const result = await api.community.clone(copy.copy_id, copy.revision, key);
        const index = await api.inferenceTemplateIndex();
        const target = index.items.find(item => item.id === result.template_id);
        message.success(t("market.cloned"));
        navigate(target ? "/inference-templates/" + target.model_id.split("/").map(encodeURIComponent).join("/") + "?edit=1" : "/inference-templates");
      }
    } catch (cause) {
      if (isStale(cause)) {
        keys.current = {};
        // Reloading replaces this component, so the notice cannot live in it.
        message.warning(t("market.copyReloaded"));
        onStale();
        return;
      }
      setError(cause instanceof Error ? cause.message : t("market.changed"));
    } finally {
      setBusy(false);
      setSaving?.(false);
    }
  }

  const extras = <>
      <Button variant="secondary" disabled={busy} onClick={() => void run("export")}>{t("market.export")}</Button>
      <ConfirmPopover destructive
        trigger={<Button variant="tertiary" className="text-fg-danger" disabled={busy || inUse}>{t("market.remove")}</Button>}
        title={t("market.removeTitle", { name: copy.spec_name })} confirmText={t("market.removeOk")}
        cancelText={t("flat.cancel")} onConfirm={() => run("remove")}>
        {t("market.removeBody")}
      </ConfirmPopover>
  </>;
  return <>
    {compact ? <MoreActions>{extras}</MoreActions> : extras}
    <Button variant="secondary" leadingIcon={ConsoleIcon.copy} disabled={busy} onClick={() => void run("clone")}>{t("market.clone")}</Button>
    {error && <Notice role="alert" tone="danger" title={error} />}
  </>;
}
