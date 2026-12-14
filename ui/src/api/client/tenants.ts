import { getJSON, sendJSON } from "../http";
import type { CreatedTenant, CreateTenantRequest, Tenant, TenantDisableReason, TenantPage } from "../tenants";

export const tenantsApi = {
  /** One page of the tenants, in creation order; a platform administrator's only. */
  tenantPage: (page: number, pageSize: number, signal?: AbortSignal) =>
    getJSON<TenantPage>(`/api/v1/tenants?page=${page}&page_size=${pageSize}`, signal),
  createTenant: (body: CreateTenantRequest) => sendJSON<CreatedTenant>("POST", "/api/v1/tenants", body),
  renameTenant: (id: number, name: string) => sendJSON<Tenant>("PATCH", `/api/v1/tenants/${id}`, { name }),
  /** Disables a tenant: its sessions end, its credentials are refused, and it starts no new work. */
  disableTenant: (id: number, reason: TenantDisableReason) => sendJSON<Tenant>("POST", `/api/v1/tenants/${id}/disable`, { reason }),
  enableTenant: (id: number) => sendJSON<Tenant>("POST", `/api/v1/tenants/${id}/enable`),
};
