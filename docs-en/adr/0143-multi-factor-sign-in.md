# ADR 0143: Multi-factor sign-in: one list of methods, factors and method material in separate tables, and a one-time sign-in ticket for the second step

Date: 2026-12-13 · Status: accepted (supersedes decisions 3 and 6, on TOTP, of the former ADR 0142 proposal; that proposal was withdrawn and no longer holds number 0142)

## Background

The console's username and password sign-in (`POST /api/v1/auth/login`) has one factor: whoever steals the password gets a session. The first second factor to add is an authenticator app (TOTP, RFC 6238). Other methods will follow: recovery codes, WebAuthn, and a second step for identity-connector sign-in too. Tables and a protocol designed for TOTP alone would be redone for each new method, so this version settles the structure for "several methods, one of them today".

## Decision

1. **One list of methods.** The leaf package `internal/server/mfa` defines `Method` (only `totp` today) and `Methods()`: which methods the server supports, and in what order a sign-in offers them, is written only there. It also implements the TOTP algorithm (HMAC-SHA1, 6 digits, 30 seconds, one step of tolerance either side, each candidate compared in constant time) and does no I/O; the store and the API name a method only through it. The console renders the methods the server sends (`GET /api/v1/auth/mfa`, `mfa_methods` on `auth/me` and on the account list, `methods` of the sign-in's next step); a method's display name is only a localization of its id, and no method is written into the frontend.

2. **"Which factors an account has" is kept in one table.** `mfa_factors` holds one row per factor: tenant, account, method, when it was enrolled, and when it last passed. Whether an account needs a second step, and with which methods, is answered by this table alone; `users` gets no flag column. The index `(tenant_id, user_id)` is not unique: an account has at most one TOTP factor, which the store checks in the enrolling transaction, and a method of which an account may hold several (WebAuthn's several keys) needs no table change. Accounts are disabled, never deleted, so factors stay with the account until removed or reset.

3. **A method's material is kept in the method's own table.** `mfa_totp_factors`, keyed by the factor id, holds the TOTP shared secret (sealed with `auth.Secretbox`, derived from the server's master secret) and the last accepted step. A code is accepted with a conditional update (only when the new step is greater than the stored one), so the same code is never accepted twice, not even by two concurrent requests. In the store, `mfaMethodStores` registers each method's "verify" and "delete material" functions, and a test asserts that every method of `mfa.Methods()` is registered and every registered method is on the list: adding a method is a line in the list, a material table, a registration, and its own enrollment routes.

4. **No session before the second step, which goes through a one-time sign-in ticket.** For an account with factors, once the password is right `POST /api/v1/auth/login` creates no session and sets no Cookie, and returns 200 `{next_step:"mfa", methods, ticket, expires_at}`: this is the next step of the sign-in, not a failure, and carries no failure code (ADR 0067). Tickets are kept in `mfa_challenges`: only the hash (unique key `(tenant_id, token_hash)`), expiring after 5 minutes, used once, each taking at most 5 wrong codes and deleted at the fifth. A ticket stands for the password it was issued under: when the account's password is changed by its owner or reset by an administrator, the same transaction deletes all of its pending tickets, or else a sign-in begun with the old password could still finish after the change. The client finishes the sign-in by calling `POST /api/v1/auth/login/mfa` with the ticket and a code, and success answers as a one-step sign-in does; an invalid ticket returns `401 MFA_CHALLENGE_INVALID`, a wrong code `401 MFA_CODE_INVALID`. After the first step the browser no longer holds the password. Connector sign-in and WebAuthn's server-side challenge will later hang on the same kind of ticket, with no further change to the client protocol.
   - Sign-in throttling: a right password that still needs its second step ends the attempt with "nothing judged" and does not clear the account's failures; a wrong code in the second step counts as a failure, under the same `429 LOGIN_THROTTLED` as a wrong password. So "alternating a right password with guessed codes" does not make guessing faster.
   - The new route joins `platformRecoveryRoutes` (sign-in still completes while the platform is limited), `notManagementAuthenticated`, `route_sessions` and `route_effects`.

5. **The account enrolls and removes its own factors, with its current password.** `POST /api/v1/auth/mfa/totp/enrollment` generates a new secret and returns it, the `otpauth://` URI and an enrollment token sealed with the master secret (valid for 10 minutes, bound to the tenant and the account); nothing is stored yet. `POST /api/v1/auth/mfa/totp` writes it only with the token, a current code and the current password. `POST /api/v1/auth/mfa/{method}/remove` needs a current code and the current password. The current password is checked under the sign-in throttle: a borrowed session can neither enroll its own device and lock the owner out, nor remove a factor without the owner. A right password ends the attempt only once the code is judged: a wrong code counts as a failure, and only a successful enrollment or removal clears the failures (a password change likewise only once the password is changed); otherwise a session holder who knows the password could guess the code a removal needs without limit, and clear on the way the failures that second-step guesses built up. These routes accept login sessions only.

6. **Recovering from a lost device.**
   - A tenant administrator removes all factors of another account with `POST /api/v1/users/{id}/mfa/reset` (`users.manage`, tenant-scoped), which also deletes all of its sessions. Not their own (`409 OWN_MFA_RESET`; they remove theirs themselves), and not a local administrator's (`409 LOCAL_ADMIN_MFA_RESET`), the same rules as a password reset. The account DTO's `actions.can_reset_mfa` says whether it can be done now.
   - `gpuworks reset-password` on the host removes all of the account's factors in the same transaction that resets the password: whoever can run the server binary on its host can always get back in.

7. **Two-factor authentication applies only to username and password sign-in.** For sign-in through an identity connector the identity source still does the second check today; connecting connector sign-in to decision 4's ticket is a later step.

## Trade-offs

- **A sign-in ticket costs a table and a route more than "resending the password".** In return the browser holds no password after the first step, each ticket's attempts are capped, and later connector sign-in and WebAuthn need no further client protocol change. The sign-in protocol is an external contract that scripted clients depend on too; shipping one that would have to change later costs more.
- **Factors and material in separate tables.** With TOTP alone, what looks like one table's worth is split in two. But "whether an account has a second factor" should have one source of truth, and what each method keeps is entirely different (TOTP a secret and a step, WebAuthn a public key, a counter and a credential id); putting them in one table would make columns of many shapes.
- **Failure counts are not persisted.** Wrong codes in the second step use the in-process sign-in throttle plus each ticket's cap of 5. A leader change or restart clears the in-process counts, but every new attempt passes the password first, and tickets do not survive into a restart's new attempts either.
- **New persisted facts**: factors (`mfa_factors`), TOTP secrets and steps (`mfa_totp_factors`), and sign-ins waiting for their second step (`mfa_challenges`). None can be derived from elsewhere. All three store `tenant_id` directly and join the "tenant data" list of ADR 0094 decision 9.

## Consequences

- Migration 319 creates the three tables, tested per the migration rules (schema, marker, repeated runs, rollback on a failure midway, upgraded and new databases alike).
- Migration 319 writes the core version marker `mfa` (version 1) in the same transaction: a release that does not know second factors would let an enrolled account sign in with its password alone, so a release that does not know the marker refuses to start (`PLUGIN_STATE_TOO_NEW`). It is a marker of its own rather than a new version of `account_states`, so that a release line that takes second factors without the later account states reads it with the same meaning.
- New codes: `MFA_CHALLENGE_INVALID`, `MFA_CODE_INVALID`, `MFA_METHOD_UNKNOWN`, `MFA_ALREADY_ENROLLED`, `MFA_NOT_ENROLLED`, `MFA_ENROLLMENT_INVALID`, `MFA_UNAVAILABLE`, `OWN_MFA_RESET`, `LOCAL_ADMIN_MFA_RESET`, defined in `internal/server/messages`, each with en/zh text.
- `auth/me` and the account DTO gain `mfa_methods`; account actions gain `can_reset_mfa`.
- Scripts that exchange a password for a JWT must handle `next_step` once the account enrolls a second factor, or switch to a platform API token.

## Later steps

None of these is in this implementation; each plugs into the structure above:

- **Recovery codes**: a method added to `mfa.Methods()`, with its own material table (one hash and use time per row), registered in `mfaMethodStores`.
- **Second step for connector sign-in too**: `GET /api/v1/auth/complete` creates no session for an account with factors and issues decision 4's ticket instead (in an HttpOnly Cookie only, never in the URL), sending the browser to the second-step page.
- **WebAuthn**: its material table holds the public key and signature counter; the server-side challenge is added to `mfa_challenges`.
- **A code for each sensitive action, and requiring platform administrators to enroll**: the withdrawn 0142 proposal sketched these; when taken up they get their own ADR, reusing `VerifyMFA` and `mfa.Methods()` rather than TOTP-only interfaces.

## Implementation status

Decisions 1 to 7 are implemented.

<!-- translation-source-sha256: 170854a6a856e722a23dd09bee6bade045eae32c08a19f1805e788ccf389dc65 # ADR 0143: Multi-factor sign-in: one list of methods, factors and method material in separate tables, and a one-time sign-in ticket for the second step -->

<!-- translation-source-sha256: 88b7dc9a973ce30969d506d59f34114c98c222f90003c0d09b82214bb8118b28 ## Background -->

<!-- translation-source-sha256: 79eafa0a95c8e46b85fb93ed7bc0a88da3b8ed8ccba902255a3baaff68510472 ## Decision -->

<!-- translation-source-sha256: a7e2091e5be78aa6ff3021481adfa61979254a629c572992b0c7153dc8025d82 ## Trade-offs -->

<!-- translation-source-sha256: 14ad12375adf175d8a7f86a7ceb65c926fa1d6ca5fc45b29e6322148e6db59f5 ## Consequences -->

<!-- translation-source-sha256: 16938ea798d2047fb7ca33bcdcefdd3c716e813f87b5c3c48da49482567049b9 ## Later steps -->

<!-- translation-source-sha256: 236fbaac3e9ca31087d537be01c481f78dbe5bf1d5f24e0415eea02a99a1670d ## Implementation status -->
