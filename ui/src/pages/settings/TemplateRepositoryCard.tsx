import { useEffect, useState } from "react";
import { useTranslation } from "react-i18next";
import { APIError } from "../../apiError";
import { useSessionUser, useSessionUserUpdate } from "../../components/sessionUser";
import { useIsAdmin } from "../../components/useIsAdmin";
import { Button } from "../../components/ui/button";
import { Input } from "../../components/ui/input";
import { RadioGroup, RadioGroupItem } from "../../components/ui/radio-group";
import { templateRepositoryApi, type TemplateRepository } from "../../templateRepositoryApi";
import { Notice } from "../../ui-kit/Notice";
import SettingsSection from "./SettingsSection";

function sourceOf(view: TemplateRepository) {
  return view.mode === "flitai" ? "flitai" : "custom";
}

export default function TemplateRepositoryCard() {
  const { t } = useTranslation("settings");
  const admin = useIsAdmin();
  const user = useSessionUser();
  const updateUser = useSessionUserUpdate();
  const [view, setView] = useState<TemplateRepository>();
  const [source, setSource] = useState("flitai");
  const [url, setURL] = useState("");
  const [reload, setReload] = useState(0);
  const [saving, setSaving] = useState(false);
  const [saved, setSaved] = useState(false);
  const [error, setError] = useState("");

  function reset(value: TemplateRepository) {
    setView(value);
    setSource(sourceOf(value));
    setURL(value.mode === "private" ? value.endpoint : "");
  }

  useEffect(() => {
    if (!admin) return;
    const controller = new AbortController();
    setView(undefined);
    setError("");
    setSaved(false);
    templateRepositoryApi.get(controller.signal).then(value => {
      if (!controller.signal.aborted) reset(value);
    }).catch(() => { if (!controller.signal.aborted) setError("repository.loadFailed"); });
    return () => controller.abort();
  }, [admin, reload]);

  const custom = source === "custom";
  const endpoint = custom ? url.trim() : "";
  const disabled = saving || view?.read_only;
  const mode = !custom ? "flitai" : endpoint ? "private" : "offline";
  const changed = view && (view.mode !== mode || (mode === "private" && view.endpoint !== endpoint) ||
    (mode !== "offline" && !view.enabled && (custom || !!view.flitai_endpoint)));
  const save = async () => {
    if (!view || !changed || disabled) return;
    setSaving(true);
    setError("");
    try {
      const next = await templateRepositoryApi.save({
        mode, revision: view.revision, enabled: mode !== "offline",
        ...(endpoint ? { endpoint } : {}),
        ...(mode === "offline" && view.offline_hub ? { hub_id: view.offline_hub } : {}),
      });
      reset(next);
      setSaved(true);
      if (user) updateUser({ ...user, template_market_online: next.enabled,
        template_market_local: next.mode === "offline" && !!next.offline_hub && next.offline_hub === next.hub_id });
    } catch (e) {
      setError(e instanceof APIError && e.status === 409 ? "repository.conflict"
        : mode === "private" && e instanceof APIError && e.status === 400 ? "repository.invalid"
        : mode === "private" ? "repository.connectionFailed"
        : mode === "flitai" && e instanceof APIError && (e.status === 400 || e.status === 422) ? "repository.unconfigured"
        : "repository.failed");
    } finally { setSaving(false); }
  };
  function edit() {
    setSaved(false);
    if (error !== "repository.conflict") setError("");
  }

  return <SettingsSection id="template-repository" title={t("repository.title")} headingId="template-repository-title">
    <div className="flex w-full max-w-xl flex-col items-start gap-4">
      {!admin ? <Notice title={t("repository.adminOnly")} /> : <>
        {!view && !error && <div role="status">{t("repository.loading")}</div>}
        {view && <>
          <RadioGroup aria-label={t("repository.source")} name="template-repository" className="flex flex-row flex-wrap gap-6"
            value={source} disabled={disabled} onValueChange={value => { setSource(value); edit(); }}>
            {["flitai", "custom"].map(value => {
              const locked = disabled || (value === "flitai" && view.private_only);
              return <label key={value} className={`inline-flex items-center gap-2 text-body ${locked ? "text-fg-muted" : "cursor-pointer"}`}>
                <RadioGroupItem value={value} disabled={locked} aria-label={t(`repository.${value}`)} />
                {t(`repository.${value}`)}
              </label>;
            })}
          </RadioGroup>
          {custom && <div className="grid w-full gap-1.5">
            <Input value={url} type="url" aria-label={t("repository.endpoint")} disabled={disabled} maxLength={512}
              autoComplete="off" placeholder={t("repository.placeholder")} aria-describedby="market-repo-help"
              onChange={e => { setURL(e.target.value); edit(); }} />
            <p id="market-repo-help" className="m-0 text-body text-fg-muted">{t("repository.offlineHint")}</p>
          </div>}
          {view.read_only ? <Notice title={t("repository.readOnly")} /> : <div className="flex items-center gap-3">
            <Button variant="primary" disabled={saving || !changed || error === "repository.conflict"} onClick={() => void save()}>
              {t(saving ? "repository.saving" : "repository.save")}
            </Button>
            {saved && <span role="status" className="text-body text-fg-muted">{t("repository.saved")}</span>}
          </div>}
        </>}
        {error && <Notice tone="danger" role="alert" title={t(error)} action={
          <Button disabled={saving} onClick={() => setReload(n => n + 1)}>{t("repository.reload")}</Button>} />}
      </>}
    </div>
  </SettingsSection>;
}
