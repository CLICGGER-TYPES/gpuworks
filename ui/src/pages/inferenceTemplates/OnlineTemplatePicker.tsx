import { useEffect, useState } from "react";
import { useTranslation } from "react-i18next";
import { api, type InferenceTemplate, type OnlineTemplateSpec, type OnlineTemplates } from "../../api";
import { APIError } from "../../apiError";
import { Button } from "../../components/ui/button";
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "../../components/ui/dialog";
import { Input } from "../../components/ui/input";
import { Alert, AlertAction, AlertDescription, AlertTitle } from "../../components/ui/alert";
import { Pager } from "../../ui-kit/Pager";
import { Segmented } from "../../ui-kit/Segmented";
import { Spinner } from "../../ui-kit/Spinner";
import { message } from "../../ui-kit/feedback";
import { engineDisplayName } from "../../engineLabels";
import { specDisplayName, templateChannelLabel } from "../inferenceTemplateFlat";
import TemplateSpecDetails from "./TemplateSpecDetails";

const pageSize = 6;

function selection(catalog: OnlineTemplates, spec: OnlineTemplateSpec) {
  return { package_digest: catalog.package_digest, model_id: spec.model_id, spec_name: spec.spec_name };
}

export default function OnlineTemplatePicker({ onClose, onImported }: {
  onClose: () => void;
  onImported: () => void;
}) {
  const { t, i18n } = useTranslation("inferenceTemplates");
  const [channels, setChannels] = useState<string[]>([]);
  const [channel, setChannel] = useState("");
  const [catalog, setCatalog] = useState<OnlineTemplates>();
  const [query, setQuery] = useState("");
  const [page, setPage] = useState(1);
  const [reload, setReload] = useState(0);
  const [selected, setSelected] = useState<OnlineTemplateSpec>();
  const [details, setDetails] = useState<InferenceTemplate>();
  const [importing, setImporting] = useState<OnlineTemplateSpec>();
  const [imported, setImported] = useState<Set<OnlineTemplateSpec>>(new Set());
  const [error, setError] = useState<Error>();
  const [conflict, setConflict] = useState<OnlineTemplateSpec>();
  const busy = !!importing;

  useEffect(() => {
    const controller = new AbortController();
    const { signal } = controller;
    async function load() {
      if (!channel) {
        const choices = await api.templateChannels(signal);
        if (!signal.aborted) {
          setChannels([choices.default_channel, ...choices.channels.filter(value => value !== choices.default_channel)]);
          setChannel(choices.default_channel);
        }
        return;
      }
      const publication = await api.onlineTemplates(channel, signal);
      if (!signal.aborted) setCatalog(publication);
    }
    load().catch(reason => { if (!signal.aborted) setError(reason as Error); });
    return () => { controller.abort(); };
  }, [channel, reload]);

  useEffect(() => {
    if (!selected || !catalog) return;
    const controller = new AbortController();
    api.onlineTemplateDetail(catalog.channel, selection(catalog, selected), controller.signal)
      .then(value => { if (!controller.signal.aborted) setDetails(value); })
      .catch(reason => { if (!controller.signal.aborted) setError(reason as Error); });
    return () => { controller.abort(); };
  }, [selected, catalog]);

  function showSpec(spec?: OnlineTemplateSpec) {
    setError(undefined);
    setConflict(undefined);
    setDetails(undefined);
    setSelected(spec);
  }

  function refresh(next: string) {
    if (busy) return;
    showSpec();
    setPage(1);
    setImported(new Set());
    setCatalog(undefined);
    if (channel === next) setReload(value => value + 1);
    else setChannel(next);
  }

  async function importSpec(spec: OnlineTemplateSpec, overwrite = false) {
    if (!catalog || busy) return;
    setImporting(spec);
    setError(undefined);
    setConflict(undefined);
    try {
      await api.importOnlineTemplate(catalog.channel, selection(catalog, spec), overwrite);
      setImported(previous => new Set(previous).add(spec));
      message.success(t("online.success", { model: spec.model_id, spec: spec.spec_name }));
      onImported();
    } catch (reason) {
      if (reason instanceof APIError && reason.code === "ONLINE_TEMPLATE_CONFLICT") setConflict(spec);
      else setError(reason as Error);
    } finally {
      setImporting(undefined);
    }
  }

  function importButton(spec: OnlineTemplateSpec) {
    if (!catalog?.can_import) return null;
    return <Button size="sm" variant="primary" loading={importing === spec}
      disabled={busy || imported.has(spec) || conflict === spec} onClick={() => void importSpec(spec)}>
      {imported.has(spec) ? t("online.imported") : t("online.import")}
    </Button>;
  }

  const sourceError = error instanceof APIError && ["UPDATE_SOURCES_UNAVAILABLE", "UPDATE_DOWNLOAD_FAILED"].includes(error.code);
  const detailSpec = details?.specs.find(spec => spec.name === selected?.spec_name);
  const terms = query.toLowerCase().trim().split(/\s+/);
  const specs = (catalog?.items || []).filter(spec => {
    const text = [spec.model_id, spec.spec_name, spec.display_name_zh_cn, spec.display_name_en, spec.engine].join(" ").toLowerCase();
    return terms.every(term => text.includes(term));
  });

  return <Dialog open onOpenChange={open => { if (!open && !busy) onClose(); }}>
    <DialogContent size="lg" className="max-w-[820px]!" closeButtonLabel={t("online.close")} closeButtonDisabled={busy}>
      <DialogHeader className="pr-6 [overflow-wrap:anywhere]">
        <DialogTitle>{selected ? selected.model_id : t("online.browse")}</DialogTitle>
        {selected && <DialogDescription>{selected.spec_name}</DialogDescription>}
      </DialogHeader>
      <div className="mb-3 flex flex-wrap items-center justify-between gap-3">
        {!!channels.length && <Segmented label={t("online.channel")} value={channel} onChange={refresh}
          options={channels.map(value => ({ value, label: templateChannelLabel(value), disabled: busy }))} />}
        {catalog && <span className="text-label text-fg-muted">{t("online.version", { version: catalog.version })}</span>}
      </div>
      {error && <Alert status="danger">
        <AlertTitle>{sourceError ? t("online.unavailable.summary") : error.message}</AlertTitle>
        {sourceError && <AlertDescription>
          <ul className="list-disc pl-4">
            <li>{t("online.unavailable.fix.connection")}</li>
            <li>{t("online.unavailable.fix.offline")}</li>
          </ul>
          <details className="break-words">
            <summary>{t("online.diagnostics")}</summary>
            {error.message}
          </details>
        </AlertDescription>}
        <AlertAction>
          <Button variant="secondary" size="sm" onClick={() => { refresh(channel); }}>{t("online.reload")}</Button>
        </AlertAction>
      </Alert>}
      {conflict && <Alert status="warning">
        <AlertTitle>{t("online.conflict", { model: conflict.model_id, spec: conflict.spec_name })}</AlertTitle>
        <div className="flex gap-2">
          <Button size="sm" onClick={() => void importSpec(conflict, true)}>{t("online.replace")}</Button>
          <Button size="sm" variant="ghost" onClick={() => { setConflict(undefined); }}>{t("flat.cancel")}</Button>
        </div>
      </Alert>}
      {(!catalog || (selected && !details)) && !error && <Spinner label={t("page.loading")} />}
      {selected && details && (detailSpec ? <div className="max-h-[52vh] min-w-0 overflow-auto">
        <TemplateSpecDetails model={details} spec={detailSpec} online />
      </div> : <p role="alert">{t("flat.empty")}</p>)}
      {catalog && !selected && <>
        <Input aria-label={t("online.search")} placeholder={t("online.search")} value={query}
          disabled={busy} onChange={event => { setQuery(event.target.value); setPage(1); setConflict(undefined); }} />
        <ul key={page} className="max-h-[52vh] overflow-auto">
          {specs.slice((page - 1) * pageSize, page * pageSize).map(spec => {
            const title = specDisplayName({ ...spec, name: spec.spec_name }, i18n.language);
            return <li key={JSON.stringify([spec.model_id, spec.spec_name])}
              className="flex flex-wrap items-center justify-between gap-3 border-b border-border py-3 last:border-b-0">
              <div className="min-w-0 flex-1 [overflow-wrap:anywhere]">
                <strong className="font-semibold">{spec.model_id}</strong>
                <div className="text-label">{engineDisplayName(spec.engine)} · {title}</div>
                {title !== spec.spec_name && <code className="text-label text-fg-muted">{spec.spec_name}</code>}
              </div>
              <div className="flex gap-2">
                <Button size="sm" variant="secondary" disabled={busy} onClick={() => { showSpec(spec); }}>{t("flat.details")}</Button>
                {importButton(spec)}
              </div>
            </li>;
          })}
        </ul>
        {!specs.length && <div className="py-5 text-center text-fg-muted">{t("flat.empty")}</div>}
        {specs.length > pageSize && <Pager page={page} pageSize={pageSize} total={specs.length}
          onChange={next => { setPage(next); setConflict(undefined); }} />}
      </>}
      {selected && <DialogFooter>
        <Button variant="secondary" disabled={busy} onClick={() => { showSpec(); }}>{t("detail.back")}</Button>
        {detailSpec && importButton(selected)}
      </DialogFooter>}
    </DialogContent>
  </Dialog>;
}
