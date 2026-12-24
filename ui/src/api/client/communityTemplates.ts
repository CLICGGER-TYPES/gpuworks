import type { CommunityCatalogPage, CommunityCatalogQuery, CommunityResolvedDetail, CommunityResolveLinkRequest, CommunityRelease, CommunityPlan, CommunityCopy, CommunityImport, CommunityImportResult, CommunityPreview, CommunityReview } from "../communityTemplates";
import { getJSON, localizedResponseError, sendJSON, type List } from "../http";

const imports = "/api/v1/community/imports";

// The browser sets the boundary and streams the same File on both calls.
// The original filename, version IDs and preview ticket never go in a URL.
async function post(path: string, file: File, signal?: AbortSignal, confirmation?: {
  metadata: CommunityImport;
  key: string;
  etag?: string;
}) {
  const body = new FormData();
  body.append("file", file);
  const headers = new Headers();
  if (confirmation) {
    body.append("metadata", JSON.stringify(confirmation.metadata));
    headers.set("Idempotency-Key", confirmation.key);
    if (confirmation.etag) headers.set("If-Match", confirmation.etag);
  }
  const response = await fetch(path, { credentials: "include", method: "POST", body, headers, signal });
  if (!response.ok) throw await localizedResponseError(response, response.statusText);
  return response;
}

async function change(copyID: string, revision: number, key: string, remove: boolean) {
  const path = "/api/v1/community/copies/" + encodeURIComponent(copyID) + (remove ? "" : "/clone");
  const response = await fetch(path, {
    method: remove ? "DELETE" : "POST", credentials: "include",
    headers: { "If-Match": '"' + revision + '"', "Idempotency-Key": key },
  });
  if (!response.ok) throw await localizedResponseError(response, response.statusText);
  return response;
}

// The server dates its own answer, so the time left on a ticket is the
// difference of two server times. It then runs on this page's monotonic
// clock: the computer's date never decides whether a ticket is valid.
function localDeadline(expiresAt: string, response: Response, received: number) {
  const left = Date.parse(expiresAt) - Date.parse(response.headers.get("Date") ?? "");
  return left > 0 ? received + left : undefined;
}

const plansPath = "/api/v1/community/plans";

function plans(query: CommunityCatalogQuery, signal?: AbortSignal): Promise<CommunityCatalogPage>;
function plans(signal?: AbortSignal): Promise<List<CommunityPlan> & { last_verified_at: string | null }>;
function plans(query?: CommunityCatalogQuery | AbortSignal, signal?: AbortSignal) {
  if (!query || !("limit" in query)) {
    return getJSON<List<CommunityPlan> & { last_verified_at: string | null }>(plansPath, query);
  }
  const search = new URLSearchParams();
  for (const key of ["hub", "model_key", "q", "source", "engine", "gpu", "compatible_only", "limit", "cursor", "index_revision"] as const) {
    const value = query[key];
    if (value !== undefined && value !== "") search.set(key, String(value));
  }
  return getJSON<CommunityCatalogPage>(plansPath + "?" + search, signal);
}

export const community = {
  plans,
  resolveLink: ({ link }: CommunityResolveLinkRequest, signal?: AbortSignal) =>
    sendJSON<CommunityRelease>("POST", imports + "/resolve-link", { link }, signal),
  detail: async (release: CommunityRelease, signal?: AbortSignal) => {
    const search = new URLSearchParams({ hub: release.hub, release_id: release.release_id });
    const response = await fetch(plansPath + "/" + encodeURIComponent(release.plan_id) + "?" + search, {
      credentials: "include", signal, headers: { "X-Template-Configuration": "yaml" },
    });
    if (!response.ok) throw await localizedResponseError(response, response.statusText);
    return response.json() as Promise<CommunityResolvedDetail>;
  },

  async clone(copyID: string, revision: number, key: string): Promise<{ template_id: number; spec_name: string }> {
    return (await change(copyID, revision, key, false)).json();
  },

  async remove(copyID: string, revision: number, key: string): Promise<void> {
    await change(copyID, revision, key, true);
  },

  original: (id: string, signal?: AbortSignal) => getJSON<List<CommunityCopy>>("/api/v1/community/copies?copy_id=" + encodeURIComponent(id), signal),
  async cancelStage(id: string) {
    const response = await fetch("/api/v1/community/stages/" + encodeURIComponent(id), { method: "DELETE", credentials: "include" });
    if (!response.ok) throw await localizedResponseError(response, response.statusText);
  },
  copies: (signal?: AbortSignal) => getJSON<List<CommunityCopy>>("/api/v1/community/copies", signal),

  async preview(input: File | CommunityRelease, signal?: AbortSignal): Promise<CommunityReview> {
    const path = imports + "/preview";
    const response = "release_id" in input
      ? await fetch(path, {
        credentials: "include", method: "POST", signal, headers: { "X-Template-Configuration": "yaml", "Content-Type": "application/json" },
        body: JSON.stringify({ hub: input.hub, plan_id: input.plan_id, release_id: input.release_id }),
      })
      : await post(path, input, signal);
    const received = performance.now();
    if (!response.ok) throw await localizedResponseError(response, response.statusText);
    const data: CommunityPreview = await response.json();
    const resolution = response.headers.get("X-Community-Resolution");
    if (resolution !== null && (resolution !== "catalog" && resolution !== "release" || !("release_id" in input))) {
      throw new Error("Invalid preview resolution");
    }
    return { ...data, resolution: resolution ?? undefined, etag: response.headers.get("ETag") ?? undefined,
      deadline: localDeadline(data.expires_at, response, received) };
  },

  async confirm(metadata: CommunityImport, key: string, file?: File, etag?: string): Promise<CommunityImportResult> {
    const response = file ? await post(imports, file, undefined, { metadata, key, etag }) : await fetch(imports, {
      credentials: "include", method: "POST",
      headers: { "X-Template-Configuration": "yaml", "Content-Type": "application/json", "Idempotency-Key": key, ...(etag ? { "If-Match": etag } : {}) },
      body: JSON.stringify(metadata),
    });
    if (!response.ok) throw await localizedResponseError(response, response.statusText);
    return response.json();
  },
};
