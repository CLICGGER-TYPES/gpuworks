import { useState } from "react";
import { useTranslation } from "react-i18next";
import { Button } from "../ui/button";
import type { MFAMethodStatus, MFAStatus } from "../../api";
import MFAProofForm from "./MFAProofForm";
import TOTPEnrollment from "./TOTPEnrollment";
import { formatMFATime, useMFAMethodName } from "./mfaMethodName";
import { api } from "../../api";

/** The enrollment panel of each method the console has one for; the server alone says which methods exist and can be enabled. */
const ENROLLMENTS: Partial<Record<string, typeof TOTPEnrollment>> = { totp: TOTPEnrollment };

type Panel = "enroll" | "remove" | null;

/**
 * MFAMethodRow is one method of GET /auth/mfa: its name, whether it is on,
 * when, and the actions the server allows now. A method the console has no
 * enrollment panel for shows its state without an Enable button.
 */
export default function MFAMethodRow({ status, onChanged, onStale }: {
  status: MFAMethodStatus;
  onChanged: (next: MFAStatus, enabled: boolean) => void;
  onStale: () => void;
}) {
  const { t, i18n } = useTranslation("auth");
  const methodName = useMFAMethodName();
  const [panel, setPanel] = useState<Panel>(null);
  const Enrollment = ENROLLMENTS[status.method];
  const name = methodName(status.method);
  const close = () => setPanel(null);

  return (
    <section aria-label={name} className="flex flex-col gap-3 rounded border border-border-subtle p-3">
      <div className="flex items-start justify-between gap-3">
        <div className="flex flex-col gap-1">
          <h3 className="text-body font-medium text-fg-default">{name}</h3>
          <span className="text-label text-fg-muted">{status.enrolled ? t("mfa.statusOn") : t("mfa.statusOff")}</span>
          {status.enrolled && status.enrolled_at && <span className="text-label text-fg-muted">{t("mfa.enabledAt", { time: formatMFATime(status.enrolled_at, i18n.language) })}</span>}
          {status.enrolled && (
            <span className="text-label text-fg-muted">
              {status.last_used_at ? t("mfa.lastUsedAt", { time: formatMFATime(status.last_used_at, i18n.language) }) : t("mfa.neverUsed")}
            </span>
          )}
        </div>
        {panel === null && status.can_enroll && Enrollment && (
          <Button variant="secondary" size="sm" aria-label={`${t("mfa.enable")} ${name}`} onClick={() => setPanel("enroll")}>{t("mfa.enable")}</Button>
        )}
        {panel === null && status.can_remove && (
          <Button variant="secondary" size="sm" aria-label={`${t("mfa.disable")} ${name}`} onClick={() => setPanel("remove")}>{t("mfa.disable")}</Button>
        )}
      </div>
      {panel === "enroll" && Enrollment && (
        <Enrollment onCancel={close} onStale={onStale} onEnabled={(next) => { close(); onChanged(next, true); }} />
      )}
      {panel === "remove" && (
        <MFAProofForm
          submitLabel={t("mfa.confirmDisable")}
          onCancel={close}
          onSubmit={async (code, password) => { const next = await api.removeMFA(status.method, code, password); close(); onChanged(next, false); }}
          errorAction={(err) => err.code === "MFA_NOT_ENROLLED" ? <Button variant="tertiary" size="sm" onClick={onStale}>{t("mfa.reload")}</Button> : undefined}
        >
          <p className="text-body text-fg-muted">{t("mfa.disableHint")}</p>
        </MFAProofForm>
      )}
    </section>
  );
}
