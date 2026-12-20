import { useState } from "react";
import { useTranslation } from "react-i18next";
import type { CommunityCatalogItem } from "../../api";
import { Notice } from "../../ui-kit/Notice";
import { SideDrawer } from "../../ui-kit/SideDrawer";
import { requestedRelease, releaseQuery } from "./communityLinks";
import { OnlineRelease } from "./OnlineRelease";

export function ClusterFitDrawer({ plan, close }: { plan: CommunityCatalogItem; close: () => void }) {
  const { t } = useTranslation("inferenceTemplates");
  const release = requestedRelease(releaseQuery(plan));
  const [saving, setSaving] = useState(false);
  return <SideDrawer busy={saving} open title={t("releaseReview.title")} subtitle={plan.spec_name + " · " + plan.version} onClose={close}>
    {release && release !== "invalid" ? <OnlineRelease release={release} expected={plan} setSaving={setSaving} /> :
      <Notice tone="warning" title={t("market.invalidLink")} />}
  </SideDrawer>;
}
