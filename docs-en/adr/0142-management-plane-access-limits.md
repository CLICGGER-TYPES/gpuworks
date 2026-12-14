# ADR 0142: Tightening access to the management plane: the management plane and terminals are limited by source network, sign-in can add TOTP, and each action that relaxes a limit needs a second factor every time

Date: 2026-12-11 · Status: Proposed (complements [ADR 0141](0141-node-holds-its-own-boundary.md): 0141 handles the server host being compromised, this ADR handles an administrator account or session being stolen; sign-in methods follow [ADR 0085](0085-external-identity-connectors.md) and [ADR 0136](0136-tenant-accounts-sign-in-and-compatibility.md), resolution of the source address follows the `TrustedProxies` of [ADR 0012](0012-public-url-resolution-order.md); the way maintenance commands open the database follows [ADR 0107](0107-maintenance-commands-open-the-served-backend.md))

## Background

What someone who steals an administrator's password or session can do today:

- **Console sign-in has only a user name and password.** `POST /api/v1/auth/login` (`api/auth.go`) has failure throttling (`api/auth_throttle.go`) but no second factor; when the password is correct, the throttle clears this account's failure count (the `CheckAccepted` branch). For connector sign-in (`GET /api/v1/auth/complete`), the second factor is the identity source's responsibility.
- **What a session can do has no second barrier.** A stolen session can link an external identity it controls to an administrator (`POST /api/v1/users/{id}/identities`), create administrators, change other people's passwords and issue platform tokens, and from then on has a sign-in path that does not go through the password.
- **The web terminal opens a root shell.** `GET /api/v1/nodes/{uuid}/terminal` requires only a signed-in session and the `nodes.terminal` permission. `TerminalSettings` (`store/terminal.go`) has only a master switch and limits on concurrency and idle time; it is stored in the settings, so `settings.manage` can change it; when parsing fails it falls back to the defaults, that is, everything open.
- **The management plane can be bound to its own address, but cannot be limited by source.** `listen.console`, `listen.agent` and `listen.gateway` in `server.yaml` already split the three functions onto their own addresses (`FunctionOf` in `serverconfig/listen.go`), judged by the member that accepts the connection in `listenerEntry` in `app/listener.go`, before forwarding to the primary and before `platformGuard`. On a host with a single NIC, or when operations and business share a network segment, binding addresses alone cannot separate them.
- `FunctionOf` classifies as `console` the routes that nodes call with an enrollment token when joining: `/api/v1/kube/enroll`, `/api/v1/kube/conflict`, `/api/v1/slurm/enroll`, `/api/v1/slurm/gpu-nodes`, and under the root `/kube/manifest.yaml`, `/kube/check.sh`, `/slurm/setup.sh`, `/slurm/check.sh`, `/slurm/token-status` (`api/api.go`). So binding `listen.console` to the operations network segment stops Kubernetes and Slurm nodes from joining.

The source address already has one resolution: `auth.ProxyTrust.ClientAddr` (`auth/proxytrust.go`) only believes forwarding headers sent by the proxies `TrustedProxies` lists.

When what is stolen is an administrator account or session, any limit that the same session can remove by itself is not a limit. So each item of this ADR answers: can the same stolen session remove it.

## Decision

1. **The management plane is limited by source network, judged where the connection is accepted.**
   - `server.yaml` gains `security.management_allowed_networks` (a list of CIDRs; empty means unrestricted). It can only be set in the configuration file, and changing it requires a restart: when you lock yourself out, signing in to the host and changing the file recovers it, and a stolen session cannot change it either.
   - The list does not accept loopback addresses (refused by start-up validation), and a request whose resolved address is a loopback address never matches any entry: when a same-host ingress proxy sends no forwarding headers, all clients resolve to the loopback address and cannot be told apart from an SSH tunnel, the default `trusted_proxies` trusts loopback addresses, and `gpuworks expose` can also open a same-host ingress at run time. Deployments managed through an SSH tunnel point the tunnel at the server's own NIC address (`ssh -L 8800:<server address>:8800`) and list that address.
   - The check is in `listenerEntry`: for a request whose `FunctionOf` is `console`, when the source (`ClientAddr`, for which `listenerEntry` gets the `ProxyTrust`) is not in the list, it answers a 403 without a body, does not forward, does not enter `platformGuard`, and exposes neither the product nor addresses. The refusal writes the access log (source, path, `management_source_refused`) through the same `businessChain` as `notServedAnswer`, so "why the console does not open" is answered by the server log.
   - In a cluster each member judges by its own configuration. The documentation requires the members' configurations to be the same; the member observations gain `management_networks_digest` (a normalized digest of the list), and the cluster command shows whether they agree; this is a surface external builds depend on, so the same change updates `internal/server/cluster/external_surface_test.go`.
   - `FunctionOf` reclassifies the enrollment routes listed above as `agent`: they authenticate with an enrollment token or a node token and were never the management plane. The access log's classification by `FunctionOf` changes with it, covered in the same change. Routes registered by extensions and exposed under `/api/v1` with `AccessPublic` stay `console`; extensions whose routes nodes need to call state their own deployment requirements. These go into the upgrade notes.

2. **Terminals are limited by source network and by kind.**
   - The source networks go in `security.terminal_allowed_networks` in `server.yaml` (empty means the same as the management plane), with start-up validation as in decision 1.
   - The kind switches go in `TerminalSettings`: `host_enabled` and `container_enabled`, default `true`, unchanged on upgrade. Turning one off is allowed at any time; turning one on (from off to on) is a relaxing action of decision 4.
   - When `TerminalSettings` fails to parse, everything is turned off instead, and the settings page gives the code `TERMINAL_SETTINGS_UNREADABLE`. Fields not included in a `PUT` keep their values.
   - When rolling back to a version that does not know these two fields, the old version only recognizes `enabled`: when both kinds are turned off, `enabled=false` is written as well, so "all off" still holds after the rollback; turning off only one kind stops holding after the rollback, which the upgrade notes state.
   - The check is in `nodeTerminal`, before taking a concurrency slot and writing the session record: a source that is not allowed returns 403 `TERMINAL_SOURCE_NOT_ALLOWED`, and a turned-off kind returns 403 `TERMINAL_KIND_DISABLED{kind}` (`kind` only takes `proto.TermTarget*`). The preflight of `GET .../terminal/settings` returns the same codes, and the console only displays them.
   - The `ClientIP` of the terminal session record does not change (it still records the socket peer, ADR 0104 decision 1). The node-local policy (ADR 0141 decision 2) is the second check.

3. **An account can bind TOTP; for an account that has bound it, every sign-in path has to pass the second step.**
   - TOTP follows RFC 6238: SHA-1, 6 digits, 30 seconds, with one step of tolerance on either side.
   - New table `user_totps`: one row per user, with the secret encrypted with `auth.Secretbox`, the time it was enabled, the last accepted step, and the failure count and lockout deadline. Accepting a code uses a conditional update (it succeeds only when the new step is greater than the stored step), so two concurrent requests cannot accept the same code.
   - New table `user_totp_recovery_codes`: one hash and its time of use per row; 10 are generated at binding and shown only once.
   - **Two-step sign-in; no session before the second step.** For an account that has bound TOTP, `POST /api/v1/auth/login` with a correct password creates no session and issues no JWT, and answers 200 with the body `{"next_step": "totp", "ticket": "…"}`: this is the next step of the sign-in flow, not a failure, so it carries no failure code (ADR 0067). When connector sign-in completes (`GET /api/v1/auth/complete`) and the account has bound TOTP, it likewise creates no session and goes to the second-step page; the ticket is only in an HttpOnly cookie and does not go into the URL: an external identity linked by a stolen session cannot get around the bound second factor either.
   - Tickets are stored in the new table `login_totp_tickets`: only the hash is stored, bound to the browser cookie, expiring after 5 minutes, single use, with an attempt count, invalidated after 5 attempts. The client calls `POST /api/v1/auth/login/totp` with the ticket and the code (or a recovery code) to complete sign-in.
   - **Throttling:** while the account still lacks the second step, a correct password does not clear this account's failure count. TOTP failures are counted per account and persisted on `user_totps` (across restarts and changes of primary); lockouts lengthen with the exponential backoff of sign-in throttling (`auth_throttle.go`), with the codes `TOTP_INVALID` and `TOTP_LOCKED`; each lockout writes the server log (an audit event once ADR 0104 is implemented).
   - The foreign keys of `login_totp_tickets`, `user_totps` and `user_totp_recovery_codes` all go to `users`, written `// Ownership: tenant, from User.`; the hashes of tickets and recovery codes are registered as credential exceptions per ADR 0094 decision 9.2 (like `TokenHash`). The same change adds them to the lists of ADR 0094 decision 9 and to `scripts/check_architecture.sh`.
   - The new routes go into `platformRecoveryRoutes` (sign-in can still complete while the platform is locked), `notManagementAuthenticated`, `route_sessions` and `route_effects`, with public route rate limiting.
   - Scripts that already exchange a password sign-in for a JWT can no longer sign in once the account binds TOTP; the upgrade notes state this, and such scripts should switch to platform tokens.

4. **Each action that relaxes a limit needs a second factor every time.**
   - Requests for the following actions must carry an on-the-spot TOTP code (request field `totp_code`); otherwise 403 `TOTP_CODE_REQUIRED`. One code authorizes only one request, and a batch request counts as one request. Action codes have their own step counter (separate from sign-in's, each only rising), so an action can be done right after signing in, and the same code cannot be replayed in two actions. These routes all accept only signed-in sessions (`sessionOnly`), and platform tokens cannot do them:
     - changing a terminal kind from off to on (`PUT` of the terminal settings, decision 2); opening a terminal session itself needs no code;
     - turning on allow items in the security settings (ADR 0129's `container_host_access`, open inference access), installing and trusting plugins;
     - unbinding one's own TOTP (which also needs the password), regenerating recovery codes;
     - accounts and permissions: creating users, granting administrator, resetting another person's password, linking an external identity to a user, issuing platform tokens;
     - importing and rotating the platform key (ADR 0141 decision 7), reissuing node tokens and revoking all (ADR 0141 decision 10).
   - There is no time window: a session stolen within a few minutes after sign-in cannot do these things either.
   - Accounts that have not bound TOTP do these actions as before, and the interface prompts them to bind; this constraint protects only accounts that have bound it, see Trade-offs. Which actions need a code is decided by the server (registered in the route table), and the console pops up an input box based on the returned code.

5. **Requiring platform administrators to bind.**
   - `auth.require_totp` in `server.yaml`, with the values `none` (default) or `platform_admins`, in the same place as the sign-in policy of ADR 0136 decision 9.2; a stolen session cannot change it.
   - When set to `platform_admins`, a platform administrator who has not bound cannot complete sign-in on any sign-in path (`TOTP_ENROLLMENT_REQUIRED`), and binding can only happen out of band, so someone who only has the password or the external identity cannot bind their own device for them:
     - `gpuworks totp enroll --tenant <tenant> --user <name>` on the host: opens the database the way ADR 0107 does (on SQLite builds it also works while the server is running; on replicated database builds it is refused by `server.lock` while the server is running), prints the secret and the `otpauth://` URI in the terminal, and takes effect after one code is confirmed;
     - or another platform administrator who has bound generates a single-use enrollment code for them on the user page (an action of decision 4). Enrollment codes are stored in the new table `totp_enrollment_codes`: only the hash is stored, expiring after 24 hours, single use, `// Ownership: tenant, from User.`.
   - Platform API tokens already issued are not affected: they cannot open terminals and cannot do the actions of decision 4 (these routes accept only sessions); revoking all of them goes through ADR 0141 decision 10.

6. **Recovery when the device is lost.**
   - Default tenant: `gpuworks reset-password --reset-totp`; when clearing only TOTP, the password can be left unchanged (`--keep-password`).
   - Tenant accounts: a tenant administrator clears it through `DELETE /api/v1/users/{id}/totp` (`users.manage`, tenant scope, an action of decision 4).

## Trade-offs

- **New persisted facts:** TOTP secrets, recovery codes, sign-in tickets, enrollment codes. None of them can be derived from anything else. WebAuthn is stronger, but browsers provide it only over HTTPS (or localhost), and many intranet deployments accessed remotely have no proper certificate, so TOTP comes first.
- **Networks and mandatory binding live only in the configuration file:** a stolen session cannot change them, and when you lock yourself out, signing in to the host recovers it. The cost is that changing them requires signing in to the host, which is decided at deployment time and rarely changed anyway.
- **The second factor protects only accounts that have bound it:** when not mandatory, if an administrator who has not bound is stolen, the attacker can bind their own device for them. To close this, set `auth.require_totp: platform_admins`.
- **Requiring a code every time is more trouble than a time window:** doing several relaxing actions in a row means entering the code several times. These actions are rare anyway, and in exchange a stolen session cannot do them at any moment.
- **A refusal at the management plane returns no body:** what the browser shows is only a 403, and the reason has to be looked up in the server log.

## Consequences

- New codes: `TERMINAL_SOURCE_NOT_ALLOWED`, `TERMINAL_KIND_DISABLED`, `TERMINAL_SETTINGS_UNREADABLE`, `TOTP_INVALID`, `TOTP_LOCKED`, `TOTP_ENROLLMENT_REQUIRED`, `TOTP_CODE_REQUIRED`, each with en/zh text. The management plane's refusal carries no code (no body is returned).
- Four new tables (`user_totps`, `user_totp_recovery_codes`, `login_totp_tickets`, `totp_enrollment_codes`); each migration is tested per the migration rules.
- The new routes (binding, confirmation, unbinding, recovery codes, enrollment codes, `login/totp`) go into the full route inventory and are tested per the API contract rules; the actions of decision 4 are registered in the route table as needing a code, and a test asserts that each one requires it.
- The new member observation `management_networks_digest`; the new CLI subcommand `gpuworks totp enroll`.
- The change to `FunctionOf`, the new `server.yaml` keys and the change for password sign-in scripts go into the upgrade notes and the configuration reference.

## Implementation status

Not implemented. Order: decision 1; decision 2; decisions 3 to 6 together (per-action codes and TOTP cannot be delivered separately, otherwise "turning on needs a second factor" in decision 2 cannot be implemented).

<!-- translation-source-sha256: a794da7b3fa212a6e0cf05ed5f9ad872a287b6abf073c48209f0939f32d9402e # ADR 0142: Tightening access to the management plane: the management plane and terminals are limited by source network, sign-in can add TOTP, and each action that relaxes a limit needs a second factor every time -->

<!-- translation-source-sha256: 1e8a18060870b435aeae3f30532f0a167710ed71e2dec44ce5c7274e2377768b ## Background -->

<!-- translation-source-sha256: 20b8f82fc0aadc06defb7519802362a93f00599b76cfc02ee8e2ea8857f36e7e ## Decision -->

<!-- translation-source-sha256: a26663e1fec449a9bb0cf2012dd0aff8b8a41cd3bdcced8703c998beb4f90a6a ## Trade-offs -->

<!-- translation-source-sha256: b6820cbfb3ef39f1fd0abbddc87099c8f9d9319b045f48c3c6d540cb47147ebe ## Consequences -->

<!-- translation-source-sha256: 74f5a17a5cc7e10c5e6061a5570b988d0758215e349c40fbca2d84658ee6b8ef ## Implementation status -->
