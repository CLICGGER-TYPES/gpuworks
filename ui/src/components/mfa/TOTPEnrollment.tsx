import { useEffect, useState } from "react";
import { useTranslation } from "react-i18next";
import { Button } from "../ui/button";
import { Notice } from "../../ui-kit/Notice";
import { message } from "../../ui-kit/feedback";
import { api, type MFAStatus, type TOTPEnrollment as Enrollment } from "../../api";
import { apiErrorText } from "../../apiError";
import { copyText } from "../../clipboard";
import MFAProofForm from "./MFAProofForm";
import OTPAuthQRCode from "./OTPAuthQRCode";

/**
 * TOTPEnrollment turns the authenticator app method on: it asks the server for
 * a secret (nothing is stored yet), shows it as a QR code and as text, then
 * confirms it with a code from the app and the current password. An expired
 * setup is started over; onStale lets the caller read the methods again.
 */
export default function TOTPEnrollment({ onEnabled, onCancel, onStale }: {
  onEnabled: (status: MFAStatus) => void;
  onCancel: () => void;
  onStale: () => void;
}) {
  const { t } = useTranslation("auth");
  const { t: tCommon } = useTranslation("common");
  const [enrollment, setEnrollment] = useState<Enrollment | null>(null);
  const [error, setError] = useState("");
  const [attempt, setAttempt] = useState(0);

  useEffect(() => {
    let alive = true;
    setEnrollment(null);
    setError("");
    api.beginTOTPEnrollment()
      .then((next) => { if (alive) setEnrollment(next); })
      .catch((err: unknown) => { if (alive) setError(apiErrorText(tCommon, err)); });
    return () => { alive = false; };
  }, [attempt, tCommon]);

  if (error) {
    return (
      <Notice tone="danger" title={t("mfa.startFailed")} action={<Button variant="tertiary" size="sm" onClick={() => setAttempt((n) => n + 1)}>{tCommon("actions.retry")}</Button>}>
        {error}
      </Notice>
    );
  }
  if (!enrollment) return <p role="status" className="text-body text-fg-muted">{t("mfa.starting")}</p>;

  async function copySecret(secret: string) {
    if (await copyText(secret)) message.success(t("mfa.copied"));
    else message.error(t("mfa.copyFailed"));
  }

  return (
    <MFAProofForm
      submitLabel={t("mfa.confirmEnable")}
      onCancel={onCancel}
      onSubmit={async (code, password) => onEnabled(await api.enableTOTP(enrollment.token, code, password))}
      errorAction={(err) => {
        if (err.code === "MFA_ENROLLMENT_INVALID") return <Button variant="tertiary" size="sm" onClick={() => setAttempt((n) => n + 1)}>{t("mfa.restart")}</Button>;
        if (err.code === "MFA_ALREADY_ENROLLED") return <Button variant="tertiary" size="sm" onClick={onStale}>{t("mfa.reload")}</Button>;
        return undefined;
      }}
    >
      <p className="text-body text-fg-default">{t("mfa.scan")}</p>
      <OTPAuthQRCode value={enrollment.otpauth_uri} label={t("mfa.qrLabel")} />
      <div className="flex flex-col gap-1">
        <span className="text-label text-fg-muted">{t("mfa.manualKey")}</span>
        <div className="flex items-center gap-2">
          <code data-testid="mfa-secret" className="break-all rounded bg-surface-muted px-2 py-1 text-body">{enrollment.secret}</code>
          <Button variant="tertiary" size="sm" onClick={() => void copySecret(enrollment.secret)}>{t("mfa.copy")}</Button>
        </div>
      </div>
    </MFAProofForm>
  );
}
