import { useEffect, useRef, useState } from "react";
import { Link, useLocation, useNavigate } from "react-router-dom";
import { useTranslation } from "react-i18next";
import { api, type CommunityCopy, type CommunityRelease, type CommunityReview } from "../../api";
import { APIError } from "../../apiError";
import PageHeader from "../../components/PageHeader";
import { Button } from "../../components/ui/button";
import { useSessionUser } from "../../components/sessionUser";
import { MarketSourceButton } from "./MarketSourceButton";
import { LocalRelease } from "./LocalRelease";
import { OnlineRelease } from "./OnlineRelease";
import OfflineCatalogImport from "./OfflineCatalogImport";
import { useIsAdmin } from "../../components/useIsAdmin";
import { FileUpload } from "../../ui-kit/FileUpload";
import { Notice } from "../../ui-kit/Notice";
import { Spinner } from "../../ui-kit/Spinner";
import { Confirmation } from "./CommunityConfirmation";
import { copiesPath, requestedRelease, sameRelease, sameSignedPlan } from "./communityLinks";

export default function CommunityImportPage() {
  const { t } = useTranslation("inferenceTemplates");
  const { search, hash, state } = useLocation();
  const admin = useIsAdmin();
  const session = useSessionUser();
  const requested = hash ? "invalid" : requestedRelease(new URLSearchParams(search));
  const online = session?.template_market_online === true || session?.template_market_local === true;
  const key = [session?.tenant?.id, session?.id, session?.role, search].join("|");
  if (requested && !session) return <Spinner label={t("catalog.running")} />;
  const showRelease = requested && requested !== "invalid" && online && !(admin && state?.localFile);
  return <div className="resource-page inference-templates-page">
    <PageHeader title={t(showRelease ? "releaseReview.title" : "market.import")} parents={[<Link key="templates" to="/inference-templates">{t("page.title")}</Link>]}
      extra={<div className="flex flex-wrap items-center gap-4">
        {admin && !requested && session && session.template_market_online !== true && <MarketSourceButton />}
        <Link className="text-fg-brand hover:underline" to={copiesPath}>{t("market.copies")}</Link>
      </div>} />
    {requested === "invalid" ? <Notice tone="warning" title={t("market.invalidLink")}
      action={<Link to="/community/import" replace>{t("market.local")}</Link>} /> :
      showRelease && requested ? <div className="mx-auto grid w-full min-w-0 max-w-5xl gap-5">
        <OnlineRelease key={key} release={requested} />
      </div> : admin ? <ImportForm key={key} requested={requested} online={online} /> :
        <Notice tone="warning" title={t(requested && !online ? "releaseReview.disabled" : "market.permissions")} />}
  </div>;
}

type Selection = { file: File; review?: CommunityReview; copy?: CommunityCopy; error?: string };

function ImportForm({ requested, online }: { requested: CommunityRelease | null; online: boolean }) {
  const { t } = useTranslation("inferenceTemplates");
  const navigate = useNavigate();
  const [selection, setSelection] = useState<Selection>();
  const [catalog, setCatalog] = useState<File>();
  const request = useRef<AbortController | undefined>(undefined);
  const [saving, setSaving] = useState(false);
  useEffect(() => () => request.current?.abort(), []);

  async function choose(file: File | null) {
    request.current?.abort();
    if (!requested && file?.name.toLowerCase().endsWith(".zip")) {
      setSelection(undefined);
      setCatalog(file);
      return;
    }
    setCatalog(undefined);
    if (!file) {
      setSelection(undefined);
      return;
    }
    const current = new AbortController();
    request.current = current;
    setSelection({ file });
    try {
      const review = await api.community.preview(file, current.signal);
      if (current.signal.aborted) return;
      if (requested && !sameRelease(requested, review)) {
        setSelection({ file, error: t("market.mismatch") });
      } else if (review.expected_local_release_id !== null && !/^"[0-9]+"$/.test(review.etag ?? "")) {
        setSelection({ file, error: t("market.noRevision") });
      } else {
        if (review.expected_local_release_id === review.release_id) {
          const copies = await api.community.copies(current.signal);
          if (current.signal.aborted) return;
          const copy = copies.items.find(c => sameSignedPlan(c, review) && review.etag === '"' + c.revision + '"');
          setSelection(copy ? { file, review, copy } : { file, error: t("market.changed") });
        } else setSelection({ file, review });
      }
    } catch (error) {
      if (!current.signal.aborted) setSelection({ file, error: error instanceof APIError ? error.message : t("market.readError") });
    }
  }

  return <div className="mx-auto grid w-full min-w-0 max-w-5xl gap-5">
    {requested && <Notice title={t(online ? "releaseReview.matchFile" : "market.offline")}>
      <div className="break-all">{requested.hub} / {requested.plan_id} / {requested.release_id}</div>
    </Notice>}
    <section className="flex min-w-0 flex-wrap items-center justify-between gap-4 rounded-xl border border-border-subtle p-5">
      <div className="grid gap-1">
        <h2 className="text-base font-semibold">{t("market.file")}</h2>
        <p className="text-body text-fg-muted">{t(requested ? "market.hint" : "market.fileTypes")}</p>
      </div>
      <FileUpload value={catalog ?? selection?.file ?? null} onChange={file => void choose(file)} disabled={saving}
        aria-label={t("market.file")} accept={".yaml,.yml,.gpuworks-catalog.tar.gz,.tar.gz" + (requested ? "" : ",.zip")} />
    </section>
    {catalog && <OfflineCatalogImport file={catalog} saving={saving} setSaving={setSaving} />}
    {selection?.error && <Notice role="alert" tone="danger" title={selection.error}
      action={<Button variant="secondary" onClick={() => void choose(selection.file)}>{t("market.recheck")}</Button>} />}
    {selection && !selection.error && !selection.review && <Spinner label={t("market.reading")} />}
    {selection?.copy ? <LocalRelease copy={selection.copy} setSaving={setSaving} onStale={() => void choose(selection.file)} onRemove={() => setSelection(undefined)} /> : selection?.review ? <Confirmation key={selection.review.preview_token} review={selection.review} file={selection.file} setSaving={setSaving}
      onCancel={() => setSelection(undefined)} recheck={() => void choose(selection.file)} /> :
      <div className="flex justify-end"><Button variant="secondary" onClick={() => navigate(copiesPath, { replace: true })}>{t("flat.cancel")}</Button></div>}
  </div>;
}
