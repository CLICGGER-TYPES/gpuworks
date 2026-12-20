import type { ReactNode } from "react";
import { useTranslation } from "react-i18next";
import type { CommunityPlan, CommunityReview, CommunityRisk } from "../../api";
import { Button } from "../../components/ui/button";
import { Tabs, TabsList, TabItem, TabPanel } from "../../components/ui/tabs";
import { useCopy } from "../../components/CopyButton";
import { CopyIdentity, Fingerprints, ReleaseFiles, Risks } from "./CommunityReview";

type Content = CommunityPlan & { yaml?: string; files?: CommunityReview["files"]; risks?: CommunityRisk[]; image?: string; weights?: string };

export function ReleaseContent({ plan, actions, children }: { plan: Content; actions?: ReactNode; children?: ReactNode }) {
  const { t } = useTranslation("inferenceTemplates");
  const [copy, holder] = useCopy();
  const risks = plan.risks ?? [];
  return <div className="grid min-w-0 gap-4 [overflow-wrap:anywhere]">
    {holder}
    {actions && <div className="sticky top-0 z-action flex flex-wrap items-center gap-2 bg-surface-floating py-2">{actions}</div>}
    <Tabs variant="underline" defaultValue="details" className="min-w-0">
      <TabsList aria-label={t("releaseReview.title")}>
        <TabItem value="details" label={t("flow.details")} />
        <TabItem value="yaml" label={t(plan.yaml ? "flow.yaml" : "flow.summary")} />
        <TabItem value="risks" label={t("flow.risks", { total: risks.length })} />
      </TabsList>
      <TabPanel value="details" className="grid min-w-0 gap-4 pt-3">
        <CopyIdentity plan={plan} />
        {children}
      </TabPanel>
      <TabPanel value="yaml" className="grid min-w-0 gap-3 pt-3">
        {plan.yaml ? <>
          <div className="flex items-center justify-between gap-2"><code>model.yaml</code>
            <Button variant="secondary" size="sm" onClick={() => void copy(plan.yaml ?? "", {success:t("flow.copied"),manualTitle:t("flow.copyError")})}>{t("flow.copy")}</Button></div>
          <pre className="m-0 max-h-[48vh] overflow-auto whitespace-pre-wrap break-all bg-surface-raised p-3" tabIndex={0}>{plan.yaml}</pre>
        </> : <div>{[plan.image,plan.weights].filter(Boolean).join(" · ")}</div>}
        {plan.files ? <ReleaseFiles plan={{...plan,files:plan.files}} /> : <Fingerprints plan={plan} />}
      </TabPanel>
      <TabPanel value="risks" className="min-w-0 pt-3">
        {risks.length ? <Risks risks={risks} /> : t("flow.noRisks")}
      </TabPanel>
    </Tabs>
  </div>;
}
