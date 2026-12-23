import type { List } from "./http";
import type { EvaluateResponse } from "./evaluate";

// Only the local resolver accepts a market URL. A successful parse returns
// CommunityRelease, the same three fields used by the browser handoff.
export interface CommunityResolveLinkRequest {
  link: string;
}

export interface CommunityRelease {
  hub: string;
  plan_id: string;
  release_id: string;
}

export interface CommunityPlan extends CommunityRelease {
  publisher_id: string;
  source: "official" | "community";
  model_key: string;
  spec_name: string;
  version: string;
  manifest_sha: string;
  file_sha: string;
}

// Online read contract. Neither catalog rows nor a read-only detail carry
// authority to import. Only the separate review can mint a preview ticket.
export interface CommunityCatalogQuery {
  model_key?: string;
  hub?: string;
  q?: string;
  source?: CommunityPlan["source"];
  engine?: string;
  gpu?: string;
  compatible_only?: boolean;
  // Supplying a page size distinguishes a paged read from the legacy list.
  limit: number;
  cursor?: string;
  index_revision?: number;
}

export interface CommunityFit {
  state: "match" | "mismatch" | "unknown";
  code: string;
  params?: Record<string, string>;
}

export interface CommunityGPU {
  vendor: string;
  name?: string;
  cc?: string;
  arch_id?: string;
}

export interface CommunityReleaseSummary extends CommunityPlan {
  config_sha: string;
  format: "yaml" | "tar.gz";
  size: number;
  risk_count: number;
  high_risk_count: number;
  local: Pick<CommunityCopy, "copy_id" | "release_id" | "version" | "revision"> | null;
  install_state: "not_imported" | "imported" | "update_available" | "unknown";
  gpu_match: CommunityFit;
}

export interface CommunityCatalogItem extends CommunityReleaseSummary {
  title_zh: string;
  title_en: string;
  engine: string;
  quantization: string;
  gpus: CommunityGPU;
  unsupported?: { gpus: CommunityGPU; quantization?: string; reason: string }[];
  recommended: boolean;
}

export interface CommunityCatalogPage {
  items: CommunityCatalogItem[];
  engines?: string[];
  total: number;
  page: number;
  previous_cursor?: string;
  last_cursor?: string;
  index_revision: number;
  next_cursor: string | null;
  last_verified_at: string | null;
  expired: boolean;
  sync_failed?: boolean;
}

// Display-only data. It cannot supply configuration, permissions or checks.
export interface CommunityDisplay {
  plan_id: string;
  release_id: string;
  publisher_id: string;
  publisher_name: string;
  guide_zh: string;
  guide_en: string;
  license: string;
  evidence_summary: string;
  gpu_count: number | null;
  min_vram_gb: number | null;
}

interface CommunityDetailFields {
  yaml?: string;
  display: CommunityDisplay | null;
  image: string;
  weights: string;
  args: string[];
  pre_start_script: string;
  min_client_capabilities: string[];
  files: CommunityPreview["files"];
  risks: CommunityRisk[];
  diff: CommunityPreview["diff"];
  checks: Record<"card_count" | "vram" | "image" | "weights" | "placement" | "deployment_permission", CommunityFit>;
}

export interface CommunityPlanDetail extends CommunityCatalogItem, CommunityDetailFields {
  resolution_source?: "catalog";
  index_revision: number;
  last_verified_at: string | null;
}

export interface CommunityReleaseDetail extends CommunityReleaseSummary, CommunityDetailFields {
  resolution_source: "release";
  index_revision?: never;
  last_verified_at: string;
}

export type CommunityResolvedDetail = CommunityPlanDetail | CommunityReleaseDetail;

export interface CommunityRisk {
  id: string;
  level: "high" | "notice";
  code: string;
  field_path: string;
  value: string;
}

export interface CommunityPreview extends CommunityPlan {
  yaml?: string;
  format: "yaml" | "tar.gz";
  image: string;
  weights: string;
  files: { path: string; size: number; sha256: string }[];
  last_verified_at: string | null;
  revocations_stale: boolean;
  expires_at: string;
  preview_token: string;
  expected_local_release_id: string | null;
  diff: { field: string; from: string; to: string }[];
  risks: CommunityRisk[];
  blockers: string[];
  can_import: boolean;
  can_deploy: boolean;
}

export interface CommunityImport {
  preview_token: string;
  expected_local_release_id: string | null;
  accepted_risk_ids: string[];
  intent: "import_only" | "configure" | "deploy_only";
}

export interface CommunityImportResult {
  template_id?: number;
  local_spec_name?: string;
  stage_id?: string;
  copy_id: string;
  release_id: string;
  reused: boolean;
  next: "copies" | "configure" | "deploy_only";
}

export interface CommunityCopy extends CommunityPlan {
  can_deploy: boolean;
  revoked?: boolean;
  update?: { release_id: string; version: string };
  yaml?: string;
  files?: CommunityPreview["files"];
  risks?: CommunityRisk[];
  image?: string;
  weights?: string;
  template_id: number;
  local_spec_name: string;
  copy_id: string;
  revision: number;
}

export interface CommunityCheck extends CommunityRelease {
  token: string;
  source: "official" | "community";
  effective_config_sha: string;
  risks: CommunityRisk[];
}

export type CommunityEvaluation = EvaluateResponse & { community_check?: CommunityCheck };

// The ETag comes from the HTTP response, never from the uploaded manifest.
export type CommunityReview = CommunityPreview & {
  etag?: string;
  resolution?: "catalog" | "release";
  /** performance.now() at which the ticket ends, when the server's answer was dated. */
  deadline?: number;
};

// Paged reads use an explicit limit. The original plans(signal) remains available.
export interface CommunityCatalogClient {
  plans(query: CommunityCatalogQuery, signal?: AbortSignal): Promise<CommunityCatalogPage>;
  detail(release: CommunityRelease, signal?: AbortSignal): Promise<CommunityResolvedDetail>;
}

// Offline confirmation sends the original File again.
// Authorization and allowed actions always come from the server.
export interface CommunityTemplatesClient {
  resolveLink(input: CommunityResolveLinkRequest, signal?: AbortSignal): Promise<CommunityRelease>;
  plans(signal?: AbortSignal): Promise<List<CommunityPlan> & { last_verified_at: string | null }>;
  preview(input: CommunityRelease | File, signal?: AbortSignal): Promise<CommunityReview>;
  confirm(input: CommunityImport, idempotencyKey: string, file?: File, etag?: string): Promise<CommunityImportResult>;
  original(id: string, signal?: AbortSignal): Promise<List<CommunityCopy>>;
  cancelStage(id: string): Promise<void>;
  copies(signal?: AbortSignal): Promise<List<CommunityCopy>>;
  clone(copyID: string, revision: number, idempotencyKey: string): Promise<{ template_id: number; spec_name: string }>;
  remove(copyID: string, revision: number, idempotencyKey: string): Promise<void>;
}
