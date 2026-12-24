import { useRef, useState } from "react";
import { useTranslation } from "react-i18next";
import { api, type CommunityCheck } from "../../api";
import { APIError, apiErrorText } from "../../apiError";
import { Button } from "../../components/ui/button";
import { Notice } from "../../ui-kit/Notice";
import { Risks } from "../inferenceTemplates/CommunityReview";
import { ActionDialog } from "../inferenceTemplates/DeploymentDialog";

// A create of a market template or a private copy of one, waiting for its
// risks to be accepted: the request, the check the server made of exactly
// that request, and the key that makes a repeated create the same one.
export interface RiskReview {
  body: Record<string, unknown>;
  check: CommunityCheck;
  key: string;
}

// DeployRiskReview shows every risk the server found in the launch, the
// deployer's own changes included, and creates the deployment once each high
// one is accepted. It is mounted per review, so nothing accepted for one
// request counts for another.
export default function DeployRiskReview({ review, onClose, onCreated }: {
  review: RiskReview; onClose: () => void; onCreated: () => void;
}) {
  const { t } = useTranslation("inferenceTemplates");
  const { t: common } = useTranslation("common");
  const [accepted, setAccepted] = useState<string[]>([]);
  const [busy, setBusy] = useState(false);
  const [retry, setRetry] = useState(false);
  // A refused request spent its check: only a new review can go on.
  const [refused, setRefused] = useState(false);
  const [error, setError] = useState("");
  const launching = useRef(false);
  const risks = review.check.risks;
  const ready = !refused && risks.every(risk => risk.level !== "high" || accepted.includes(risk.id));

  async function launch() {
    if (!ready || launching.current) return;
    launching.current = true;
    setBusy(true);
    setError("");
    try {
      await api.createCommunityDeployment(review.body, review.check.token, accepted, review.key);
      onCreated();
    } catch (failure) {
      if (!(failure instanceof APIError) || failure.status >= 500) {
        // The server may have committed. Retry only this same request.
        setRetry(true);
        setError(t("market.launchUnknown"));
      } else {
        setRefused(true);
        setError(apiErrorText(common, failure));
      }
    } finally {
      launching.current = false;
      setBusy(false);
    }
  }

  return <ActionDialog title={t("market.evaluated")} subtitle={String(review.body.name ?? "")} onClose={onClose} busy={busy}>
    <Risks risks={risks} accepted={accepted} onAccept={setAccepted} disabled={busy || retry || refused} />
    <p className="text-fg-muted">{t("market.launchHint")}</p>
    {error && <Notice role="alert" tone="danger" title={error} />}
    <div className="flex flex-wrap gap-2">
      <Button disabled={!ready || busy} onClick={() => void launch()}>
        {t(busy ? "market.launching" : retry ? "market.retryLaunch" : "market.launch")}
      </Button>
      <Button variant="secondary" disabled={busy} onClick={onClose}>{t("flat.cancel")}</Button>
    </div>
  </ActionDialog>;
}
