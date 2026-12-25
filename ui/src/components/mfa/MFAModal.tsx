import { useEffect, useState } from "react";
import { useTranslation } from "react-i18next";
import { Button } from "../ui/button";
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from "../ui/dialog";
import { Notice } from "../../ui-kit/Notice";
import { message } from "../../ui-kit/feedback";
import { api, type MFAStatus } from "../../api";
import { apiErrorText } from "../../apiError";
import MFAMethodRow from "./MFAMethodRow";

/**
 * MFAModal lists every second-factor method the server offers, with the
 * caller's state and the actions the server allows, and lets them turn a
 * method on or off. onChanged runs after either, so the caller can read the
 * account (/auth/me) again.
 */
export default function MFAModal({ open, onClose, onChanged }: { open: boolean; onClose: () => void; onChanged: () => void }) {
  const { t } = useTranslation("auth");
  const { t: tCommon } = useTranslation("common");
  const [status, setStatus] = useState<MFAStatus | null>(null);
  const [error, setError] = useState("");
  const [attempt, setAttempt] = useState(0);

  useEffect(() => {
    if (!open) return;
    let alive = true;
    setStatus(null);
    setError("");
    api.mfaStatus()
      .then((next) => { if (alive) setStatus(next); })
      .catch((err: unknown) => { if (alive) setError(apiErrorText(tCommon, err)); });
    return () => { alive = false; };
  }, [open, attempt, tCommon]);

  const reload = () => setAttempt((n) => n + 1);

  return (
    <Dialog open={open} onOpenChange={(next) => { if (!next) onClose(); }} disablePointerDismissal>
      <DialogContent closeButtonLabel={tCommon("actions.close")} style={{ width: "min(480px, calc(100vw - 32px))", maxWidth: "calc(100vw - 32px)" }}>
        <DialogHeader>
          <DialogTitle>{t("mfa.title")}</DialogTitle>
          <DialogDescription>{t("mfa.description")}</DialogDescription>
        </DialogHeader>
        <div className="flex flex-col gap-3">
          {error && (
            <Notice tone="danger" title={t("mfa.loadFailed")} action={<Button variant="tertiary" size="sm" onClick={reload}>{tCommon("actions.retry")}</Button>}>
              {error}
            </Notice>
          )}
          {!error && !status && <p role="status" className="text-body text-fg-muted">{t("mfa.loading")}</p>}
          {status && status.methods.length === 0 && <p className="text-body text-fg-muted">{t("mfa.empty")}</p>}
          {status?.methods.map((method) => (
            <MFAMethodRow
              key={method.method}
              status={method}
              onStale={reload}
              onChanged={(next, enabled) => {
                setStatus(next);
                message.success(t(enabled ? "mfa.enabledDone" : "mfa.disabledDone"));
                onChanged();
              }}
            />
          ))}
        </div>
      </DialogContent>
    </Dialog>
  );
}
