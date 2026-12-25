import { useState } from "react";
import { useTranslation } from "react-i18next";
import { api, type ModelBatchDeleteItem, type ModelBatchDeleteRequest, type ModelBatchDeleteResult, type ModelListFilter } from "../../api";
import { APIError, apiErrorText } from "../../apiError";
import { Button } from "../../components/ui/button";
import { Dialog, DialogContent, DialogFooter, DialogHeader, DialogTitle } from "../../components/ui/dialog";
import { Notice } from "../../ui-kit/Notice";
import { message } from "../../ui-kit/feedback";
import { ModelDeploymentLink, modelReferences } from "./ModelInUseDialog";

/**
 * The model list's batch deletion (docs/dev/batch-operations.md): the
 * selection on this page, or every model of the current filter results,
 * which the server finds again and holds to the count confirmed here. The
 * server decides each model and says why one stays, as for a single delete;
 * this shows what it said.
 */
export default function ModelBatchDelete({ selectedIDs, pageRows, total, limit, filterSelectable, filter, allFiltered, onSelectAllFiltered, onClear, onDone }: {
  /** The checked rows of this page. */
  selectedIDs: number[];
  /** How many rows this page has. */
  pageRows: number;
  /** The filter results' count, as the server last listed them. */
  total: number;
  /** The server's batch_delete_limit, named when the filter results are over it. */
  limit: number;
  /** The server's batch_delete_filter_selectable: whether the whole filter results fit one batch. */
  filterSelectable: boolean;
  filter: ModelListFilter;
  /** Whether the scope is the whole filter results rather than the selection. */
  allFiltered: boolean;
  onSelectAllFiltered: () => void;
  onClear: () => void;
  onDone: (result: ModelBatchDeleteResult) => void;
}) {
  const { t } = useTranslation("models");
  const { t: tCommon } = useTranslation("common");
  const [confirming, setConfirming] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [result, setResult] = useState<ModelBatchDeleteResult | null>(null);
  const count = allFiltered ? total : selectedIDs.length;
  if (!count && !result) return null;

  const summary = (r: ModelBatchDeleteResult) => t("batch.summary", { deleted: r.deleted, notFound: r.not_found, failed: r.failed });
  const run = async (request: ModelBatchDeleteRequest) => {
    setBusy(true); setError("");
    try {
      const done = await api.batchDeleteModels(request);
      setConfirming(false);
      onDone(done);
      if (done.failed === 0) { setResult(null); message.success(summary(done)); }
      else setResult(done);
    } catch (e) {
      // A refusal of the request as a whole (the filter results changed, the
      // scope is too large): its code in this page's language.
      setError(e instanceof APIError ? apiErrorText((key, options) => tCommon(key, options), e) : (e as Error).message);
    } finally {
      setBusy(false);
    }
  };
  const remove = () => void run(allFiltered ? { filter, expected_total: total } : { ids: selectedIDs });
  const failed = result?.items.filter((item) => item.status === "failed") ?? [];
  // The server says which kept models can go with their stopped deployments.
  const withStopped = failed.filter((item) => item.code === "MODEL_IN_USE" && modelReferences(item.params).deletable);
  const reason = (item: ModelBatchDeleteItem) => apiErrorText((key, options) => tCommon(key, options), new APIError(item.code ?? "", item.params, item.message ?? "", 409));

  return <>
    {count > 0 && <div className="flex flex-wrap items-center gap-2" role="group" aria-label={t("batch.aria")}>
      <span className="text-body text-fg-default">{allFiltered ? t("batch.allFiltered", { count: total }) : t("batch.selected", { count })}</span>
      {!allFiltered && selectedIDs.length === pageRows && total > pageRows && (!filterSelectable
        ? <span className="text-label text-fg-muted">{t("batch.overLimit", { limit })}</span>
        : <Button size="sm" variant="link" onClick={onSelectAllFiltered}>{t("batch.selectAllFiltered", { count: total })}</Button>)}
      <Button size="sm" variant="link" onClick={onClear}>{t("batch.clear")}</Button>
      <Button size="sm" variant="destructive" onClick={() => { setError(""); setConfirming(true); }}>{t("batch.delete", { count })}</Button>
    </div>}
    <Dialog open={confirming} onOpenChange={(open) => { if (!open && !busy) setConfirming(false); }}>
      <DialogContent closeButtonLabel={tCommon("actions.close")} closeButtonDisabled={busy} style={{ width: "min(560px, calc(100vw - 32px))" }} className="flex flex-col gap-4">
        <DialogHeader><DialogTitle>{t(allFiltered ? "batch.confirmFiltered" : "batch.confirmSelected", { count })}</DialogTitle></DialogHeader>
        <p className="m-0 text-body text-fg-default">{t("batch.confirmBody")}</p>
        {error && <Notice tone="danger" title={error} />}
        <DialogFooter>
          <Button variant="secondary" disabled={busy} onClick={() => setConfirming(false)}>{t("action.cancel")}</Button>
          <Button variant="destructive" loading={busy} onClick={remove}>{t("batch.confirmAction", { count })}</Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
    {result && <Dialog open onOpenChange={(open) => { if (!open && !busy) setResult(null); }}>
      <DialogContent closeButtonLabel={tCommon("actions.close")} closeButtonDisabled={busy} style={{ width: "min(640px, calc(100vw - 32px))" }} className="flex max-h-[calc(100dvh-32px)] flex-col gap-4">
        <DialogHeader><DialogTitle>{t("batch.resultTitle")}</DialogTitle></DialogHeader>
        <Notice tone="warning" title={summary(result)} />
        {error && <Notice tone="danger" title={error} />}
        <ul className="m-0 flex min-h-0 list-none flex-col gap-3 overflow-y-auto p-0" aria-label={t("batch.failedList")}>
          {failed.map((item) => <li key={item.id} className="flex flex-col gap-1">
            <span className="font-medium text-fg-default">{item.name || `#${item.id}`}</span>
            <span className="text-fg-muted">{reason(item)}</span>
            {item.code === "MODEL_IN_USE" && <span className="flex flex-wrap gap-2">
              {modelReferences(item.params).deployments.map((d) => <ModelDeploymentLink key={d.id} deployment={d} />)}
            </span>}
          </li>)}
        </ul>
        <DialogFooter>
          <Button variant="secondary" disabled={busy} onClick={() => setResult(null)}>{tCommon("actions.close")}</Button>
          {withStopped.length > 0 && <Button variant="destructive" loading={busy}
            onClick={() => void run({ ids: withStopped.map((item) => item.id), delete_stopped_deployments: true })}>{t("batch.deleteWithStopped", { count: withStopped.length })}</Button>}
        </DialogFooter>
      </DialogContent>
    </Dialog>}
  </>;
}
