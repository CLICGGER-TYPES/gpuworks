import type { ProductMessage } from "../apiError";

export interface AuthUser {
  /** /auth/me display hint. Absence means offline. Every action is authorized on the server. */
  template_market_online?: boolean;
  template_market_local?: boolean;
  id: number;
  username: string;
  /** The account's display name, "" when it has none; /auth/me only. Not unique: show the username with it. */
  display_name?: string;
  role: string;
  /** The length a new password must have; /auth/me only. */
  password_policy?: { min_length: number; max_length: number };
  /** The effective local administrator floor; /auth/me only, display only. */
  local_admin?: boolean;
  /** Whether this session may set its own display name; /auth/me only, decided by the server. */
  can_set_display_name?: boolean;
  /** The methods of the account's second factors (ids the server defines, e.g. "totp"); empty for none; /auth/me only. */
  mfa_methods?: string[];
  /** The tenant the account, and so the session, is in, with the page its users sign in on; /auth/me only. */
  tenant?: { id: number; slug: string; name: string; sign_in_path: string };
}

/** GET /api/v1/auth/sign-in-options: how this server signs people in. */
export interface SignInOptions {
  /** "all", or "local_admin" when only local administrators use a password. */
  local_password: "all" | "local_admin";
  /** How the sign-in page shows the password form; "hidden" on a tenant's page where nobody can use one. */
  password_form: "shown" | "folded" | "hidden";
  /** Identity sources a user can sign in through now; empty for none. */
  entries: SignInEntry[];
  /** The refusal of this browser's last sign-in through an identity source, from its one-time cookie. */
  refusal?: ProductMessage;
  /** The tenant's sign-in page that refused sign-in began on, when it left the browser on /login: the page goes there; absent otherwise. */
  return_path?: string;
  /** Why the page offers most people no way in now (IDENTITY_SOURCES_UNAVAILABLE, or IDENTITY_SOURCES_NOT_CONFIGURED when none is offered on this page); absent otherwise. */
  notice?: ProductMessage;
  /** The tenant this page signs in to, when it names one by slug (/t/<slug>/login); absent on /login. */
  tenant?: { slug: string; name: string };
}

/** One "sign in with ..." button: url is the core's sign-in start. */
export interface SignInEntry {
  source: string;
  label: string;
  icon?: string;
  url: string;
}

/** One second-factor method in GET /api/v1/auth/mfa: the caller's state and what the server lets them do now. */
export interface MFAMethodStatus {
  /** The method's id as the server defines it ("totp"); the console only localizes it. */
  method: string;
  enrolled: boolean;
  enrolled_at: string | null;
  last_used_at: string | null;
  can_enroll: boolean;
  can_remove: boolean;
}

/** GET /api/v1/auth/mfa, and the answer of enabling or removing a method: every supported method. */
export interface MFAStatus {
  methods: MFAMethodStatus[];
}

/** POST /api/v1/auth/mfa/totp/enrollment: a secret to show; nothing is stored until it is confirmed with a code. */
export interface TOTPEnrollment {
  secret: string;
  otpauth_uri: string;
  /** Sent back with the first code to confirm this enrollment. */
  token: string;
  expires_at: string;
  digits: number;
  period_seconds: number;
}
