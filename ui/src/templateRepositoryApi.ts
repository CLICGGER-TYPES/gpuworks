import { getJSON, localizedResponseError, sendJSON } from "./api/http";

export type RepositoryMode = "flitai" | "private" | "offline";

export interface TemplateRepository {
  mode: RepositoryMode;
  revision: string;
  hub_id: string;
  endpoint: string;
  market_origin: string;
  flitai_endpoint: string;
  flitai_origin: string;
  private_only: boolean;
  enabled: boolean;
  trusted_hubs: string[];
  offline_hub: string;
  offline_count: number;
  offline_expires_at: string;
  offline_unavailable: boolean;
  read_only: boolean;
}

export type RepositoryUpdate = Pick<TemplateRepository, "mode" | "revision" | "enabled"> &
  Partial<Pick<TemplateRepository, "hub_id" | "endpoint">> & { trust?: string };

const path = "/api/v1/server/template-repository";

export const templateRepositoryApi = {
  get: (signal?: AbortSignal) => getJSON<TemplateRepository>(path, signal),
  async save(update: RepositoryUpdate, catalog?: File): Promise<TemplateRepository> {
    if (!catalog) return sendJSON<TemplateRepository>("PUT", path, update);
    const body = new FormData();
    body.append("config", JSON.stringify(update));
    body.append("catalog", catalog);
    const response = await fetch(path, { method: "PUT", credentials: "include", body });
    if (!response.ok) throw await localizedResponseError(response, response.statusText);
    return response.json();
  },
};
