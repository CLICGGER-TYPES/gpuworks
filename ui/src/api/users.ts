/** One account in GET /api/v1/users, as an administrator manages it; only what the console reads is typed. */
export interface ManagedUser {
  id: number;
  username: string;
  display_name: string;
  role: string;
  local_admin: boolean;
  state: string;
  /** The methods of the account's second factors (ids the server defines); empty for none. */
  mfa_methods: string[];
  /** The changes the administrator can make now, decided by the server. */
  actions: { can_reset_mfa: boolean };
}
