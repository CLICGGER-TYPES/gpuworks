import { getJSON, sendJSON } from "../http";
import type { AuthUser, MFAStatus, SignInOptions, TOTPEnrollment } from "../auth";

export const authApi = {
  me: () => getJSON<AuthUser>("/api/v1/auth/me"),
  /** Unauthenticated: the sign-in page renders it as is; tenant is the slug of a tenant's sign-in page. */
  signInOptions: (tenant?: string) =>
    getJSON<SignInOptions>(tenant === undefined ? "/api/v1/auth/sign-in-options" : `/api/v1/auth/sign-in-options?tenant=${encodeURIComponent(tenant)}`),
  /** Replaces the signed-in user's password and ends all of their sessions. */
  changePassword: (currentPassword: string, newPassword: string) =>
    sendJSON<{ status: string }>("POST", "/api/v1/auth/password", { current_password: currentPassword, new_password: newPassword }),
  /** Sets the signed-in account's own display name ("" clears it); answers what /auth/me answers. */
  setDisplayName: (displayName: string) => sendJSON<AuthUser>("PUT", "/api/v1/auth/display-name", { display_name: displayName }),
  /** Every supported second-factor method with the caller's state and allowed actions. */
  mfaStatus: () => getJSON<MFAStatus>("/api/v1/auth/mfa"),
  /** Starts a TOTP enrollment; the server stores nothing until enableTOTP confirms it. */
  beginTOTPEnrollment: () => sendJSON<TOTPEnrollment>("POST", "/api/v1/auth/mfa/totp/enrollment"),
  /** Confirms an enrollment with a code from the authenticator and the current password. */
  enableTOTP: (token: string, code: string, currentPassword: string) =>
    sendJSON<MFAStatus>("POST", "/api/v1/auth/mfa/totp", { token, code, current_password: currentPassword }),
  /** Removes one method, proven by a code of it and the current password. */
  removeMFA: (method: string, code: string, currentPassword: string) =>
    sendJSON<MFAStatus>("POST", `/api/v1/auth/mfa/${encodeURIComponent(method)}/remove`, { code, current_password: currentPassword }),
};
