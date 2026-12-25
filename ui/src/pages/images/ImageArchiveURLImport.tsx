import { useConsoleActions } from "../../extensions/featureAccess";
import { Badge } from "../../components/ui/badge";
import { Button } from "../../components/ui/button";
import { Card, CardContent, CardHeader, CardTitle } from "../../components/ui/card";
import { DetailList, DetailListItem, DetailListLabel, DetailListValue } from "../../components/ui/detail-list";
import { Field, FieldLabel } from "../../components/ui/field";
import { Input } from "../../components/ui/input";
import { Notice } from "../../ui-kit/Notice";
import { useEffect, useRef, useState } from "react";
import { useTranslation } from "react-i18next";
import { api, type ImageArchivePreview, type ImageCatalogEntry } from "../../api";
import { APIError } from "../../apiError";
import { OutboundHostAccess, useOutboundHostAccess } from "../../components/OutboundHostAccess";
import ArchiveURLResolveAlert from "./ArchiveURLResolveAlert";
import { bytes } from "./ImagePageHelpers";

export function ArchiveAddressField({ id, name, url, onChange, onResolve, loading, disabled = false, readOnly = false, variant = "secondary" }: {
  id: string; name: string; url: string; onChange: (value: string) => void;
  onResolve: () => void; loading: boolean; disabled?: boolean; readOnly?: boolean; variant?: "primary" | "secondary";
}) {
  const { t } = useTranslation("images");
  return (
    <Field>
      <FieldLabel htmlFor={id}>{t("import.url.label")}</FieldLabel>
      <div className="flex items-center gap-2">
        <Input id={id} name={name} value={url} disabled={disabled} readOnly={readOnly}
          placeholder="https://containerimages.example/runner.tar"
          onChange={readOnly ? undefined : (event) => onChange(event.target.value)}
          onKeyDown={readOnly ? undefined : (event) => {
            if (event.key !== "Enter" || event.nativeEvent.isComposing) return;
            event.preventDefault();
            if (!loading) onResolve();
          }} />
        {!readOnly && <Button type="button" variant={variant} disabled={disabled} loading={loading} onClick={onResolve}>{t("import.url.resolve")}</Button>}
      </div>
    </Field>
  );
}

export function ArchivePreviewDetails({ preview, expectedRef }: { preview: ImageArchivePreview; expectedRef?: string }) {
  const { t } = useTranslation("images");
  return (
    <DetailList>
      <DetailListItem>
        <DetailListLabel>{t("import.url.size")}</DetailListLabel>
        <DetailListValue>{bytes(preview.size_bytes)}</DetailListValue>
      </DetailListItem>
      <DetailListItem>
        <DetailListLabel>{t("import.url.tags")}</DetailListLabel>
        <DetailListValue className="flex flex-wrap justify-end gap-1">
          {preview.repo_tags?.length ? preview.repo_tags.map((tag) => (
            <Badge key={tag} size="sm" status={tag === expectedRef ? "success" : "info"} title={tag} className="h-auto min-h-badge-sm whitespace-normal break-all">{tag}</Badge>
          )) : t("import.url.tagsUnknown")}
        </DetailListValue>
      </DetailListItem>
    </DetailList>
  );
}

type Props = {
  showTitle?: boolean;
  setBusy?: (busy: boolean) => void;
  onInvalidate?: () => void;
  /** Every catalog version currently listed, searched for a matching tag. */
  versions: ImageCatalogEntry[];
  /**
   * Called when the archive's reference already exists in the catalog. The
   * caller opens that version and records the URL on it.
   */
  onMatched: (version: ImageCatalogEntry, preview: ImageArchivePreview) => void;
  /**
   * Called when nothing matches. The caller prefills the custom image form
   * with the reference the archive carries and the address it came from.
   */
  onPrefill: (preview: ImageArchivePreview) => void;
};

/**
 * ImageArchiveURLImport turns a pasted `docker save` archive address into a
 * catalog entry. The server reads the archive's real references out of its
 * tail, so the operator never has to guess them from the file name.
 */
export default function ImageArchiveURLImport({ versions, onMatched, onPrefill, onInvalidate, setBusy, showTitle = true }: Props) {
  const { t } = useTranslation("images");
  const [url, setUrl] = useState("");
  const { actions } = useConsoleActions();
  const access = useOutboundHostAccess([url], actions.has("server.configure"));
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<Error | null>(null);
  const [preview, setPreview] = useState<ImageArchivePreview | null>(null);

  const pending = useRef<AbortController | null>(null);
  useEffect(() => () => { pending.current?.abort(); setBusy?.(false); }, [setBusy]);

  const matchedVersion = (tags: string[]) =>
    versions.find((version) => tags.includes(version.image_ref)) || null;

  const resolve = async () => {
    const address = url.trim();
    if (!address) {
      setError(new Error(t("import.url.required")));
      return;
    }
    pending.current?.abort();
    const request = new AbortController();
    pending.current = request;
    onInvalidate?.();
    setLoading(true);
    setBusy?.(true);
    setError(null);
    setPreview(null);
    try {
      await access.authorize();
      if (request.signal.aborted) return;
      const result = await api.previewImageArchiveURL(address, request.signal);
      if (request.signal.aborted) return;
      setPreview(result);
      const match = matchedVersion(result.repo_tags || []);
      if (match) {
        onMatched(match, result);
        return;
      }
      if (result.repo_tags?.length) onPrefill(result);
    } catch (e) {
      if (!request.signal.aborted) setError(e instanceof APIError ? e : new Error(t("import.url.failed")));
    } finally {
      if (!request.signal.aborted) { setLoading(false); setBusy?.(false); }
    }
  };

  const tags = preview?.repo_tags || [];
  const match = preview ? matchedVersion(tags) : null;
  return (
    <Card>
      {showTitle && <CardHeader><CardTitle>{t("import.url.title")}</CardTitle></CardHeader>}
      <CardContent className="space-y-3">
        <p className="text-body text-fg-muted">{t("import.url.description")}</p>
        <ArchiveAddressField id="image-archive-url" name="image_archive_url" url={url} loading={loading} variant="primary"
          onResolve={() => void resolve()} onChange={(value) => {
            pending.current?.abort();
            setUrl(value);
            setLoading(false);
            setBusy?.(false);
            setPreview(null);
            setError(null);
            onInvalidate?.();
          }} />
        <OutboundHostAccess access={access} />
        {error && <ArchiveURLResolveAlert error={error} fallback={t("import.url.failed")} />}
        {preview && <ArchivePreviewDetails preview={preview} />}
        {preview && !preview.previewable && <Notice title={t("import.url.notPreviewable")} />}
        {match && <Notice role="status" title={t("import.url.matched", { ref: match.image_ref })} />}
        {preview && !match && tags.length > 0 && <Notice title={t("import.url.prefilled", { ref: tags[0] })} />}
      </CardContent>
    </Card>
  );
}
