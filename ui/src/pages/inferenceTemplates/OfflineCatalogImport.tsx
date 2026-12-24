import { useEffect, useState } from "react";
import { useTranslation } from "react-i18next";
import { useNavigate } from "react-router-dom";
import { APIError } from "../../apiError";
import { useSessionUser, useSessionUserUpdate } from "../../components/sessionUser";
import { Button } from "../../components/ui/button";
import { templateRepositoryApi, type TemplateRepository } from "../../templateRepositoryApi";
import { FileUpload } from "../../ui-kit/FileUpload";
import { Notice } from "../../ui-kit/Notice";

export default function OfflineCatalogImport({ file, saving, setSaving }: {
  file: File; saving: boolean; setSaving: (saving: boolean) => void;
}) {
  const { t } = useTranslation("inferenceTemplates");
  const { t: settings } = useTranslation("settings");
  const navigate = useNavigate();
  const user = useSessionUser();
  const updateUser = useSessionUserUpdate();
  const [view, setView] = useState<TemplateRepository>();
  const [trust, setTrust] = useState<File | null>(null);
  const [needsTrust, setNeedsTrust] = useState(false);
  const [error, setError] = useState("");
  const [reload, setReload] = useState(0);
  useEffect(() => { setTrust(null); }, [file]);
  useEffect(() => {
    const controller = new AbortController();
    setView(undefined);
    setError("");
    setNeedsTrust(false);
    templateRepositoryApi.get(controller.signal).then(value => {
      if (controller.signal.aborted) return;
      setView(value);
      setNeedsTrust(value.trusted_hubs.length === 0);
      if (value.trusted_hubs.length) setTrust(null);
    }).catch(() => { if (!controller.signal.aborted) setError("market.archiveFailed"); });
    return () => controller.abort();
  }, [file, reload]);

  const tooLarge = file.size > 128 * 1024 * 1024 || (trust?.size ?? 0) > 8192;
  async function install() {
    if (!view || view.read_only || saving || tooLarge || (needsTrust && !trust)) return;
    setSaving(true);
    setError("");
    try {
      await templateRepositoryApi.save({ revision: view.revision, mode: "offline", enabled: false,
        ...(trust ? { trust: await trust.text() } : {}) }, file);
      if (user) updateUser({ ...user, template_market_online: false, template_market_local: true });
      navigate("/inference-templates?view=market", { replace: true });
    } catch (e) {
      if (e instanceof APIError && e.status === 409) {
        setView(undefined);
        setError(settings("repository.conflict"));
      } else if (e instanceof APIError && e.code === "COMMUNITY_UNTRUSTED") {
        setNeedsTrust(true);
        setError("market.archiveUntrusted");
      } else setError(e instanceof APIError ? e.message : "market.archiveFailed");
    } finally { setSaving(false); }
  }

  if (view?.read_only) return <Notice tone="warning" title={t("market.archiveReadOnly")} />;
  return <section className="grid justify-items-start gap-3">
    <p className="m-0 text-body">{t("market.archiveHint")}</p>
    {needsTrust && <>
      <span className="text-body text-fg-muted">{t("market.archiveTrust")}</span>
      <FileUpload value={trust} onChange={setTrust} accept=".json" disabled={saving} aria-label="trust.json" />
    </>}
    {tooLarge && <Notice tone="danger" role="alert" title={t("market.archiveTooLarge")} />}
    {error && <Notice tone="danger" role="alert" title={error.startsWith("market.") ? t(error) : error}
      action={!view && <Button variant="secondary" disabled={saving} onClick={() => setReload(n => n + 1)}>{settings("repository.reload")}</Button>} />}
    <Button variant="primary" disabled={!view || saving || tooLarge || (needsTrust && !trust)} onClick={() => void install()}>
      {t("market.archiveInstall")}
    </Button>
  </section>;
}
