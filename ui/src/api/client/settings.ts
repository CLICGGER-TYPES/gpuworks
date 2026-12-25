import { getJSON, sendJSON } from "../http";
import type {
  AccessAddressCheck,
  AccessAddressRetryRequest,
  AccessAddressRetryResponse,
  AccessAddressSaveResponse,
  AccessAddressStatus,
  Branding,
  SecuritySettings,
  ServerListen,
  ServerListenUpdate,
} from "../settings";

export const settingsApi = {
  settings: () => getJSON<Record<string, any>>("/api/v1/settings"),
  putSetting: (key: string, value: unknown) =>
    sendJSON<void>("PUT", `/api/v1/settings/${key}`, value),
  serverListen: () => getJSON<ServerListen>("/api/v1/server/listen"),
  updateServerListen: (body: ServerListenUpdate) => sendJSON<ServerListen>("PUT", "/api/v1/server/listen", body),
  restartServer: () => sendJSON<{ status: string }>("POST", "/api/v1/server/restart"),
  accessAddress: () => getJSON<AccessAddressStatus>("/api/v1/access-address"),
  checkAccessAddress: (url: string) => sendJSON<AccessAddressCheck>("POST", "/api/v1/access-address/check", { url }),
  saveAccessAddress: (url: string) => sendJSON<AccessAddressSaveResponse>("PUT", "/api/v1/access-address", { url }),
  clearAccessAddress: () => sendJSON<void>("DELETE", "/api/v1/access-address"),
  retryAccessAddress: (body: AccessAddressRetryRequest) => sendJSON<AccessAddressRetryResponse>("POST", "/api/v1/access-address/retry", body),
  branding: () => getJSON<Branding>("/api/v1/branding"),
  updateBranding: (body: Partial<Branding>) => sendJSON<Branding>("PATCH", "/api/v1/branding", body),
  securitySettings: () => getJSON<SecuritySettings>("/api/v1/security/settings"),
  updateSecuritySettings: (body: Partial<SecuritySettings>) => sendJSON<SecuritySettings>("PATCH", "/api/v1/security/settings", body),
};
