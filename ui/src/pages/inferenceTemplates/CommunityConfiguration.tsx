import { useState } from "react";
import { Link, useNavigate } from "react-router-dom";
import { useTranslation } from "react-i18next";
import { api, usePolling, type CommunityCopy } from "../../api";
import PageHeader from "../../components/PageHeader";
import { Button } from "../../components/ui/button";
import CommunityDeployment from "../deploy/CommunityDeployment";
import { Notice } from "../../ui-kit/Notice";
import { Spinner } from "../../ui-kit/Spinner";
import { copiesPath, copyPath } from "./communityLinks";

// Resolve only the current managed spec. A stale link must not silently
// select the new release, a different publisher or the model's default.
async function configuration(query: URLSearchParams) {
  if (query.size !== 2 || query.getAll("copy_id").length !== 1 || query.getAll("release_id").length !== 1) return null;
  const { items } = await api.community.copies();
  const copy = items.find(c => c.copy_id === query.get("copy_id") && c.release_id === query.get("release_id"));
  if (!copy?.local_spec_name || !copy.template_id) return null;
  return loadConfiguration(copy);
}

export async function loadConfiguration(copy: CommunityCopy) {
  const model = await api.inferenceTemplate(copy.model_key);
  if (model.id !== copy.template_id || model.model_id !== copy.model_key) return null;
  const matches = model.specs.filter(spec => spec.source === "community" && spec.name === copy.local_spec_name);
  if (matches.length !== 1) return null;
  const spec = matches[0];
  const [weights, engines] = await Promise.all([
    api.templateWeightModels(copy.template_id, spec.source, spec.name),
    api.engines(),
  ]);
  const params = engines.items.find(profile => profile.name === spec.engine)?.param_specs ?? [];
  return { copy, spec, weights: weights.models, params };
}

export default function CommunityConfiguration({ query }: { query: URLSearchParams }) {
  const { t } = useTranslation("inferenceTemplates");
  const navigate = useNavigate();
  const [saving, setSaving] = useState(false);
  const { loading, error, data, refetch } = usePolling(() => configuration(query), 0);
  return <div className="resource-page">
    <PageHeader title={t("market.draft")} parents={[<Link key="list" to={copiesPath}>{t("market.copies")}</Link>]}
      extra={<Button variant="secondary" disabled={saving} onClick={() => navigate(data ? copyPath(data.copy.copy_id) : copiesPath, { replace: true })}>{t("market.exit")}</Button>} />
    {loading ? <Spinner label={t("page.loading")} /> : error ?
      <Notice role="alert" tone="danger" title={t("market.readError")} action={<Button variant="secondary" onClick={() => void refetch()}>{t("flat.retry")}</Button>} /> :
      data ? <CommunityDeployment key={data.copy.copy_id + ":" + data.copy.revision} {...data} setSaving={setSaving} /> : <Notice role="alert" tone="warning" title={t("market.changed")} />}
  </div>;
}
