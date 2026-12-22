import { useEffect, useState } from "react";
import { api, type CommunityCatalogItem, type CommunityCopy, type CommunityPlan, type InferenceProfileSummary,
  type InferenceSpec, type InferenceTemplate, type InferenceTemplateIndex, type WeightSource } from "../../api";
import { useSessionUser } from "../../components/sessionUser";
import { copyPath, releaseQuery, sameRelease } from "./communityLinks";

export type Selection = { model: InferenceTemplate; spec?: InferenceSpec } |
  { release: CommunityPlan; spec?: InferenceSpec; quantization?: string; indexRevision?: number };

type Published = { plan: CommunityCatalogItem; path: string };
type Library = { index?: InferenceTemplateIndex; copies?: CommunityCopy[]; published?: Published[]; failed?: boolean };

export type PlanCard = {
  path: string;
  modelID: string;
  template?: string;
  profile: InferenceProfileSummary;
  release?: CommunityPlan;
  installed?: boolean;
  recommended?: boolean;
};

// Keep the verified page cursor with each link. A sibling is not necessarily
// on the page or inside the hardware filters that opened the current detail.
async function marketPlans(modelKey: string, hub: string | undefined, signal: AbortSignal) {
  const results: Published[] = [];
  let cursor: string | undefined;
  let revision: number | undefined;
  const seen = new Set<string>();
  do {
    const page = await api.community.plans({ model_key: modelKey, hub, limit: 100, cursor, index_revision: revision }, signal);
    if (signal.aborted) return [];
    if (page.expired || (revision && revision !== page.index_revision)) throw new Error("catalog");
    for (const plan of page.items) {
      if (plan.model_key !== modelKey || (hub && hub !== plan.hub)) continue;
      const params = new URLSearchParams({ view: "market", model_key: modelKey, limit: "100" });
      if (hub) params.set("hub", hub);
      if (cursor) {
        params.set("cursor", cursor);
        params.set("index_revision", String(revision));
      }
      params.set("market_release", releaseQuery(plan).toString());
      results.push({ plan, path: "/inference-templates?" + params });
    }
    cursor = page.next_cursor || undefined;
    if (cursor && seen.has(cursor)) throw new Error("cursor");
    if (cursor) seen.add(cursor);
    revision = page.index_revision;
  } while (cursor);
  return results;
}

function nativePath(id: string, source: string, name: string) {
  const query = new URLSearchParams({ from: source === "user" ? "view=mine" : "view=builtin", spec_source: source, spec: name });
  return "/inference-templates/" + id.split("/").map(encodeURIComponent).join("/") + "?" + query;
}

const releaseKey = (plan: CommunityPlan) => JSON.stringify([plan.hub, plan.plan_id]);

export function relatedCards(selection: Selection, library: Library) {
  const model = "model" in selection ? selection.model : undefined;
  const release = "release" in selection ? selection.release : undefined;
  const cards = new Map<string, PlanCard>();
  const copies = new Map(library.copies?.map(copy => [JSON.stringify([copy.template_id, copy.local_spec_name]), copy]));
  const items = library.index?.items ?? [];
  const summaries = new Map<string, InferenceProfileSummary>();
  for (const item of items) {
    for (const profile of item.profiles) {
      const source = profile.source ?? item.source;
      if (source === "community") {
        const copy = copies.get(JSON.stringify([item.id, profile.name]));
        if (!copy || copy.model_key !== item.model_id || copy.revoked) continue;
        cards.set(releaseKey(copy), { path: copyPath(copy.copy_id), modelID: copy.model_key,
          release: copy, installed: true, profile: { ...profile, name: copy.spec_name } });
      } else if (source === "user" || source === "upstream") {
        const path = nativePath(item.model_id, source, profile.name);
        if (model?.model_id === item.model_id) summaries.set(path, profile);
        else cards.set(path, { path, modelID: item.model_id, template: item.display_title, profile: { ...profile, source } });
      }
    }
  }
  // The loaded detail owns the local selection, even while the optional
  // index is in flight, or after a save/delete has changed the model.
  if (model) {
    for (const spec of model.specs) {
      const path = nativePath(model.model_id, spec.source, spec.name);
      cards.set(path, { path, modelID: model.model_id, template: model.display_title,
        profile: { ...summaries.get(path), ...spec } });
    }
  }
  const local = release && cards.get(releaseKey(release));
  let current = selection.spec ?? (release && local?.release && sameRelease(local.release, release) ? local.profile : undefined);
  for (const { plan, path } of library.published ?? []) {
    const key = releaseKey(plan);
    const installed = cards.get(key);
    if (installed) continue;
    const profile = { source: plan.source, name: plan.spec_name, display_name_en: plan.title_en, display_name_zh_cn: plan.title_zh,
      engine: plan.engine, gpus: plan.gpus, quantization: plan.quantization, detected_compatible: plan.gpu_match.state === "match" };
    cards.set(key, { path, modelID: plan.model_key, release: plan, recommended: plan.recommended, profile });
    if (release && releaseKey(release) === key && release.release_id === plan.release_id) current = profile;
  }
  if (release) cards.delete(releaseKey(release));
  if (model && selection.spec) cards.delete(nativePath(model.model_id, selection.spec.source, selection.spec.name));
  return { cards: Array.from(cards.values()), current: current ?? { quantization: "release" in selection ? selection.quantization : undefined } };
}

function weightKey(sources: WeightSource[] = []) {
  const names = sources.map(w => JSON.stringify([w.provider, w.repo_id, w.subfolder || "", w.revision || ""]));
  return [...new Set(names)].sort().join("\n");
}

export function relatedGroups(cards: PlanCard[], current: Pick<InferenceProfileSummary, "quantization" | "weight_sources">) {
  const active = current.quantization?.trim().toUpperCase();
  const weights = weightKey(current.weight_sources);
  type Group = {
    key: string; precision: string; name: string; version: string; sourceTitle: string; rank: number; cards: PlanCard[];
  };
  const groups = new Map<string, Group>();
  const labels = new Map<string, Group[]>();
  for (const card of cards) {
    const value = card.profile.quantization?.trim().toUpperCase();
    const precision = value && value !== "UNKNOWN" ? value : "";
    const sources = card.profile.weight_sources ?? [];
    const identity = weightKey(sources);
    const key = JSON.stringify([precision, identity]);
    const existing = groups.get(key);
    if (existing) {
      existing.cards.push(card);
      continue;
    }
    const rank = !precision ? 3 : precision !== active ? 2 : weights && weights === identity ? 0 : 1;
    const primary = sources[0];
    const name = primary ? [primary.repo_id, primary.subfolder].filter(Boolean).join("/") : "";
    const sourceTitle = sources.map(s => s.provider + ":" + s.repo_id + (s.revision ? "@" + s.revision : "") +
      (s.subfolder ? "/" + s.subfolder : "")).join("\n");
    const version = sources.map(s => s.provider + (s.revision ? "@" + s.revision.slice(0, 10) : "")).join(" · ");
    const group = { key, precision, name, version, sourceTitle, rank, cards: [card] };
    groups.set(key, group);
    const label = JSON.stringify([precision, name]);
    const peers = labels.get(label);
    if (peers) peers.push(group);
    else labels.set(label, [group]);
  }
  // Use the market's short revision labels only when they disambiguate the groups.
  for (const peers of labels.values()) {
    if (peers.length === 1) peers[0].version = "";
    else if (new Set(peers.map(g => g.version)).size < peers.length) {
      for (const group of peers) group.version = group.sourceTitle.replaceAll("\n", " · ");
    }
  }
  for (const group of groups.values()) {
    group.cards.sort((a, b) => Number(!!b.profile.detected_compatible) - Number(!!a.profile.detected_compatible));
  }
  return [...groups.values()].sort((a, b) => a.rank - b.rank ||
    a.precision.replace(/\d+$/, "").localeCompare(b.precision.replace(/\d+$/, ""), "en") ||
    b.precision.localeCompare(a.precision, "en", { numeric: true }) ||
    a.name.localeCompare(b.name, "en"));
}

export function useRelatedPlans(selection: Selection, active: boolean) {
  const user = useSessionUser();
  const marketAvailable = !!(user?.template_market_online || user?.template_market_local);
  const model = "model" in selection ? selection.model : undefined;
  const hub = "release" in selection ? selection.release.hub : undefined;
  const revision = "release" in selection ? selection.indexRevision : undefined;
  const id = "release" in selection ? selection.release.model_key : selection.model.model_id;
  const [attempt, retry] = useState(0);
  const key = JSON.stringify([user?.tenant?.id, user?.id, user?.role, user?.template_market_online,
    user?.template_market_local, id, hub, revision, attempt]);
  // Keep only this detail's completed result while switching tabs. A newly
  // loaded model, catalog revision or user must never inherit the old cards.
  const [result, setResult] = useState<Library & { key: string; model?: InferenceTemplate; loading: boolean }>();
  const cached = result?.key === key && result.model === model ? result : undefined;
  const complete = cached?.loading === false;
  useEffect(() => {
    // Without a market, the local index determines whether to offer this tab.
    if (complete || (marketAvailable && !active)) return;
    const controller = new AbortController();
    const { signal } = controller;
    const data: Library = {};
    const update = (loading: boolean) => { if (!signal.aborted) setResult({ key, model, ...data, loading }); };
    async function load() {
      update(true);
      try {
        data.index = await api.relatedInferenceTemplates(id, signal);
      } catch { data.failed = true; }
      if (signal.aborted) return;
      update(true);
      const modelKey = data.index?.model_key || id;
      const managed = data.index?.items?.some(item => item.profiles.some(profile => (profile.source ?? item.source) === "community"));
      await Promise.all([
        managed && api.community.copies(signal).then(res => { data.copies = res.items; update(true); }, () => { data.failed = true; }),
        marketAvailable && marketPlans(modelKey, hub, signal).then(rows => { data.published = rows; }, () => { data.failed = true; }),
      ]);
      update(false);
    }
    void load();
    return () => controller.abort();
  }, [active, complete, key, id, hub, marketAvailable, model]);
  return { ...relatedCards(selection, cached ?? {}), marketAvailable, loading: !complete, failed: cached?.failed, retry: () => retry(n => n + 1) };
}
