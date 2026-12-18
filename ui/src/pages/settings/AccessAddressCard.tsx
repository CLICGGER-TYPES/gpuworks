import { useCallback, useEffect, useState } from "react";
import { Link } from "react-router-dom";
import { useTranslation } from "react-i18next";
import {
  api,
  type AccessAddressCheck,
  type AccessAddressCheckItem,
  type AccessAddressStatus,
} from "../../api";
import { APIError, apiErrorText } from "../../apiError";
import { Badge } from "../../components/ui/badge";
import { Button } from "../../components/ui/button";
import { Input } from "../../components/ui/input";
import { loadConsoleManifest } from "../../extensions/featureAccess";
import { formatTime } from "../../i18n/datetime";
import { Notice } from "../../ui-kit/Notice";
import { Spinner } from "../../ui-kit/Spinner";
import { message } from "../../ui-kit/feedback";
import SettingsSection from "./SettingsSection";

const POLL_INTERVAL_MS = 10_000;

function badgeStatus(status: AccessAddressCheckItem["status"]): "success" | "warning" | "danger" | "neutral" {
  if (status === "pass") return "success";
  if (status === "warn") return "warning";
  if (status === "fail") return "danger";
  return "neutral";
}

function itemText(tCommon: (key: string, opts?: Record<string, unknown>) => string, item: AccessAddressCheckItem): string {
  if (!item.code) return item.message ?? "";
  const params: Record<string, unknown> = {};
  for (const [k, v] of Object.entries(item.params ?? {})) {
    params[k] = Array.isArray(v) ? v.join(", ") : v;
  }
  const translated = tCommon(`apiError.${item.code}`, { ...params, defaultValue: "" });
  return translated || item.message || item.code;
}

export default function AccessAddressCard() {
  const { t } = useTranslation("settings");
  const { t: tCommon } = useTranslation("common");
  const [status, setStatus] = useState<AccessAddressStatus | null>(null);
  const [loading, setLoading] = useState(true);
  const [loadError, setLoadError] = useState("");
  const [draft, setDraft] = useState("");
  const [dirty, setDirty] = useState(false);
  const [previewCheck, setPreviewCheck] = useState<AccessAddressCheck | null>(null);
  const [checking, setChecking] = useState(false);
  const [saving, setSaving] = useState(false);
  const [clearing, setClearing] = useState(false);
  const [retrying, setRetrying] = useState(false);

  const load = useCallback(async (initial = false) => {
    if (initial) setLoading(true);
    try {
      const next = await api.accessAddress();
      setStatus(next);
      setLoadError("");
      setDraft((prev) => (dirty ? prev : next.url));
    } catch (error) {
      setLoadError(apiErrorText(tCommon, error));
    } finally {
      if (initial) setLoading(false);
    }
  }, [dirty, tCommon]);

  useEffect(() => {
    void load(true);
    const timer = setInterval(() => {
      void load(false);
    }, POLL_INTERVAL_MS);
    return () => clearInterval(timer);
  }, [load]);

  const activeCheck = previewCheck ?? status?.check ?? null;
  const httpsStayWarning = activeCheck?.items.find((it) => it.code === "ACCESS_ADDRESS_HTTPS_NODES_STAY");
  const revertedBucket = status?.convergence.buckets.find((b) => b.state === "reverted" && b.count > 0);

  const runCheck = async () => {
    const target = draft.trim();
    if (!target) return;
    setChecking(true);
    try {
      const res = await api.checkAccessAddress(target);
      setPreviewCheck(res);
    } catch (error) {
      message.error(apiErrorText(tCommon, error));
    } finally {
      setChecking(false);
    }
  };

  const runSave = async () => {
    const target = draft.trim();
    if (!target) return;
    setSaving(true);
    try {
      const res = await api.saveAccessAddress(target);
      setPreviewCheck(res.check);
      setDraft(res.url);
      setDirty(false);
      message.success(t("accessAddress.saved"));
      void loadConsoleManifest();
      await load(false);
    } catch (error) {
      if (error instanceof APIError && error.body && typeof error.body === "object" && "check" in error.body) {
        const body = error.body as { check?: AccessAddressCheck };
        if (body.check) setPreviewCheck(body.check);
      }
      message.error(apiErrorText(tCommon, error));
    } finally {
      setSaving(false);
    }
  };

  const runClear = async () => {
    setClearing(true);
    try {
      await api.clearAccessAddress();
      setPreviewCheck(null);
      setDraft("");
      setDirty(false);
      message.success(t("accessAddress.cleared"));
      void loadConsoleManifest();
      await load(false);
    } catch (error) {
      message.error(apiErrorText(tCommon, error));
    } finally {
      setClearing(false);
    }
  };

  const runRetryReverted = async () => {
    if (!revertedBucket) return;
    setRetrying(true);
    try {
      const res = await api.retryAccessAddress({ filter: "reverted", expected_total: revertedBucket.count });
      message.success(t("accessAddress.retryDone", { succeeded: res.succeeded, total: res.total }));
      await load(false);
    } catch (error) {
      message.error(apiErrorText(tCommon, error));
    } finally {
      setRetrying(false);
    }
  };

  return (
    <SettingsSection
      title={t("accessAddress.title")}
      extra={
        <div className="flex flex-wrap items-center gap-2">
          <Button variant="outline" loading={checking} disabled={!draft.trim()} onClick={() => void runCheck()}>
            {t("accessAddress.check")}
          </Button>
          <Button loading={saving} disabled={!draft.trim()} onClick={() => void runSave()}>
            {t("accessAddress.save")}
          </Button>
          {status?.url && (
            <Button variant="outline" color="danger" loading={clearing} onClick={() => void runClear()}>
              {t("accessAddress.clear")}
            </Button>
          )}
        </div>
      }
    >
      <div className="flex w-full max-w-[860px] flex-col gap-3">
        {loading && <Spinner label={t("accessAddress.title")} />}
        {loadError && <Notice tone="danger" title={loadError} />}

        {httpsStayWarning && (
          <Notice
            tone="warning"
            title={itemText(tCommon, httpsStayWarning)}
            action={
              <Link className="underline" to="/nodes?access_address=downgrade_refused">
                {t("accessAddress.httpsStayAction")}
              </Link>
            }
          >
            {t("accessAddress.httpsStayFix")}
          </Notice>
        )}

        <div className="flex flex-col gap-1">
          <label htmlFor="access-address-url" className="text-sm font-medium">
            {t("accessAddress.url")}
          </label>
          <Input
            id="access-address-url"
            aria-label={t("accessAddress.url")}
            value={draft}
            placeholder={t("accessAddress.placeholder")}
            onChange={(e) => {
              setDraft(e.target.value);
              setDirty(true);
            }}
          />
          {!loading && !loadError && !status?.url && !previewCheck && (
            <span className="text-xs text-fg-muted">{t("accessAddress.unset")}</span>
          )}
        </div>

        {status && (status.holder || status.pin_count > 0) && (
          <div className="flex flex-wrap items-center gap-4 text-sm">
            {status.holder && (
              <span>
                <span className="text-fg-muted">{t("accessAddress.holder")}: </span>
                <code>{status.holder}</code>
              </span>
            )}
            {status.pin_count > 0 && (
              <span>
                <span className="text-fg-muted">{t("accessAddress.pins")}: </span>
                {t("accessAddress.pinsCount", { count: status.pin_count })}
                {status.pins_last_changed_at && (
                  <span className="text-fg-muted">
                    {" · "}
                    {t("accessAddress.pinsChanged", { time: formatTime(status.pins_last_changed_at) })}
                  </span>
                )}
              </span>
            )}
          </div>
        )}

        {activeCheck && activeCheck.items.length > 0 && (
          <div className="flex flex-col gap-1.5">
            <span className="text-sm font-medium">{t("accessAddress.checks")}</span>
            {activeCheck.items.map((item) => (
              <div key={`${item.id}-${item.code ?? ""}`} className="flex flex-wrap items-center gap-2 text-sm">
                <Badge size="sm" status={badgeStatus(item.status)}>{item.status}</Badge>
                <span className="font-medium">{t(`accessAddress.checkSteps.${item.id}`, { defaultValue: item.id })}</span>
                {item.code && (
                  <span className={item.status === "fail" ? "text-danger-fg" : "text-fg-muted"}>
                    {itemText(tCommon, item)}
                  </span>
                )}
              </div>
            ))}
          </div>
        )}

        {status && (status.convergence.total > 0 || status.convergence.buckets.length > 0) && (
          <div className="flex flex-col gap-2">
            <div className="flex flex-wrap items-center gap-2">
              <span className="text-sm font-medium">{t("accessAddress.convergence")}</span>
              <span className="text-sm text-fg-muted">
                {status.convergence.known}/{status.convergence.total}
              </span>
              {status.convergence.known < status.convergence.total && (
                <Badge size="sm" status="info">{t("accessAddress.counting")}</Badge>
              )}
              {revertedBucket && (
                <Button size="xs" variant="outline" loading={retrying} onClick={() => void runRetryReverted()}>
                  {t("accessAddress.retryReverted")}
                </Button>
              )}
            </div>
            <div className="flex flex-col gap-1">
              {status.convergence.buckets.map((bucket) => (
                <details key={bucket.state} className="rounded border border-border px-3 py-1.5 text-sm">
                  <summary className="flex cursor-pointer items-center gap-2">
                    <span>{t(`accessAddress.states.${bucket.state}`, { defaultValue: bucket.state })}</span>
                    <Badge size="sm" status="neutral">{bucket.count}</Badge>
                  </summary>
                  <div className="mt-2 flex flex-col gap-1">
                    {bucket.samples.map((node) => (
                      <div key={node.node_uuid} className="flex flex-wrap items-center gap-2">
                        <code>{node.node_name || node.node_uuid}</code>
                        {node.code && <Badge size="sm" status="neutral">{node.code}</Badge>}
                        {node.reason && <span className="text-fg-muted">{node.reason}</span>}
                      </div>
                    ))}
                  </div>
                </details>
              ))}
            </div>
          </div>
        )}

        {status && status.entries.length > 0 && (
          <div className="flex flex-col gap-1.5">
            <span className="text-sm font-medium">{t("accessAddress.entries")}</span>
            {status.entries.map((entry) => (
              <div key={`${entry.kind}-${entry.uuid}`} className="flex flex-wrap items-center gap-2 text-sm">
                <Badge size="sm" status="neutral">{entry.kind}</Badge>
                <span className="font-medium">{entry.name}</span>
                <Badge size="sm" status="neutral">
                  {t(`accessAddress.entryStatus.${entry.status}`, { defaultValue: entry.status })}
                </Badge>
                {entry.command && <code className="break-all text-xs">{entry.command}</code>}
              </div>
            ))}
          </div>
        )}
      </div>
    </SettingsSection>
  );
}
