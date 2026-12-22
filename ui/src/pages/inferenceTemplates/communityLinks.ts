import type { CommunityCopy, CommunityResolvedDetail, CommunityPlan, CommunityRelease, InferenceTemplate } from "../../api";

export const copiesPath = "/inference-templates?view=mine&origin=imported";

export type TemplateView = "mine" | "market" | "builtin";

export function templateView(query: URLSearchParams, online: boolean): TemplateView {
  const view = query.get("view");
  if (view === "community" || query.has("copy_id")) return "mine";
  if (view === "market") return online ? "market" : "mine";
  if (view === "mine" || view === "builtin") return view;
  if (query.get("organization") === "my-templates") return "mine";
  // Shared catalogs predate view=. Bare links open the user's own templates.
  return ["organization", "query", "engine", "operation", "chip"].some(key => query.has(key)) ? "builtin" : "mine";
}

// A model can have both an upstream spec and user-saved specs. Never grant
// whole-model actions on a partial projection of that model.
export function modelsForView(models: InferenceTemplate[], view: "mine" | "builtin"): InferenceTemplate[] {
  const source = view === "mine" ? "user" : "upstream";
  return models.flatMap(model => {
    const specs = model.specs.filter(spec => (spec.source || model.source) === source);
    if (!specs.length) return [];
    if (specs.length === model.specs.length) return [model];
    return [{ ...model, specs, can_export: false, can_delete: false, export_single_only: true }];
  });
}

// Managed specs include historical releases and opaque local names. Only
// the copies endpoint identifies the release to show for each publisher.
export function catalogView<T extends InferenceTemplate>(model: T): T {
  if (!model.specs.some(spec => spec.source === "community")) return model;
  return { ...model, specs: model.specs.filter(spec => spec.source !== "community"),
    can_delete: false, can_export: false, export_single_only: true };
}

export function copyPath(id: string) {
  return copiesPath + "&copy_id=" + encodeURIComponent(id);
}

export function configurePath(copy: Pick<CommunityCopy, "copy_id" | "release_id">) {
  return "/deploy?" + new URLSearchParams({ copy_id: copy.copy_id, release_id: copy.release_id });
}

// A handoff is a locator, never a remote URL or an instruction to fetch.
// Don't let an ambiguous link lose the version the user intended to review.
export function requestedRelease(query: URLSearchParams): CommunityRelease | null | "invalid" {
  const names = ["hub", "plan_id", "release_id"] as const;
  if (!query.size) return null;
  const identifier = /^[A-Za-z0-9][A-Za-z0-9._+-]{0,127}$/;
  if (query.size !== names.length || names.some(name => !identifier.test(query.get(name) ?? ""))) return "invalid";
  return { hub: query.get("hub")!, plan_id: query.get("plan_id")!, release_id: query.get("release_id")! };
}

export function releaseQuery({ hub, plan_id, release_id }: CommunityRelease) {
  return new URLSearchParams({ hub, plan_id, release_id });
}

// A stored original may be a different packing of the same signed release.
// Only use this comparison when choosing an already installed copy.
export function sameSignedPlan(a: CommunityPlan, b: CommunityPlan) {
  return sameRelease(a, b) && a.publisher_id === b.publisher_id && a.source === b.source &&
    a.model_key === b.model_key && a.spec_name === b.spec_name && a.version === b.version &&
    !!a.manifest_sha && a.manifest_sha === b.manifest_sha;
}

export function samePlan(a: CommunityPlan, b: CommunityPlan) {
  return sameSignedPlan(a, b) && a.file_sha === b.file_sha;
}

export function validResolution(detail: CommunityResolvedDetail) {
  if (detail.resolution_source === "release") {
    return Number.isFinite(Date.parse(detail.last_verified_at)) &&
      !["index_revision", "title_zh", "title_en", "engine", "quantization", "gpus", "unsupported", "recommended"]
        .some(key => key in detail);
  }
  return (detail.resolution_source === "catalog" || detail.resolution_source === undefined) &&
    Number.isSafeInteger(detail.index_revision) && detail.index_revision > 0 &&
    typeof detail.title_zh === "string" && typeof detail.title_en === "string" &&
    !!detail.gpus?.vendor && !!detail.engine && !!detail.quantization && typeof detail.recommended === "boolean";
}

export function sameRelease(a: CommunityRelease, b: CommunityRelease) {
  return a.hub === b.hub && a.plan_id === b.plan_id && a.release_id === b.release_id;
}
