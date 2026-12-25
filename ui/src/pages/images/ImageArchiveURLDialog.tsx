import { useConsoleActions } from "../../extensions/featureAccess";
import { useEffect, useRef, useState } from "react";
import { useTranslation } from "react-i18next";
import { api, type ImageArchivePreview, type ImageCatalogEntry } from "../../api";
import { APIError, apiErrorText } from "../../apiError";
import { OutboundHostAccess, useOutboundHostAccess } from "../../components/OutboundHostAccess";
import ArchiveURLResolveAlert from "./ArchiveURLResolveAlert";
import { Button } from "../../components/ui/button";
import { Checkbox } from "../../components/ui/checkbox";
import { Dialog, DialogContent, DialogHeader, DialogTitle, DialogDescription, DialogFooter } from "../../components/ui/dialog";
import { HelpTip } from "../../ui-kit/HelpTip";
import { Notice } from "../../ui-kit/Notice";
import { ArchiveAddressField, ArchivePreviewDetails } from "./ImageArchiveURLImport";

type Props = {
  open: boolean;
  /** The catalog version this node would end up holding. */
  version: ImageCatalogEntry | null;
  /** Human label of the target node, for the dialog title. */
  nodeLabel: string;
  /** Prefilled when a declared address was chosen; empty for a new address. */
  initialURL: string;
  onCancel: () => void;
  /**
   * Records the address on the image and starts the transfer. It rejects when
   * the server refuses either step, so the reason stays on screen.
   */
  onStart: (url: string, relay: boolean) => Promise<void>;
};

/**
 * ImageArchiveURLDialog asks one node to fetch one image from a `docker save`
 * archive published over HTTP.
 *
 * Distributors can use a declared address without previewing it.
 * Managers resolve the address before downloading, so the operator sees
 * the references the archive actually carries. When the archive turns out to
 * carry some other image, the transfer is refused here: the operator asked for
 * this specific image, and the address they pasted belongs to a different one.
 * An archive that cannot be inspected (compressed, or a mirror without Range
 * support) is a different case and stays allowed — the node loads it and
 * reports the reference it really carried.
 */
export default function ImageArchiveURLDialog({
  open,
  version,
  nodeLabel,
  initialURL,
  onCancel,
  onStart,
}: Props) {
  const { t } = useTranslation("images");
  const { t: tCommon } = useTranslation("common");
  const [url, setUrl] = useState(initialURL);
  const { actions } = useConsoleActions();
  const canManage = actions.has("images.manage");
  const access = useOutboundHostAccess([url], open && canManage && actions.has("server.configure"));
  const [relay, setRelay] = useState(false);
  const [resolving, setResolving] = useState(false);
  const [starting, setStarting] = useState(false);
  const [preview, setPreview] = useState<ImageArchivePreview | null>(null);
  const [resolveError, setResolveError] = useState<Error | null>(null);
  const [startError, setStartError] = useState<Error | null>(null);

  const pending = useRef<AbortController | null>(null);

  const resolve = async (address: string, authorize = true) => {
    const trimmed = address.trim();
    if (!trimmed) {
      setResolveError(new Error(t("import.url.required")));
      setPreview(null);
      return;
    }
    pending.current?.abort();
    const request = new AbortController();
    pending.current = request;
    setResolving(true);
    setResolveError(null);
    try {
      if (authorize) await access.authorize();
      if (request.signal.aborted) return;
      const result = await api.previewImageArchiveURL(trimmed, request.signal);
      if (!request.signal.aborted) setPreview(result);
    } catch (e) {
      if (request.signal.aborted) return;
      setPreview(null);
      setResolveError(e instanceof APIError ? e : new Error(t("import.url.failed")));
    } finally {
      if (!request.signal.aborted) setResolving(false);
    }
  };

  // A permission change also discards any edited address and pending preview.
  useEffect(() => {
    if (!open) return;
    setUrl(initialURL);
    setRelay(false);
    setPreview(null);
    setResolveError(null);
    setStartError(null);
    setResolving(false);
    setStarting(false);
    if (canManage && initialURL.trim()) void resolve(initialURL, false);
    return () => pending.current?.abort();
  }, [open, initialURL, canManage]);

  const errorMessage = (error: Error, fallback: string) => error instanceof APIError
    ? apiErrorText((key, options) => tCommon(key, { ...options, defaultValue: fallback }), error)
    : error.message;

  const tags = preview?.repo_tags ?? [];
  // A mismatch is only known once the archive named its references. An archive
  // that named none is unverifiable, not wrong.
  const mismatch =
    Boolean(version) &&
    tags.length > 0 &&
    !tags.includes(String(version?.image_ref));
  const declared = Boolean(
    version && (version.registry_sources ?? []).includes(url.trim()),
  );

  const canStart = Boolean(url.trim()) && !resolving && !mismatch && (canManage || declared);
  const submit = async () => {
    if (!canStart) return;
    setStarting(true);
    setStartError(null);
    try {
      if (relay) await access.authorize();
      await onStart(url.trim(), relay);
    } catch (e) {
      setStartError(e instanceof APIError ? e : new Error(t("action.pullFailed")));
    } finally {
      setStarting(false);
    }
  };

  return (
    <Dialog open={open} onOpenChange={(next, details) => {
      if (next) return;
      if (starting) details.cancel();
      else onCancel();
    }}>
      <DialogContent size="lg" className="image-typography flex max-h-[calc(100dvh-2rem)] flex-col" nestedBackdrop closeButtonLabel={tCommon("actions.close")} closeButtonDisabled={starting}>
        <DialogHeader className="shrink-0">
          <DialogTitle className="break-words">{t("nodeTable.archiveDialog.title", { ref: version?.image_ref ?? "", node: nodeLabel })}</DialogTitle>
          {canManage && <DialogDescription>{t("nodeTable.archiveDialog.description")}</DialogDescription>}
        </DialogHeader>
        <div data-slot="dialog-body" className="min-h-0 space-y-3 overflow-y-auto">
          <ArchiveAddressField id="node-archive-url" name="node_archive_url" url={url} loading={resolving}
            disabled={starting} readOnly={!canManage} onResolve={() => void resolve(url)} onChange={(value) => {
              pending.current?.abort();
              setResolving(false);
              setUrl(value);
              setPreview(null);
              setResolveError(null);
              setStartError(null);
            }} />
          <OutboundHostAccess access={access} />
          {canManage && !declared && url.trim() && <p className="text-body text-fg-muted">{t("nodeTable.archiveDialog.recordNote", { ref: version?.image_ref ?? "" })}</p>}
          {preview && <ArchivePreviewDetails preview={preview} expectedRef={version?.image_ref} />}
          {mismatch && <Notice tone="danger" role="alert" title={t("nodeTable.archiveDialog.mismatch")}>
            {t("nodeTable.archiveDialog.mismatchDetail", { ref: version?.image_ref ?? "", tags: tags.join("、") })}
          </Notice>}
          {!mismatch && preview && !preview.previewable && <Notice tone="warning" title={t("nodeTable.archiveDialog.unverified")}>
            {t("import.url.notPreviewable")}
          </Notice>}
          {!preview && resolveError && <ArchiveURLResolveAlert error={resolveError} fallback={t("import.url.failed")} />}
          {startError && <Notice tone="danger" role="alert" title={errorMessage(startError, t("action.pullFailed"))}>
            {startError instanceof APIError ? `HTTP ${startError.status} · ${startError.code}` : undefined}
          </Notice>}
          <div className="flex items-center gap-2">
            <label className="flex items-center gap-2">
              <Checkbox checked={relay} disabled={starting} onCheckedChange={(checked) => setRelay(checked === true)} />
              {t("nodeTable.relay")}
            </label>
            <HelpTip content={t("nodeTable.relayHelp")} />
          </div>
        </div>
        <DialogFooter className="shrink-0">
          <Button type="button" disabled={starting} onClick={onCancel}>{t("common.cancel")}</Button>
          <Button type="button" variant="primary" loading={starting} aria-busy={starting} disabled={!canStart}
            onClick={() => void submit()}>{t("nodeTable.pull")}</Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
