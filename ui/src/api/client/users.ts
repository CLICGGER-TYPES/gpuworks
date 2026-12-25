import { sendJSON } from "../http";
import type { ManagedUser } from "../users";

export const usersApi = {
  /** Removes every second factor of an account and ends its sessions; answers the updated account. */
  resetUserMFA: (id: number) => sendJSON<ManagedUser>("POST", `/api/v1/users/${id}/mfa/reset`),
};
