import { useCallback, useEffect, useRef, useState } from "react";
import { Alert, Button, Space, Typography, message } from "antd";
import { useTranslation } from "react-i18next";
import { api, type SecuritySettings } from "../../api";
import { apiErrorText } from "../../apiError";
import { useIsAdmin } from "../../components/useIsAdmin";
import { Field, FieldDescription } from "../../components/ui/field";
import { Switch } from "../../components/ui/switch";
import SettingsSection from "./SettingsSection";

const { Text } = Typography;

/** SECURITY_ANCHOR is the fragment the playground links to (/settings#security). */
export const SECURITY_ANCHOR = "security";

/** How long a deep link keeps the card in view while the cards above it load. */
const SETTLE_MS = 3000;

export default function SecurityCard() {
  const { t } = useTranslation("settings");
  const { t: tCommon } = useTranslation("common");
  const isAdmin = useIsAdmin();
  const [previewNetwork, setPreviewNetwork] = useState<boolean>();
  const [openAccess, setOpenAccess] = useState<boolean>();
  const [hostAccess, setHostAccess] = useState<boolean>();
  // The policy as last read from (or written to) the server. Comparing against
  // it keeps a save to the switches the administrator actually moved, so the
  // partial PATCH never carries a stale value for the other one.
  const [stored, setStored] = useState<SecuritySettings>();
  const [loadError, setLoadError] = useState("");
  const [saving, setSaving] = useState(false);
  const cardRef = useRef<HTMLDivElement>(null);

  const load = useCallback(() => api.securitySettings()
    .then((settings) => {
      setPreviewNetwork(settings.playground_preview_network);
      setOpenAccess(settings.inference_open_access);
      setHostAccess(settings.container_host_access);
      setStored(settings);
      setLoadError("");
    })
    .catch((error) => setLoadError(apiErrorText(tCommon, error))), [tCommon]);

  useEffect(() => { void load(); }, [load]);
  // The card is rendered after navigation, so the browser's own jump to the
  // fragment happened against an empty page; and the cards above it load
  // their own data and grow afterwards. Follow the card while the page
  // settles, until the user scrolls on their own.
  useEffect(() => {
    if (window.location.hash !== `#${SECURITY_ANCHOR}` || typeof ResizeObserver === "undefined") return;
    const card = cardRef.current;
    if (!card) return;
    const jump = () => card.scrollIntoView?.({ block: "start" });
    const observer = new ResizeObserver(jump);
    const stop = () => {
      observer.disconnect();
      window.removeEventListener("wheel", stop);
      window.removeEventListener("touchmove", stop);
      window.removeEventListener("keydown", stop);
    };
    jump();
    observer.observe(document.body);
    window.addEventListener("wheel", stop, { passive: true });
    window.addEventListener("touchmove", stop, { passive: true });
    window.addEventListener("keydown", stop);
    const timer = window.setTimeout(stop, SETTLE_MS);
    return () => {
      window.clearTimeout(timer);
      stop();
    };
  }, []);

  // The backend patches only the fields it is given; send exactly the ones the
  // administrator changed since the last load or save.
  const pending: Partial<SecuritySettings> = {};
  if (stored) {
    if (previewNetwork !== undefined && previewNetwork !== stored.playground_preview_network) {
      pending.playground_preview_network = previewNetwork;
    }
    if (openAccess !== undefined && openAccess !== stored.inference_open_access) {
      pending.inference_open_access = openAccess;
    }
    if (hostAccess !== undefined && hostAccess !== stored.container_host_access) {
      pending.container_host_access = hostAccess;
    }
  }
  const dirty = Object.keys(pending).length > 0;

  const save = async () => {
    if (!dirty) return;
    setSaving(true);
    try {
      const saved = await api.updateSecuritySettings(pending);
      setPreviewNetwork(saved.playground_preview_network);
      setOpenAccess(saved.inference_open_access);
      setHostAccess(saved.container_host_access);
      setStored(saved);
      message.success(t("security.saved"));
    } catch (error) {
      message.error(t("error.save", { detail: apiErrorText(tCommon, error) }));
    } finally {
      setSaving(false);
    }
  };

  const loaded = previewNetwork !== undefined && openAccess !== undefined && hostAccess !== undefined;
  const switches = [
    { id: "security-preview-network", label: t("security.previewNetwork"), help: t("security.previewNetworkHelp"), checked: previewNetwork, onChange: setPreviewNetwork },
    { id: "security-inference-open-access", label: t("security.inferenceOpenAccess"), help: t("security.inferenceOpenAccessHelp"), checked: openAccess, onChange: setOpenAccess },
    { id: "security-container-host-access", label: t("security.containerHostAccess"), help: t("security.containerHostAccessHelp"), checked: hostAccess, onChange: setHostAccess },
  ];
  return (
    <div id={SECURITY_ANCHOR} ref={cardRef}>
      <SettingsSection
        title={t("security.title")}
        extra={<Button type="primary" loading={saving} disabled={!isAdmin || !loaded || !dirty} onClick={() => void save()}>{t("common.save")}</Button>}
      >
        <Space direction="vertical" size={8} style={{ width: "100%", maxWidth: 720 }}>
          <Text type="secondary">{t("security.description")}</Text>
          {loadError && <Alert type="error" showIcon message={loadError} action={<Button size="small" onClick={() => void load()}>{tCommon("actions.retry")}</Button>} />}
          {!isAdmin && <Alert type="info" showIcon message={t("security.adminOnly")} />}
          <div className="mt-2 flex flex-col gap-2">
            {switches.map(({ id, label, help, checked, onChange }) => (
              <Field key={id}>
                <Switch
                  id={id}
                  label={label}
                  className="p-0"
                  checked={checked ?? false}
                  aria-busy={!loaded && !loadError}
                  disabled={!isAdmin || !loaded}
                  onCheckedChange={onChange}
                />
                <FieldDescription>{help}</FieldDescription>
              </Field>
            ))}
          </div>
        </Space>
      </SettingsSection>
    </div>
  );
}
