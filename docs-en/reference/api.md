# Complete REST API Routes

This document lists the HTTP endpoints for managing GPUWorks resources, including nodes, models, deployments, and settings. Management endpoints use the `/api/v1` prefix;
authentication and response conventions appear first, followed by endpoints organized by resource type. Replace `{id}`, `{uuid}`, and similar placeholders in paths with actual resource identifiers.

For your first call, see [Log In and Query the Inference Service List](api-conventions.md#示例登录并查询推理服务列表), which includes address, login, request, and response examples.

Model inference uses a separate set of endpoints: `/v1/*` is the external OpenAI-compatible gateway, and `/api/v1/playground/v1/*` is
the internal Playground proxy. See [OpenAI-Compatible Gateway](openai-gateway.md) for their calling conventions; they are not listed again here.
The OpenAI-compatible batch endpoints (`/v1/files`, `/v1/batches`) are the exception: they are listed together with the management batch routes in the [Batches](#batches批处理任务) section.

## Authentication Model

### Distinguish Credential Purposes First

Authentication first establishes who is making a request, then checks whether that identity can perform the operation. Choose credentials for your access purpose; management, node connection, and inference credentials are not interchangeable:

| Credential | Identity and usage | How to provide it |
|---|---|---|
| Management login session | A logged-in user, for management APIs and the console | Browsers use the `gpuworks_session` Cookie; programs take the `token` from the login response and send it in the `Authorization: Bearer <JWT>` request header |
| Platform API token | The token's owner, for programmatic management API access | `Authorization: Bearer gwp_…`; token scope further restricts permissions |
| Node token | A registered node, for agent connections | The hub handshake at `GET /api/v1/agent/connect` (a yamux connection is established after the WebSocket upgrade) |
| Inference API key | An inference caller, for the `/v1/*` gateway | See [OpenAI-Compatible Gateway](openai-gateway.md); not used to log in to management APIs |

The Cookie and JWT for a management login session are two credentials from the same login. Both must be associated with a session that is still valid on the server.
Missing or invalid credentials, or an expired or revoked session, return `401 AUTHENTICATION_REQUIRED`. See [Auth](#auth) below for login and expiration rules.

### The Authentication Column in Route Tables

| Label | Calling requirements |
|---|---|
| `JWT` | Any valid management identity; use a login session or a platform API token within its allowed scope |
| `JWT(admin)`, `admin` | In addition to management authentication, the current user must have the `admin` role; otherwise, returns `403 ADMINISTRATOR_REQUIRED` |
| Management session | Accepts only a Cookie or JWT obtained by logging in; does not accept platform API tokens |
| None | Does not validate management JWTs; the endpoint may still enforce constraints such as origin checks |

`JWT` is a historical abbreviation in these tables. It does not mean that only Bearer JWTs are accepted. Routes that use dedicated credentials, such as node connections, are labeled separately.

Every management route also declares an action (`<resource>.<verb>`, such as `nodes.read`); see [Route Actions](#路由的动作) for the full list.

### Additional Restrictions on Platform API Tokens

Platform tokens operate with the owner's **current role**, further restricted by their own `read` or `write` scope.
For example, a regular user's `write` token cannot perform administrator-only operations. See [Platform Tokens](#platform-tokens平台-api-令牌) for creation and revocation.

| Condition | Behavior or error |
|---|---|
| Using a `read` or `recoverable` token | Requests are allowed by the effect of the route they match, query included ([ADR 0133](../adr/0133-assistant-and-token-changes-by-effect.md)): a `read` token may GET, HEAD, OPTIONS, `POST /api/v1/mcp`, and previews, probes and tests that change no state (such as `POST /api/v1/evaluate` and `PUT /api/v1/deployments/{id}?dry_run=1`); other requests return `403 PLATFORM_TOKEN_READ_ONLY`. A `recoverable` token may also make recoverable changes; an irreversible request (deleting, uninstalling, upgrading, renting machines, credentials and security settings and so on) returns `403 PLATFORM_TOKEN_RECOVERABLE_ONLY` with `params` `{scope, effect}`. An extension route's write is treated as irreversible. Whether the endpoint supports the HTTP method still depends on the specific route. A GET that hands out an enrollment token (`GET /api/v1/kube/clusters/{uuid}/manifest`, `GET /api/v1/slurm/clusters/{uuid}/setup`) counts as irreversible: whoever holds the token can bring machines into the platform, which no later request undoes, so neither a `read` nor a `recoverable` token gets it. The fields of a list or a detail that carry a credential (a Kubernetes entry's `apply_command` and `verify_command`, a Slurm entry's `setup_command`, `check_command`, `remove_command` and `uninstall_agents_command`, a node detail's `token` and `install_command`) likewise go only to a `write` token and a login session; the other fields are the same. Secrets in a deployment's launch configuration go only to callers who may edit the deployment; see [Secrets in the Launch Configuration](#启动配置里的密钥) |
| Using any platform token to access `/api/v1/platform-tokens`, `auth/activity` or the web terminal (`GET /api/v1/nodes/{uuid}/terminal`) | Returns `403 PLATFORM_TOKEN_NOT_ALLOWED`; these operations require a login session. The terminal refuses a `write` token too |
| The token is unknown or expired, or its owner has been deleted | Returns `401 AUTHENTICATION_REQUIRED` |
| A platform token is presented but the server cannot read the token's or its owner's record right now (for example while the control-plane database changes leader) | Whether the token is valid cannot be told, so the request gets `503 SERVICE_UNAVAILABLE` with `Retry-After: 2`; keep the token and send the request again shortly. The cause is in the server log (`api could not check the platform token`, about one line per 10 seconds of one outage) |

### Public Installation and Health Check Endpoints

The following endpoints are outside `/api/v1` and publicly accessible:

| Path (all use GET) | Purpose |
|---|---|
| `/install.sh` | Agent installation script |
| `/healthz` | Liveness and load balancer health checks; the management endpoint `/api/v1/healthz` still requires authentication |
| `/dl/gpuworks-agent-<os>-<arch>` | Download the agent binary for the specified operating system and architecture |
| `/dl/gpuworks-agent.run` | Offline agent installation package |
| `/dl/gpuworks-agent.run.sha256` | Offline package checksum in `sha256sum` format |

Downloads are served from the node connection listener address. The offline package is a self-extracting sh script that includes the linux-amd64, linux-arm64, and darwin-arm64
agents and `install.sh`. It does not contain a node token. If the server has no embedded agents, the offline package returns 404.

## Error and Response Conventions

### JSON Fields and List Structure

JSON fields use snake_case, such as `node_uuid`, as described in [API Conventions](api-conventions.md).
When returning a collection of objects, elements appear in the `items` field rather than in a top-level array. `total` is the total number of matches after filtering:
without pagination, it equals the length of `items`; with pagination, it may exceed the number of items on the current page.

| List type | Response structure and meaning |
|---|---|
| Unpaginated | `{"items": [...], "total": N}`, returning all matching objects |
| Page-based pagination | Also includes `page` and `page_size`, the current page number and the requested number of items per page, respectively |
| Cursor-based pagination | Returns `{"items": [...]}`; the cursor marks the last position read, and the endpoint determines whether a total is returned |

### Reading Error Responses

Check the HTTP status first, then read `error` (the error description), `code` (a stable error code), and `params` (related values).
Ordinary errors may contain only `error`; do not assume that `code` or `params` is always present.
See [HTTP API Conventions: Errors](api-conventions.md#错误) for examples and general handling. The sections below list only endpoint-specific restrictions and errors.

### Nodes and Deployments: Pages, Filters, and Sorting

The following rules apply to `GET /api/v1/nodes` and `GET /api/v1/deployments`. Both require management authentication and have no request body.
Provide the following optional parameters in the URL query string:

| Parameter | Type | Default and usage |
|---|---|---|
| `page` | Integer | Page numbers start at 1; defaults to 1 when pagination is enabled and this parameter is omitted |
| `page_size` | Integer | 1–200 items per page; defaults to 50 when pagination is enabled |
| `q` | String | No name filtering when omitted; performs a case-insensitive substring match. See the corresponding resource below for matching fields |
| `state` | String | No state restriction when omitted; separate multiple values with commas to match any of them |
| `sort` | String | Newest first when omitted or empty; `sort=<column>` sorts in ascending order, and `sort=-<column>` sorts in descending order. See the corresponding resource below for available columns |

Including either `page` or `page_size` enables pagination, and the response contains `items`, `page`, `page_size`, and `total`.
When both parameters are omitted, all matching objects are returned for convenient scripting and programmatic access; filtering and sorting still apply.
Processing **filters all objects first, sorts them next, and then selects the current page**. Objects with equal sort values remain ordered newest first.

Invalid page numbers or page sizes return `400 LIST_PAGE_INVALID` rather than silently falling back to defaults.
Unknown filter values or sort columns return `400 LIST_FILTER_INVALID`.

`GET /api/v1/inference-templates` uses the same page validation and response structure but **always paginates**, defaulting to page 1 with 50 items per page.
It also has hardware and text filters: `gpu` is the card name, `vendor` is optional, and `cc` and `arch_id` each require `gpu`. These are caller-supplied filter values; they do not attest to hardware detected or verified by the server. Each row carries `master_state`: `present` when one of the registered models its specs' weight sources offer (the rule the deploy form uses for the models it offers) has files in place on a node or in a shared storage, `absent` when such models are registered but none has files in place (a node's cache of a shared storage does not count), and `unregistered` when none is registered. The template detail does not carry it. `GET /api/v1/models` and `GET /api/v1/gpus` also support pagination; see their route entries for parameters.

### Real-Time Event Streams and Response Compression

`GET /api/v1/events` and `GET /api/v1/instances/{uuid}/logs` use SSE, a continuous stream of server-sent events,
with `Content-Type: text/event-stream`. Do not read them as a single JSON response.
`/api/v1/events` only indicates which resources have changed; it does not carry resource objects. After receiving a notification, clients fetch the corresponding resources again.
The `key` of a `deployment`, `instance`, `batch`, `benchmark` or `apikey` event names a tenant's row and goes only to accounts that can read the row: those of the row's tenant, and, for a `deployment` or `instance` of any tenant, those that may take `fleet.read`. Not even a platform administrator gets the `key` of another tenant's `batch`, `benchmark` or `apikey`. Every other account gets the same event with an empty `key`, and with its `reason` only when that is a short word of lower-case letters, `_`, `-` and `:`: it learns which list may have changed, not which row of another tenant did. An event of these kinds that recorded no tenant has an empty `key` for every account: `instance` progress that agents report in batches (`reason` `progress`), and notices sent again after the server restarts. What an account may do is checked again with its sign-in every second, for connections already open too.
Of the other events, `account_state` (whose `key` is `<tenant id>:<account id>`) goes only to accounts of that account's tenant, and `tenant_state` only to accounts of the default tenant; events of platform data (nodes, storages, networks, settings and the like) go unchanged to accounts of the default tenant. An account outside the default tenant gets a `key` and the `reason` as it is only on events of the catalog every tenant shares (`model`, `image`, `inference_template`); `modelfile` events, and a `node` going online or offline (starting `state:`) or its routine status report (`status`), have an empty `key` and keep their `reason` under the short-word rule above; every other event of platform data carries only its name, because the role ceiling keeps that data from it. The `node` event on connecting (`connected`) and the coalesced `status` go out as usual.
Every agent reports its status once a minute, which arrives as a `node` event with `reason` `status`; one stream forwards at most one such event every 5 seconds:
the first in a window goes out at once and the rest collapse into one event, with an empty `key`, at the window's end. Other node changes (going online or offline, scheduling, deletion) are never coalesced.
A new connection first gets a `node` event (`reason` `connected`; during a control-plane cluster leadership term it also carries `since` in RFC3339 UTC for the term's start and `since_reason: "leader_change"`, and for a platform administrator `leader_change`, why this member became the leader: `{at, notice, code, params, message}`, where `at` is when it took over and `notice` is true for an unplanned change at most 24 hours old; the first term after the database process starts has none; a single server omits all of them, see [ADR 0120](../adr/0120-member-local-data-in-a-cluster.md) decision 8) and a `ping`, then a `ping` (`event: ping`, `data: {}`) every 2 seconds. A `ping` names no resource and needs no refetch; it only shows that the connection still delivers. It is a named event rather than an SSE comment because an `EventSource` never hands comments to the page. After a disconnect or a retryable end event, the console reconnects to the new leader within 3 seconds; on a connection that has sent a `ping`, the console treats about 4 seconds without any event as a dead connection (for example after the control-plane address moves to another member, when the old connection neither closes nor delivers), closes it and reconnects at once; a connection that has never sent a `ping` is not judged this way.
`/api/v1/instances/{uuid}/logs` starts with the container's last 200 lines and then follows new output. While the agent of the instance's node is not connected it answers 503 with `Retry-After: 2`; clients wait that many seconds and open it again. Once the node has been recorded offline for more than 2 minutes it answers 409 `NODE_OFFLINE` (`params.node`) without `Retry-After`: clients stop retrying and show the reason.
When the follow ends (other than by the client leaving), the last event of the stream is `event: end` with `data` `{"code", "error", "params"?, "retry"}`: `code` says why, `error` is the English fallback, and `retry` is the server's decision on whether the client should open it again. `LOG_FOLLOW_CONTAINER_STOPPED` (the container is not running) and `LOG_FOLLOW_BROKEN` (the container runs but the runtime's log reader keeps ending right after it starts, `params` with `runtime` and `restarts`; the container's log file is most likely damaged, and only recreating the instance restores it) have `retry` `false`; `LOG_FOLLOW_UNAVAILABLE` (the agent could not open the container's log, `params.runtime`), `LOG_FOLLOW_NO_RUNTIME` (the node has no container runtime configured) and `LOG_STREAM_ENDED` (the agent gave no reason, as an older agent does) have `retry` `true`.

For regular management resource endpoints that return `Content-Type: application/json`, send `Accept-Encoding: gzip` to enable gzip compression.
Event streams, log streams, file transfers, and image transfers remain unchanged. WebSocket upgrades are unaffected.

### How Setting Changes Reach Nodes

Changes to pull credentials, networks and their attachments, node labels, storages (create, edit, node overrides), the orphan cleanup switch or the image catalog return as soon as they are saved, without waiting for the nodes: the server schedules one state update for each affected online node, each node is updated on its own without waiting for the others, changes in quick succession are sent together, and what is sent is the latest state at that time; the image catalog is sent about 250 ms after the first change, with the changes made meanwhile. A successful response means only that the change is saved. A node that cannot receive an update for now does not hold up the others, and gets the complete latest state when it reconnects. Deleting a storage still waits for the online nodes before it returns.

## Auth

| Method | Path | Description | Authentication |
|---|---|---|---|
| POST | `/api/v1/auth/login` | Log in with a username and password and create a persistent session; returns a session-bound JWT and sets an opaque Cookie. For an account with [two-factor authentication](#两步验证) it creates no session and returns the next step and a sign-in ticket | None |
| POST | `/api/v1/auth/login/mfa` | The second step of two-factor sign-in: `{ticket, method?, code, tenant?}`; on success the same answer as a one-step sign-in | None |
| POST | `/api/v1/auth/logout` | Revoke the session associated with the submitted credential and clear the Cookie; repeated logout is idempotent | None |
| GET | `/api/v1/auth/me` | Return the current user and live permissions; does not extend the idle timeout | Management session or platform API token |
| POST | `/api/v1/auth/activity` | Report real activity and extend the idle timeout; no request body; returns 204 on success | Management session |
| POST | `/api/v1/auth/password` | Change the signed-in user's own password; on success all of that user's management sessions end | Management session |
| PUT | `/api/v1/auth/display-name` | Set the current account's own display name: `{display_name}`; returns the same shape as `auth/me`. Open only to an account linked to no external identity | Management session |
| GET | `/api/v1/auth/mfa` | The current account's two-factor authentication: every method the server supports, each with whether it is enrolled, when it was enrolled and last used, and the actions open | Management session |
| POST | `/api/v1/auth/mfa/totp/enrollment` | Start enrolling an authenticator app (TOTP): returns a new secret, the `otpauth://` URI and an enrollment token; nothing is stored yet | Management session |
| POST | `/api/v1/auth/mfa/totp` | Finish the TOTP enrollment: `{token, code, current_password}` | Management session |
| POST | `/api/v1/auth/mfa/{method}/remove` | Remove one method from the current account: `{code, current_password}` | Management session |
| GET | `/api/v1/auth/sign-in-options` | The sign-in page's ways to sign in: `{local_password, password_form, entries:[{source,label,icon,url}], refusal?, return_path?, notice?, tenant?}`; `?tenant=<slug>` gives those of the tenant sign-in page `/t/<slug>/login` | None |
| GET | `/api/v1/auth/sign-in/start?source=<source>` | Start of a sign-in through an identity connector: sets the browser-binding cookie and redirects (302) to the connector's start route | None |
| GET | `/api/v1/auth/complete?ticket=<ticket>` | Redeems the sign-in ticket in the browser that started the sign-in, creates the session and redirects (302) to the console | None (browser-binding cookie) |

### Login Request and Response

`POST /api/v1/auth/login` requires no existing login credentials. Send a JSON request body with `Content-Type: application/json`.
There are no path or query parameters.

| Request field | Type and requirement | Meaning and constraints |
|---|---|---|
| `username` | String, required | Username; leading and trailing whitespace is trimmed for lookup; up to 256 characters; must not contain control characters |
| `password` | String, required | The user's password, validated as provided without trimming whitespace |
| `tenant` | String, optional | The slug of the account's tenant, from the sign-in page's path `/t/<slug>/login`; absent or `""` for the default tenant ([ADR 0136](../adr/0136-tenant-accounts-sign-in-and-compatibility.md) decision 3.1). The account is looked up in that tenant only; a slug no tenant has is answered `401 INVALID_CREDENTIALS`, as a wrong username or password, after hashing the password once as for an unknown username, so neither the answer nor its time tells whether the tenant exists; the throttle counts it against the account under that slug, as for an unknown username |

The request body is limited to 1 MiB and must be a single JSON object, not multiple concatenated JSON values.
Success returns HTTP 200 and sets `gpuworks_session` through `Set-Cookie`. Example response structure:

```json
{
  "token": "<JWT>",
  "user": {"id": 1, "username": "admin", "role": "admin"}
}
```

`token` is the JWT for subsequent requests; `user` contains the user ID, username, and role (`admin` or `user`).
For a complete request example, see [Set the Address and Log In](api-conventions.md#1-设置地址并登录).

`auth/me` returns current user information and the length a new password must have, in the form `{"id":1,"username":"admin","display_name":"","role":"admin","local_admin":true,"can_set_display_name":true,"password_policy":{"min_length":8,"max_length":128},"mfa_methods":[],"tenant":{"id":1,"slug":"default","name":"Default","sign_in_path":"/login"}}`.
`mfa_methods` are the [two-factor](#两步验证) methods the account has enrolled, `[]` for none; always `[]` for a platform API token.
`tenant` is the tenant the account is in, which is the tenant of the session whatever sign-in page it started from; when the console manifest gives `tenant_shown`, the console shows from it, in the account menu, which tenant the caller is signed in to (an installation that has only the default tenant and can create no other shows none). `tenant.sign_in_path` is that tenant's sign-in page (`/login` for the default tenant, `/t/<slug>/login` for any other), where the console returns after signing out.
`display_name` is the account's [display name](#显示名), `""` when it has none. `can_set_display_name` says whether the current request can change its own display name with `PUT /api/v1/auth/display-name`: `true` for a login session of an account linked to no external identity; always `false` for a platform API token. The console offers the entry by it alone.
`local_admin` says whether this request has the plugin host's local administrator floor (see [Installable extensions](../dev/extensions.md#本地管理员兜底)): it is `true` only for a user whose role is `admin`, who is marked a local administrator in the database, and who calls with a login session; a platform API token always reads `false`. It is for display only.
The Cookie is set to `HttpOnly` and `SameSite=Lax` and stores an opaque session credential, not a JWT.
When a request includes both Bearer and Cookie credentials, Bearer takes precedence; an invalid Bearer does not fall back to the Cookie.

An incorrect username or password returns `401 INVALID_CREDENTIALS`; overly frequent login attempts return `429 LOGIN_THROTTLED`.
Wait for the number of seconds specified by the `Retry-After` response header before retrying. Failures count against the account in its tenant: guesses at one tenant's account do not slow another tenant's account of the same name, and the same account's password change (`POST /api/v1/auth/password`) shares the count with its sign-in. An account whose tenant is disabled returns `403 TENANT_DISABLED` (ahead of the account's own state); a disabled account returns `403 USER_DISABLED`; a locked account returns `403 ACCOUNT_LOCKED` (`params.reason`, plus `params.until` when the lock has an end); when
`auth.local_password` in `server.yaml` is `local_admin` and the user is not a local administrator, it returns `403 LOCAL_PASSWORD_DISABLED`
(all of these are judged only after the password checks out, so none tells anyone else about the account's state). For other errors, see [Common HTTP Statuses and Error Codes](api-conventions.md#常见-http-状态与错误码).

### Two-Factor Authentication

An account can enroll second factors ([ADR 0143](../adr/0143-multi-factor-sign-in.md)). The methods the server supports are one list, today only `totp` (an authenticator app, RFC 6238: SHA-1, 6 digits, 30 seconds, one step of tolerance either side); the console renders the methods the server sends and decides nothing itself. Two-factor authentication applies to username and password sign-in only; for sign-in through an identity connector the identity source does the second check.

**Sign-in.** For an account with second factors, `POST /api/v1/auth/login` creates no session and sets no Cookie once the password is right, and returns HTTP 200:

```json
{"next_step": "mfa", "methods": ["totp"], "ticket": "<ticket>", "expires_at": "2026-12-13T08:05:00Z"}
```

This is the next step of the sign-in, not a failure, so it carries no error code. Before `expires_at` the client calls `POST /api/v1/auth/login/mfa`:

| Request field | Type and requirement | Meaning |
|---|---|---|
| `ticket` | string, required | The sign-in ticket the first step returned |
| `code` | string, required | The current code of the chosen method; spaces and hyphens are ignored |
| `method` | string, optional | One of `methods`; absent or `""` is the account's first method |
| `tenant` | string, optional | The tenant slug the first step used; absent for the default tenant |

Success returns the same answer as a one-step sign-in (`token`, `user` and the Cookie). A ticket is valid for 5 minutes and used once, and the server keeps only its hash; each ticket takes at most 5 wrong codes and is void after the fifth, and a change or reset of the account's password voids its pending tickets. An unknown, expired, used or void ticket returns `401 MFA_CHALLENGE_INVALID`, and the sign-in starts again with the password; a wrong code returns `401 MFA_CODE_INVALID{method}`. Each code is accepted once: the same code cannot finish two sign-ins.

Throttling: a right password that still needs its second step does not clear the account's failures, and a wrong code in the second step counts as a failed sign-in like a wrong password (the same `429 LOGIN_THROTTLED`).

**Enrolling and removing.** These routes accept login sessions only (a platform API token gets `403 PLATFORM_TOKEN_NOT_ALLOWED`), make the same origin check as sign-in, and the requests that need the current password share the sign-in throttle with a password change: a right password with a wrong code also counts as a failed sign-in, and only a successful enrollment or removal clears the failures; a password change likewise clears them only when the password is changed.

- `GET /api/v1/auth/mfa` returns `{"methods":[{"method":"totp","enrolled":false,"enrolled_at":null,"last_used_at":null,"can_enroll":true,"can_remove":false}]}`: one item per method the server supports; `can_enroll` and `can_remove` are the actions open now.
- `POST /api/v1/auth/mfa/totp/enrollment` (no body) returns `{secret, otpauth_uri, token, expires_at, digits, period_seconds}`. Show `otpauth_uri` as a QR code for the authenticator app to scan, or type in `secret`. Nothing is stored yet; `token` is valid for 10 minutes. An account that already has one gets `409 MFA_ALREADY_ENROLLED`.
- `POST /api/v1/auth/mfa/totp` with `{token, code, current_password}` finishes the enrollment and returns the same shape as `GET /api/v1/auth/mfa`. A wrong current password returns `400 CURRENT_PASSWORD_INVALID`, a wrong code `400 MFA_CODE_INVALID`, and a `token` that expired or is not this account's `400 MFA_ENROLLMENT_INVALID` (start the enrollment again). Existing sessions are not affected.
- `POST /api/v1/auth/mfa/{method}/remove` with `{code, current_password}` removes the method and returns the same shape as `GET /api/v1/auth/mfa`. An unknown method returns `400 MFA_METHOD_UNKNOWN`; one not enrolled `409 MFA_NOT_ENROLLED`.

When the server has no master secret to seal second factors with, these routes return `503 MFA_UNAVAILABLE`. Recovering from a lost device: `POST /api/v1/users/{id}/mfa/reset` under [Accounts](#accounts账号与外部身份) below; for a local administrator, `gpuworks reset-password` (which also removes all of the account's second factors).

### Signing In Through an Identity Connector

An identity connector is an extension module that integrates the site's identity source (OIDC, SAML, an office platform's OAuth2 and so on); the server still creates accounts and sessions ([ADR 0085](../adr/0085-external-identity-connectors.md)). With no connector installed, `entries` is empty and the sign-in page has password sign-in only.

`GET /api/v1/auth/sign-in-options` needs no sign-in and returns:

```json
{"local_password":"all","password_form":"shown","entries":[{"source":"acme","label":"Acme ID","url":"/api/v1/auth/sign-in/start?source=acme"}],"refusal":{"code":"IDENTITY_USERNAME_TAKEN","params":{"username":"alice"},"message":"another account already has this username"}}
```

| Field | Meaning |
|---|---|
| `local_password` | `auth.local_password` of `server.yaml`: `all`, or `local_admin` (only local administrators sign in with a password; see [Configuration](configuration.md)) |
| `password_form` | How the sign-in page shows the password form: `shown`, or `folded` (when `local_password` is `local_admin` and a connector is available, the form is folded behind "Sign in with a password as a local administrator"), or `hidden` (the sign-in page of a non-default tenant when `local_password` is `local_admin`: local administrators are all in the default tenant, so nobody can use a password on that page) |
| `entries` | The entries available now on this sign-in page: a connector can show its entry only on the sign-in pages of some tenants |
| `entries[].source` | The connector's source name |
| `entries[].label` | The button text, given by the connector and shown as is |
| `entries[].icon` | The icon name the connector gave, returned as is; the field is reserved, and the console does not show it today |
| `entries[].url` | The button's link: the server's sign-in start; on a non-default tenant's sign-in page it carries `&tenant=<slug>` |
| `refusal` | Why this browser's last sign-in through a connector was refused: a product message `{code, params, message}` (like the evaluation endpoints' product messages: `message` is the English fallback, empty for `SERVICE_UNAVAILABLE`, and the console shows localized text from `code` and `params`); absent when there is none. It comes from the refusal cookie (see below), and its code is always one in the table below |
| `return_path` | When the refused sign-in started on a tenant's sign-in page and the connector's callback sent the browser to `/login`, the path of that page (`/t/<slug>/login`): the sign-in page goes there to show the refusal. Given only to a request without `?tenant=`, together with `refusal` |
| `tenant` | With `?tenant=<slug>`, the tenant this sign-in page signs in to, `{slug, name}`; the default tenant's `/login` (no parameter) has no such field, and neither has `?tenant=default` on an installation that has only the default tenant and can create no other (where the console manifest gives no `tenant_shown`). A slug no tenant has (an empty one included) returns `404 TENANT_NOT_FOUND` (`params.slug`), and the parameter given more than once returns `400 FIELD_INVALID`. Only someone who knows a slug sees the tenant's name; there is no list of tenants. Connector entries appear on every tenant's sign-in page by default, and a sign-in through a connector lands in the tenant its sign-in ticket names, whatever the page (ADR 0136 decision 4) |
| `notice` | When `local_password` is `local_admin` and no connector is available now, why nobody but the local administrators can sign in, for the sign-in page to say: `{code:"IDENTITY_SOURCES_UNAVAILABLE", message}` when connectors offer entries that are not available now (their feature is locked or hidden), `{code:"IDENTITY_SOURCES_NOT_CONFIGURED", message}` when no connector offers one on this sign-in page at all; absent otherwise |

A connector whose feature is locked or hidden is not listed in `entries`. The sign-in page renders only this answer: whether the password form is shown or folded, and what refusal is shown, are the server's to decide; parameters in the address bar have no effect.

How one sign-in goes:

1. The browser opens `GET /api/v1/auth/sign-in/start?source=<source>`. The server makes a random browser binding, writes it with the source name into a one-time cookie (`HttpOnly`, `SameSite=Lax`, 10 minutes, path `/api/v1/auth`; `Secure` as for the session cookie) and redirects (302) to the connector's start route, with the query parameter `handle`: derived from the source and the binding, and impossible to turn back into the binding. An unknown or unavailable source also goes through the refusal cookie with a 302 to `/login` (see below), and the sign-in page shows `IDENTITY_SOURCE_UNAVAILABLE`, with `params.source` when an extension of this server offers a sign-in entry for the source; it never redirects anywhere else. Started from a tenant's sign-in page, the URL also has `tenant=<slug>`: the slug goes into the binding cookie and to the connector in the query parameter `tenant`, as a hint only, and the session is in the ticket's tenant; a slug no tenant has (or the parameter given more than once) is refused with `IDENTITY_SOURCE_UNAVAILABLE` too. Without `tenant` it is the same as starting from `/login`, and a sign-in can start from a link even when the connector's entry is not on a sign-in page.
2. The connector takes the browser to the identity source and checks the result when it comes back; the server then issues a one-time ticket bound to `handle` (valid for 60 seconds, redeemable once, stored only as a hash) and redirects (302) the browser to `GET /api/v1/auth/complete?ticket=<ticket>`. When the connector's sign-in is refused (for example `IDENTITY_NOT_PROVISIONED`), the server sends the browser straight to the sign-in page with the refusal.
3. `/api/v1/auth/complete` first checks that sign-in through the source is still available, then redeems the ticket: it only checks that the ticket matches the binding cookie the browser brings (the ticket must have been issued for the source the browser started with), and looks at neither `Origin` nor `Sec-Fetch-Site` (this request, returning through the identity source, is cross-site by nature). When they match and the account is enabled, it creates the session, writes the session cookie and redirects (302) to `/`; the binding cookie is cleared either way.

Every ticket presented is spent: whether or not redemption succeeds, and whether or not the request brought a binding cookie, a well-formed one, or a source still available, the ticket it carries is deleted, so once tried in another browser it cannot be tried again. When two requests redeem one ticket at once, only one succeeds.

When a sign-in is refused, the server writes a one-time refusal cookie `gpuworks_sign_in_refusal` (attributes as for the binding cookie, 60 seconds; its content is the code and params, signed with a key derived from the master key for this purpose alone) and redirects (302) to the sign-in page the sign-in started on, with no parameters: `/login`, or a tenant's `/t/<slug>/login`. A refusal in a connector's callback always goes to `/login` first, and `return_path` then takes the browser back to the tenant's sign-in page, once: after that page has asked for its options, opening `/login` stays on `/login`. The sign-in page shows it from `refusal` of `sign-in-options`: reading does not clear it; the next `sign-in/start`, or any successful sign-in, does. A cookie with a bad signature, past its time or with a code outside the table below counts as none. These are the only refusals the sign-in page can show; any other cause is logged on the server and shown as `SERVICE_UNAVAILABLE`:

| Code | When |
|---|---|
| `IDENTITY_TICKET_INVALID` | The ticket does not exist, expired, was used, was not issued for the source this browser started with, or does not match this browser's binding (for example, the redemption link was opened in another browser) |
| `IDENTITY_SOURCE_UNAVAILABLE` | Sign-in through the source is not available when the sign-in starts, or became unavailable after the ticket was issued (no extension offers a sign-in through it, or its feature is locked or hidden); `params.source` when the source has a sign-in entry |
| `TENANT_DISABLED` | The tenant being signed in to is disabled; someone without an account gets none created in it |
| `USER_DISABLED` | The account is disabled |
| `ACCOUNT_LOCKED` | The account is locked (`params.reason` is `admin`, `policy` or `security`, plus `params.until` when the lock has an end) |
| `IDENTITY_NOT_PROVISIONED` | No account is linked to the external identity, and none is created for it now: `auth.external.provision` is `existing`, or the connector completed the sign-in without provisioning (for example while its feature is read-only, see [ADR 0135](../adr/0135-account-display-name-and-sign-in-without-provisioning.md)) |
| `IDENTITY_USERNAME_TAKEN` | The username of the account the connector would create is taken (`params.username`) |
| `IDENTITY_SIGN_IN_FAILED` | The identity source did not confirm the sign-in: it refused, or what came back did not check out (`params.source`, `params.label`; the text uses `label`) |
| `SERVICE_UNAVAILABLE` | The server could not complete the sign-in (for example, a database read or write failed); the error is in the server log, and starting the sign-in again is enough |

All three routes are limited per client address, then `429 TOO_MANY_REQUESTS` with `Retry-After`. `sign-in/start` and `complete` follow the rules of an extension's `public` route (60 a minute per address per route with bursts of 30). `sign-in-options` allows 1200 a minute per address with bursts of 600: all the browsers of a company often arrive through one NAT address, thousands of people open the sign-in page at almost the same time at the start of the day, and each opening reads it once; the answer is read from memory and touches no database, so the wide budget lets no one take up anything. Redemption first looks the ticket up on a read-only connection, so an unknown ticket never takes the single writer connection.

While the whole server is limited, these three routes, and a connector's start and callback routes marked `SignIn`, keep working: they are signing in. A module's other `public` routes follow their method (see [ADR 0088](../adr/0088-extension-public-routes-under-a-platform-limit.md)).

### Change Password

`POST /api/v1/auth/password` changes only the signed-in user's own password. It accepts only a login session (a platform API token returns `403 PLATFORM_TOKEN_NOT_ALLOWED`) and applies the same origin checks as login.

| Request field | Type and requirement | Meaning |
|---|---|---|
| `current_password` | String, required | The current password, verified as is |
| `new_password` | String, required | The new password; it must meet the [administrator password rules](security.md#管理员密码) |

Success returns `200 {"status":"password_changed"}` and clears the current Cookie: all of the user's management sessions, this one included, end, and the user signs in again with the new password. If `initial-credentials` in the data directory records this user, the server tries to delete it; a failure is only logged as a warning.

Both passwords are checked in the same request, and every error returns 400:

| Case | Error code | Notes |
|---|---|---|
| The current password is wrong | `CURRENT_PASSWORD_INVALID` | When the new password is also rejected, `params.new_password` holds its error code |
| The new password's length is out of range | `PASSWORD_LENGTH` | `params.min` and `params.max` are the bounds |
| The new password is a common weak password, a repetition or a sequence | `PASSWORD_GUESSABLE` | |
| The new password has control characters or is not valid UTF-8 | `PASSWORD_CHARACTERS` | |
| The new password is the current one | `PASSWORD_UNCHANGED` | Judged only when the current password is right |

Checking the current password shares the login throttle (counted per source address and the username in the account's tenant); too many attempts return `429 LOGIN_THROTTLED` with `Retry-After`. A right current password clears the account's failures only when the password is changed, not when the new password breaks the policy or equals the current one.

### When Sessions Expire

By default, a session expires after 24 hours without real activity and lasts no more than 7 days from login. The Cookie expiration uses the latter absolute deadline.
Both time limits are configurable; see [Management Session Configuration](configuration.md#管理会话). The JWT in the login response has its own 24-hour validity period
and must also be associated with a valid session. An unexpired JWT alone does not mean the login is still valid.

| Situation | Result |
|---|---|
| Calling `auth/me` or passive polling | Does not extend the idle timeout |
| Performing management write requests through a login session, or calling `auth/activity` to report real activity | Extends the idle timeout but not the absolute deadline measured from login |
| Password change or reset (console or `reset-password`) | Revokes the user's management sessions and invalidates associated JWTs; does not revoke platform API tokens or API keys |
| The account is disabled (`POST /api/v1/users/{id}/disable`) | Deletes all of the user's management sessions at once; sign-in, platform tokens and inference API keys are refused (`USER_DISABLED`); the data and keys are kept and work again once the account is enabled |
| The tenant is disabled (`POST /api/v1/tenants/{id}/disable`) | Deletes all of the tenant's management sessions at once; its accounts' sign-in, platform tokens and inference API keys are refused (`TENANT_DISABLED`), the tokens and keys on other members within a minute; the accounts, data and keys are kept and work again once the tenant is enabled |
| The account is locked (`POST /api/v1/users/{id}/lock`) | Deletes all of the user's management sessions at once; sign-in and platform tokens are refused (`ACCOUNT_LOCKED`), while inference API keys keep working; sign-in works again once it is unlocked or the lock ends |
| Logout | Revokes the session associated with the submitted credential, invalidates associated JWTs, and clears the Cookie; repeated logout still succeeds |
| A JWT not bound to a session before the upgrade, or an old Cookie | Requires logging in again |

Platform API tokens authenticate independently according to their own scope and validity period; `auth/activity` does not extend them.

### Login Endpoint Errors and Origin Checks

An invalid session returns `401 AUTHENTICATION_REQUIRED`; unavailable session storage returns 503.
Login, logout, and management write requests using login sessions check the request origin; cross-origin requests return `403 MANAGEMENT_ORIGIN_REJECTED`.

## Accounts (Accounts and External Identities)

The only account is the administrator created at installation by default. Administrators list accounts here, disable and enable them, lock and unlock them, revoke all of an account's API keys, and maintain the links from an account to an outside identity source
([ADR 0085](../adr/0085-external-identity-connectors.md), [ADR 0100](../adr/0100-account-and-tenant-states.md)); an identity connector (DingTalk, for example) finds the account by its link at sign-in, and it can neither create an administrator nor disable, lock or change one.

| Method | Path | Description | Authentication |
|---|---|---|---|
| GET | `/api/v1/users` | Every account of the tenant (a platform administrator may name one with `?tenant_id=`), disabled and locked ones included: `{items:[{id,username,display_name,role,local_admin,disabled,disabled_at,state,lock,api_keys_active,api_keys_usable,mfa_methods,actions,created_at,updated_at}], total}`; the fields are described in [the account's state fields](#账号的状态字段) below. With `page` or `page_size` (1 to 200 per page, 50 by default) it returns only that page in id order: `{items, page, page_size, total}`, where `total` is the tenant's number of accounts; without either it returns every account of the tenant (kept for scripts), and a console should read it page by page; `q` and `state` are not taken (`400 LIST_FILTER_INVALID`) | Administrator login session |
| POST | `/api/v1/users` | Create a member account in the tenant: `{username, password?, display_name?}`. `username` is unique within the tenant; a `password`, when given, is its local password, and without one the account has none and signs in only through an external identity linked to it later. It is always a member: the administrator role is given only by `grant-admin`. Returns 201 with the account | Administrator login session |
| POST | `/api/v1/users/{id}/password` | An administrator sets another account's password: `{password}`, checked against the password rules; the account's sessions are deleted, its platform tokens and API keys are kept. It cannot change one's own password (`409 OWN_PASSWORD_RESET`; change your own with `POST /api/v1/auth/password`) or a local administrator's (`409 LOCAL_ADMIN_PASSWORD_RESET{id}`; the local administrator changes its own, or an operator resets it on the server with `gpuworks reset-password`). Returns the updated account | Administrator login session |
| POST | `/api/v1/users/{id}/grant-admin` | Make the account an administrator of its tenant, without a body; an administrator is returned as it is. Returns the updated account | Administrator login session |
| POST | `/api/v1/users/{id}/revoke-admin` | Make the account a member, without a body; a member is returned as it is. Returns the updated account | Administrator login session |
| POST | `/api/v1/users/{id}/disable` | Disables the account: deletes all of its sessions, and sign-in, platform tokens and inference API keys are refused. Returns the updated account | Administrator login session |
| PUT | `/api/v1/users/{id}/display-name` | Sets the account's [display name](#显示名): `{display_name}`, `""` clears it. Administrators and accounts linked to an external identity can be changed too. Returns the updated account | Administrator login session |
| POST | `/api/v1/users/{id}/enable` | Enables the account; its data and keys work again, and a lock stays. Returns the updated account | Administrator login session |
| POST | `/api/v1/users/{id}/lock` | Locks the account: `{reason, until?}`, where `reason` is `admin`, `policy` or `security` and `until` (RFC 3339, optional) is when it unlocks by itself. Deletes all of its sessions; sign-in and platform tokens are refused with `ACCOUNT_LOCKED`, while inference API keys keep working. Locking a locked account replaces the reason and the end and keeps the time the lock started. Returns the updated account | Administrator login session |
| POST | `/api/v1/users/{id}/unlock` | Unlocks the account; an account that is not locked is returned as it is, and a disable stays. Returns the updated account | Administrator login session |
| POST | `/api/v1/users/{id}/mfa/reset` | Removes every [two-factor](#两步验证) method of another account (when it lost its device), no request body; deletes all of the account's sessions, and its next sign-in uses the password alone. An account without one is returned as it is. Not for your own (`409 OWN_MFA_RESET`; use `POST /api/v1/auth/mfa/{method}/remove`) nor a local administrator's (`409 LOCAL_ADMIN_MFA_RESET{id}`; an operator uses `gpuworks reset-password` on the server). Returns the updated account | Administrator login session |
| POST | `/api/v1/users/{id}/revoke-api-keys` | Revokes every unrevoked API key of the account in one transaction: `{revoked, user}`, where `revoked` is how many were revoked and `user` the updated account | Administrator login session |
| GET | `/api/v1/users/{id}/identities` | The account's links to outside identity sources: `{items:[{id,source,subject,created_at,last_sign_in_at}], total}` | Administrator login session |
| POST | `/api/v1/users/{id}/identities` | Adds a link: `{source, subject}`; returns 201 and the link | Administrator login session |
| DELETE | `/api/v1/users/{id}/identities/{identityID}` | Removes one of the account's links; returns 204 | Administrator login session |

- These routes accept login sessions only: a platform API token returns `403 PLATFORM_TOKEN_NOT_ALLOWED`, and a member returns `403 ADMINISTRATOR_REQUIRED`.
- A missing account (or an id that is not a positive integer) returns `404 USER_NOT_FOUND`; a missing link, or one that belongs to another account, returns `404 EXTERNAL_IDENTITY_NOT_FOUND`.
- `source` is the identity connector's source name and must match `[a-z][a-z0-9_]{1,31}`; `subject` is the identity source's immutable id, 1 to 256 bytes. A violation returns `400 EXTERNAL_IDENTITY_INVALID`, and a pair that is already linked returns `409 EXTERNAL_IDENTITY_TAKEN`.
- While the whole server is limited (read-only or locked), disabling an account and removing a link still work: they only take access away. Enabling an account and adding a link give access and are refused as changes (`403 PLATFORM_READ_ONLY` / `PLATFORM_LOCKED`).
- A missing account, an id that is not a positive integer, or an account of another tenant returns `404 USER_NOT_FOUND` from `lock`, `unlock`, `revoke-api-keys`, `display-name`, `password`, `grant-admin` and `revoke-admin`.
- Tenants ([ADR 0136](../adr/0136-tenant-accounts-sign-in-and-compatibility.md) decisions 1 and 2): every one of these routes acts on the accounts of one tenant, the caller's own without a parameter. A platform administrator may add `?tenant_id=<id>` to read and write that tenant's accounts without changing its own tenant; a value that is not exactly one positive integer without leading zeros (at most 4294967295) returns `404 TENANT_NOT_FOUND` without params, and such an integer that names no tenant returns it with `{tenant_id}`. Any other caller that adds the parameter gets `403 ACTION_NOT_ALLOWED{action}` (`action` is the route's action, `users.read` or `users.manage`), even when it names the caller's own tenant.
- Roles: the default tenant's administrators are the platform administrators, so no account of the default tenant (the local administrator included) changes role through `grant-admin` or `revoke-admin`; whoever calls, they return `409 PLATFORM_ADMIN_ROLE_FIXED{id}`. Other tenants have no administrator floor: the last tenant administrator may be revoked, and a platform administrator grants again. Role and the disabled and locked states are independent, so a disabled or locked account may change role. A role change applies at once in this process to the account's platform tokens and API keys, and on other members when their caches expire (platform tokens 1 minute, API keys 5 minutes); sessions read the database on every request, so the next request has the new role. `can_grant_admin` and `can_revoke_admin` in `actions` say which change is open now; both are `false` in the default tenant.
- Input of account creation and password setting: `username` is text of 1 to 64 characters without surrounding white space and without control or invisible characters, else `400 USERNAME_INVALID{max}`; a username the tenant already has returns `409 IDENTITY_USERNAME_TAKEN{username}`; a password outside the rules returns the same `400 PASSWORD_LENGTH` and related codes as a password change; a display name outside its rule returns `400 DISPLAY_NAME_INVALID`. Where only local administrators sign in with a password (`auth.local_password: local_admin`), creating an account with a `password` and setting a password return `409 LOCAL_PASSWORD_DISABLED` (before the account is read); creating one without a password still works. Setting a password refuses in this order: one's own account `OWN_PASSWORD_RESET`, a missing account `USER_NOT_FOUND`, a local administrator `LOCAL_ADMIN_PASSWORD_RESET`, and only then the password rules.
- A lock's input: a `reason` outside `admin`, `policy` and `security` (an omitted one included) returns `400 STATE_REASON_INVALID{reason}`; an `until` that is not after now returns `400 ACCOUNT_LOCK_UNTIL_INVALID{until}`; the input is checked before the account.
- While the whole server is limited, locking an account, revoking all of its keys and `revoke-admin` still work (they only take access away); unlocking, `grant-admin`, creating an account and setting a password give access and are refused as changes. Setting a display name (the administrator's and the account's own) is refused as a change. While only growth is refused, creating an account, setting a password, `grant-admin` and `revoke-admin` are served: an account takes no resources.
- The last local administrator who can sign in (an administrator whose `local_admin` is true, enabled and not locked now) can be neither disabled nor locked; that returns `403 LAST_LOCAL_ADMIN`. The platform keeps one account that can sign in while the identity source is unreachable, and this also keeps an administrator from shutting themselves out. A lock with `until` counts until it ends; a local administrator who already cannot sign in is not on this floor. Disabling or locking an ordinary administrator or a member is unrestricted.
- Disabling takes effect at once in this process; other cluster members refuse the user's inference API keys within 5 seconds (a cached key's owner is read again every 5 seconds; while a member cannot read the database, within 30 seconds: it answers 503, as temporarily unavailable, for a key it could not re-read successfully for 30 seconds), and its platform tokens at the latest when their cache (1 minute) expires. Sessions are read from the database per request, so they end at once everywhere. Locking deletes the sessions at once too; platform tokens are refused at once in this process and at the latest after 1 minute on other members; a lock leaves the API keys alone. Revoking all keys takes effect at once in this process and on other members within 5 seconds as well (30 seconds while a member cannot read the database).
- Whether a lock has ended is judged on read, never written: once `until` has passed, the account reads as not locked, `lock` is `null`, and no event is sent; the expired lock stays on the row until the next lock or unlock.
- Lock and disable are independent: an account can be locked and disabled at once, and is then refused as disabled; unlocking a disabled account leaves it disabled; enabling a locked account leaves it locked.
- A password sign-in to a locked account returns `403 ACCOUNT_LOCKED` after the password matched, with the params `reason` and, when set, `until`; a sign-in through an identity source shows the same code on the sign-in page. Its platform tokens return the same `403 ACCOUNT_LOCKED`; its existing sessions read as gone (`401 AUTHENTICATION_REQUIRED`).
- Disabling does not interrupt work already running: a [batch](#batches批处理任务) submitted with the account's key before it was disabled still sends its requests, while new requests and new batches are refused.
- A link is looked up only by `(source, subject)`, never matched automatically by username or email; linking an existing account to an external identity is done explicitly by an administrator here.

### The account's state fields

The server computes an account's state; the console shows it as it is:

| Field | Meaning |
|---|---|
| `display_name` | The account's [display name](#显示名), `""` when it has none |
| `state` | `enabled`, `locked` or `disabled`; an account that is disabled and locked is `disabled` |
| `lock` | The lock in force `{reason, locked_at, until}` (also given on a disabled account); `null` when there is none or it has ended; an `until` of `null` means until it is unlocked |
| `api_keys_active` | The number of the account's unrevoked API keys |
| `api_keys_usable` | Whether those keys can call the gateway now: `true` for a locked account (a lock does not cut off keys), `false` for a disabled one |
| `mfa_methods` | The [two-factor](#两步验证) methods the account has enrolled, `[]` for none |
| `actions` | The actions open now `{can_lock, can_unlock, can_disable, can_enable, can_revoke_api_keys, can_grant_admin, can_revoke_admin, can_reset_mfa}`: `can_reset_mfa` is true when the account has two-factor methods and is not a local administrator; `can_lock` and `can_disable` already count the last local administrator's floor, and a locked account can be locked again (with another reason or end); `can_unlock` is true while a lock is in force; `can_revoke_api_keys` is true while `api_keys_active` is above 0; `can_grant_admin` is true on a member and `can_revoke_admin` on an administrator, and both are `false` in the default tenant. They look at the account only, not at whether the whole server is limited (while it is, unlocking and enabling are refused as changes, see above) |

When credentials may have leaked, a lock does not stop whoever holds an API key: disable the account, or revoke its keys.

```json
{"id":2,"username":"member","display_name":"","role":"user","local_admin":false,"disabled":false,"disabled_at":null,"state":"locked","lock":{"reason":"security","locked_at":"2026-11-05T12:00:00Z","until":"2099-01-01T19:04:05Z"},"api_keys_active":2,"api_keys_usable":true,"mfa_methods":[],"actions":{"can_lock":true,"can_unlock":true,"can_disable":true,"can_enable":false,"can_revoke_api_keys":true,"can_grant_admin":false,"can_revoke_admin":false,"can_reset_mfa":false},"created_at":"2026-11-01T08:00:00Z","updated_at":"2026-11-02T09:00:00Z"}
```

### Display names

A display name is an optional, human-readable name on an account ([ADR 0135](../adr/0135-account-display-name-and-sign-in-without-provisioning.md)). It is not unique and is never used to sign in, find or link an account; wherever the console calls an account by it, the username can be seen too.

- The body is `{"display_name":"…"}`; an unknown field returns 400. Surrounding white space is removed first; what is left must be valid UTF-8 of at most 128 characters without control characters, otherwise (an omitted or `null` `display_name` included) the answer is `400 DISPLAY_NAME_INVALID` with the param `max` (128). Empty after the white space is removed clears it. The input is checked before the account.
- Three sources write it: an administrator with `PUT /api/v1/users/{id}/display-name`; an identity connector from the identity source's profile when it creates an account and at directory sync (never an administrator's, see [installable extensions](../dev/extensions.md#身份连接器)); an account linked to no external identity changes its own with `PUT /api/v1/auth/display-name`.
- An account linked to an external identity that changes its own display name gets `403 DISPLAY_NAME_SET_BY_IDENTITY_SOURCE`: the identity source decides it, and the next sync would write over it; an administrator can still change it.
- Each change writes an `account changed` log line with `action` `display_name`, without the new or the old value.

## Tenants (Tenants)

A platform administrator creates tenants here, reads them, renames them, and disables and enables them ([ADR 0136](../adr/0136-tenant-accounts-sign-in-and-compatibility.md) decision 11, [ADR 0100](../adr/0100-account-and-tenant-states.md) decision 5); while no extension sets a tenant capacity no tenant can be created, and existing tenants are unaffected (see below). All six routes take the action `tenants.manage` (platform scope, administrator level), so only a platform administrator calls them: a member of the default tenant gets `403 ADMINISTRATOR_REQUIRED`, and a caller of another tenant (its administrators included) gets `403 ACTION_NOT_ALLOWED{action}`, so a tenant's own administrator cannot enable its tenant. Tenants are never deleted.

| Method | Path | Description | Authentication |
|---|---|---|---|
| GET | `/api/v1/tenants` | Every tenant in id order (the default tenant first): `{items:[tenant], total, actions:{can_create}, create_refusal}`. With `page` or `page_size` (1 to 200 a page, 50 by default) only that page: `{items, page, page_size, total, actions, create_refusal}`; `q` and `state` are not taken (`400 LIST_FILTER_INVALID`) | Administrator login session |
| POST | `/api/v1/tenants` | Create a tenant: `{slug, name, admin?: {username, password?, display_name?}}`. With `admin`, the same transaction creates that account by the rules of `POST /api/v1/users` and makes it the new tenant's administrator; when any step is refused, nothing is created. Returns 201 with the tenant and `admin` (the account created, with the fields of the account list; `null` when none was asked for) | Administrator login session |
| GET | `/api/v1/tenants/{id}` | Read one tenant | Administrator login session |
| PATCH | `/api/v1/tenants/{id}` | Rename a tenant: `{name}`. Only `name` changes; `slug` never does once the tenant exists. The same name writes nothing. Returns the tenant as it is now | Administrator login session |
| POST | `/api/v1/tenants/{id}/disable` | Disable a tenant: `{reason}`, where `reason` is `admin`, `policy` or `security`. Returns the tenant as it is now; a disabled tenant is returned as it is, keeping the first disable's reason and time, and nothing is written. What it does is under [Disabling and enabling a tenant](#停用与启用租户) below | Administrator login session |
| POST | `/api/v1/tenants/{id}/enable` | Enable a tenant, without a body. Returns the tenant as it is now; an enabled tenant is returned as it is and nothing is written | Administrator login session |

The tenant's fields:

| Field | Meaning |
|---|---|
| `id` | The tenant id; the default tenant's is 1 |
| `slug` | Its name in the sign-in path; it never changes |
| `name` | Its display name |
| `state` | `enabled` or `disabled` |
| `disable` | While disabled, `{reason, disabled_at}`: the reason (`admin`, `policy` or `security`) and when it was disabled (UTC); `null` while enabled |
| `created_at` | When the tenant was created (UTC) |
| `sign_in_path` | The page where the tenant's users sign in: `/login` for the default tenant, `/t/<slug>/login` for another |
| `actions` | What can be done now: `{can_rename, can_disable, can_enable}`; `can_disable` is `true` for an enabled tenant other than the default one; `can_enable` is `true` for a disabled tenant; while the server is limited (read-only or locked) `can_rename` and `can_enable` are `false`, and `can_disable` is unaffected |

The list's `actions.can_create` says whether `POST /api/v1/tenants` would create a tenant now; when it would not, `create_refusal` is the refusal it would answer, `{code, params?, message}`, and otherwise `null`. The console shows the refusal before anything is submitted.

How many tenants can be created is decided by the tenant capacity an extension pushes (ADR 0136 decision 11.4). While no extension sets a tenant capacity only the default tenant is allowed: creating a tenant answers `409 TENANT_CAPACITY_NOT_SET` (no parameters), and existing tenants are not affected; at a capacity an extension set it answers 409 with the extension's notice as code and parameters. While the server (on a cluster, the leader) has just started serving and has not read the capacity in force back yet, creating a tenant answers `503 TENANT_CAPACITY_NOT_READ` with `Retry-After: 1`, and the list's `create_refusal` is the same.

```json
{"code":"TENANT_CAPACITY_NOT_SET","error":"a new tenant cannot be created: no extension sets a tenant capacity"}
```

```json
{"items":[{"id":1,"slug":"default","name":"Default","state":"enabled","disable":null,"created_at":"2026-12-10T08:00:00Z","sign_in_path":"/login","actions":{"can_rename":true,"can_disable":false,"can_enable":false}},{"id":2,"slug":"acme","name":"Acme","state":"enabled","disable":null,"created_at":"2026-12-10T09:30:00Z","sign_in_path":"/t/acme/login","actions":{"can_rename":true,"can_disable":true,"can_enable":false}}],"page":1,"page_size":50,"total":2,"actions":{"can_create":true},"create_refusal":null}
```

- A `slug` is 2 to 32 characters of `a-z`, `0-9` and `-`, starting with a letter and not ending with `-`; otherwise `400 TENANT_SLUG_INVALID{min, max}`. A slug another tenant has (`default` is the default tenant's) returns `409 TENANT_SLUG_TAKEN{slug}`. A `name`, trimmed, is not empty, at most 128 characters and free of control characters; otherwise `400 TENANT_NAME_INVALID{max}` (on creation and rename alike, and for a rename without `name`). The slug is checked first, then the name, then the administrator, whose refusals are those of `POST /api/v1/users` (`USERNAME_INVALID`, `DISPLAY_NAME_INVALID`, `PASSWORD_LENGTH` and the like); where only local administrators sign in with a password, an `admin.password` returns `409 LOCAL_PASSWORD_DISABLED`.
- A missing tenant, or an id that is not a positive integer, returns `404 TENANT_NOT_FOUND` (with `tenant_id` when the id is a number).
- How many tenants can be created is the tenant capacity a module compiled into the server pushes ([installable extensions](../dev/extensions.md#租户容量)): it counts every tenant, the default one included, and a creation past it returns `409` with the pushing side's notice as code and params. Lowering the capacity below the tenants there are touches none of them; it only stops new ones. While no extension sets a tenant capacity only the default tenant is allowed, and creating a tenant answers `409 TENANT_CAPACITY_NOT_SET` (see above).
- While the whole server is limited to read-only or locked, creating and renaming a tenant are refused as changes (`403 PLATFORM_READ_ONLY` or `PLATFORM_LOCKED`, or the limiting side's notice), and the list's `create_refusal` is that refusal; a limit that refuses only growth serves both: a tenant holds no resources.
- Before answering 201, creating a tenant raises the tenancy records of this member's `ux.db` and `stats.db` to the version of the database's `tenancy` marker ([upgrade and compatibility](../how-to/upgrade-and-compatibility.md)); when that fails it answers 500, the tenant already exists, and the next start raises them from the marker; so after a 500 from creating a tenant, read the tenant list again instead of resending the request (a resend answers 409 `TENANT_SLUG_TAKEN`). The other members of a cluster raise theirs at their own next start.
- Every creation, rename, disable and enable logs a `tenant changed` line: `action` (`create`, `rename`, `disable` or `enable`), `actor_user_id` and `tenant_id`, with `slug` on a creation and `admin_user_id` when it created an administrator.

### Disabling and enabling a tenant

A disabled tenant refuses every credential of its accounts and starts no new work, while what runs keeps running ([ADR 0100](../adr/0100-account-and-tenant-states.md) decisions 5 and 7). The accounts' own rows are not written: once the tenant is enabled, each account is in the state it had, and a disabled or locked one is still disabled or locked. A disable's answer:

```json
{"id":2,"slug":"acme","name":"Acme","state":"disabled","disable":{"reason":"policy","disabled_at":"2026-12-13T10:00:00Z"},"created_at":"2026-12-10T09:30:00Z","sign_in_path":"/t/acme/login","actions":{"can_rename":true,"can_disable":false,"can_enable":true}}
```

- A `reason` other than `admin`, `policy` or `security` (an omitted one included) returns `400 STATE_REASON_INVALID{reason}`; a body key the route does not take returns 400. The default tenant cannot be disabled: `409 TENANT_DEFAULT_PROTECTED`. A missing tenant returns `404 TENANT_NOT_FOUND`.
- **Credentials.** The disable deletes all of the tenant's management sessions in the same transaction. After it, its accounts' password sign-in (with the right password; a wrong one is still `401 INVALID_CREDENTIALS`), new sessions, sign-in through an identity connector and ticket redemption, and platform tokens return `403 TENANT_DISABLED`, ahead of the account's own `USER_DISABLED` and `ACCOUNT_LOCKED`; an inference API key returns `403 TENANT_DISABLED` on the gateway routes and `403 tenant_disabled` on Files and Batches ([OpenAI-compatible gateway](openai-gateway.md#认证)).
- **When it takes effect.** Sign-in, creating a session, ticket redemption and every new-work write below read the tenant's row in their own transaction, so they take effect at once on every member. Platform tokens, inference API keys and existing sessions are checked against each member's in-memory snapshot of the disabled tenants: the member that writes a disable or enable rebuilds it at once, and the other members read it again every minute, so in a cluster a disable or enable written through another member reaches this member within one minute (the sessions were deleted with the disable, so within that minute only platform tokens and API keys can still be answered). When the snapshot cannot be read, another tenant's key returns 503 (retry), never valid; the default tenant never reads it. A tenant created after the snapshot was read is enabled: every tenant is created enabled, and only a disable puts one into the snapshot. A PD role's added units also read the snapshot, so they may be accepted before a disable written through another member arrives; the controller then holds the accepted units waiting, as under "Placement" below, and never places them.
- **New work.** These writes return `409 TENANT_DISABLED` for a disabled tenant and write nothing: creating or cloning a deployment, starting a stopped one, adding replicas (`PUT /api/v1/deployments/{id}/replicas`, a PD role's added units, scheduled replica counts), waking (by hand, on a schedule and a waiting wake), an edit that starts, wakes, or adds replicas or units, moving a unit to another node included (`PUT /api/v1/deployments/{id}`), a restart (`POST /api/v1/deployments/{id}/restart`, one replica's `POST /api/v1/instances/{uuid}/restart`, and an edit that restarts the replicas, whose replacements could not be placed), creating a batch (in the console; `/v1/batches` returns `409 tenant_disabled`) and creating an evaluation run. Writes that reduce are served: stopping, sleeping, fewer replicas, deleting. A scheduled action refused this way records `SCHEDULE_ACTION_FAILED` with `reason_code` `TENANT_DISABLED`; a waiting wake records no failure and keeps waiting, until the tenant is enabled again or the wait times out. Batches already created run to the end, but when their target deployment sleeps the wake is refused, so the batch waits until its completion window ends. Evaluations differ: their new work is starting one, and a queued run starts only at admission, so a queued evaluation run that has not started fails before it starts, with `BENCHMARK_CREDENTIAL_EXPIRED` and `reason` `tenant_disabled`, whether or not it goes through the gateway. A started run that loads an instance directly runs to the end; one that loads through the gateway uses this tenant's key, so its later requests are refused by the gateway.
- **Placement.** The controller places no replica of a disabled tenant: a replica to be placed waits with the scheduling reason `tenant_disabled` and is checked again about every minute. So a disabled tenant's replicas lost to a node failure are not replaced until the tenant is enabled again; when a node is drained, its replacement replica waits the same way, and the old replica stays where it is and keeps running; a rolling restart under way when the tenant is disabled stops, takes no further replica down, and goes on once the tenant is enabled again; a deployment whose partition changed keeps its old generation running, replaced once the tenant is enabled again. Enabling queues the tenant's deployments in the controller at once, and the waiting replicas are placed.
- **Under a server limit.** Disabling takes access away and is served while the server is read-only or locked; enabling gives it back and is refused as a change (`403 PLATFORM_READ_ONLY` or `PLATFORM_LOCKED`, or the limiting side's notice), and `can_enable` is then `false`; a limit that refuses only growth serves an enable.
- **Events.** After the commit, a disable publishes a `management-session` event for each session it deleted (`reason` `tenant-disabled`) and then a `tenant_state` event (`key` the tenant id, `reason` `disabled`); an enable publishes `tenant_state` (`enabled`). A repeated request that changes no state publishes nothing. The event stream sends `tenant_state` only to accounts of the default tenant.

## Nodes (Node Connection)

| Method | Path | Description | Authentication |
|---|---|---|---|
| GET | `/api/v1/agent/connect` | WS upgrade entry point for persistent agent connections | Node token (not a management JWT) |
| GET | `/install.sh` | curl\|sh installation script | None |
| GET | `/api/v1/healthz` | Health check (control plane): the body of `/healthz`. A control-plane cluster member adds its own answers `live`, `business_ready`, `schedulable` and `entry_candidate` (booleans; while `/api/v1/readyz` answers 503 because the proof is inside its readiness margin, the member route to the leader is down or the clock is skewed, `business_ready` and `entry_candidate` are false), once it has refused business `business_refusals` (the count per refusal code since the process started), and with a member certificate `certificate_expires_at` (the earliest expiry of the certificates the member presents, RFC 3339, see [ADR 0119](../adr/0119-member-certificate-renewal.md)), on a member that does not lead and has measured its clock `clock_offset` (the median of this member's clock minus the leader's `offset_ms`, its error bound `uncertainty_ms`, the reference `leader`, the `state` `ok`, `warn` or `closed`, and `measured_at`, see [ADR 0109](../adr/0109-member-serving-state.md) decision 12), and while a storage stall warning stands `storage_stalls` (the `code` and its parameters `tier`, `recorded_tier`, `election_timeout_ms`, `threshold_ms`, `log_write_max_ms`, `loop_late_max_ms`, `over_minutes` and `window_minutes`, with `suggested_tier` and `steps` for the first code and `limit_ms` for the third, and `since`, when it began, see [ADR 0125](../adr/0125-storage-stalls-against-the-election-timeout.md)), once data directory headroom is sampled `storage_headroom` (`level` `ok`, `low` or `critical`, `available_bytes`, `total_bytes`, `required_bytes`, `critical_bytes`, `sampled_at`, and the `member_storage_headroom` diagnostics `check`, see [ADR 0109](../adr/0109-member-serving-state.md) decision 7), and while the trust-root digests are behind `material_digests` (the `code` `CLUSTER_MATERIAL_DIGESTS_BEHIND` or `CLUSTER_MATERIAL_DIGESTS_STALE`, its parameters `oldest_age_ms`, `warn_ms`, `limit_ms`, `entries`, `bytes` and `read_bytes_per_s`, and `since`, when it began, see [ADR 0109](../adr/0109-member-serving-state.md) decision 10), once any material-proof renewal has exceeded the tier's slow-renewal budget S `proof_renewals` (`slow_count`, `tier`, `slow_renewal_ms`, `last_total_ms`, `last_ready`, `last_failure_stage`, stage breakdown `last_stages` and `last_observed_at`, see [ADR 0109](../adr/0109-member-serving-state.md) decision 10), while data-tier materials have missing or unstable files `materials` (`missing`, `material_unstable`, see [ADR 0148](../adr/0148-data-materials-degrade-trust-roots-close.md) decision 6), and on the leader while embedded catalog replay waits for all confirmed members to match its build `catalog_replay` (`state`, `reason`, `build`, `seeded_build`, `total_members`, `matching_members`, `mismatched_members`, `unanswered_members`, `since`, see [ADR 0151](../adr/0151-start-steps-in-a-cluster.md) decisions 1–2), with `Cache-Control: no-store`; whether the client accepts gzip does not change these fields | JWT |
| GET | `/api/v1/readyz` | Business readiness check (no login required, for load balancers and the cluster entry): 200 with the fixed body `{"status":"ready"}` when ready; 503 while the business database cannot be read or the member has not opened business (a setting whose stored value cannot be read does not count: it is reported only by `GET /api/v1/settings` and by the readers of that setting), and in a control-plane cluster also while a member that does not lead has its route to the leader judged down (refusal code `leader_unreachable`) or its clock differs from the leader's by more than 30 s (refusal code `clock_skew`, product code `CLUSTER_CLOCK_SKEW`, reopening once back within 5 s), or while its data is superseded by a restore of the cluster, having seen a higher generation of the same cluster (refusal code `cluster_data_superseded`, product code `CLUSTER_DATA_SUPERSEDED`, without `Retry-After`, until the process stops); the response carries no settings, identities or counts | None |
| GET | `/api/v1/entry-proof` | Entry proof (no login required, answered on every listener even while member business is closed): validates `nonce` (16–64 hex chars; 400 `ENTRY_PROOF_NONCE_INVALID` otherwise). Cluster members return their ed25519 SPKI public key, cluster generation, readiness verdict, and signature (never the certificate); single servers return an HMAC under a random startup key. Rate limited to 50/s (burst 100) per source and 500/s total (429 with `Retry-After: 1`); checker nonces pre-registered over the member channel bypass rate limits | None |
| GET | `/api/v1/peer-transfers` | Peer transfer observations for this management-server process. Optional single `transfer_id`; returns effective relay policy, active relay count, bandwidth waiting count, cumulative results, and bounded runtime observations. Missing observations return an empty list; unavailable capability returns 503, invalid filters 400. Counters measure inner TLS stream bytes, not verified file progress. During a control-plane cluster leadership term, also includes `since` (RFC3339 UTC start of the term) and `since_reason: "leader_change"`, omitted on a single server ([ADR 0120](../adr/0120-member-local-data-in-a-cluster.md) decision 8). | JWT |
| GET | `/healthz` | Health check (no login required, for liveness/load balancing): 200 while the process runs, with the JSON body `{"status":"ok","version":…,"edition":…,"nodes":…,"sessions":…}`, where `nodes` and `sessions` are the number of nodes and of agent connections. The node count is waited for at most 1 second; when it cannot be read (a database error or stall) the answer does not wait and is still 200, with `status`, `version` and `edition` only, never a count of 0. A control-plane cluster member whose business is closed (not open yet, its material eligibility proof lapsed, inside a cluster upgrade window, its business withdrawn, or closed after the request came in) gives the same answer: the two counts are read by the business service, and the member does not give them. Whether business is ready is `/api/v1/readyz` | None |
| GET | `/api/v1/engines?target_vendor=amd` | Engine parameter dictionary for a target vendor. Omitting `target_vendor` returns the general profile. Unknown vendors return 400. When an engine returns `image_dependent: true`, pass the resolved `image` reference and set `pd=true` for PD deployments. Only image-dependent profiles read the catalog. These reads require `images.read` and return 403 `ACTION_NOT_ALLOWED` if denied. On Ascend, only a non-PD deployment with explicit memory support on a CANN vLLM system image receives `kv_offloading_size`. Unsupported tiers and dependent keys are omitted from `param_specs`, `quick_form_keys` and `param_dict`. The options for `kv_offload_backend` match `kv_backends` and the selector is omitted if empty. The AMD profile describes implementation scope without certifying a particular GPU or ROCm version | JWT |
| GET | `/api/v1/accelerator-vendors` | The accelerator vendor dictionary, given by each vendor's definition and independent of the nodes in the cluster: each item has `id`, `brand`, `frameworks` (the image frameworks that belong to the vendor), `runtimes` (the runtime drivers its cards carry workloads on; empty means found and monitored only), `features` (the platform features offered on its cards), and an optional `partition_backend` (the dGPU backend). The console takes the vendors' order, names and frameworks from it | JWT |
| GET | `/api/v1/nodes` | List nodes; paginate with `page`/`page_size` and filter by `q`/`state`/`label` (see “Error and Response Conventions”); `source=` filters by where nodes came from, comma-separated values being alternatives: `provider:<external platform account id>` is the nodes that joined through that account (on one of its instances, or through a cluster connected from it), `cluster:<cluster entry uuid>` the nodes that joined through that cluster, and `manual` the nodes added by hand; an account or cluster that does not exist matches no node, and a value of no known form answers 400 `LIST_FILTER_INVALID`; a paged response also carries `sources`, the sources there are to choose from across every node (whatever the filters), each `{value,provider_name?,provider_kind?,cluster_name?,nodes}` where `value` is the filter value above, accounts first, then clusters, then `manual`, an account's `nodes` taking in its clusters' nodes; each item's `source` is the external platform the node joined through, `{resource,provider_id?,provider_name?,provider_kind?,cluster_uuid?,cluster_name?}` (`resource` is `vm`, `container`, `host`, `kubernetes` or `slurm`, or an empty string when the resource cannot be told (the account's kind connects several kinds of instance and the instance does not say which it is, or the kind is unknown), the field still being present; a cluster connected on its own has no `provider_*`; a node added by hand has no `source`); when the server cannot read where nodes came from, each item carries `source_unknown: true` instead, with no `source` (so it is not taken for a node added by hand; the field is omitted otherwise), a paged response's `sources` is an empty array, and a request with `source=` answers 500; nodes connected from a Kubernetes cluster carry the system labels `gpuworks.ai/kubernetes-cluster` and `gpuworks.ai/kubernetes-node` (see “Node Labels: Written and Generated”), and `cordon_reason` is `kube_unschedulable` while Kubernetes has them cordoned | JWT |
| GET | `/api/v1/nodes/facets` | Filter options and node count distributions; the `q`, `state`, and `label` query parameters are the same as for the node list. Returns distributions of user labels, system labels, and GPU models (including reported `arch_id`); see [Node List](#节点列表的筛选与返回字段) | JWT |
| GET | `/api/v1/dashboard/summary` | Dashboard summary: node counts by state and hardware totals, deployment counts by state, and capacity grouped by vendor and label (`label_key`; uses the most common key when omitted or when no node has that key); also current GPU metrics, card occupancy and tasks in flight, see [Dashboard summary](#仪表盘汇总的返回字段) | JWT |
| GET | `/api/v1/dashboard/attention` | The overview's "needs attention": one item `{code,count,list,filter,objects?}` per kind of thing to handle; the server counts and filters the list with one predicate, see [Needs attention](#需要关注) | JWT |
| POST | `/api/v1/nodes` | Create a node awaiting connection and return the installation command and token; see [Connection Parameters for Node Creation](#创建节点的连接参数) for all fields and conditions | JWT(admin) |
| GET | `/api/v1/agent/rejects` | Recent rejected connection attempts (in-memory ring); during a control-plane cluster leadership term, also includes `since` (RFC3339 UTC start of the term) and `since_reason: "leader_change"`, omitted on a single server ([ADR 0120](../adr/0120-member-local-data-in-a-cluster.md) decision 8) | JWT |
| GET | `/api/v1/agent/upgrade-errors` | Recent agent upgrade failures | JWT |
| POST | `/api/v1/agent-upgrades/preview` | Preview eligibility and target for all or selected nodes | JWT(admin) |
| POST | `/api/v1/agent-upgrades` | Create a run using the preview UUID snapshot, target, manifest fingerprint, and idempotency key | JWT(admin) |
| GET | `/api/v1/agent-upgrades/summary` | Read the running server’s Agent target version, group counts and the active batch ID. The eligible total `align` is the sum of `upgrade` (older Agent), `downgrade` (newer Agent) and `different_build` (unknown order). The `check` count covers online Agents currently unavailable for upgrade. Offline Agents are counted separately in `offline`. Paged node queries accept `align`, its three eligible groups, `check`, or `all` for `agent_upgrade` before pagination and return the fleet-wide `agent_fleet`, per-row `agent_eligibility`, and `agent_version_change` on eligible rows | JWT |
| GET | `/api/v1/agent-upgrades` | List paginated runs and the queued item that refuses a new run, `blocked_by_item` | JWT |
| GET | `/api/v1/agent-upgrades/{id}` | Read run progress, counts, and the platform's upgrade `slots` | JWT |
| GET | `/api/v1/agent-upgrades/{id}/items` | Read paginated node outcomes, optionally filtered by state; queued nodes of a running run carry `wait` | JWT |
| POST | `/api/v1/agent-upgrades/{id}/stop` | Cancel queued nodes and keep observing the active node | JWT(admin) |
| POST | `/api/v1/agent-upgrades/{id}/continue-preview` | Preview remaining nodes from a paused run | JWT(admin) |
| POST | `/api/v1/agent-upgrades/{id}/items/{uuid}/release` | Record an administrator's finding and mark a node whose outcome is unknown as verified ahead of time (optional: the system settles it when the node reconnects, and the batch no longer pauses for it) | JWT(admin) |
| POST | `/api/v1/nodes/precheck` | Check the host environment and bidirectional connectivity required for SSH connection; see [SSH Checks and Installation](#ssh-检查与安装) for address rules | JWT(admin) |
| POST | `/api/v1/nodes/install` | Install the agent through SSH; connection parameters are the same as for node creation. Use `no_systemd` to select the Linux background execution mode. See [SSH Checks and Installation](#ssh-检查与安装) for conflicts and replacement conditions | JWT(admin) |
| GET | `/api/v1/nodes/{uuid}` | Node details (including the GPU list; an administrator's login session and `write` token also get `token` and `install_command`; the node token is the agent's identity) | JWT |
| GET | `/api/v1/nodes/{uuid}/fs` | Browse the node filesystem (for registering local models) | JWT |
| POST | `/api/v1/nodes/{uuid}/doctor` | Trigger the node self-check RPC. Each of `checks[]` has `stage`, `status` (`pass`/`warn`/`fail`/`skip`/`na`) and `code` (UPPER_SNAKE); an agent finding also carries `finding` (`id`, `status`, `code`, evidence and recheck command); `summary` is the most serious status among them | JWT |
| POST | `/api/v1/nodes/{uuid}/connection-diagnostics` | Read Agent runtime observations over existing ctrl without SSH; also saved URL, optional SSH and public-entry history. Empty body or `{}`, no recovery/address changes; see [Node Connection Diagnostics](#节点连接诊断) | JWT(admin) |
| POST | `/api/v1/nodes/{uuid}/upgrade` | Trigger a remote agent upgrade; a Kubernetes node upgrades in place like any node (its agent runs from the node's state directory and declares `upgrade.kube_binary`); one that could not start from the state directory (noexec, say) does not declare it, and the upgrade marks it `kubernetes` and skips it | JWT |
| PUT | `/api/v1/nodes/{uuid}/scheduling` | Set `scheduling` to `cordoned`, `draining`, or `schedulable` and return the node; invalid values return 400 `FIELD_INVALID`. See [Node Scheduling and Accelerator Switching](#节点调度与加速卡切换) for the effects of each state | JWT |
| PUT | `/api/v1/nodes/{uuid}/gpus/scheduling` | Set whether one card takes new deployments: `{"pcie_bdf":"0000:3f:00.0","scheduling":"stopped"}` (a card without a PCI address is named by `uuid`). `stopped` disables scheduling and `schedulable` enables it. Both persist until an administrator changes the decision, across reports and server restarts, with no expiry. Health and outside use remain visible; cards without an explicit decision still follow automatic verdicts. Returns the node (with its cards); a card's `scheduling_stopped` and `scheduling_allowed` give its state and `scheduling_actions` what may be done now; a card an extension holds also carries `scheduling_held_by` (the extension's source) and `scheduling_hold` (the extension's `{code, params, message}`), see "Extension-held cards" below. Invalid values or no card named: 400 `FIELD_INVALID`; unknown node or card: 404; making a passed-through or driverless card schedulable: 409 `CARD_NOT_OWNED`; making a card an extension holds schedulable: 409 with the extension's `code` and `params` (`CARD_SCHEDULING_HELD` when it gives no code); making a card schedulable on a node whose runtime does not carry its vendor: 409 `ACCELERATOR_RUNTIME_UNSUPPORTED` (params `vendor`, `os`, `arch`, `runtime`, `required_os`, `required_arch`, `required_runtime`) or `ACCELERATOR_RUNTIME_UNREPORTED` (the node has not reported all runtime facts); such a card's `schedulable` is false, its `scheduling_actions` is empty and `runtime_refusal` says why | JWT |
| GET | `/api/v1/nodes/{uuid}/health-checks` | The current state of each check on each of the node's cards, as a table (read from server memory, never reaching the agent): `checks` are the columns (only checks that apply to some card, with their period in seconds), `cards[].cells[]` the cells (`status` is `pass`/`warn`/`fail`/`skip`/`na`, `code` a finding code or the code for why a check was not run, such as `CARD_CHECK_NOT_RUN_YET` before its first run; `checked_at`, `duration_ms`, `stale`), and `cards[].worst` (the most serious of `fail`, `warn`, `skip`, `pass`, `na`), `cards[].can_recheck` and `summary` (cells per status) are computed by the server. An older agent's lower-case codes and old state words are converted when the server reads them. `?pcie_bdf=` (or `uuid=`) narrows it to one card. Before the node has reported, `cards` is empty and `reports` false; offline, the last known states are given and marked `stale`. Optional `notice` is the server-computed `{code, level}` explanation; `level` is `info` or `warning`. Codes are `CARD_CHECKS_OFFLINE`, `CARD_CHECKS_UNSUPPORTED`, `CARD_CHECKS_WAITING`, `CARD_CHECKS_STALE`, `CARD_CHECKS_PASSTHROUGH`, `CARD_CHECKS_NO_DRIVER`, `CARD_CHECKS_HELD_ELSEWHERE`, `CARD_CHECKS_NO_USABLE_CARDS`, or `CARD_CHECKS_NO_CARDS`; the field is omitted when checks can be displayed normally. `reports` only says the current snapshot contains checks for host-owned cards; it does not identify Agent capability. When the node is online and its report is current, the selected cards' ownership takes precedence; if none can be checked by the host, missing Agent capability does not prompt an upgrade. During a control-plane cluster leadership term, also includes `since` (RFC3339 UTC start of the term) and `since_reason: "leader_change"`, omitted on a single server ([ADR 0120](../adr/0120-member-local-data-in-a-cluster.md) decision 8). | JWT |
| GET | `/api/v1/nodes/{uuid}/health-checks/detail?pcie_bdf=&check=` | The last run of one check on one card (`last`; `last_ran` too when `last` was skipped; `last_problem` when an earlier run found a problem; each run has `status`, `code`, `at`, `duration_ms`, a `probe` command to recheck it, and `evidence`), fetched from the agent over RPC; the agent answers from memory and runs nothing. Concurrent requests for the same cell make one call and its answer is reused for 5 seconds; at most 2 requests per node and 16 in all are in flight, beyond which it answers 429 (with `Retry-After`). Missing card or unknown check: 400 `FIELD_INVALID`; node offline: 409 `NODE_OFFLINE`; agent too old: 409 `CARD_CHECKS_UNSUPPORTED` (neither calls the agent) | JWT |
| GET | `/api/v1/nodes/{uuid}/health-records` | The node's failure records (a stretch in which a check warned or failed): ongoing ones first, then the newest; filtered by `?pcie_bdf=` (or `uuid=`) and `?check=`, paged with `page`/`page_size` (50 per page by default). Each has `card_ident`, the `card_index`/`card_name`/`pcie_bdf` of a card still on the node (`removed` is true for one that is gone), `check`, `status` (`warn`/`fail`), `code`, `started_at`, `ended_at` (absent while ongoing), `last_seen_at`, `duration_seconds`, `count`, `flapping`, `ongoing`, `first_evidence` and `latest_evidence`; `retention_days` is how long records are kept (30) | JWT |
| POST | `/api/v1/nodes/{uuid}/gpus/recheck` | Run the runtime check on one card now: `{"pcie_bdf":"0000:3f:00.0"}` (or `uuid`). The answer is recorded on the card like the periodic check's, so its state follows at the next report; returns the runtime check's detail as `health-checks/detail` does (`last.status` is `skip`, with `last.code` saying why, when the card is serving, used outside the platform, the host cannot be asked right now, or another runtime check on the node is in progress, such as this card's re-check with a wider budget after a timeout, whose answer comes with the next report). Errors as above | JWT |
| GET | `/api/v1/nodes/{uuid}/replicas` | Instances still running on the node and how eviction handles them: `{"scheduling", "items": [{"instance", "deployment_id", "deployment", "state", "kind"}]}`. `kind` is `pool` (moves to another node), `pinned` (the deployment is pinned only to this node and waits), or `named` (a multi-node or PD rank: a drain starts a replacement on another node first and switches over once it runs, waiting if there is no node to go to; only forced eviction removes it immediately); stopped and failed instances are excluded. While draining, rows may also include `drain_reason` (latest structured scheduling feedback), `drain_reason_at`, `drain_message` (the English message of the latest failed attempt on another node), and `drain_failure` (that attempt's structured failure reason, shaped like an instance's `runtime_failure`; absent for older attempts). These are existing observations, not a new persisted drain state; use the timestamp to distinguish historical feedback. The optional top-level `drain_offline` indicates that the agent is currently disconnected, so retirement and container removal cannot be confirmed; it clears after reconnection. | JWT |
| POST | `/api/v1/nodes/{uuid}/evict` | Force eviction: immediately remove every replica on the node without waiting for replacements (the replica's leader drains, followed by its followers). Replicas are recreated wherever placement is possible, without counting toward retries; returns `{"evicted": [leader UUID…]}` (202). Returns 409 `NODE_SCHEDULABLE` if the node is still schedulable | JWT |
| PUT | `/api/v1/nodes/{uuid}/labels` | Replace node labels (key/value; an empty object clears them). Keys must not use the platform-reserved `gpuworks.ai/` namespace or its subdomains | JWT |
| PATCH | `/api/v1/nodes/{uuid}/name` | Set the node display name with a string `name`. Send `{"name":""}` to clear it. A missing or `null` `name` returns 400 `FIELD_INVALID` and leaves the name unchanged | JWT |
| PATCH | `/api/v1/nodes/{uuid}/accelerator` | Select the accelerator vendor managed on the node: `{"accelerator":"auto"}`; also accepts `nvidia`, `ascend`, `hygon`, `ppu`, or `amd`. On success, restarts the agent and returns the node; see [Node Scheduling and Accelerator Switching](#节点调度与加速卡切换) for restrictions | JWT |
| GET | `/api/v1/nodes/{uuid}/pull-proxy` | The proxy used by the node: `proxy` (the first proxy entry that selects it, in the same form as an item in `/pull/proxies`; `null` when no entry selects it, in which case the node agent uses its own environment) and `runtime`: the runtime type. Docker nodes also include the proxy actually used by dockerd, whether it matches the entry (`applied`; when the node has no proxy, compares systemd's currently loaded `configured_*` configuration with actual values), live-restore, whether `daemon.json` also configures a proxy, and the agent's privileges (`root` / `sudo` / `none`) | JWT |
| GET | `/api/v1/nodes/{uuid}/network` | Removed: 410 `SETTING_REMOVED` (`route` points to `/api/v1/pull/proxies`). Node proxies and site addresses are configured by node labels in pull settings (`/nodes/{uuid}/pull-proxy` identifies the entry used by the node) | JWT |
| PUT | `/api/v1/nodes/{uuid}/network` | Removed: 410 `SETTING_REMOVED`, as above | JWT(admin) |
| POST | `/api/v1/nodes/{uuid}/runtime/restart` | Restart the node's dockerd to apply the proxy, executed by the agent (requires root or passwordless sudo); failures return `RUNTIME_RESTART_FAILED`. If dockerd does not have live-restore enabled, the node's containers also stop | JWT(admin) |
| GET | `/api/v1/nodes/{uuid}/networks` | Networks resolved for each role on the node (NIC/IP/HCA/hints), the management network (address, NAT, disabled roles), reported NICs, RDMA port inventory (including send/receive rates over the last two minutes), and accelerator network port inventory (`accelerator_ports`) | JWT |
| GET | `/api/v1/nodes/{uuid}/ssh` | View the node's SSH credential configuration (without plaintext keys) | JWT |
| PUT | `/api/v1/nodes/{uuid}/ssh` | Write the node's SSH credentials (for offline recovery) | JWT(admin) |
| DELETE | `/api/v1/nodes/{uuid}/ssh` | Delete the node's SSH credentials | JWT(admin) |
| PUT | `/api/v1/nodes/{uuid}/server-url` | Change the node's recorded management node address, see [below](#修改管理节点接入地址) | JWT(admin) |
| PUT | `/api/v1/nodes/{uuid}/server-dial-address` | Change the address of a node the server dials, see [below](#修改-server-发起连接节点的地址) | JWT(admin) |
| POST | `/api/v1/nodes/{uuid}/recovery/probe` | Manually trigger one recovery probe for an offline node; when it does nothing, `skipped_code` (`RECOVERY_SKIPPED_*`) says why, and on failure `error_code` is the same code recorded on the node; `skipped_reason` and `error` are the English text | JWT(admin) |
| POST | `/api/v1/nodes/{uuid}/token/regenerate` | Regenerate the node token (disconnects the current connection) | JWT(admin) |
| DELETE | `/api/v1/nodes/{uuid}` | By default, uninstall the agent using saved SSH credentials (Kubernetes nodes are not uninstalled: the agent belongs to the cluster's DaemonSet and re-enrolls as long as the DaemonSet still selects the node), delete the record after confirming completion, and return `{"status":"deleted","agent_uninstalled":true}`. If no SSH credentials are saved, return 409 `NODE_DELETE_SSH_REQUIRED`, retain the node, and suggest configuring SSH and retrying, or manually uninstalling the agent before using `?force=true`. If uninstallation is not confirmed, return 409 `NODE_UNINSTALL_UNCONFIRMED`, retain the node and SSH credentials, and suggest fixing SSH and retrying, or manually uninstalling before force removal. Explicitly specifying `?force=true` skips uninstallation, deletes only the record, and returns `agent_uninstalled:false`. When deployments use the node (an instance on it, or the node among their nodes), both modes return 409 `NODE_IN_USE` before uninstalling anything; `params.deployments` lists each `{id, name, state, instances}`, and `count` is how many of them are the caller's tenant's (the list holds at most 20); nodes are shared by every tenant, so only the caller's tenant's deployments are named, and other tenants' deployments that use the node are only counted, in `other_tenants` (absent when there are none), and `deployment_count` is how many there are in every tenant (the params are described in [Refusals of Something Still in Use](api-conventions.md#仍被使用的拒绝)). `deletable_with_deployments` tells whether the caller may delete them together with the node: they are all stopped with no instance record left, and all in the caller's tenant or the caller is a platform administrator; then `?delete_stopped_deployments=true` deletes those deployments (other tenants' included) and the node in one transaction, and any still running, or other tenants' deployments the caller may not delete, refuse the whole deletion, deleting nothing; instances on the node that belong to no deployment return 409 `NODE_DELETE_HAS_INSTANCES` (`instance_count`); the node's own instance rows only waiting to be removed are not counted (they go with the node). A refusal that comes only after the SSH uninstall finished, because a deployment named the node meanwhile, also carries `agent_uninstalled: true`; the node stays, and a retry with `force=true` removes it. A non-boolean force value or repeated parameter returns 400; a nonexistent node returns 404 | JWT |
| GET | `/api/v1/events` | SSE change event stream (during a cluster leadership term, the initial `node` `connected` frame carries `since` and `since_reason: "leader_change"`, and for a platform administrator the reason `leader_change`, omitted on a single server) | JWT |

### Bulk Agent Upgrades

An administrator first posts the platform-wide scope to `/api/v1/agent-upgrades/preview`, independently of node list filters and pagination:

```json
{"scope":"all"}
```

Alternatively, submit `{"node_uuids":["node-a"]}`. The preview returns the complete `node_uuids` snapshot, `target_version`, `manifest_fingerprint`, per-node eligibility in `nodes`, eligibility `counts`, and `blocked_by_item`: while another run still has queued nodes (a paused run included), it is that run's first queued node (`run_id`, `node_uuid`, `name`, with `reason` `active_run`), and creating returns 409 `AGENT_UPGRADE_ACTIVE`; upgrades holding slots do not refuse a new run. Reuse that snapshot and target in the create request:

```json
{
  "node_uuids": ["node-a", "node-b"],
  "expected_target_version": "v0.6.0",
  "expected_manifest_fingerprint": "<preview.manifest_fingerprint>",
  "idempotency_key": "<client-generated-unique-key>"
}
```


The preview’s `target_build` and the update API’s `server.current_build` share running-build metadata: `version`, `kind` (`stable`, `prerelease`, `development`, `unknown`), and, when available, `commit`, `built_at`, `build_channel`, `published_version`, and `published_at`. Build time describes the running binary, not a remote candidate. Published fields require the version, full commit, and build time to match a verified signed index. Agent previews read only the existing update-check cache and do not make new outbound requests; local artifact previews remain available when a source is unavailable or no record matches.

Success returns 202 and a run object with `id`, `state`, `counts`, and `slots`. The run object no longer has `blocked_by_item` (the queued item that refuses a new run is the top-level `blocked_by_item` of the run list and the preview). `slots` is the platform's upgrade slots: `limit` is how many upgrades may hold a slot at once (a server constant, 8), and `in_use` how many do (upgrades in flight, plus unknown outcomes within 5 minutes of their timeout), shared by single-node upgrades and runs. Among node outcomes, only the queued nodes of a running run (not paused, stopped or interrupted) carry `wait`, one reason per node in this order of precedence: `own_attempt_held` (the node's previous upgrade, in run `run_id`, still holds a slot), `first_node_pending` (no node of the run is confirmed on the target yet, so it upgrades one node first; it names the node being upgraded, or no node when none is in flight), `conflicts_with` (it serves a deployment with the slot holder that `run_id`, `node_uuid` and `name` name, and the two are never upgraded together; of several, the one that started earliest), and `slots_full` (every slot is held). A queued node the next pass would start has no `wait`. For example `{"code":"conflicts_with","run_id":47,"node_uuid":"node-a","name":"gpu-a"}`. An identical request with the same idempotency key returns the original run. A changed request, target, or artifact returns 409 and requires another preview. `GET /agent-upgrades` and `GET /agent-upgrades/{id}/items` support `page` and `page_size`; items also accept a single `state` filter. `processed` includes all terminal outcomes and does not mean `succeeded`; `unconfirmed` is an unknown outcome: it holds its own slot for 5 minutes after the timeout while the other slots go on; when the run's 2 most recently settled nodes both end with an unknown outcome, the run pauses with `pause_reason` `repeated_unknown_outcome` (`artifact_unavailable` when the package is missing). While Agent upgrades hold slots or a run still has queued nodes, the server upgrade endpoints answer 409: `SERVER_UPGRADE_WAITS_FOR_AGENT` (`params.count` is how many upgrades hold slots; `params.node` is the one whose slot is released last and `params.run_id` its run; `params.minutes` the most minutes left to wait) or `SERVER_UPGRADE_WAITS_FOR_AGENT_BATCH` (`params.run_id`, `params.queued`).

Stopping cancels the nodes that have not started: queued ones, and those still draining requests before their upgrade was sent; the nodes already sent their upgrade are observed until they settle. To continue, call `continue-preview`, then create a new run with `source_run_id` pointing to the original run; cancellation of the original queue and creation of the new run are atomic. An administrator may post `{"note":"处理依据"}` to `items/{uuid}/release` to mark a node whose outcome is unknown as verified ahead of time; success returns 204. The original result remains and verification is audited separately. Management identities can read results; bulk writes require an administrator and reject read-only platform tokens. The existing single-node route retains its permissions, adds `run_id` to its 202 response, and shares the execution slots with runs. For workflow and workload impact, see [Upgrade the Agent](../how-to/upgrade-and-compatibility.md#升级-agent).

### Node List Filters and Response Fields

`GET /api/v1/nodes` and `/api/v1/nodes/facets` explicitly read the latest committed node and GPU facts and refresh the shared fleet snapshot. Changes committed through an external database connection do not wait for snapshot expiry. Uncommitted changes remain invisible, and long write transactions do not block these reads. Background monitoring and controllers keep the fleet snapshot's report window.

`q` matches node names, hostnames, and UUIDs. `state` indicates only the agent connection state: `online`, `offline`, or `connecting`;
accelerator problems do not change it. Sortable columns are `name`, `state`, `agent_version`, `gpu_count`, `cpu_cores`, `mem_total`, and `created_at`.

Node objects always return `has_gpu`: `true` means the observed inventory contains accelerators (including passed-through, driverless, or faulty cards), `false` means the latest successful probe confirmed no cards, and `null` means no inventory report has arrived or an empty inventory came from a failed probe. A failed probe retains previously observed card presence; connection state does not affect this field. `gpu_count` counts only cards owned by the node, so it can be smaller than the `gpus` hardware inventory.

With pagination, node objects omit `topology` (topology) and `path_usage` (path usage); see `GET /api/v1/nodes/{uuid}` carries `container_resource_limits`, whether the node can enforce inference container CPU and memory limits (ADR 0121), read from the agent's live connection and not stored: `status` is `supported` (the agent declared `launch.resource_limits`), `unsupported` (`code` is the reason the agent reported, `RESOURCE_LIMITS_RUNTIME_UNSUPPORTED` or `RESOURCE_LIMITS_CGROUP_UNAVAILABLE`, with the node's runtime in `params.runtime`, or `AGENT_UPGRADE_REQUIRED` for an agent too old to report one) or `unknown` (the node is offline). A deployment with limits is not placed on an `unsupported` node. The node list does not carry the field.

`GET /api/v1/nodes/{uuid}` for details.
Paginated responses also include two fields unaffected by filters: `all`, the total number of nodes, and `labels`, user labels across all nodes, in the form `[{"key", "values"}]`.

Filter by labels using `label=key=value`, which can be repeated. Multiple values for the same key use OR; different keys use AND,
following the same matching rules as deployment placement conditions.
Keys starting with `gpuworks.ai/` match system labels, such as `gpuworks.ai/vendor=nvidia` and `gpuworks.ai/gpu-model=A100`;
other keys match user labels. Unknown system keys or invalid values return `400 LIST_FILTER_INVALID`.

`GET /api/v1/nodes/facets` returns **filter options and corresponding node counts** and accepts the same `q`, `state`, and `label` parameters.
Deployment forms and placement condition editors can use it directly to generate options and counts without first reading all nodes. The response includes:

| Content | Meaning |
|---|---|
| Matching node count | Total number of nodes that satisfy the current filters |
| User label values and system label values | Each value includes the number of nodes carrying it; system labels include server-provided display text and exclude the node's own `gpuworks.ai/node` label |
| GPU model | `vendor`, `name`, and `cc` describe the vendor, name, and compute capability; reported `arch_id` is included and distinct architectures are counted separately; `model` corresponds to the value of the `gpuworks.ai/gpu-model` system label |
| Count and GPU memory for each GPU model | Node count, plus `cards` (card count) and `memory_bytes` (maximum GPU memory per card) |

### Dashboard Summary Response Fields

Every count in `GET /api/v1/dashboard/summary` is computed by the server; the dashboard only displays it. Besides the node counts and capacity groups, the main fields are:

| Field | Meaning |
|---|---|
| `current_metrics.vram_used_bytes`, `current_metrics.vram_total_bytes` | VRAM used and total of the online nodes' own cards, summed only over cards with a sample of both in the last two minutes, so their ratio is the VRAM utilization; both are `null` when no card has both |
| `deployments.running`, `warming`, `sleeping`, `pending`, `other` | Deployments bucketed by effective state; each deployment is in exactly one bucket and they add up to `total`. `warming` is pulling an image or starting, `sleeping` is asleep or going to sleep as a whole, `pending` is waiting for a placement, and `other` includes partially ready (`partial`) PD deployments as well as stopped, failed, or offline deployments |
| `cards` | The same card state counts as the `summary` of `GET /api/v1/scheduling/overview`, plus `allocated`; `null` when the scheduling overview cannot be built, meaning unknown rather than no cards |
| `cards.allocated` | Cards held by deployments, i.e. `awake + asleep`: a sleeping deployment's cards stay reserved for its wake and count as allocated; cards held outside the platform, unhealthy or offline do not. `allocated / cards` is the allocation rate |
| `tasks.batches` | Batches the caller may see (every user's for an administrator, otherwise the caller's own): `active` are in progress or finalizing, `waiting` are validating their input; `null` when the Batch API is not served or the count failed |
| `tasks.benchmarks` | Evaluation runs admitted and waiting to start, or running, of every user (evaluation runs are not owned per user) |
| `tasks.benchmarks_queued` | Evaluation runs waiting in the queue and not admitted yet, also of every user; counted apart from `tasks.benchmarks` |

### Needs attention

`GET /api/v1/dashboard/attention` lists the kinds of thing the overview's "needs attention" shows, as `{items,total,unavailable}`. Each item is one kind:

| Field | Meaning |
|---|---|
| `code` | The kind: `NODE_OFFLINE` (offline nodes), `GPU_UNUSABLE` (cards whose allocation state is `unusable`; not the same measure as `dashboard/summary`'s `unusable_gpus`, which counts only owned cards), `DEPLOYMENT_FAILED` (deployments whose state is `failed`), `CLOUD_ACCOUNT_INVALID` (cloud accounts in state `invalid`, one item per platform type), `CLUSTER_ENROLLMENT_STALLED` (the rows of the external platforms page with a cluster entry no node has joined for long: an account whose connected entry is `stalled`, and each `stalled` cluster connected on its own); the console words each code |
| `count` | How many things of the kind there are; only kinds above 0 are listed |
| `list`, `filter` | `list` is the collection the things are in (`nodes`, `gpus`, `deployments`, `providers`, `kube_clusters`, `slurm_clusters`), and `filter` the query parameters that collection's list API takes, each with its values (`{"state":["offline"]}`), sent comma-separated; asking the list with it gives a `total` equal to `count`, as the server counts and filters with one predicate. `providers` with `state=stalled` is the exception, below |
| `objects` | The things themselves `{id,name,provider_id?}`, given on every item only when all kinds add up to 5 or fewer; `id` is what the collection's detail opens by (a node's or a cluster entry's UUID, a card's UUID (empty for a card without one, which has no detail), a deployment's or an account's id), and `provider_id` appears only on a cluster entry connected from a cloud account; `list` appears only when the object is in another collection (a cluster entry connected on its own, as a row of the platforms page, with `kube_clusters` or `slurm_clusters`) |

When the external platforms page filters by state, one server filter decides its rows: `GET /providers?state=<state>` keeps the accounts themselves in that state **and** the accounts whose connected cluster entry is, and names in `standalone_entries` the UUIDs of the cluster entries connected on their own in that state (always an array with `state`, absent without it); filtering `GET /kube/clusters?state=` and `GET /slurm/clusters?state=` gives the same standalone entries. `CLUSTER_ENROLLMENT_STALLED`'s `count` is these rows (account rows plus `standalone_entries`), named one by one when all kinds add up to five or fewer. All three take the same six values (`valid`, `invalid`, `active`, `pending`, `stalled`, `revoked`, the `states` of `GET /providers/kinds`): an account's state holds for no cluster entry and an entry's for no account itself. The page keeps the standalone rows by `standalone_entries` and reads both entry lists unfiltered as before, so an expanded account row and the delete confirmation's "clusters connected from it" use every entry; the console decides nothing.

`total` is the sum of the items' `count`; `unavailable` lists the codes the server could not count this time, which are not items and not zeros. Every kind reads the server's snapshots (nodes, the GPU inventory, the deployment list) or small tables (cloud accounts, cluster entries), never every node or instance on each request. Nodes come from the shared fleet snapshot, which is rebuilt on the next read after a change a node event announces; a write that announces nothing (another process writing the database, for one) reaches the `NODE_OFFLINE` count within 10 seconds, and until then the count may differ from `GET /nodes?state=offline`, which rebuilds on every read.

### Node Connection Diagnostics

Administrators manually trigger `POST /api/v1/nodes/{uuid}/connection-diagnostics` with an empty body or `{}`. Custom URLs, SSH parameters and other fields are refused. Runtime observations use the named node's existing session; SSH uses only its saved identity and address. No recovery, address/token/installation changes or Agent restart/reinstall occur. SSH retains the existing host-key policy.

| Field | Meaning |
|---|---|
| `node_uuid`, `checked_at`, `connect_mode`, `saved_server_url` | Node, report time, direction and safe saved URL; not a process configuration readback |
| `last_seen_at`, `recovery_phase`, `recovery_attempts`, `last_probe_at`, `last_recovery_error`, optional `last_recovery_code` (the last error's code; older records have none), optional `last_reject_reason`/`last_reject_at` | Existing reporting/recovery and controlled rejection history, not recovery performed by this request; unknown rejection reasons are not echoed |
| `exposure` | `null` or `{url,state,observed_at}`: the connector's last record and original time, not a new liveness check |
| `checks` | `agent_control` describes this RPC, offline/old-agent or failure result; optional `ssh`, `configuration`, `node_http`. Each has `stage`, `outcome`, `vantage`, and only when observed: `target`, `source`, `observed_at`, `http_status` |
| `agent_report?` | A sanitized existing `DoctorReport`, retaining only whitelisted primitive `connection.*` facts. `report` is empty; Findings, typed evidence and other original content are not forwarded |
| `guidance` | Localized guidance distinguishing runtime observations, SSH snapshots, HTTP scope, local CLI and manual URL synchronization |

An online Agent advertising `node.connection_diagnostics` returns the receiving connection's own snapshot over an independent lightweight RPC: `connection.source=agent_runtime`, actual Server URL, direction, current ctrl/data, observed transport stages with durations/original times, and available proxy facts. The Server waits at most 15 seconds; the Agent enforces its own 10-second budget. Cancelling the HTTP wait does not remotely cancel execution. No new connection or full `node.doctor` is started. A switch to an old session after capability checking cannot invoke hardware diagnosis; late replaced-session replies are discarded. After an RPC attempt, SSH is not run serially afterward.

`agent_control.outcome=runtime_snapshot` establishes this ctrl round trip and sanitized snapshot, not file-transfer or inference health. Data `attached` is a connection observation; `detached` waits for reconnection without automatic ctrl fallback. `disabled`, `not_negotiated`, `pending` and `unknown` are distinct; missing facts are never filled in as successful. Online RPC does not manufacture CLI-only log history.

SSH with `vantage=control_plane` describes control-plane login. HTTP with `vantage=node` is an SSH-environment request to the saved URL's health endpoint, possibly with a different proxy environment. `configuration.source=state_file|legacy_arguments` identifies the snapshot source, not effective configuration after flags/env overrides. A `server_dial` node does not call the control-plane URL; that check is not applicable.

Offline, old-agent, cancelled, timed-out or invalid-response cases can still return HTTP 200 partial reports; inspect each `outcome`. SSH can be an available alternative; otherwise run `gpuworks-agent doctor --connectivity --state <actual-directory>` through the node console. HTTP health does not establish WS/authentication/SSE health. Address differences prompt verification, never an automatic address change.

A body that is not valid JSON, holds several values or exceeds 1 KiB returns 400 `NODE_CONNECTION_DIAGNOSTICS_INPUT`, and any field (such as `url`) 400 `REQUEST_FIELD_UNKNOWN` (`params.field` the field, its value not echoed); failure to read node settings returns 500 `NODE_CONNECTION_SETTINGS_UNAVAILABLE` without the DB error; an unknown node returns 404.

The report excludes SSH passwords, private keys, node tokens, complete configuration, process arguments and environment variables. This POST is not wired into the AI assistant's existing read-only GET tool; appearing in the API catalog does not mean the assistant can execute this diagnosis.

### Connection Parameters for Node Creation

`POST /api/v1/nodes` creates a node awaiting connection and returns the installation command and token. The connection direction determines address field requirements:

- **`agent_dial` (the default for `connect_mode`)**: The request body must include `server_url`, the address the agent dials; the UI prefills it with the current browser address.
  If missing, returns 400 `SERVER_URL_REQUIRED`. It must be an absolute http(s) address without credentials, query, or fragment; otherwise, returns 400 `SERVER_URL_INVALID`.
  After enrollment, `server_url` is the address the platform keeps, which SSH out-of-band recovery and reinstall commands use; only an administrator changes it ([below](#修改管理节点接入地址)). An online agent reports the address it actually dials in its handshake (whether it came from the configuration file, the environment or a flag; diagnostic smoke handshakes do not count), and the node detail gives it as `agent_server_url` when it differs from the record, for an administrator to adopt; the server neither stores it nor adopts it on its own.
- **`server_dial`**: The agent never connects to the server, so `server_url` can be omitted and is not saved if provided; `server_url` in the response is empty.
  `install_command` returns a command for the [offline package](../how-to/connect-nodes.md#离线包): `sh gpuworks-agent.run --token '…' --connect-mode server_dial --listen '…'`.
- **Listen address**: `server_dial_listen` defaults to `0.0.0.0:18800`; it must be a valid `host:port` / `:port` with a port between 1 and 65535; otherwise, returns 400 `SERVER_DIAL_LISTEN_INVALID` (`address`).

**Enrollment limits**: the server can register node enrollment guards (for extension modules, such as a site's node cap). When a guard refuses a new node, `POST /api/v1/nodes`, `POST /api/v1/nodes/install`, `POST /api/v1/providers/{id}/install` and `POST /api/v1/providers/{id}/instances` answer 403 with the guard's `code` and `params` (`NODE_ENROLLMENT_REFUSED` when the guard gives no code) and create no node; SSH installs, cloud instance installs and instance rentals check before they start. A refused Kubernetes agent gets 403 `KUBE_ENROLL_REFUSED` from `/api/v1/kube/enroll` (`params.reason: enrollment_refused`, `params.refusal_code` the guard's code, the guard's other params alongside), which the agent treats as final; a refused Slurm agent gets 403 `SLURM_ENROLL_REFUSED` from `/api/v1/slurm/enroll` with the same `params`. A node that enrolled before is never refused when it enrolls again. An `apply` of a cluster entry no node has joined through yet checks first as well. With no guard registered these endpoints behave as before.

### Change the Management Node Address

`PUT /api/v1/nodes/{uuid}/server-url` (administrators) changes the node's recorded `server_url`, the address SSH out-of-band recovery reinstalls the agent with and reinstall commands name; the agent's configuration on the node is unchanged. The body is `{"server_url": "…"}`, with the same requirements as on node creation. The node detail's `server_url_editable` is true when it can be changed: the agent dials the server and an address was recorded at enrollment (nodes the server dials and nodes joined through Kubernetes or Slurm have none). Success returns 200 with the node detail (without the token).

| Case | Response |
|---|---|
| The node does not exist | 404 |
| The node keeps no address to change | 409 `SERVER_URL_NOT_APPLICABLE` |
| `server_url` is empty | 400 `SERVER_URL_REQUIRED` |
| Not an absolute http(s) address without credentials, query or fragment | 400 `SERVER_URL_INVALID` (`url`) |

### Change the Address of a Server-Dialed Node

`PUT /api/v1/nodes/{uuid}/server-dial-address` (administrators) changes the address the server dials a `server_dial` node at, for a node whose IP or port mapping changed: the agent never connects to the server, so the server cannot learn the new address. The body is `{"host_address": "…"}`, written as on node creation: a bare host gets the node's listen port (`server_dial_listen`) added, and `host:port` is used as given (a port mapping). Success returns 200 with the node detail (without the token), whose `server_dial_address` is the saved address; the server then forgets the node's earlier failed redials: while the node is offline it dials the new address on the next reconnect round (every 10 seconds by default); while it is online the current connection stays and the new address is used after it drops. For nodes rented from CompShare, Vast or RunPod, out-of-band recovery rewrites this address from the provider's current port mapping. The node detail's `server_dial_address_editable` is true when the address can be changed, that is, for a `server_dial` node.

| Case | Response |
|---|---|
| The node does not exist | 404 |
| The agent dials the server (`agent_dial`) | 409 `SERVER_DIAL_ADDRESS_NOT_APPLICABLE` |
| `host_address` is empty | 400 `HOST_ADDRESS_REQUIRED` |
| The address or port is invalid | 400 `HOST_ADDRESS_INVALID` (`address`) |

### SSH Checks and Installation

`POST /api/v1/nodes/precheck`, `POST /api/v1/nodes/install`, and `PUT /api/v1/nodes/{uuid}/ssh` share these SSH authentication fields:

| Field/value | Meaning |
|---|---|
| `auth_mode: "platform_key"` | Attempts only the server's platform key; no password or private key needs to be submitted |
| `auth_mode: "private_key"` | Attempts only the private key in `private_key_pem` |
| `auth_mode: "password"` | Attempts only the SSH `password` protocol, using the password in `password` |
| `auth_mode: "keyboard_interactive"` | Attempts only the SSH `keyboard-interactive` protocol, reusing `password`; supports one non-echoing password response and a bounded number of informational rounds with no questions, but not multiple questions, repeated password prompts, or MFA |
| `auth_mode` omitted or empty | Tries available credentials in order: platform key, user private key, user password, cloud instance password, and finally keyboard-interactive with the request's or stored `password`; unavailable credentials are skipped |

An explicit mode does not fall back to another protocol. If authentication methods have no overlap, the error identifies the configured methods and suggests checking the target SSH configuration or selecting keyboard-interactive. Network and host-key errors retain their existing classifications.

After successful installation or when saving credentials, the server still attempts to authorize the platform public key. Success clears the password/private key; only failed authorization retains the credential used. The `auth_mode` returned by `GET /api/v1/nodes/{uuid}/ssh` identifies the stored credential type, not the protocol selected for that request: a retained password gives `password`, never `keyboard_interactive`; empty secrets give `platform_key`, and a private key gives `private_key`. The response contains no plaintext password or private key; `has_password` / `has_private_key` indicates whether each is stored. Subsequent recovery uses the automatic order above.

Every check returned by the precheck, the SSH install (`checks`), the cloud install (`checks`, `precheck_details`, `install_details`) and saving SSH credentials (`platform_key`) has the same shape `{id, status, code?, params?, message?, evidence?}`: `id` is the lower_snake check identifier (such as `ssh_auth`, `install_dir_space`, `server_reachability`); `status` is only `pass`/`warn`/`fail`/`skip`/`na`, where `skip` means the check should have run but did not (a probe timeout, a missing prerequisite) and `na` means it does not apply to this host, and neither is a pass; `code` is the UPPER_SNAKE outcome code and `params` its interpolation parameters, which the client renders as `apiError.<code>`, `message` being only the English fallback; `evidence` is what a remote command, SSH or the cloud provider API returned, never the explanation. A `pass` without a `code` only reports what it observed (in `evidence`). The cloud install's `checks` are always `precheck` (the most serious status among the precheck items, with the ids of those needing attention in `params.checks`), `install_agent`, and `agent_dial` or `server_dial`.

`POST /api/v1/nodes/precheck` checks the host environment. Connectivity checks are returned according to the connection mode and detected results and may include:

- `server_reachability`: Whether the node can access the server.
- `server_to_agent`: Whether the server can dial `host_address` (defaults to the SSH host). If the address includes a port, that port is used; otherwise, the port from `server_dial_listen` is used (default `0.0.0.0:18800`). In `server_dial` mode, an unreachable address is `fail` rather than `warn`.
- `connectivity`: Connectivity summary. See [No Network Connectivity Between the Node and Server](../how-to/connect-nodes.md#节点与-server-网络不通) for troubleshooting.

The last two checks are not displayed when `agent_dial` can reach the server.

On both Linux and macOS, `POST /api/v1/nodes/install` uploads the agent and `install.sh`, then runs the script.
The requirements and error codes for `server_url` and `server_dial_listen` are the same as for [node creation](#创建节点的连接参数). On Linux, execution modes are:

- Register `gpuworks-agent.service` by default.
- `no_systemd: true` uses nohup, does not modify existing services or agents in other directories, and does not reject installation merely because the host is already connected.
  Only an agent already running in the installation directory causes 409 `NODE_INSTALL_EXISTING_AGENT_SAME_DIR` (`dir`); after confirming replacement, retry with `replace_existing_agent`.
  When a directory above the installation directory is closed to the dedicated runtime user `udocker` and the probe establishes that the node will run a root agent with runveil and that user, it answers 400 `NODE_INSTALL_DIR_UNTRAVERSABLE` (`dir`, `mode`, `install_dir`, `fix`) and uploads nothing; `POST /api/v1/providers/{id}/install` answers the same. The precheck request may carry `runtime_driver` so that its row matches the install.

macOS ignores `no_systemd`.

When `install_dir` is omitted, `/opt/gpuworks` is used, falling back to `/tmp/gpuworks` if the default directory is not writable. If an explicitly specified directory is not writable, installation fails without a fallback.

### Node Scheduling and Accelerator Switching

The three values for `PUT /api/v1/nodes/{uuid}/scheduling` have the following effects:

- `cordoned`: No new replicas start; existing replicas continue serving. The candidate pool lists the node separately as `cordoned`; manually placed multi-node or PD ranks assigned to it wait with the reason `node_cordoned`, while automatically placed ones move to other nodes when the replica is about to start (`UNIT_PLACED`).
- `draining`: Also migrates the replicas on this node one at a time. A replacement starts on another node first; once it is running, the original replica drains. This proceeds one replica at a time per deployment. Multi-node and PD replicas move the same way, replacement first (the replacement node has the same compute network, the same GPU architecture, and free cards; the placement is rewritten only once it runs, recorded in the timeline as `NODE_DRAIN_MOVED`), and stay in place waiting if there is no node to go to. Single-node deployments pinned to this node do not move.
- `schedulable`: Resumes scheduling; waiting replicas retry immediately.

A node's `scheduling_by` says who set its current state: `operator` (set through this endpoint) or `platform` (the platform stopped scheduling on its own); a schedulable node, or one stopped before an upgrade, has no such field.
The platform lifts only the stops it set. When `scheduling_by` is `platform`, `cordon_reason` gives the current reason: `runtime_gpu_blocked` (the runtime cannot run instances: it cannot give containers their accelerators, or the selected runtime never came up; the node's `runtime_gpu_blocked` says which: `gpu_plugin_missing`, `gpu_runtime_unconfigured`, `runtime_unreachable` or `runtime_setup_failed`), `card_needs_host_reboot` (a card needs a host reboot or power cycle to recover), `kube_unschedulable` (Kubernetes has the node cordoned; the platform lifts its stop once Kubernetes uncordons it), or `slurm_node_unavailable` (Slurm will not start jobs on the node, see below; the platform lifts its stop once Slurm runs jobs there again).
A node that borrows its cards from Slurm ([Connect a Slurm Cluster](../how-to/connect-slurm-nodes.md)) carries `slurm_node`, its name in Slurm. When Slurm will not start jobs on it (the placeholder jobs would queue forever) it also carries `slurm_unavailable` (`gres_missing`: slurmd registered fewer GPUs than the Slurm manager node configures, usually because there is no `gres.conf`; `invalid_registration`: the registration was refused; `down`: down or not responding; `drained`: drained or draining) and `slurm_reason` (Slurm's own Reason text, for display only), and `cordon_reason` is `slurm_node_unavailable`; it also carries `slurm_fixes`, the steps the server gives for that state, in order, each `{code, commands}`: `code` is `gres_conf` (add a line to `gres.conf` on the Slurm manager node; the command is the line the server composed from the node's card count, for example `NodeName=gpu000 Name=gpu File=/dev/nvidia[0-1]`, present only for NVIDIA cards whose count is known), `reconfigure`, `resume`, `restart_slurmd`, `resume_drained` or `check_slurmd`; a client shows its own text for each `code` and the `commands` as written. The cluster entry's "check and apply" can also add the `gres.conf` line on the Slurm manager node (see the Slurm section below). Once Slurm runs jobs there again these fields disappear with the next report and the platform lifts the stop it set.

After the platform stops scheduling, setting `schedulable` through this endpoint takes effect at once; while the reason remains, the next report stops it again.
An extension module can also hold a node out of scheduling (an extension-held cordon): the node's next report (or the extension applying it at once) sets it `cordoned` with `scheduling_by` naming the extension's source; it is never set `draining`, and replicas already there keep serving and are recreated there, in place, when their instance fails or is lost (on no more cards than they had; added replicas and new deployments still wait). An extension-held cordon outranks the platform's and yields to an operator's: the platform's reason clearing does not lift it; while it is held, setting `schedulable` answers 409 with the extension's `code` and `params` (`NODE_SCHEDULING_HELD` when it gives no code), and setting `cordoned` or `draining` works as usual. Once the extension lets go, the node falls back to the platform's stop while the platform's reason remains, and is schedulable otherwise.
While the whole server is limited (read-only or locked), setting `cordoned` or `draining`, and setting a card `stopped`, work as usual; setting `schedulable` (a node or a card) returns 403 with the limit's code ([ADR 0091](../adr/0091-reducing-writes-under-a-platform-limit.md)).
A node's `uncordon` says what setting `schedulable` does now, as the server decides it: `allowed`; `confirm` (the platform has a reason to stop scheduling and its next report stops it again); `refused` (an extension holds the node, and `cordon_message` is the extension's `{code, params, message}`).
Extension-held cards: an extension module can also hold a single card out of scheduling. From the node's next report (or the extension applying it at once) the card takes no new deployment: its `schedulable` is false, `scheduling_held_by` names the extension's source, `scheduling_hold` is the extension's `{code, params, message}`, and `scheduling_actions` offers only `stopped`. The node itself stays schedulable, and instances already running on the card keep serving. A card hold outranks an administrator's enable and yields to their disable: while it is held, `PUT /api/v1/nodes/{uuid}/gpus/scheduling` with `schedulable` answers 409 with the extension's `code` and `params` (`CARD_SCHEDULING_HELD` when it gives no code), and `stopped` works as usual; once the hold ends, the card follows the administrator's decision or the platform's verdict again. The scheduler's refusal reason is `gpus_held` (params `gpus`, `count`, `node`).

`PATCH /api/v1/nodes/{uuid}/runtime` sets the node's container runtime preference `{runtime: auto|docker|nerdctl|udocker}`; it is saved after the agent accepts it. The node's `runtime_choices` lists the values this node may be set to, in display order: a Mac has only `auto`, every other node all four; **a Kubernetes node has no such field** (its instances are pods of the cluster, so there is no runtime to choose), and setting one returns 409 `NODE_RUNTIME_KUBE_NODE`. An invalid value returns 400 `NODE_RUNTIME_INVALID`.

`GET /api/v1/nodes/{uuid}` carries `gpu_isolation` for a Kubernetes node whose NVIDIA instance pods are held to their own card by `CUDA_VISIBLE_DEVICES` alone (soft isolation: the pods can see every GPU device of the node): `level` (`soft`), `reason` (`cdi_names_missing`: the toolkit resolves `NVIDIA_VISIBLE_DEVICES` as CDI names and no CDI spec names the card), `toolkit` (`gpu_operator` or `host`, when the agent can tell), `cards`, and `fixes`: each has a `code` and `commands` to run in order, exactly as written, chosen by the server from `toolkit`. It comes from the agent's latest status report and is not stored: it is absent while the node is offline, strictly isolated, or runs an older agent, and the node list does not carry it.

`GET /api/v1/nodes/{uuid}` carries `ucx_netlink_hang` for a node whose kernel hangs UCX (bundled with NIXL, which PD's `vllm-nixl-ucx` and `sglang-nvidia-nixl-ucx` move the KV over): `kernel` (the kernel release, omitted when it cannot be read) and `fixes`, each with a `code` (`disable_ipv6_now`, `disable_ipv6_persist`) and `commands` to run in order, as written (turn IPv6 off for the whole host; the first lasts until the next reboot, the second writes `/etc/sysctl.d/90-gpuworks-ucx.conf` to keep it). It comes from the agent's latest status report (checked again every 15 minutes) and is never stored: a node that is offline, unaffected or runs an older agent has no such field; the node list does not carry it.

`PATCH /api/v1/nodes/{uuid}/accelerator` selects which vendor's cards to manage on a host with multiple vendors. The selection is saved only after the agent accepts it and restarts in place.
The returned node's `accelerator_preference` indicates the selection; `accelerator_vendors` lists `{vendor, cards, model}` for each vendor on the host.

- Invalid value: 400 `NODE_ACCELERATOR_INVALID`; the host has no cards from that vendor: 400 `NODE_ACCELERATOR_NOT_ON_HOST`.
- The node has instances that are not stopped: 409 `NODE_ACCELERATOR_HAS_INSTANCES` (`params.count`); agent rejection or an offline agent also returns 409.
- The node does not exist: 404.
- When AMD platform capabilities or runtime requirements are not met, evaluation/creation returns a structured refusal. `ACCELERATOR_FEATURE_UNSUPPORTED` includes `vendor` and `feature`. Final AMD placement without an assigned device returns `ACCELERATOR_DEVICE_SELECTION_REQUIRED`; automatic placement does not return it before device selection is complete.

### Node Labels: Written and Generated

Nodes have two types of labels, represented by two DTO fields:

- `labels`: Written by operations staff (`PUT /api/v1/nodes/{uuid}/labels`), with custom keys and values.
- `system_labels`: Read-only labels computed by the platform from facts about the node itself. They are not stored in the database and are recomputed on every read, so card replacements, network changes,
  and network renames are reflected immediately.

Generated keys are all under the reserved `gpuworks.ai/` namespace. Written labels must not use that namespace or its subdomains
(`rack.gpuworks.ai/...`), so the key identifies whether a value is a platform fact or human-authored. Labels used to attach networks follow the same rule.
When upgrading to the version that introduces this rule, migration 119 deletes existing keys of this type from nodes (case-insensitively), along with networks
attached using those keys. Label conditions in deployments that reference these keys are left unchanged, because removing a condition relaxes the constraints. Such deployments
are not scheduled to any node until someone modifies them.

| Key | Value | Description |
|---|---|---|
| `gpuworks.ai/node` | Node UUID | `display` is the node name |
| `gpuworks.ai/vendor` | Canonical vendor ID | One per host |
| `gpuworks.ai/cpu-arch` | `amd64` / `arm64` | |
| `gpuworks.ai/gpu-model` | Normalized model name | One entry per model; nodes with mixed cards have multiple entries |
| `gpuworks.ai/gpu-arch` | Architecture generation within the vendor (`turing`, `910b`, etc.) | Omitted for unrecognized cards |
| `gpuworks.ai/compute-network` | Network ID; `management` when the management network handles the role | Omitted if the role has no network |
| `gpuworks.ai/storage-sync-network` | Same as above | |
| `gpuworks.ai/serving-network` | Same as above | |
| `gpuworks.ai/storage` | Storage ID | One entry per storage that applies to the node; `display` is the storage name |
| `gpuworks.ai/provider` | Cloud provider kind (`runpod`, `vast`, `autodl`, `compshare`, etc.) | Only nodes rented through a cloud account; nodes added by hand have none |
| `gpuworks.ai/region` | Region as the provider names it | Same as above |
| `gpuworks.ai/kubernetes-cluster` | Cluster UUID | Only nodes connected from a Kubernetes cluster; `display` is the cluster name, and a rename does not affect matching |
| `gpuworks.ai/kubernetes-node` | Node name in Kubernetes | Same as above; `display` is the same value |
| `gpuworks.ai/slurm-cluster` | UUID of the Slurm cluster entry | Only nodes connected from a Slurm cluster entry (a node whose agent was installed by hand and merely borrows cards from Slurm has none); `display` is the entry name, and a rename does not affect matching |
| `gpuworks.ai/slurm-node` | Node name in Slurm | Same as above; `display` is the same value |

The same key can have multiple entries (the values form a set). Each entry is `{key, value, display, display_code}`: `value` is the literal value
used for matching, `display` is display text, and `display_code` is provided only when the value is platform terminology (vendor or management network), referring to
an existing client translation. Clients prefer `display_code` and fall back to `display` if it is unavailable. Network and node values are IDs rather than names,
so renaming changes only `display` and does not affect label-based matching.

## Kubernetes (Cluster Connection)

A Kubernetes cluster joins as one DaemonSet: an administrator creates the cluster and runs the returned command with `kubectl apply` in the cluster; the agent on every selected GPU node exchanges the cluster's connect token for its own node token, and from then on behaves like an ordinary node.

| Method | Path | Description | Authentication |
|---|---|---|---|
| GET | `/api/v1/kube/clusters` | List clusters, filterable by `state` (the four values below, comma-separated; other values return 400 `LIST_FILTER_INVALID`; `valid` and `invalid` are an account's states and hold for no entry, so a list asking for them is empty, which lets one filter go to both the accounts and the entries): `{items:[{id,uuid,name,namespace,server_url,agent_image,agent_image_source,effective_agent_image,vendors,node_selector,runtime_class,image_pull_secret,containerd_socket,state_dir,api_server,engine_ports,idle_return_seconds,priority,allow_preemption,cluster_uid,stalled,revoked,state,category,resources,node_count,created_at,pool_ids,namespace_shared_with,can_apply,can_remove,operation_blocked?,apply_command?,verify_command?,remove_commands?,source?:{provider_id,provider_name,provider_kind,cluster_id}}], total}`; `apply_command` contains the connect token and is returned only to an administrator's login session and `write` token, and **never when the AI assistant reads this endpoint**; `verify_command` is the command that checks the agent pods node by node after an apply (`curl -fsSL '<server>/kube/check.sh?token=…' \| bash`), likewise carries the connect token, goes to whoever gets `apply_command`, and is no longer given once the token is revoked; an entry has no vendor: `vendors` counts the joined nodes by vendor, `[{vendor,nodes}]` (most nodes first; an empty `vendor` means nodes that reported no cards), each agent detecting its own node's vendor; `remove_commands` (administrators only, also for revoked entries) are the kubectl commands that remove the entry's agents from the cluster, to run in order: delete the DaemonSet (`kubectl -n <namespace> delete daemonset gpuworks-agent --ignore-not-found --wait`), the ClusterRoleBinding `gpuworks-agent-<namespace>`, the ClusterRole `gpuworks-agent-<namespace>`, the PriorityClass `gpuworks-inference-<namespace>`, and the namespace, all with `--ignore-not-found`, and none needs the connect token; `source` appears only for clusters connected from a cloud account's cluster; `namespace_shared_with` names the other entries that use the same namespace and may be of the same cluster (sorted; an entry no node has joined yet counts, entries known to be of different clusters do not); in one cluster the one applied later takes over the other's agents, and the console warns about it; `pool_ids` are the cloud node pool IDs a cloud entry uses (ascending, an empty array for a manual entry, kept after the cloud account is deleted); `cluster_uid` is empty until the first node joins; `idle_return_seconds` of -1 means borrowed cards are never returned; `agent_image_source` is the registry the entry pulls the published agent image from (`dockerhub`, `swr`, `quay`), and `effective_agent_image` is the image the manifest actually names (`agent_image` when that is set); `stalled` is computed by the server: no node has joined, the cluster is not revoked and it is older than `stalled_after_seconds` of `GET /kube/defaults`, so a client suggests troubleshooting; `state` is where the entry stands, the one value a client shows and filters by, decided in this order: `revoked` (the token is revoked), `stalled` (as above), `pending` (no node has joined yet), `active` (a node has joined); `category` is `kubernetes` and `resources` is `[{type:"kubernetes"}]`, the Kubernetes item of `categories` in `GET /providers/kinds`, which an entry connected on its own is listed under among the external platforms; `can_apply` and `can_remove` say whether the server can apply the manifest to the source cluster or delete it from there, and `operation_blocked` says why not: `no_source` (an entry made by hand, so the server has no way into the cluster), `private_api` (the cloud says the cluster's API server has no public address, so `kubectl apply` must run from inside the cluster's network; not decided while the cloud account cannot be asked, the operation itself then reports the failure), `revoked` (the token is revoked: only applying is refused, removing still works). The server keeps the cloud's cluster listing for 1 minute, so polling the list does not call the cloud API each time | JWT |
| GET | `/api/v1/kube/defaults` | The dictionary the cluster form needs: `{namespace, state_dir, engine_ports, idle_return_seconds, idle_return_keep (-1, the idle_return_seconds value that means never return), agent_image, stalled_after_seconds, agent_image_source, agent_image_sources:[{id, image}], priority, priority_max, allow_preemption, check_codes:{precheck:[], verify:[]}}`; `check_codes` are the codes the two check scripts (the pre-check and the check after an apply) print, in the order a client explains them: `OK`, `IMAGE_PULL_FAILED`, `SERVER_UNREACHABLE` (pre-check only), `PULL_SECRET_MISSING` (pre-check only), `NO_NODE_SELECTED`, `NOT_SCHEDULED`, `POD_CREATE_FAILED`, `CONTAINER_FAILED`, `STILL_STARTING`, `DAEMONSET_MISSING` (check after an apply only), `APPLY_FAILED` (pre-check only), `KUBECTL_MISSING`, `KUBECTL_FAILED`; `priority` is the priority a create request that omits it takes (10000), from 0 to `priority_max`, and `allow_preemption` defaults to false; `agent_image` is the image in the default registry (`agent_image_source`, Huawei Cloud SWR) at the current runtime revision, and `agent_image_sources` lists every registry the agent image is published to (the default first) with its image; `namespace`, `state_dir`, `engine_ports`, `idle_return_seconds` and `agent_image` are the values the server takes when a create request omits the field; a client shows them only as hints and leaves the field empty; the dictionary has no vendor (an entry has none; a RuntimeClass affects only NVIDIA instance Pods, and other vendors' devices come through the agent's own device plugin and ignore it) | JWT |
| POST | `/api/v1/kube/clusters` | Create a cluster: `{name, server_url, namespace?(gpuworks-system), agent_image?(your own image; left empty, nothing is stored and the manifest is rendered with the image at the current runtime revision in the `agent_image_source` registry), agent_image_source?(dockerhub\|swr\|quay; when omitted, Huawei Cloud SWR for a new manual entry (persisted as swr; historical blank sources retain Docker Hub semantics), and for a cloud entry by the cluster's region: swr in Alibaba Cloud's mainland China regions, dockerhub elsewhere; other values return 400), node_selector?("k=v,k2=v2"), runtime_class?(affects only NVIDIA instance Pods; empty means each node decides: use the nvidia RuntimeClass if it exists, otherwise the default runtime), image_pull_secret?(name of a docker-registry Secret in the namespace used to pull the agent image; empty means none), containerd_socket?(empty means the agent finds it itself), state_dir?(/opt/gpuworks), api_server?("https://host:port"; empty means the cluster's kubernetes Service), engine_ports?(40000-42767), idle_return_seconds?(60), priority?(10000, 0 to 1000000000: the PriorityClass value of the hold and instance Pods), allow_preemption?(false: the PriorityClass says preemptionPolicy: Never), provider_id?, provider_cluster_id?, provider_pool_ids?(give provider_id and provider_cluster_id together to connect from this cluster of a cloud account; see GET /providers/{id}/clusters; `provider_pool_ids` is then required and names the cluster's GPU node pools the entry uses, one or several, of any vendor, and `node_selector` may no longer be given; a manual entry gives none of the three and keeps the free-form `node_selector`)}`; returns 201. Unusable parameters return 400 `KUBE_CLUSTER_INVALID` (`field`, `reason`; also for a node pool that does not exist or none chosen; an entry has no vendor, so node pools may be of any vendor), a duplicate name returns 409 `KUBE_CLUSTER_NAME_TAKEN`, and a source cluster that already has an entry returns 409 `KUBE_CLUSTER_SOURCE_TAKEN` (`cluster`; a cluster has one entry, so edit its node pools to use more of them). On creation the server checks the node pools against the cloud provider, and a cloud error returns 424 | JWT(admin) |
| POST | `/api/v1/kube/precheck` | The pre-check script before connecting: `{server_url, namespace?, agent_image?, agent_image_source?, node_selector?, image_pull_secret?}`; omitted fields take the defaults of a new entry made by hand (as for `POST /kube/clusters`). Returns `{script, file_name("gpuworks-precheck.sh"), image, server}`: `image` is the agent image every selected node pulls, `server` the `host:port` they dial (80 for http and 443 for https when the URL names no port). The script runs with bash on a machine where kubectl reaches the cluster: it starts a temporary DaemonSet `gpuworks-precheck` on the nodes that would join (the agents' node selection, tolerations, pull secret, host network and DNS, no privilege) and prints one line per node, “node code detail” (the codes are `check_codes.precheck` of `GET /kube/defaults`); it exits 0 when every node passed and deletes what it created when it ends. Nothing is stored and the script carries no connect token; cloud entries that select nodes by node pool are not supported. Unusable parameters return 400 `KUBE_CLUSTER_INVALID` (`field`: `server_url`, `node_selector`, `image_pull_secret`, `agent_image_source`, otherwise `manifest`) | JWT(admin) |
| PUT | `/api/v1/kube/clusters/{uuid}/pools` | Replace the entry's node pools: `{provider_pool_ids}`, with the same rules as creation (at least one, all of the entry's source cluster, otherwise 400 `KUBE_CLUSTER_INVALID`; the node pools may be of any vendor); returns the updated cluster (one item of the GET list, its fields still at the top level) plus `stopped_instances` (see below; an empty array when none). The manifest is rendered from the new node pools at once, but **the DaemonSet in the cluster changes only when the manifest is applied again** (`POST …/apply` or kubectl); agents on the pools taken away exit and their nodes go offline; after 15 minutes offline, the server asks another online agent of the same entry whether the node still exists and still runs one of the entry's agent Pods, and when not, and the node has no instances, the node record is removed automatically (when the entry has no other online node nothing is asked; delete the node by hand). The body may carry `confirm_drop_instances` (boolean, default false): when taking node pools away leaves out nodes that still run instances, an unconfirmed request returns 409 `KUBE_SELECTION_DROPS_INSTANCES` (`nodes`: each with `node_uuid`, `node_name`, `kube_node`, `deployments`; `verified`: false means no online agent could be asked and the nodes listed are all those that run instances, which only may be affected), and it is saved only when resent with `true`; nothing is asked when the node pools do not change. When resent with `true`, the server first recomputes the nodes that leave and asks the instances on them that have not finished to stop (in the same transaction as the save, so a failed validation or a duplicate name stops nothing; state changed to `removing`; replicas of the same deployment on other nodes are untouched; it does not wait for the agents; when it has established that the nodes leave it also cordons them, a node already cordoned or draining keeps its state, and with `verified` false only the instances are stopped and nothing is cordoned), then saves; `stopped_instances` lists the instances asked to stop: `instance_uuid`, `deployment` (the deployment name), `node_uuid`, and is an empty array when no node leaves An entry made by hand, or one whose cloud account is deleted, returns 409 `KUBE_CLUSTER_NO_SOURCE`; for a cloud entry made earlier with a free-form node selector, editing its node pools makes it select by the pools alone (the node selector is cleared) | JWT(admin) |
| PUT | `/api/v1/kube/clusters/{uuid}` | Edit the entry: every body field is optional, omitted means keep and an empty string clears: `name, node_selector, agent_image, agent_image_source, image_pull_secret, runtime_class, containerd_socket, api_server, engine_ports, idle_return_seconds, priority, allow_preemption`, and `confirm_drop_instances` (boolean, default false, not a setting of the entry). Unknown fields return 400; `namespace`, `server_url`, and `state_dir` are fixed at creation and cannot change; a cloud entry selects nodes by node pool, and changing its `node_selector` returns 400 `KUBE_CLUSTER_INVALID` (change node pools with `PUT …/pools`). When a changed `node_selector` leaves out nodes that still run instances, the server asks one online agent of the entry to read those nodes and decide, and an unconfirmed request returns 409 `KUBE_SELECTION_DROPS_INSTANCES` (parameters as for `PUT …/pools`); it is saved only when resent with `confirm_drop_instances: true`, the server first asking the instances on the leaving nodes to stop (as for `PUT …/pools`), and nothing is asked and no instance is stopped when the selection does not change. Validation is as on creation: 400 `KUBE_CLUSTER_INVALID` (`field`, `reason`), a duplicate name returns 409 `KUBE_CLUSTER_NAME_TAKEN`, and an unknown uuid returns 404. Returns `{cluster, changed, reapply, commands, stopped_instances, warnings}`: `cluster` is one item of the GET list, `changed` is the JSON names of the fields that changed (sorted), and `reapply` true means the manifest changed and the cluster keeps running the old one until it is applied again; `commands` (administrators only, for an entry made by hand and not revoked) is one kubectl line: `kubectl delete priorityclass gpuworks-inference-<namespace> --ignore-not-found && <apply command>` (Kubernetes cannot change a PriorityClass's value or `preemptionPolicy` in place, and an earlier priority change may not have been applied yet); empty when the manifest did not change; `stopped_instances` are the instances asked to stop after confirmation (`instance_uuid`, `deployment`, `node_uuid`), an empty array when none; `warnings` is what the edit allowed but you should know (each with `code` and `params`, an empty array when none): after changing `engine_ports`, when running instances hold ports outside the new range, one `KUBE_ENGINE_PORTS_OUTSIDE` is carried (`range`: the new range; `instances`: each with `instance_uuid`, `deployment`, and the `ports` outside the range), saving succeeds as usual and those instances keep their ports. A cloud entry is applied with `POST …/apply`, and the server deletes and recreates a changed PriorityClass itself. `runtime_class`, `engine_ports`, and `idle_return_seconds` are not in the manifest: after saving, the server sends them to the entry's online agents at once (offline ones get them when they reconnect), with no apply and no agent restart, so when only these three change `reapply` is false and `commands` is empty; the new values apply to instance Pods started afterwards, instance ports allocated afterwards, and later idle-return decisions, and running instances are unchanged (including those whose ports fall outside the new range, see `warnings`) | JWT(admin) |
| GET | `/api/v1/kube/clusters/{uuid}/manifest` | The cluster's manifest (`application/yaml`), with the enrollment token | JWT(admin); a platform token must be `write` (handing out the enrollment token counts as irreversible) |
| GET | `/api/v1/kube/clusters/{uuid}/rollout` | For an entry made from a cloud account: the server reads the agent DaemonSet and its pods from the cluster with temporary credentials it fetches from the account, judges node by node, and returns `{done, poll_after_seconds?, desired, rows:[{node?, pod?, code, detail?}]}`; `code` is one of `check_codes.verify` of `GET /kube/defaults`, judged by the same rules as `GET /kube/check.sh` (the `detail` of a failed pull comes from the kubelet's events); a row with neither `node` nor `pod` is about the DaemonSet as a whole (`DAEMONSET_MISSING`, `NO_NODE_SELECTED`, `POD_CREATE_FAILED` and so on); `desired` is how many pods the DaemonSet wants, null before it is counted or without a DaemonSet; while `done` is false waiting may still change the answer, and the client asks again after `poll_after_seconds` (10). It only reads the cluster and stores nothing. An entry made by hand returns 409 `KUBE_CLUSTER_NO_SOURCE`; credentials that cannot be fetched or a cluster that refuses return 424 `KUBE_CLUSTER_OPERATION_FAILED` (`step`: `kubeconfig` or `api_server`, `reason`) | JWT(admin) |
| POST | `/api/v1/kube/clusters/{uuid}/revoke` | Revoke the connect token: nodes already connected are unaffected, and new nodes can no longer join | JWT(admin) |
| POST | `/api/v1/kube/clusters/{uuid}/apply` | Apply the cluster's manifest to its source cluster: `{dry_run}` (required; if omitted, returns 400 `KUBE_CLUSTER_INVALID` and never executes by default). The server obtains a short-lived kubeconfig from the cloud account on the spot (not stored; ADR 0063) and server-side applies the objects one by one; with `dry_run`, it only has the API server check them; when a PriorityClass's value or `preemptionPolicy` changed, which Kubernetes does not allow in place, the server deletes and recreates it and the `action` of that item is `replace`. Returns `{dry_run, results:[{kind,name,namespace?,action(create\|update\|replace\|failed\|not_tried\|dependent),error?}]}`. If the cloud account cannot issue credentials or the cluster refuses, returns 424 with the same `results` in the body, plus `code: KUBE_CLUSTER_OPERATION_FAILED` and `params:{step(kubeconfig\|api_server),reason}`. An entry created by hand, or whose cloud account was deleted, returns 409 `KUBE_CLUSTER_NO_SOURCE` | JWT(admin) |
| POST | `/api/v1/kube/clusters/{uuid}/remove` | Delete the manifest's objects from the source cluster (the DaemonSet first, then the rest in reverse order; cluster-wide objects are named for the namespace, so other entries of the cluster are untouched; `action` additionally has `delete\|absent`); request, response, and errors are the same as apply | JWT(admin) |
| DELETE | `/api/v1/kube/clusters/{uuid}` | Delete the cluster, returning 204; returns 409 `KUBE_CLUSTER_HAS_NODES` (`node_count`) while it still has nodes | JWT(admin) |
| GET | `/kube/manifest.yaml?token=` | Fetch the manifest with the connect token, for `kubectl apply -f`; an unknown or revoked token returns 404 | Connect token |
| GET | `/kube/check.sh?token=` | Fetch the check after an apply with the connect token (`text/x-shellscript`), for `curl … \| bash`: it only reads the `gpuworks-agent` DaemonSet in the entry's namespace and prints one line per node, “node code detail” (the codes are `check_codes.verify` of `GET /kube/defaults`); an unknown or revoked token returns 404 | Connect token |
| POST | `/api/v1/kube/enroll` | The agent exchanges `{token, cluster_uid, node_name}` for a node token: returns `{node_uuid, node_token, idle_return_seconds}`; the same node of the same cluster always gets the same node. The token binds to a cluster UID on first use, after which another cluster gets 403 `KUBE_ENROLL_REFUSED` (`params.reason: other_cluster`); an unknown or revoked token returns 403 (`params.reason: unknown_token`; an agent that has enrolled before keeps its saved identity); a Kubernetes node belongs to only one entry at a time: when another entry of the same cluster selects the same node and that entry's agent on it is online or was seen in the last 15 minutes, it returns 403 (`params.reason: node_taken`, `params.entry` the name of the entry holding the node), after which the node can move to the other entry | Connect token |

## Slurm (Cluster Connection)

A Slurm cluster joins through one health check: an administrator creates the cluster entry, runs the command it returns as root on the Slurm manager node (which puts a `HealthCheckProgram` in slurm.conf), the slurmd of every GPU compute node runs the check script, the script installs the agent on that node, and the agent trades the entry's enrollment token for a node token of its own and is an ordinary node from then on. Nodes added to the cluster later join the same way.

| Method | Path | Description | Auth |
|---|---|---|---|
| GET | `/api/v1/slurm/clusters` | List entries, filterable by `state` (as for kube, comma-separated; other values return 400 `LIST_FILTER_INVALID`, and an account's state likewise lists nothing): `{items:[{id,uuid,name,server_url,slurm_cluster_name,run_as,account_user,install_dir,script_dir,sbatch_args,idle_return_seconds,pending_timeout_seconds,revoked,state,stalled,node_count,online_count,slurm_gpu_nodes,list_as_of?,missing_count,missing_nodes,waiting?,shared_storage_hint?,category,resources,source?,can_apply,can_remove,operation_blocked?,delete_with_nodes_allowed,delete_with_nodes_blocker?,created_at,setup_command?,check_command?,remove_command?,uninstall_agents_command?}], total}`. The commands carry the enrollment token and go only to an administrator's login session and `write` token; **the AI assistant never gets them from this endpoint**, and a revoked entry has no `setup_command` or `check_command` (the latter is the same command with `-s -- --check`: it only checks and changes nothing). `state` is as for Kubernetes: `revoked`, `stalled` (no node enrolled, not revoked, created more than `stalled_after_seconds` ago), `pending`, `active`. `slurm_cluster_name` is Slurm's own `ClusterName`, bound by the first node that enrolls and empty before. `node_count` is the nodes that enrolled, `online_count` those of them whose agent is online; `slurm_gpu_nodes` is the number of GPU nodes (`sinfo`) an enrolled agent last reported (0 before the first report), but never fewer than `node_count`: every node that enrolled has a GPU (agents are installed only on nodes with one) and a report can be up to a report interval old, so right after a node enrolls it may not be listed yet, and the entry never shows more nodes joined than GPU nodes; `missing_count` is how many of them have no agent online and `shared_storage_hint` suggests registering the cluster's shared filesystem as model storage, `{name,type,path,label_key,label_value}` being what the console fills the add-storage form with (`type` is `shared_dir`, applied to the entry's nodes by the `gpuworks.ai/slurm-cluster` label); it is given only for an entry made from an Alibaba Cloud E-HPC cluster that is not revoked, has joined nodes, and none of whose nodes has an enabled shared storage (`nfs`, `nfs_cache`, `shared_dir`) yet, and the directory is `/opt/gpuworks-models`, under the `/opt` E-HPC mounts from the cluster's NAS on every node; `list_as_of` (RFC 3339) appears only while the entry has enrolled nodes, none of whose agents is online, and its list is not empty: only agents report the list, so it is the one from before they went, at most as new as when an agent was last seen, which this is; `missing_nodes` the first `missing_nodes_limit` of them by name, `{name,reason,slurm_state,slurm_reason?,node_uuid?}` (`node_uuid` only for a node that enrolled and is offline; deleting it with `DELETE /api/v1/nodes/{uuid}` also takes it off the list, and the next report stores the list whole again, so a node still in the cluster is back on it): `reason` is `not_enrolled` (the node never enrolled: the health check has not run there yet, or the node has no NVIDIA GPU) or `offline` (enrolled, agent not connected); `slurm_state`/`slurm_reason` are Slurm's own words for the node. `waiting` is given only while no node has joined and the entry is not revoked, and is the server's reading of why there is none, `{reason, hosts?}`: `joining` (the setup was seen run less than two health-check intervals ago, 10 minutes: the health check reaches the nodes within one to one and a half intervals and half an interval more is allowed, so no node having contacted the server yet is normal, not a problem; the entry is not `stalled` meanwhile), `no_compute_nodes` (the cloud's cluster listing says it has no compute nodes, read live: the three `Nodes` counts of E-HPC `ListClusters` add up to 0), `server_unreachable` (the platform's last check or apply found hosts that cannot reach the entry's `server_url`; `hosts` are those, `{role, name, status, reason}`), `no_node_called` (the setup was seen run, because someone fetched the connect command's script or the platform applied it, and, that window having passed, no node has since asked the server for the token's status or enrolled) or `not_applied` (the setup was not seen run; fetching the script with the check command, `&check=1`, does not count). The last three are things the server saw itself, kept in memory only and not in the database; a restart forgets them, so for an entry created before this server process started none is claimed, and `waiting` is absent when nothing known says why. `category` is `slurm` and `resources` is `[{type:"slurm"}]`: the Slurm item of `categories` in `GET /providers/kinds`. `source` is the cloud account cluster the entry was made from, `{provider_id,provider_name,provider_kind,provider_cluster_id}`. `can_apply` true means the platform can run the setup on the Slurm manager node through the cloud account (the entry has a source and is not revoked, the account's driver can run commands on the Slurm manager node, and the cluster schedules with Slurm), and `can_remove` that it can take the setup out of the cluster again (the same, but a revoked entry also qualifies); when it cannot, `operation_blocked` is why: `no_source` (an entry made by hand), `no_provider` (the source account was deleted), `provider_unsupported` (the account's driver cannot run commands on the Slurm manager node), `cluster_unknown` (the last sync lists no node of the cluster and the account's cluster listing does not have it), `cluster_listing_pending` (the cluster listing is still being read in the background and there is no earlier one to use; the next poll has it), `cluster_listing_failed` (the cluster listing failed, the key may not list, or a region is missing, so the cluster cannot be said not to be in the account), `not_slurm_cluster` (the cluster schedules with something else) or `revoked` (the token is revoked; only applying is refused); a client shows "Check and apply" from these, disabled with the reason, and decides nothing itself; the cluster's region and scheduler come from its nodes in the last sync and, when it has none, from the cloud's cluster listing (the server reads it in the background per account, caches it for 1 minute, and a request waits at most 5 seconds before using the last listing or reporting `cluster_listing_pending`; polling the list neither calls the cloud API each time nor flickers between enabled and disabled when the API is slow; replacing the account's key or deleting the account drops it). `delete_with_nodes_allowed` says the entry's nodes are all offline, have no instances, and no deployment names any of them (stopped deployments included), so `DELETE …?with_offline_nodes=true` would succeed now; when it would not, `delete_with_nodes_blocker` is why, the first that holds in this order: `online` (an agent is connected), `instances` (a node still has instances), `deployments` (a deployment names one of the nodes; the deletion answers 409 `SLURM_CLUSTER_NODES_IN_USE` listing them). Deployments are looked up only for an entry neither of the first two blocks | JWT |
| GET | `/api/v1/slurm/defaults` | What the form needs: `{run_as, install_dir, script_dir, idle_return_seconds, idle_return_min_seconds, idle_return_max_seconds, pending_timeout_seconds, pending_timeout_min_seconds, pending_timeout_max_seconds, health_check_interval_seconds, stalled_after_seconds, report_interval_seconds, missing_nodes_limit, quick_tunnel_url}`. `report_interval_seconds` is how often an agent reports and fetches its settings, that is, the longest an edit takes to reach the nodes. `quick_tunnel_url` is the platform's own temporary public address right now (the address of the Cloudflare quick tunnel of `gpuworks expose` while it is on and up), an empty string when there is none: an entry's `server_url` must not be it (it changes when the connector is rebuilt), so the form warns about it and does not block it | JWT |
| POST | `/api/v1/slurm/clusters` | Create an entry: `{name, server_url, run_as?(root), account_user?, install_dir?(/var/lib/gpuworks), script_dir?(/opt/gpuworks-slurm), sbatch_args?, idle_return_seconds?(60), pending_timeout_seconds?(600), provider_id?, provider_cluster_id?}`; `provider_*` go together (a cloud account's HPC cluster; one entry per cluster, else 409 `SLURM_CLUSTER_SOURCE_TAKEN`). An unusable parameter is 400 `SLURM_CLUSTER_INVALID` (`params.field`, `params.reason`), a duplicate name 409 `SLURM_CLUSTER_NAME_TAKEN`. Returns 201 and one list item (with the three commands) | JWT(admin) |
| PUT | `/api/v1/slurm/clusters/{uuid}` | Edit an entry: every field is optional, omitted means unchanged, an empty string clears: `name, account_user, sbatch_args, idle_return_seconds, pending_timeout_seconds`. `server_url`, `run_as`, `install_dir` and `script_dir` are written into the scripts on the nodes and cannot be edited; sending them, or an unknown field, is 400. Returns `{cluster, changed}` with the JSON names of the changed fields (ascending). Agents pick the new settings up on their next report (at most `report_interval_seconds`); nothing is re-run on the cluster | JWT(admin) |
| GET | `/api/v1/slurm/clusters/{uuid}/setup` | The commands an administrator runs on the cluster: `{setup_command?, check_command?, remove_command, uninstall_agents_command, setup_url?, check_script_url?, default_interval_seconds}`, each as root on the Slurm manager node; a revoked entry has no `setup_command`, `check_command`, `setup_url` or `check_script_url`. Uninstalling takes two steps: run `uninstall_agents_command`, wait one health-check interval (the agent on each node uninstalls itself at its next check), then run `remove_command` (restores slurm.conf and runs `scontrol reconfigure`) | JWT(admin); a platform token must be `write` (handing out the enrollment token counts as irreversible) |
| GET | `/api/v1/slurm/clusters/{uuid}/script` | The console's "View script": the full text of the setup script the Slurm manager node is served (`text/x-shellscript`, check script included), differing from `GET /slurm/setup.sh` only by the enrollment token, which is always shown as `REDACTED-ENROLLMENT-TOKEN` here; a revoked entry has it too, an unknown entry is 404; the AI assistant cannot read it | JWT(admin) |
| POST | `/api/v1/slurm/clusters/{uuid}/revoke` | Revoke the enrollment token: nodes that already enrolled are unaffected and new nodes cannot enroll; `remove_command` and the two scripts stay available so the entry can be uninstalled. Returns one list item | JWT(admin) |
| DELETE | `/api/v1/slurm/clusters/{uuid}` | Delete an entry, 204; 409 `SLURM_CLUSTER_HAS_NODES` (`node_count`) while it has nodes (deleting those nodes on the Nodes page needs no SSH). After the agents were uninstalled, `?with_offline_nodes=true` deletes the entry together with its nodes (the entry is revoked first, then the nodes are deleted, then the entry, so the health check cannot enroll a node again meanwhile; if a step after the revocation fails the entry stays revoked), only when no node is online and none has instances; otherwise 409 `SLURM_CLUSTER_NODES_ONLINE` (`count`) or `SLURM_CLUSTER_NODES_HAVE_INSTANCES` (`count`), or, when deployments name any of the nodes (stopped ones included), 409 `SLURM_CLUSTER_NODES_IN_USE` (`deployments` lists the caller's tenant's deployments `{id, name, state, instances}`, `count` is how many of them are the caller's tenant's (the list holds at most 20), and other tenants' deployments are only counted, in `other_tenants`, absent when there are none, and `deployment_count` is how many there are in every tenant), and nothing is revoked or deleted; a deployment that names a node, or an instance placed on one, after that check is answered for the caller with 409 `NODE_IN_USE` or `NODE_DELETE_HAS_INSTANCES`, the node stays and the entry stays revoked; instance rows only waiting to be removed go with their node; a `with_offline_nodes` that is not a single boolean is 400 `SLURM_CLUSTER_INVALID` | JWT(admin) |
| POST | `/api/v1/slurm/clusters/{uuid}/apply` | The platform runs the setup on the cluster's Slurm manager node (Alibaba Cloud E-HPC through Cloud Assistant; the Slurm manager node's instance ID comes from `ehpc:GetCluster`), for entries with `can_apply` true; the request body is `{"dry_run": bool}` and `dry_run` is required (missing, not a boolean or not a single JSON object answers 400, a missing one `SLURM_CLUSTER_INVALID` with `params.field` `dry_run`), so applying is never taken by omission: `true` only checks (see below) and `false` applies; repeatable (compute nodes scaled out since get their `gres.conf` line on the next run). First every node Slurm itself lists (`scontrol -o show node`) whose configured `Gres=` has `gpu:N` and that `gres.conf` has no gpu line for gets `NodeName=<n> Name=gpu File=/dev/nvidia0` (`/dev/nvidia[0-<N-1>]` for several cards, N being its `gpu:N`; typed and socket-suffixed spellings are read too; neither the nodes nor the counts depend on the instances the account synced, so a new cluster never synced and nodes whose names do not fit `<cluster>_<host>` are covered all the same); a node that already has a gpu line (including a `NodeName` expression that covers it, a `NodeName` anywhere in the line, and a general gpu line without `NodeName`) is never touched. Then the entry's setup script is fetched and run (writes the check script and the enrollment token file, distributes them to the nodes when needed, edits slurm.conf, `scontrol reconfigure`); finally nodes still drained for the missing GPUs get `state=resume`, and an administrator's own drain stays. One run at a time per Slurm manager node: a retry after the client gave up waiting may find the previous run still going on the Slurm manager node and gets 424 `SLURM_APPLY_FAILED` (`step: run`, `reason: busy`); wait a few minutes and retry. Waits up to 6.5 minutes; success returns `{status, manager_instance, steps:[{id,status}], gres:{added,present,no_gpu_gres}, distribute:{shared,ok,failed}, resumed_nodes, resume_failed_nodes, reach, cluster}`: `status` is `ok` or `partial` (finished, but something is left to do by hand, see the steps), `steps` are, in order, `gres`, `check_script`, `distribute`, `slurm_conf`, `reconfigure`, `resume` and, when hosts were asked, `reach` last, with status `pass`, `warn` or `skip`; `reach` is the per-host answer to whether the server's address (`server_url`'s `/healthz`) can be reached, `{hosts:[{role, name, status, reason?}], nodes_unlisted?, nodes_permission?}`: `role` is `controller` or `node`, `status` is `ok`, `failed` or `unknown` (could not be asked, which is no failure), and `reason` is, for `failed`, `dns`, `connect`, `timeout`, `tls`, `http`, `no_curl` or `other`, and for `unknown`, `not_asked`, `node_not_running`, `assistant_offline` or `command_failed`; the setup script asks from the Slurm manager node itself (and from the nodes it can reach over root ssh, unless the platform asks the nodes), and the platform asks each GPU compute node through Cloud Assistant (the nodes come from E-HPC `ListNodes`; only nodes with a card that are running are asked, at most 8 at a time and 90 seconds in all, while the Slurm manager node runs its script); `nodes_unlisted` is why the compute nodes could not be listed (`permission_missing`, with `nodes_permission` the missing permission such as `ehpc:ListNodes`, or `failed`); a `failed` host makes the `reach` step `warn` and `status` `partial`; `no_gpu_gres` are node names the account's sync lists with a card whose `Gres=` in Slurm has no `gpu` (nothing was added: slurmd would refuse them; nodes the sync did not list never appear here). When it cannot run, 409 `SLURM_APPLY_NOT_APPLICABLE` (`reason`: `no_source`, `no_provider`, `not_slurm_cluster`, `cluster_unknown` (the last sync lists no node of the cluster), `cluster_listing_pending`, `cluster_listing_failed` (see the entry list), `provider_unsupported`, `revoked`); other failures are 424: `SLURM_APPLY_PERMISSION_MISSING` (`permission`, e.g. `ehpc:GetCluster`, `ecs:RunCommand`), `SLURM_APPLY_MANAGER_UNKNOWN`, `SLURM_APPLY_FAILED` (`step`: `cluster`, `assistant`, `run`, `gres`, `setup`, `resume`; `reason` is a stable word from the script, such as `busy`, `server_unreachable`, or the setup precheck's `not_root`, `slurmctld_unreachable`, `conf_unreadable`; `output` is the last lines the Slurm manager node printed; with `reason` `server_unreachable` there are also `url`, the management node address the Slurm manager node could not reach (without the one-time code), and `kind`, one of `dns`, `connect`, `timeout`, `tls`, `http`, `no_curl`, `other`, taken from curl's exit status). **`dry_run: true` only checks and changes nothing**: no `gres.conf` line is added, no file written, nothing distributed, slurm.conf untouched, no `scontrol reconfigure`, no node resumed; it runs the same read-only logic, so what it reports is what the following `dry_run: false` does. Its failures and refusals have the apply's codes (a Slurm manager node that printed something other than a plan is 424 `SLURM_APPLY_FAILED` too); success returns `{dry_run: true, status, manager_instance, slurm_cluster, gres:{would_add:[{node,files,line}],present,no_gpu_gres}, script:{check_script,token_file,shared,fstype,copy_to,copy_files}, conf:{path,changed,interval,node_state,block,chained_program?,chained_state?,commented:[{line,key,value}],includes,unnamed_program?}, configless, rearm, resume_nodes, warnings, reach, cluster}`: `would_add` are the gres lines it would append (`line` is the text written to `gres.conf`); with `shared` false, `copy_to` are the nodes it would copy `copy_files` to; `conf.block` are the three settings of the block it would add, as written; `conf.changed` false means slurm.conf is already as the setup would write it; `commented` are the cluster's own `HealthCheck*` settings it would keep as comments in place (their program keeps running through the check script: `chained_program`, `chained_state`); `includes` and `unnamed_program` are the `Include` files the setup cannot see into and a program slurmctld runs that slurm.conf does not name; with `configless` false, slurm.conf has to be copied to the nodes by hand; `rearm` true means an earlier armed agent uninstall would be undone; `resume_nodes` are the nodes that would be resumed; `warnings` are codes that would each make the setup end `partial`: `conf_include`, `program_not_in_conf`, `not_configless`, `no_gpu_gres`, `server_unreachable` (a host cannot reach the server's address, `reach` says which; asked read-only as above), and `status` is `partial` with any, else `ok`. Only the `GWKS_APPLY` and `GWKS_SLURM` marker lines the script prints are read. The command Cloud Assistant gets holds only a one-time setup URL (`/slurm/setup.sh?once=<code>`; the random code lives in server memory only, is valid for ten minutes, works once, and is dropped when the apply ends unspent); the enrollment token appears only in the script body the Slurm manager node downloads (which writes it to the root-only token file), so the invocation record the cloud account keeps for 30 days holds no token; the two uninstall steps (`remove`) work the same way | JWT(admin) |
| POST | `/api/v1/slurm/clusters/{uuid}/remove` | The platform runs one of the two uninstall steps on the Slurm manager node, under the same conditions as apply (a revoked entry may be removed): `{"step":"uninstall_agents"}` makes every node's check script uninstall its agent on its next run and returns `wait_seconds` (one health-check interval) and `next_step: "remove_check"`; after that wait `{"step":"remove_check"}` restores slurm.conf and runs `scontrol reconfigure` (`status: "noop"` when there was nothing to restore). Returns `{step, status, manager_instance, wait_seconds, next_step?, cluster}`; an unknown `step` is 400 `SLURM_CLUSTER_INVALID`; failures as for apply | JWT(admin) |
| GET | `/slurm/setup.sh?token=` | The setup script the Slurm manager node runs, by enrollment token (`text/x-shellscript`; options `--remove`, `--uninstall-agents`, `--interval N`, `--check` (only checks and changes nothing, prints the same `GWKS_SLURM` markers with `status=plan` in place of `status=ok`, plus `install_mode`, `distribute_plan` and `conf_comment`, ending `step=done mode=check`; not combinable with `--remove` or `--uninstall-agents`); every step prints one `GWKS_SLURM key=value` marker line). An unknown token is 404; a revoked token still serves it (uninstalling needs it). The platform's own run on a cloud cluster's Slurm manager node uses `?once=<code>` instead (one-time, see apply); an unknown, spent or expired code is 404 | enrollment token / one-time code |
| GET | `/slurm/check.sh?token=` | The check script, by enrollment token (setup also writes it to the script directory); it carries no token: setup writes the token to a `token` file in the script directory (readable by root only) and the check script reads it; as above | enrollment token |
| GET | `/slurm/token-status?token=` | The one question the check script asks before it installs an agent: `{"status":"active"\|"revoked"\|"unknown"}`, nothing else; a revoked token installs no new agent (agents already enrolled keep running) | enrollment token |
| POST | `/api/v1/slurm/enroll` | The agent trades `{token, slurm_cluster_name, node_name}` for a node token: returns `{node_uuid, node_token, settings:{sbatch_args,idle_return_seconds,pending_timeout_seconds,account_user}}`. The same Slurm node of the same entry always gets the same node; the token binds `slurm_cluster_name` on first use and any other Slurm cluster is 403 `SLURM_ENROLL_REFUSED` (`params.reason: other_cluster`); an unknown or revoked token is 403 (`unknown_token`); a node another entry of the same Slurm cluster holds (seen within 15 minutes) is 403 (`node_taken`, `params.entry` names the holder); a new node an enrollment guard refuses is 403 (`enrollment_refused`, `params.refusal_code` is the guard's code; the agent does not fall back to a saved identity, asks again at most once a minute and joins once there is room; a node that already joined does not pass the guard when it enrolls again) | enrollment token |
| POST | `/api/v1/slurm/gpu-nodes` | An enrolled agent reports its Slurm cluster's nodes (`sinfo -a`, hidden partitions included): `{digest, state_digest, nodes?:[{name,listed_only?,state,reason?,gpus}]}`, with the node's own token (`Authorization: Bearer`). `digest` is a digest of the membership (node names, whether each is a GPU node, GPU counts), `state_digest` of the GPU nodes' states and reasons; a `listed_only` node has no `gpu` GRES and is kept by name alone (so that "no longer listed" means "left the cluster"; it is not counted as a GPU node). The server remembers the two digests it last stored per entry and answers with the settings alone when both repeat, without reading the database; when one differs (and the entry's list was not written within the last minute) it answers `need_nodes: true` and the agent reports again with `nodes` (an empty array means the cluster has no nodes). Only a changed membership replaces the table; when just states or reasons changed, only the changed rows are updated, and nothing is written when none did. Returns `{need_nodes, settings}`; a token that is not a Slurm node's is 401 | node token |

## Models

| Method | Path | Description | Authentication |
|---|---|---|---|
| GET | `/api/v1/models` | List models; supports `page`/`page_size`, `q`, `source` (`huggingface/modelscope/url/local`), `operation`, and `source_id`. The last three accept comma-separated values; `source_id` uses case-insensitive whole-value matching. `sort` accepts `name/source/source_id/published_at/created_at/weight/presence`. Paginated responses return a `presence{ready_nodes,cached_nodes,ready_storages,in_flight,in_flight_percent,failed}` presence summary and a `summary` for all models; query model details for per-location information; `batch_delete_limit` is the most models one batch deletion deletes, and `batch_delete_filter_selectable` says whether the current filter results (`total` of them) can be deleted in one batch (more than 0 and no more than the limit), which the console reads to offer "select all filter results". See [List Filtering and Presence Summary](#列表筛选与就位汇总) | JWT |
| GET | `/api/v1/models/presence?ids=1,2` | Read only the requested models' presence summaries for download progress. `ids` is required: comma-separated positive integers, at most 200 entries, deduplicated. Returns an object keyed by model ID, with the same fields as list `presence`. Known models with no copies have zero counters; unknown/deleted IDs are omitted. Invalid, empty or excessive input returns 400; storage read failure returns 500. Progress events refresh current-page summaries; state/model changes still refresh the list | JWT |
| POST | `/api/v1/models` | Register a model from a public repository (HF/ModelScope). When the source site answers that it has no such repository or revision, returns 422 `MODEL_REPO_NOT_FOUND` / `MODEL_REVISION_NOT_FOUND` and registers nothing; with `force: true` in the body it registers anyway. A site that is unreachable, refuses access (401/403), or whose 404 comes only from a mirror does not block registration (201); `metadata_notice` says why. When a model with the same source, source ID (case-insensitive), revision and subfolder is already registered, returns 409 `MODEL_ALREADY_REGISTERED` with the existing model in `params.id` and `params.name`, and leaves it unchanged; without a revision, the commit the site pins decides | JWT |
| POST | `/api/v1/models/preview-url` | Preview an HTTP model directory (`url`); requires an http/https URL with a hostname and no embedded credentials. Invalid URLs return 400 `MODEL_SOURCE_URL_INVALID`; valid but unreadable directories return 502 `HTTP_DIRECTORY_UNREACHABLE` | JWT |
| POST | `/api/v1/models/register-url` | Register an HTTP model directory (`source_url`, optional `source_id` and `name`); URL validation is the same as preview-url. Returns 201 on successful registration. When the source ID is already registered from another address: if the new directory has the same weight byte count as the registered model, it is the same model at a new address, so the record's `source_url` changes to the new address and the files nodes already hold are kept; if the byte counts differ or cannot be compared, it returns 409 `MODEL_SOURCE_ID_TAKEN` and leaves the existing record unchanged | JWT |
| POST | `/api/v1/models/local/preview` | Preview whether a local directory on a node can be registered as a model. With `storage_id`, inspection uses the selected storage root on that node. A directory on a shared mount returns `MODEL_FILE_SHARED_MOUNT`. | JWT |
| POST | `/api/v1/models/local` | Register a local model on a node. `create_only: true` requires `storage_id` and revalidates the directory. An incompatible architecture for the same model ID returns 409 `MODEL_SOURCE_ID_TAKEN`. An existing copy returns 409 `MODEL_ALREADY_REGISTERED`. Ordinary registration can still refresh model metadata. A shared mount returns `MODEL_FILE_SHARED_MOUNT`, and a pending deletion prevents refresh. | JWT |
| GET | `/api/v1/models/{id}/logo` | Get the model logo image | JWT |
| GET | `/api/v1/models/{id}` | Get model details | JWT |
| PATCH | `/api/v1/models/{id}` | Change the source ID of a local / HTTP-directory model (`{"source_id"}`; `source_id_editable` in the details says whether it can be changed). A public-repository model returns 400 `MODEL_SOURCE_ID_FIXED`, a name another model already has returns 409 `MODEL_SOURCE_ID_TAKEN`, and an in-progress copy, download, or removal returns 409 `MODEL_TRANSFER_ACTIVE`. Existing copies keep their paths | JWT |
| DELETE | `/api/v1/models/{id}` | Delete a model. When deployments reference it the answer is 409 `MODEL_IN_USE`, with `params.deployments` listing each `{id, name, state, instances}` and `count` how many of them are the caller's tenant's (the list holds at most 20); models are shared by every tenant, so only the caller's tenant's deployments are named, and other tenants' deployments that reference it are only counted, in `other_tenants` (absent when there are none), and `deployment_count` is how many there are in every tenant (the params are described in [Refusals of Something Still in Use](api-conventions.md#仍被使用的拒绝)). `deletable_with_deployments` says whether the caller may delete them together with the model: all of them are stopped with no instance row left (a stopped or failed row still there means teardown or a resource release is not done), and all are in the caller's tenant or the caller is a platform administrator; then `?delete_stopped_deployments=true` deletes those deployments (other tenants' included) together with the model in one transaction, and a running one, or other tenants' deployments the caller may not delete, still refuse the whole deletion | JWT(admin) |
| POST | `/api/v1/models/batch-delete` | Delete models in a batch (rules in [Rules for Batch Operations](../dev/batch-operations.md)). The body gives either `ids` (the selection or the current page) or `filter` (the current filter results: `{q, source[], operation[], source_id[]}`, meaning what the query parameters of `GET /api/v1/models` mean); `filter` must come with `expected_total`, the count the user confirmed, and when the server evaluates it again to another count the answer is 409 `BATCH_SELECTION_CHANGED` (`params.expected`, `params.matched`) and no model is deleted. Optional `delete_stopped_deployments` means what it does for a single delete. An empty scope is 400 `BATCH_SELECTION_EMPTY`; more than `batch_delete_limit` (200) is 400 `BATCH_SELECTION_TOO_LARGE` (`params.limit`, `params.count`); a malformed scope is 400 `FIELD_INVALID`. Each model follows the single delete's semantics; all are deleted in one transaction, each under its own savepoint, so a refused model does not affect the others. Returns 200 `{total, deleted, not_found, failed, items[]}`, `items` in ascending id order, each `{id, name?, status, code?, params?, message?, deleted_deployments?, deleted_other_tenants?}`: `status` is `deleted`, `not_found` (already gone, not a failure) or `failed`; `deleted_deployments` are the caller's tenant's deployments deleted with the model, `{id, name}`, and `deleted_other_tenants` counts other tenants' deployments deleted with it (only a platform administrator may; absent when there are none); a failed item's `code` and `params` are the ones the single `DELETE` answers for the same cause (such as `MODEL_IN_USE` with its `deployments`, `other_tenants` and `deletable_with_deployments`; a cause the single delete answers with 409 `CONFLICT`, such as an unconfirmed cache deletion, is `CONFLICT` on the item too, with the same English `message`). A failed database write answers the whole batch 500, with nothing deleted | JWT(admin) |
| POST | `/api/v1/models/{id}/metadata/refresh` | Fetch model metadata again (config/README/logo). When nothing was read, the error is what the source site answered: 404 `MODEL_REPO_NOT_FOUND` / `MODEL_REVISION_NOT_FOUND`, 403 `MODEL_REPO_ACCESS_DENIED` (`params.host`, `params.repo`, and `params.status` are the site and its HTTP status); when the site gave no answer about the repository, 502 `MODEL_METADATA_UNREACHABLE` or `MODEL_METADATA_FORBIDDEN` | JWT |
| POST | `/api/v1/models/{id}/download` | Start a public repository download: `storage_id` selects the storage (defaults to the default storage when omitted). For local storage, also provide `node_uuid` or `node_uuids`; for shared storage, one writer node downloads the model once. A node or shared storage that already holds the model is not downloaded to again: 200 `{"status":"present"}` when all of them hold it, otherwise 202 `{"status":"downloading"}` | JWT |
| POST | `/api/v1/models/{id}/download/cancel` | Cancel a model download in a specified storage (`storage_id`; local storage also requires `node_uuid`); an empty body, whitespace, and `{}` all select the default storage, while local storage still requires `node_uuid`; retain downloaded data for retry | JWT |
| POST | `/api/v1/models/{id}/copy` | Copy model files between two locations: `source`/`target` each contain `{storage_id, node_uuid?}`. Copy locally when the same node can read the source and write the target; otherwise, transfer directly between nodes. Returns 400 if the source and target are the same location; shared storage is identified by storage ID (ignoring the node). State conflicts such as offline or non-writable storage still return 409 | JWT |
| POST | `/api/v1/models/{id}/nodes/{uuid}/cache/retry` | Retry a failed NFS Cache copy (`preparation.retryable=true`), with request body `{storage_id}`; returns 202 when accepted. Returns 409 `MODEL_CACHE_RETRY_BLOCKED` if the task has not failed, the node is disconnected, capacity is insufficient, termination of the previous task is unconfirmed, or a concurrent change occurs | JWT |
| DELETE | `/api/v1/models/{id}/storages/{storage_id}` | Delete model files from shared storage (and all node caches for NFS with caching), returning `{"deleted","size_bytes","files_kept"?}`; returns 409 `MODEL_IN_USE` while active deployments read it, whose `params.deployment_ids` lists only the caller's tenant's deployments and whose `other_tenants` counts the others, absent when there are none; returns 409 `STORAGE_SHARED_BY_OTHER_CONTROL_PLANES` if another gpuworks control plane is using it. Use `?force=1` to force deletion. When this installation's control plane identity cannot be read or saved, nothing is deleted and no node is asked: a lost database connection returns 503 (retryable), another database error 500. An imported directory is checked again first, through a writable node that can inspect it: when it is no longer one complete model (such as a parent directory imported with force), only the record is deleted, the files are kept and `files_kept` is true; when the directory is no longer there, only the record is deleted; when every writable node runs an older agent it returns 409 `AGENT_UPGRADE_REQUIRED`, and when the check fails it returns 409, deleting nothing in either case. Follow the [storage recovery procedure](../how-to/storages.md) to verify a pending removal after writer retirement. | JWT(admin) |
| POST | `/api/v1/models/{id}/register-path` | Register an existing path on a node as local files for this model | JWT |
| POST | `/api/v1/models/{id}/nodes/{uuid}/sync` | Perform direct peer sync from an explicitly selected source node (`source_node`, optional `rate_limit_kib_s`; when no source node is provided, retry using the source node from the failed record) | JWT |
| POST | `/api/v1/models/{id}/nodes/{uuid}/sync/probe` | Test the direct-connection handshake from the source node to the target node without transferring bytes | JWT |
| POST | `/api/v1/models/{id}/nodes/{uuid}/sync/cancel` | Cancel peer sync | JWT |
| DELETE | `/api/v1/models/{id}/nodes/{uuid}` | Evict model files from a node (local storage or node cache; `?storage_id=` specifies the storage), returning `{"logical_bytes","physical_bytes","files_kept"?}`. Rejects nodes occupied by an active deployment with 409 `MODEL_IN_USE`, whose `params.deployment_ids` lists only the caller's tenant's deployments and whose `other_tenants` counts the others, absent when there are none. Any download in progress at that path is canceled first, and the operation waits for it to end; you can download again immediately after the response. A registered or imported directory is checked again first: when it is no longer one complete model (such as a parent directory registered with force), only the record is deleted, the files are kept and `files_kept` is true; when the directory is no longer there, only the record is deleted; when the node runs an older agent it returns 409 `AGENT_UPGRADE_REQUIRED`, and when the check fails it returns 409, deleting nothing in either case. Deleting an existing copy requires `file_id` and `expected_path`. Relative paths also require `expected_root`. A changed path or root returns 409 `MODEL_FILE_CHANGED`. For an existing pending operation, `MODEL_FILE_CHANGED` also carries `removal_id`. Online read-only confirmation requires the original confirmation parameters and `verify_removal_id`. It clears the registration only when the agent verifies the original volume identity and finds neither the model path nor its staged data. An ordinary retry also checks the original volume. For legacy operations without volume identity, retry cleanup only when the staged directory still exists and matches the recorded identity. Otherwise verify the original disk offline. An agent without the capability for the requested operation returns 409 `AGENT_UPGRADE_REQUIRED`. | JWT(admin) |

Automatic downloads, copies, and deployment acquisition keep different models in separate directories within the same storage and node. An empty `revision` still selects the source's default branch and remains distinct from explicit `main`. If another model owns the historical default directory, the new copy uses a `-model-<model ID>` suffix and retains it on retries. Ownership checks also recognize absolute paths reported by agents. If the suffixed directory is occupied too, writes are rejected; download, copy, and sync return 409 `MODEL_FILE_PATH_OCCUPIED` (`storage_id`, `path`, `model_id`). Existing copies are not moved automatically, and manual registration retains the caller's chosen directory. This check does not identify different storage definitions or symlinks that refer to the same physical directory.

### List Filtering and Presence Summary

Local-node and shared-storage rows in model details may include `transfer_error_code`. Final file-listing outcomes are `MODEL_DOWNLOAD_NETWORK_EXHAUSTED` (temporary network or upstream retries exhausted), `MODEL_DOWNLOAD_SOURCE_NOT_FOUND` (repository or revision missing), `MODEL_DOWNLOAD_SOURCE_ACCESS_DENIED` (401/403), `MODEL_DOWNLOAD_SOURCE_THROTTLED` (persistent rate limiting), and `MODEL_DOWNLOAD_SOURCE_REJECTED` (another definite source rejection). `message` retains the original platform and address error details; the page displays both category and detail. `retry` appears while a download waits to retry the same address, as `{attempt, attempts, wait_seconds, throttled, cause, file, listing}` (`file` is the repository path being retried, at most 256 bytes: a longer one is cut from the front, keeping the file name at its end, and gets a `…` prefix, and control characters, bidi control characters and line and paragraph separators are replaced with U+FFFD, so it is not always the path verbatim and must not be matched exactly against the repository's file list; a retry of the file list has `listing: true` and no `file`): the next attempt is number `attempt` of `attempts`, `wait_seconds` from the report; `throttled` means the source asked for the wait (429/503), otherwise `cause` is the innermost text of the last failure (at most 160 bytes, shown as evidence only). It comes from the agent's live progress and is kept in memory only: it disappears once bytes arrive or the address changes, and it is never stored. An older agent sends none, and the field is then omitted. Older agents, unknown errors and mixed failure categories across sources may omit the field; omission does not mean success. Restarting a download clears its old download error code and assigns a new transfer ID. Late reports from the old task cannot overwrite the new one. On a peer sync row left at `download_required`, `transfer_error_code` says why the copy ended: `PEER_TRANSFER_CANCELED` (an operator cancelled it), `PEER_TRANSFER_INTERRUPTED` (the server process coordinating it stopped and the source node was gone when the copy was taken over), `PEER_SOURCE_DISCONNECTED` (the source node's session with the coordinating server ended while it was sending, with the session error in `message`), `PEER_DIRECT_CONNECT_FAILED` (the source node could not connect to the target and the copy was not relayed, with the dial error in `message`), `PEER_SOURCE_UNAVAILABLE` (the selected source node was offline, no longer held a complete copy or shared no storage-sync network with the target when it was chosen or the copy started, or between two relay-busy attempts), `NODE_OFFLINE` (the target node went offline between two relay-busy attempts), `PEER_TARGET_UNCONFIRMED` (the source sent everything, but the target did not report within the confirmation wait that it installed the copy), `PEER_PUBLIC_DOWNLOAD_UNAVAILABLE` (an automatically sourced copy failed and the public download could not be prepared instead, with the reason in `message`), or `PEER_TRANSFER_FAILED` (any other failure, with the original text in `message`); each can be retried. `PEER_NO_SOURCE` (no online node has the model and the model has no public source) needs a node with a copy online, or a source set on the model, first. When the source or target node refuses the copy because its storage is being remounted, the row stays `syncing` with `transfer_error_code` `STORAGE_REMOUNTING` and tries once more from the same source; if the very next attempt is refused for a remount too, it stops at `download_required`: a refusal by the source records `PEER_SOURCE_UNAVAILABLE`, one by the target records `PEER_TARGET_STORAGE_UNAVAILABLE`, with the node's own text in `message`. Failures the target node reports, and its refusals, carry target-side codes, with the node's own text in `message`: `PEER_RECEIVE_INTERRUPTED` (the archive did not arrive whole: the connection broke, or the source did not connect in time), `PEER_TARGET_DISK_FULL` (the target has no room), `PEER_COPY_INVALID` (the copy that arrived does not unpack or fails its check), `PEER_TARGET_STORAGE_UNAVAILABLE` (the target storage is unusable), `PEER_TARGET_UNSUPPORTED` (the target runtime cannot load image archives), `PEER_ARCHIVE_TOO_LARGE`, and `IMAGE_ARCHIVE_LOAD_FAILED` (the image archive arrived and did not load); they replace the server's `PEER_TRANSFER_FAILED` and `PEER_TARGET_UNCONFIRMED`. A source node that could not finish sending because of its own copy gives a source-side code, with the source's own text in `message`: `PEER_SOURCE_UNAVAILABLE` when, asked to send, it no longer held a complete copy (the model directory is gone or unfinished, or its runtime has no such image), and `PEER_SOURCE_READ_FAILED` when the copy is there and did not read (its check before sending, or a model file that went missing or did not read once the send was under way, or saving the image failed); check the copy on the source node or choose another source. A failure report without a code from an older agent records `PEER_TRANSFER_FAILED`.

`GET /api/v1/models` without pagination parameters returns all models with presence details for each node and storage. The models are the platform's catalog and read the same in every tenant, but where their files lie belongs to the fleet: a caller outside the default tenant reads this list and `GET /api/v1/models/{id}` without `nodes` and `storages`, every other field the same; filters and sorting still work on the full rows.
With `page` or `page_size`, it returns `{items, page, page_size, total, summary}`:

- Each row omits `readme`, `nodes`, and `storages`, and uses `presence{ready_nodes, cached_nodes, ready_storages, in_flight, in_flight_percent, failed}` to summarize presence instead; query `GET /api/v1/models/{id}` for details.
- `summary{registered, ready_files, sources, weight_gib}` covers all models and is unaffected by filters.

Use the query parameters as follows:

| Parameter | Usage |
|---|---|
| `q` | A substring of the name, source ID, or revision |
| `source` | `huggingface`, `modelscope`, `url`, or `local`; separate multiple values with commas |
| `operation` | Capability type; separate multiple values with commas. Matching any value is sufficient |
| `source_id` | Case-insensitive whole-value matching of source IDs; separate multiple values with commas. Use this to find registered models by a template's weight source |
| `sort` | `name`, `source`, `source_id`, `published_at`, `created_at`, `weight`, or `presence`; `published_at` is the creation time on the source site, falling back to the most recent update time when unavailable; `presence` sorts by the number of nodes where the model is ready |

### Register an Existing Node Path

The request for `POST /api/v1/models/{id}/register-path` is
`{"node_uuid":"…","path":"/data/existing-model","storage_id":1}`.
`path` is the host path of an existing directory on the node. Provide an absolute path; it can be outside the selected local storage root.
`storage_id` selects the storage to which the record belongs, rather than restricting the path. If omitted, it uses the storage of the model's existing copy on the node first, or the default local storage otherwise.
This operation only registers existing files; it does not copy or move directories. To import a library from shared storage, use the storage scan/import endpoints.

Returns `200 {"status":"registered"}` on success. The node inspects the directory (the agent's `model.inspect_dir`) and returns every finding; the management node decides whether to register it:
the directory is registered only when it is readable, contains non-empty files, has no incomplete downloads, and its metadata identifies exactly one complete model entry. Formats with embedded metadata, such as GGUF, do not require `config.json`. `registered` means the selected model directory has been registered;
it does not guarantee that the engine can load the model. Do not treat a request as invalid because the path is outside the storage root.

`"force":true` is for a directory the recognition rules or code misjudge. An empty directory (`empty_model_directory`), an unfinished download (`unfinished_download`; delete the `.part` file when it is a leftover), or a known component of another model (`model_component`) still prevents registration. Other findings may be overridden, including no or several recognized models, an unknown component, missing files and unreadable files.
The success response lists them in `registration_findings` (`status` is `warn`), and the server log records a warning with the node, path and checks it went past. A registration that goes past findings does not rewrite the model's existing metadata; for a complete directory, `force` changes nothing. `POST /api/v1/models/local` and each item of `POST /api/v1/storages/{id}/import` accept the same `force` with the same check and decision; an import item's findings are in `imported[].registration_findings` and a refusal is in `failed[].error_detail`.

An empty `path` returns 400; a missing target model returns 404. A directory that fails the check returns 409 `MODEL_DIRECTORY_REJECTED`, with every finding in `params.findings` (`check`, `status`, `path`, `detail`; those that refused it are `fail`) and `params.forceable` true when retrying with `"force":true` would register it (always false for a refusal with `force`), and the existing registration is not replaced.
`.part`/`.part.state` leftovers beside a file complete at the size `.part.state` records do not count as unfinished downloads. If the agent does not support `model.inspect_dir`, the endpoint returns `AGENT_UPGRADE_REQUIRED`; upgrade the agent first. Errors such as unavailable RPC to the actual node may also return 409; handle them according to the error details.

## Images / Storages (Image Catalog and Storage Policies)

| Method | Path | Description | Authentication |
|---|---|---|---|
| GET | `/api/v1/images` | List image series | JWT |
| GET | `/api/v1/images/versions` | List image version rows; each row includes `present_nodes`/`total_nodes` and `reference_count`, without per-node rows (see series details for node rows) | JWT |
| GET | `/api/v1/images/engines` | Get the engine dictionary `[{"name","label"}]` for image forms, in display order: all deployment engines plus the catalog-only `vllm-omni` | JWT |
| GET | `/api/v1/images/community/repos` | Get community image repository cards (the six built-in categories merged with the `image_community_catalog` setting, without tags) | JWT |
| GET | `/api/v1/images/community/browse` | Use `?repo=` to list all upstream tags for the repository (any repository is allowed, with no semver filtering; cached in memory for 1 hour). An empty or malformed repository name returns 400; an upstream report that the repository does not exist returns 404 | JWT |
| PATCH | `/api/v1/images/versions/{id}` | Update an image version row: accepts only `enabled` and `registry_sources` (acquisition URLs can also be added to system versions). Other keys return 400 `REQUEST_FIELD_UNKNOWN` (`params.field` the key), and a body that is not valid JSON 400 `IMAGE_VERSION_PATCH_INVALID`; the image catalog does not hold startup configuration (ADR 0031) | JWT(admin) |
| GET | `/api/v1/images/{id}` | Get image series details; each version's node rows include `node_name`, `node_state`, `image_digest_id`, and `updated_at`. Rows acquired through peer sync also include `source_node_name`. `state` only says whether the node's runtime holds the image; the outcome of the last acquisition is in `transfer_error_code` and `message`: `present` with `transfer_error_code=IMAGE_REFETCH_FAILED` means a forced re-fetch failed and the node kept the image it had, with the failure reason in `message`, kept until the next acquisition; `PEER_TRANSFER_CANCELED` means an operator cancelled the peer transfer; `PEER_DIRECT_CONNECT_FAILED` means the source node could not connect to the target and the copy was not relayed, with the dial error in `message`; `PEER_TRANSFER_INTERRUPTED` means the server process coordinating the peer transfer stopped and the source node was unavailable when the transfer was taken over, and the transfer can be retried; `PEER_SOURCE_DISCONNECTED` means the source node's session with the coordinating server ended while it was sending, with the session error in `message`, and the transfer can be retried; `PEER_SOURCE_UNAVAILABLE` means the selected source node was offline, no longer had the image or shared no storage-sync network with the target when it was chosen or the copy started, or between two relay-busy attempts; `NODE_OFFLINE` means the target node went offline between two relay-busy attempts; `PEER_TARGET_BUSY` means the target is already receiving this image in another transfer; `PEER_ARCHIVE_TOO_LARGE` means the image archive exceeded the peer transfer size limit; `PEER_TARGET_UNCONFIRMED` means the archive was sent but the target did not report its load within the confirmation wait; `PEER_TAKEOVER_FAILED` means the server process coordinating the transfer stopped and, with the source node online, the copy could not be started again within the grace; `PEER_TRANSFER_FAILED` means any other failure, with the original text in `message`; each of these can be retried. Failures the target node reports, and its refusals, carry target-side codes, with the node's own text in `message`: `PEER_RECEIVE_INTERRUPTED` (the archive did not arrive whole: the connection broke, or the source did not connect in time), `PEER_TARGET_DISK_FULL` (the target has no room), `PEER_COPY_INVALID` (the copy that arrived does not unpack or fails its check), `PEER_TARGET_STORAGE_UNAVAILABLE` (the target storage is unusable), `PEER_TARGET_UNSUPPORTED` (the target runtime cannot load image archives), `PEER_ARCHIVE_TOO_LARGE`, and `IMAGE_ARCHIVE_LOAD_FAILED` (the image archive arrived and did not load); they replace the server's `PEER_TRANSFER_FAILED` and `PEER_TARGET_UNCONFIRMED`. A source node that could not finish sending because of its own copy gives a source-side code, with the source's own text in `message`: `PEER_SOURCE_UNAVAILABLE` when, asked to send, it no longer held a complete copy (the model directory is gone or unfinished, or its runtime has no such image), and `PEER_SOURCE_READ_FAILED` when the copy is there and did not read (its check before sending, or a model file that went missing or did not read once the send was under way, or saving the image failed); check the copy on the source node or choose another source. A failure report without a code from an older agent records `PEER_TRANSFER_FAILED`. A `present` row with one of these peer transfer codes means a forced re-fetch failed with that code and the node kept the image it had | JWT |
| PATCH | `/api/v1/images/{id}` | Update an image series: `enabled`; community/custom series also allow changes to `common_args`/`common_env` (system series return 400 `OFFICIAL_IMAGE_SERIES_MANAGED`) | JWT(admin) |
| DELETE | `/api/v1/images/{id}` | Delete a community/custom image version; system images return 400 `OFFICIAL_IMAGE_DELETE_FORBIDDEN`. Returns 409 `IMAGE_IN_USE` (`deployment_count`, `instance_count`, `model_count`) if still referenced by deployments, unfinished instances, or models (using the same reference criteria as system image deletion/deprecation) | JWT(admin) |
| DELETE | `/api/v1/image-series/{id}` | Delete a community/custom image series; returns 409 `IMAGE_IN_USE` if any version is still referenced (the same params, summed over the versions) | JWT(admin) |
| POST | `/api/v1/images/import` | Accepts two request body types: a system catalog manifest with `schema_version` (schema 2/3; other values return 400), or `{"series":[...]}` for community/custom additions (cannot set `source=official`). A custom addition's JSON is read by the [request body](api-conventions.md#请求体) rules: an unknown key, a wrong type or a key stated twice is answered `REQUEST_FIELD_*`. The older keys files exported by older releases state are accepted and not used: a series' `vendors`, and a version's `vendors`, `supported_gpus`, `unsupported_gpus` and the launch defaults moved off the catalog (`command_mode`, `model_mount_path`, `entrypoint_display`, `cmd_display`, `env`, `docker_args`, `extra_mounts`; ADR 0031). Beside `{items, total}` the response carries `ignored_keys`, the path of every older key taken and not used, in file order (such as `series[0].versions[1].env`), `[]` when there is none. These keys are kept until the releases before ADR 0031 leave support; after that they are answered `REQUEST_FIELD_UNKNOWN` like any other undeclared key. YAML (a YAML `Content-Type`, or a body that is not JSON) is read by the same rules: an unknown key, a key stated twice or a wrong type (including a list or a mapping where text goes) is answered with the same `REQUEST_FIELD_*` and path. YAML names only the line, so when the value's kind, its text and its target type still cannot tell which of several candidates on one line it is (flow style), `params.field` is `body` with no `expected` | JWT(admin) |
| POST | `/api/v1/images/sync` | Update the system image catalog from the release channel; ignores the request body and returns version counts and series. When the catalog in force was uploaded by hand and differs from the channel's, it is replaced only with `?replace_uploaded=true`. For errors, see [Catalog Import Results](#目录导入结果) | JWT(admin) |
| POST | `/api/v1/images/preview-archive-url` | Parse a `docker save` archive URL before downloading: `{"url"}` → `url`, `size_bytes`, `repo_tags`, `previewable`, and optional `metadata_by_tag` with the engine, framework, their versions, and host architecture per reference | JWT(admin) |
| GET | `/api/v1/images/nodes/{uuid}/runtime-images` | List tagged node images. Optional query parameter `namespace`. Returns references, immutable identities, sizes, and source and deployment namespaces. | JWT(admin) |
| POST | `/api/v1/images/nodes/{uuid}/runtime-images/inspect` | Inspect the selected image configuration for catalog fields. Submit the same selection plus `node_uuid` as `runtime_image` alongside one custom version to `POST /api/v1/images/import`. | JWT(admin) |
| POST | `/api/v1/images/nodes/{uuid}/preview-archive-path` | Preview a local image tar on the selected node. Accepts `{"archive_path":"/absolute/file.tar"}` and returns `repo_tags` and optional `metadata_by_tag` to prefill the selected reference and its configuration. `IMAGE_ARCHIVE_PREVIEW_FAILED` includes `params.reason` for a missing file, permission refusal, non-regular file, invalid archive or timeout. | JWT(admin) |
| POST | `/api/v1/images/{id}/nodes/{uuid}/sync` | Trigger image acquisition on a node: an empty request body pulls according to [Pull Settings](../how-to/configure-pull-settings.md) (uses the same candidates as deployment startup; you cannot specify a repository); `source: url` / `url-relay` imports an HTTP archive; or use direct peer sync from `source_node` (optional `rate_limit_kib_s`, unrestricted by sync groups). Admins can load a compute-node file with `source: local` and an absolute `archive_path`. Specify `force: true` to replace a present image; active transfers keep their ownership. When the image is already present, a local import without force returns 202 with state `present` and no transfer ID. A node that cannot start loading the file returns 409 `IMAGE_ARCHIVE_LOAD_FAILED` with a classified `params.reason`. Invalid paths or mixed sources return 400 `IMAGE_ARCHIVE_PATH_INVALID`. A `source` value other than `""`, `default`, `url`, `url-relay`, or `local` returns 400 `IMAGE_SOURCE_REMOVED`; returns 409 `IMAGE_SOURCE_FORBIDDEN` if source rules leave the node with no available pull source. With `"force":true`, pulls again even if the image is already `present` on the node. When the target node's agent has just disconnected and sent a heartbeat within the last 30 seconds, the request waits up to 5 seconds for it to reconnect before going on, and a retry does the same; if it does not reconnect in time, or the node was already offline before that, the response is 409 with `error` `target node is offline`. `source_node` is not waited for: a source with no connection is answered at once with 409 (`selected source node is offline…`), so another source can be chosen | JWT (admin for local files) |
| POST | `/api/v1/images/{id}/nodes/{uuid}/sync/probe` | Test the direct-connection handshake from `source_node` to the target node without transferring bytes | JWT |
| POST | `/api/v1/images/{id}/nodes/{uuid}/sync/retry` | Retry image acquisition on a node; peer sync reuses the recorded source node and previous rate limit. A local retry requires an admin to supply `source: local` and `archive_path` again. An empty retry of a previous local import returns 400 `IMAGE_ARCHIVE_PATH_REQUIRED` | JWT (admin for local files) |
| POST | `/api/v1/images/{id}/nodes/{uuid}/cancel` | Cancel an image transfer in progress on this node | JWT |
| DELETE | `/api/v1/images/{id}/nodes/{uuid}` | Delete this image from the node | JWT(admin) |
| POST | `/api/v1/images/{id}/nodes/{uuid}/inspect` | Read the image's OCI configuration (`entrypoint`/`cmd`/`env`/`volumes`) and image ID on the node; configuration is returned only in the response and is not written back to the catalog | JWT(admin) |
| GET | `/api/v1/storages` | List storage (type, path or export, node summary and problem nodes, model count, and deployments using it); for a local storage `nodes.on_shared_fs` is the number of nodes on which its directory sits on a shared filesystem, and with `?all_nodes=1` those nodes' states carry `shared_fs:{type,source?}` (such as `nfs4`, `10.0.0.5:/opt`; `type` is `network` when mountinfo did not say) | JWT |
| GET | `/api/v1/storages/{id}` | Get a single storage; `?all_nodes=1` returns the status of each node. Node statuses carry `checks` (each with `id`, `status` and an optional `message`); check `mount_options` compares the options the node mounted with against the storage's current effective options: `pass` when they match, `warn` with code `STORAGE_MOUNT_OPTIONS_OUTDATED` (`params`: `mounted`, `wanted`), `skip` when they cannot be compared, with code `STORAGE_MOUNT_OPTIONS_UNKNOWN` (the node's options are not known), `STORAGE_MOUNT_OPTIONS_NOT_MOUNTED` (not mounted yet) or `STORAGE_MOUNT_OPTIONS_NODE_OFFLINE` (node offline), and `na` for mounts the agent does not make (local, mounted shared directories, existing mounts); outdated options do not make the node unavailable. Node statuses also carry `can_remount` and, when false, `remount_blocked` (code and params: `STORAGE_REMOUNT_NOT_NEEDED`, `STORAGE_REMOUNT_NODE_OFFLINE`, `STORAGE_REMOUNT_AGENT_TOO_OLD`, or `STORAGE_REMOUNT_IN_USE` with `params.instances`, the number of running instances that read it); the list endpoint does not carry them | JWT |
| POST | `/api/v1/storages` | Add storage; NFS types are test-mounted on one node first, and storage that cannot be written to is saved as disabled (read-only). Validation errors are told apart by cause, all 400: `STORAGE_PATH_INVALID` (malformed path, `params.path`), `STORAGE_PATH_DENIED` (under `storage_denied_paths`, `params.path`), `STORAGE_PATH_REQUIRED` (no directory), `STORAGE_CACHE_LIMIT_NEGATIVE` (negative cache limit); the same applies to updates, trial mounts and node overrides | admin |
| PATCH | `/api/v1/storages/{id}` | Update the name, enabled status, default status, node scope, path, mount options, cache directory and limit, or `nfs`↔`nfs_cache` type. Switching `nfs_cache` to `nfs` requires empty node caches, otherwise 409 `STORAGE_CACHE_NOT_EMPTY` (`params`: `entries`, `nodes`, `transferring`, `node_uuids`). Include `expected_updated_at` from the read response to prevent overwriting concurrent changes; a version change returns 409 `STORAGE_CONFIG_CHANGED` | admin |
| DELETE | `/api/v1/storages/{id}` | Remove a storage object (without deleting files) and remove models stored only in it from the model list; returns 409 `STORAGE_IN_USE` if deployments are bound to it or a deployment's model is stored only in it: `deployments` lists `{id, name}`, `instances` lists the instances still reading its files as `{id, name}` (`id` is the instance UUID, `name` its deployment's name), with `deployment_count` and `instance_count` (the params are described in [Refusals of Something Still in Use](api-conventions.md#仍被使用的拒绝)) | admin |
| POST | `/api/v1/storages/probe` | Test-mount a storage definition on one node without leaving it mounted. Results name the actual `node_uuid`, `node_name`, `target` (the export or directory path actually checked) and `checked_at` (control-plane receipt and decode time); they describe only this node and this check. Older responses may omit the latter two fields. | admin |
| GET | `/api/v1/storages/{id}/control-planes` | Get other gpuworks control planes using the shared storage (heartbeats), refreshing this installation's heartbeat. When this installation's control plane identity cannot be read or saved, no heartbeat is written and no node is asked: a lost database connection returns 503 (retryable), another database error 500; other failures, such as no online writable node, return 409 | JWT |
| PATCH | `/api/v1/storages/{id}/node-overrides` | Atomically update cache overrides for fixed `node_uuids`; omitted `cache_path`/`cache_max_bytes` remain unchanged, null inherits, and a limit of 0 means unlimited. New overrides do not expand the node scope | admin |
| POST | `/api/v1/storages/{id}/cache/reconcile` | Submit background cache reconciliation with `{node_uuids, mode}` (`mode` is `"trim"` or `"clear"`); the 202 response returns the accepted count. See the cache status in storage details for per-node results | admin |
| POST | `/api/v1/storages/{id}/remount` | `{node_uuids}` (1 to 256, no duplicates; otherwise 400 `FIELD_INVALID` with `params.field` `node_uuids`): remount the storage on these nodes with its options now ([ADR 0116](../adr/0116-storage-remount-on-demand.md)). `can_remount` is decided again per node from the database, and only the nodes that may be remounted get the RPC. 200 returns `results` in the order asked, each with `node_uuid` and `remounted`, plus `mount_options` on success or `error` (code and params) otherwise: `NOT_FOUND` for an unknown node, `STORAGE_REMOUNT_NOT_APPLICABLE` when the storage does not apply to it, a `remount_blocked` code, or the agent's refusal `STORAGE_REMOUNT_IN_USE`, `STORAGE_REMOUNT_BUSY`, `STORAGE_REMOUNT_PROBE_FAILED` (the old mount untouched; `params` `reason`, `detail`), `STORAGE_REMOUNT_UMOUNT_FAILED` (the old mount still there; `params.detail`) or `STORAGE_REMOUNT_MOUNT_FAILED` (the storage is failed on the node until the storage check mounts it with the new options; `params` `reason`, `detail`). A missing storage is 404 | admin |
| GET | `/api/v1/storages/{id}/model-files` | Get model files in storage: one row per model for shared storage, and one row per node for local storage and `nfs_cache` node caches (including the last-used time and bound deployments) | JWT |
| POST | `/api/v1/storages/{id}/scan` | Scan model directories in shared storage, with pagination (`cursor`) | admin |
| POST | `/api/v1/storages/{id}/import` | Import scanned directories; writes only to the database. **Key points**: first `POST /api/v1/storages/{id}/scan` for the candidates, then send each `items[]` entry with the candidate's `rel_path`, `source`, `source_id` and `revision` unchanged | admin |
| DELETE | `/api/v1/storages/{id}/cache` | Evict all evictable node caches for `nfs_cache` storage; use `?node_uuid=` to restrict this to one node. Returns `removed`, `freed_bytes` and `failed` (each with `node_uuid`, `node_name`, `message`); any failure is 409 `STORAGE_CACHE_CLEAR_FAILED` (`params`: `failed` node count, `node` first node name), and an offline node with no cache of this storage is not a failure | admin |
| GET | `/api/v1/storages/{id}/files` | Browse files in storage ([ADR 0053](../adr/0053-storage-files.md)): `?path=` (relative to the storage root; empty means the root) `&cursor=&limit=` (up to 500 per page, ordered by name bytes; an empty `next_cursor` indicates the last page). Returns `{path, node_uuid, writable, items[{name, path, dir, symlink, size, mtime, writable}], next_cursor}`. Top-level `writable` indicates whether children can be created in the current directory; item-level `writable` indicates whether the item can be renamed/deleted. Symbolic links are listed but not followed. For shared storage, `node_uuid` is optional (automatically selects an online, ready node with agent support and a connected data lane, preferring writable nodes). It is required for local storage; otherwise, returns 400 `STORAGE_FILE_NODE_REQUIRED`. The current local directory and directory entries can carry `model_action` with either a registered copy’s `file_id` or a `register_path` for preview. If omitted, there is no model action. Symbolic links carry no registration action. For `nfs_cache`, browses NFS itself, not the node cache | admin |
| GET | `/api/v1/storages/{id}/files/download` | Download a file or directory: `?node_uuid=&path=&format=zip\|tar.gz`. Files are returned unchanged (`Content-Length`, `application/octet-stream`); directories are archived while streaming (zip by default, `application/zip` or `application/gzip`, no `Content-Length`). Symbolic links are skipped and listed in `SKIPPED_SYMLINKS.txt` inside the archive. `Content-Disposition: attachment` includes the filename (directories append `.zip`/`.tar.gz`). Errors before byte transfer starts return JSON; errors afterward close the connection directly. Downloads remain available when storage is disabled | admin |
| PUT | `/api/v1/storages/{id}/files/upload` | Stream an upload in a single request: `?node_uuid=&path=&extract=tar\|tar.gz\|zip&overwrite=true\|false`, with file bytes as the request body (`application/octet-stream`). `path` is the destination file without extraction, or the destination directory with extraction. The server does not write to disk or cache the upload; `Content-Length` is the expected size (unknown when omitted). The agent first stages the upload in `.gpuworks/incoming/`, then atomically renames it to the destination after completion (including extraction) before returning `{path, bytes, files}`. All checks that do not require the agent are completed before reading the request body | admin |
| POST | `/api/v1/storages/{id}/files/mkdir` | Create a directory with `{node_uuid, path}` (including missing parents); existing directories do not cause an error. Returns `{path}` | admin |
| POST | `/api/v1/storages/{id}/files/rename` | Rename or move with `{node_uuid, from, to}`; both paths must be in writable regions, and the destination must not exist. Returns `{path}` | admin |
| DELETE | `/api/v1/storages/{id}/files` | Delete a file or directory with `?node_uuid=&path=`: first moves it to the storage's trash directory, then deletes the bytes in the background; 204 | admin |
| GET | `/api/v1/storages/settings` | Get the control plane display name and reserved free space on cache disks | JWT |
| PATCH | `/api/v1/storages/settings` | Update the preceding settings | admin |
| GET | `/api/v1/storages/usage` | Get model disk usage statistics for each node | JWT |

### Register an image already on a node

As an administrator, call `GET /api/v1/images/nodes/{uuid}/runtime-images`. In the example, `list` is the response and `selectedIndex` identifies the row chosen by the user. Take `ref` and `identity` from that row, and `runtime`, `namespace` and `target_namespace` from the top level. Both namespace fields are empty strings for Docker. For nerdctl, `namespace` is the source and `target_namespace` is the node’s deployment target.

```js
const row = list.items[selectedIndex];
const selection = {
  ref: row.ref,
  identity: row.identity,
  runtime: list.runtime,
  namespace: list.namespace,
  target_namespace: list.target_namespace
};
const inspectBody = selection;
const importBody = {
  runtime_image: { ...selection, node_uuid: nodeUUID },
  series: [{
    source: "custom", engine: "vllm", framework: "cuda",
    versions: [{ image_ref: row.ref, framework_version: "13.0" }]
  }]
};
```

Send `inspectBody` to `POST .../runtime-images/inspect` on the same node to read the metadata. Complete the catalog fields and send `importBody` to `POST /api/v1/images/import`. Use the GET request’s node UUID for `nodeUUID` and the image’s actual engine, framework and version. When a cross-namespace copy is needed, import returns the registered version and the node copies in the background. Use node distribution to monitor the transfer state and bytes copied or to cancel it.

### Storage Configuration and Cache Status

- `updated_at` serves as the edit version; `override_only: true` on a target indicates a node configuration override only, which does not participate in scope selection. Omitting it or setting it to `false` preserves explicit selection semantics.
- NFS cache nodes can include `cache{used_bytes,reclaimable_bytes,protected_bytes,limit_bytes,state,reason?,message?}`.
  `state` is `pending`, `running`, `failed`, `offline`, `blocked`, `satisfied`, or `unavailable`.
- An absent `cache` means statistics are unknown, not 0; when a new directory has not been verified, do not substitute the old directory's disk capacity.

### Storage File Operation Scope and Errors

Uploads, directory creation, renaming, and deletion are allowed only under `files/` and `.gpuworks/apps/`; these two region directories themselves cannot be deleted or renamed.

| HTTP Status | Error Code | Meaning |
|---|---|---|
| 403 | `STORAGE_FILE_REGION_READONLY` | The path is outside a writable region, or the operation attempts to modify the region directory itself |
| 400 | `STORAGE_FILE_PATH_INVALID` | The path contains `..` or backslashes, or resolves outside the storage root |
| 404 | `STORAGE_FILE_NOT_FOUND` | The path does not exist |
| 409 | `STORAGE_FILE_EXISTS` | The destination already exists |
| 409 | `STORAGE_FILE_AGENT_UNSUPPORTED` | The node agent does not support file operations; `params.node` identifies the node |
| 422 | `STORAGE_FILE_EXTRACT_FAILED` | Extraction failed |
| 503 | `STORAGE_FILE_DATA_LANE_UNAVAILABLE` | The node data lane is not connected when an upload or download starts, so nothing was transferred; retry is allowed. If the lane drops during the transfer the answer is 500 with the same code: part of the content may have been written, so check the target before transferring again |
| 502 | `STORAGE_FILE_OPERATION_FAILED` | Another node-side operation failed |

May also return 409 `STORAGE_DISABLED` (write operations), `STORAGE_NOT_WRITABLE`, `NODE_OFFLINE`, or `STORAGE_UNAVAILABLE_ON_NODE`.

### Catalog Import Results

`POST /images/sync` and `POST /images/import` with `schema_version` import the system catalog and return
`{catalog_version, created, updated, deleted, deprecated, skipped:[], series:[...]}`.
Counts are per version row; `series` contains the system series after import. System versions absent from the manifest are deleted if unreferenced, or deprecated if referenced.
Community/custom imports return the affected series as `{items:[...], total}`.

Failures leave the catalog unchanged. Handle the following errors:

- All release sources are unreachable: 502 `UPDATE_SOURCES_UNAVAILABLE`; an index exists but no catalog file matches it: 502 `UPDATE_DOWNLOAD_FAILED`.
- The channel has not published a catalog: 404 `UPDATE_NOT_PUBLISHED`.
- The edition has no online channel: 409 `UPDATE_NO_CHANNEL`; upload the catalog file instead.
- Invalid content: 400 `IMAGE_MANIFEST_INVALID`; a name or ref conflicts with a community/custom row: 400 `IMAGE_IMPORT_CONFLICT`.
- Uploading the compatibility catalog for older servers returns 400 `IMAGE_MANIFEST_LEGACY_PROJECTION`. The response parameter `params.path` names the signed index entry `image_catalog_v10.path`. Download the file it points to and upload that file.

`POST /images/sync` over a catalog uploaded by hand, when the channel's catalog differs and `replace_uploaded=true` is absent, returns 409 `IMAGE_CATALOG_UPLOADED` (`params.current` and `params.latest` are the two catalog versions) and leaves the catalog unchanged.

The version row's `rolling_tag`, `deprecated`, and `deprecated_since` describe rolling tags and deprecation status;
`reference_count` counts deployments, unfinished instances, and models that reference the ref. The images are the platform's catalog and read the same in every tenant, but what uses an image and which nodes hold it do not: for a caller outside the default tenant, `reference_count` counts only its own tenant's deployments and unfinished instances (models, being the platform's catalog, count as before), and the version rows of a series' details carry no per-node `nodes`; `present_nodes` and `total_nodes` are unchanged.
For the format and import rules, see [Image Catalog and Inference Image Families](image-families.md).

## Inference Templates (Inference Catalog/Templates)

| Method | Path | Description | Authentication |
|---|---|---|---|
| GET | `/api/v1/inference-templates` | List inference templates. Each row's `master_state` (`present`/`absent`/`unregistered`) says whether its registered models have files in place; the rule is under "Nodes and Deployments: Pages, Filters, and Sorting" above | JWT |
| DELETE | `/api/v1/inference-templates?model_id=…` | Delete a custom template and all its specs by model_id. A deployment reference returns 409 `INFERENCE_TEMPLATE_DEPLOYMENT_REFERENCE` (`deployments` lists `{id, name}`, with `deployment_count`) and a component reference returns 409; both preserve all specs. Deleting one spec (`DELETE /api/v1/inference-templates/spec`) that a deployment pins returns 409 `INFERENCE_SPEC_DEPLOYMENT_REFERENCE` (`spec` and the same `deployments` and `deployment_count`). Set `keep_template=true` on a single-plan deletion to return 409 `STATE_CHANGED` if only one plan remains. Without this option, removing the final user plan deletes its template. | JWT(admin) |
| GET | `/api/v1/inference-templates/index` | Get the template index (a lightweight list for selectors) | JWT |
| GET | `/api/v1/inference-templates/organizations` | List organizations/publishers represented in the templates | JWT |
| GET | `/api/v1/inference-templates/chips` | Static catalog of accelerator cards supported by templates, including canonical `key`, `display_name`, and optional `aliases`/`arch_id` | JWT |
| GET | `/api/v1/inference-templates/chips/resolve` | Read-only resolver for a custom watched chip (`name`, `vendor`, optional `cc`, `arch_id`); an empty query returns per-vendor `vendor_profiles`, otherwise returns catalog/alias matches, cross-vendor conflicts, detected duplicates, field validation codes, and a catalog-wide match preview | JWT |
| GET | `/api/v1/inference-templates/my-chips` | List accelerator cards detected in the current cluster, with `key`, `vendor`, `name`, `display_name`, optional `cc`, and reported `arch_id` (omitted when unavailable) | JWT |
| GET | `/api/v1/inference-templates/summary` | Get template summary statistics | JWT |
| GET | `/api/v1/inference-templates/weight-models` | Registered models for the weight sources one spec declares (`template_id`, `spec_source`, and `spec_name` are required; a missing one returns 400 `TEMPLATE_WEIGHT_MODELS_QUERY_INVALID`, an unknown spec 404): `models` are the models serving any source (repo ID matched case-insensitively, a whole repository serves a subfolder request, newest first, each once, rows shaped as in the paged list; a rank-scoped source lists only rank 0's artifact, and a known revision must equal the one the source states); `sources` lists the sources in declared order, and `reuse_model_id` is the newest same-provider model a choice of that source reuses | JWT |
| GET | `/api/v1/inference-templates/weight-source-probe` | The deploy form tests one weight source a spec declares before registering from it (`template_id`, `spec_source`, `spec_name`, `provider`, and `repo_id` are required; a missing one returns 400 `WEIGHT_SOURCE_PROBE_QUERY_INVALID`; `revision` and `subfolder` are sent as declared, a source the spec does not declare returns 400 `WEIGHT_SOURCE_NOT_DECLARED`, and an unknown spec returns 404). The management node reads the source under the rules a registration uses and returns `{proceed, present?, host?, reason?}`: `proceed: true` with the answering address in `host` when it read the repository; otherwise `proceed: false` with a `reason` whose codes are those of a registration's `metadata_notice` (`MODEL_REPO_NOT_FOUND`, `MODEL_REVISION_NOT_FOUND`, `MODEL_REPO_ACCESS_DENIED`, `MODEL_METADATA_UNREACHABLE`, `MODEL_METADATA_FORBIDDEN`). When the registered model that choosing the source reuses already has files in place on a node or in a shared storage, the site is not contacted and the answer is `proceed: true, present: true` | JWT |
| GET | `/api/v1/inference-templates/channels` | List supported template channels and the default channel without contacting external sources. | JWT |
| GET | `/api/v1/inference-templates/channels/{channel}` | List supported models and specs in a signed catalog, its channel, version, digest and import permission. | JWT |
| GET | `/api/v1/inference-templates/channels/{channel}/spec` | Preview an online spec with the listed `package_digest`, `model_id` and `spec_name`. Includes documentation, image, weight sources, API, monitoring and assets. | JWT |
| POST | `/api/v1/inference-templates/channels/{channel}` | Import the selected spec and dependencies using the same three fields. The server records the channel and version. A changed catalog returns 409. Replacing an existing user spec requires `overwrite: true`. When a template outside the shared library already uses the model ID, the answer is 409 `ONLINE_TEMPLATE_MODEL_ID_TAKEN`, with `overwrite` too. | JWT(admin) |
| GET | `/api/v1/inference-templates/export` | Download a package for `model_id` with its documentation, assets and component metadata. Supply both `spec_source` and `spec_name` to select one spec. They are required if two specs share a name. | JWT(admin) |
| GET | `/api/v1/inference-templates/export/{digest}` | Export an executable template package by content digest | JWT(admin) |
| GET | `/api/v1/inference-templates/model/*` | Get template details by model path. `can_delete` indicates whether the caller may request whole-template deletion. `can_delete_spec` is true if the caller may remove a user plan from a multi-plan template. References are checked at deletion time. | JWT |
| GET | `/api/v1/inference-templates/yaml?model_id=…` | Return flat YAML in the import format. The editor can pass `spec_source=user` or `upstream` to read all specs from one source and save them unchanged without losing fields. A detail preview passes both `spec_source` and `spec_name` to request just one spec. The response includes `readme_*` fields only when the source is omitted or the template belongs to the user. | JWT |
| GET | `/api/v1/inference-templates/schema` | Get the dictionary for the flat YAML editor: field completion, hover descriptions, and constraints for initial client-side validation (authoritative validation still occurs at import); optional `spec.gpus.arch_id` must be nonblank and matches the reported architecture ID exactly, ignoring case (missing IDs do not match) | JWT |
| POST | `/api/v1/inference-templates/clone` | Clone the template at `source_model_id` into editable user specs. Supply both `spec_source` and `spec_name` to copy a single spec. When built-in and user specs share a name, omitting the selection returns 409 | JWT(admin) |
| POST | `/api/v1/inference-templates/evaluate` | Check flat YAML or a catalog package without writing data; accepts the same request as `import` and supports `?overwrite=true`. Returns 200 `{valid, errors, warnings}`; for check scope and results, see [Pre-Import Checks](#导入前检查) | JWT(admin) |
| POST | `/api/v1/inference-templates/import` | Import a template/catalog package; returns `{models, package_digest}` on success, with an additional `warnings` field when warnings exist (same as `evaluate`; the field is absent when there are no warnings) | JWT(admin) |
| POST | `/api/v1/inference-templates/sync` | “Check for updates”: fetch the official inference catalog package from the release channel and reconcile upstream sources (leaving user specs unchanged); ignores the request body. Returns `{models, package_digest, version}`; models or specs this server cannot read are skipped and stay as they are, and the response then also carries `skipped: [{model_id, spec?, reason}]` (`spec` is omitted when a whole model is skipped; see [What an Official Package Carries That This Server Cannot Read](inference-catalog-package.md)). Returns 409 `UPDATE_CATALOG_INCOMPATIBLE` if the catalog package schema is newer than this server supports; returns 400 `OFFICIAL_CATALOG_NEEDS_NEWER_SERVER` if the package cannot be read at all: damaged, inconsistent with its manifest, or without a single model this server can read (`params.error` contains the original error, and the UI indicates that this version of the inference templates requires the latest server version). For other errors, see [Catalog Import Results](#目录导入结果) | JWT(admin) |
| POST | `/api/v1/inference-templates/official` | Upload an official inference catalog package (request body is a `.tar.gz` catalog package, up to 32 MiB), using the same upstream reconciliation as “Check for updates,” with the same response and skip rules. Returns 400 `OFFICIAL_CATALOG_PACKAGE_REQUIRED` if the input is not a catalog package, or 400 `OFFICIAL_CATALOG_NEEDS_NEWER_SERVER` if the package cannot be read at all | JWT(admin) |

For template package structure and import rules, see [Executable Inference Catalog Package](inference-catalog-package.md).

`GET /api/v1/inference-templates/index` retains the complete index by default. With `compatibility=detected&vendor=<known vendor>`, the server computes each profile's `detected_compatible` from cards reported by online nodes and returns the participating `hardware`. Add `node_uuid` to scope a manual node selection; it reads that node, so it also takes `nodes.read`, and a caller without it (no caller outside the default tenant has it) gets `403 ACTION_NOT_ALLOWED` with `params.action` `nodes.read`, whether or not the node exists. An invalid mode/vendor returns 400; an unknown node returns 404. Offline nodes have no compatible cards. This field means chip-rule compatibility only; deployment evaluate still checks memory, the specific selected cards, and the complete launch.

Pass `related_to=org/model` to list only visible templates for the same model. The response includes the resolved `model_key` of the original and each profile’s `weight_sources` and `context_length` when available. A configured plan limit takes precedence over the model context length. Callers with access to node inventory can also see `detected_compatible` when GPUs are available. The related list omits `hardware`.

Template details expose `detected_support` with the server-selected `preferred_engine` and `warnings` (including `alternative_available`). The UI only presents these facts. Hardware-filtered lists, details, and recommendations share the server chipmatch unsupported veto and specificity rules; the browser does not recompile name regexes or infer architecture eligibility.

### Offline Preview of Signed Marketplace Templates

`GET /api/v1/auth/me` includes `template_market_online: true` when the cluster allows online catalog reads. An active offline catalog sets `template_market_local: true` and supports browsing, previewing and importing its exact releases. Only online sources accept pasted market links. If both flags are absent or false, the UI hides Marketplace but still lists imported copies and accepts individual signed files. Neither flag grants permissions. The server checks policy on every catalog request and requires `templates.read` for browsing, `templates.manage` for imports and `deployments.create` to configure a deployment.

Administrators read `revision` with `GET /api/v1/server/template-repository` and send a `PUT` to the same path. For an internal market, use `{"revision":"<revision>","mode":"private","enabled":true,"endpoint":"https://market.internal"}`. The controller discovers the identity and keys over HTTPS, verifies all three signed streams and commits them together. Omit `hub_id` and `trust`. An internal address that claims the `flitai` ID returns 422 until FlitAI public keys are pinned. For FlitAI use `mode=flitai` and `enabled=true` without a URL. An upgraded controller does not contact the public market until an administrator enables it this way. A stale revision returns 409. For offline use set `mode=offline` and `enabled=false` without a URL. If the installed catalog has expired or fails verification, the switch still takes effect, that catalog is removed and `offline_unavailable` is `true` in the response. For `multipart/form-data`, send the same JSON text as `config` and the signed ZIP as `catalog`. On first offline import without pinned keys, supply an independently obtained `trust.json` as text in `config.trust`. See [Configure the template market repository](../how-to/deploy-offline.md#配置模板市场仓库). Once saved, the database selects the source and legacy `online.json` no longer applies.

| Method | Path | Description | Authentication |
|---|---|---|---|
| GET | `/api/v1/community/plans` | Search the verified cluster index and check local versions. Offline mode returns 403 `COMMUNITY_OFFLINE` | JWT |
| GET | `/api/v1/community/plans/{plan_id}` | Require `hub` and `release_id` for signed details, optional public display data, local differences and resource checks. No preview ticket or download | JWT |
| GET | `/api/v1/community/copies` | Returns `items, total`. Each read-only copy includes `copy_id, revision`, its original spec name, publisher and current release. `template_id, local_spec_name` identify the local parent and managed spec for that release | JWT |
| POST | `/api/v1/community/imports/resolve-link` | Parse a trusted marketplace import link locally and return only the exact release locator | JWT |
| POST | `/api/v1/community/imports/preview` | Preview an exact online release or one signed upload. Check differences, risks, files and resources without installing anything | JWT(admin) |
| POST | `/api/v1/community/imports` | Confirm an online or offline import or a version change with an idempotency key | JWT(admin) |
| POST | `/api/v1/community/copies/{id}/clone` | Create an independently editable user template and preserve its origin. Returns 201 with `template_id, spec_name` | JWT(admin) |
| DELETE | `/api/v1/community/copies/{id}` | Remove a market copy after checking deployment references. Returns 204 | JWT(admin) |
| DELETE | `/api/v1/community/stages/{id}` | Cancel a staging lease owned by the current account in its tenant. Repeated cancellation returns 204 | JWT(admin) |

Cloning and deletion require `Idempotency-Key` and a strong `If-Match: "1"` using the listed `revision`. Retries by the same account replay the original result. Stale revisions return 412. Reusing the key with different input or deleting a copy in use returns 409. Cloning a release whose `docker_args` hold an argument an ordinary import refuses returns 400 with the code of that argument, see [Disallowed Docker Arguments](deployment-launch-sources.md#docker-参数里不允许的项). Deletion checks every version and derivative, retaining pinned snapshots, private origins and shared weights. Conflicts list only deployment IDs the caller can read.

Generic import, overwrite and evaluation verify market envelopes before returning 409 `COMMUNITY_PREVIEW_REQUIRED` for a valid file. Use market preview and confirmation. Invalid signatures and revoked releases cannot fall back to user imports. Plain unsigned YAML remains a user template. To download the original use `GET /api/v1/inference-templates/export` with `model_id`, `spec_source=community` and `spec_name=<local_spec_name>`. Digest and whole-model exports cannot repackage managed specs. The CLI command `gpuworks community export --server URL --copy-id ID --token-file PATH --out PATH` checks the received SHA-256 and writes to a new file.

To evaluate an imported marketplace plan, look up local weights with `GET /api/v1/inference-templates/weight-models`. Pass the copy’s `template_id`, `community`, and `local_spec_name` as `template_id`, `spec_source`, and `spec_name`. Submit the full deployment configuration to `POST /api/v1/evaluate` with the same catalog parent `template_id`, `template_spec_source=community`, `template_spec_name=<local_spec_name>`, and the selected local weight `model_id`. For visible copies, new deployments can select only the current release. A private derivative uses its own parent, the `user` source, and the exact spec name. Only the owning account in its tenant can access it. It retains its original release.

The server verifies the stored original against local signatures and known revocations. It checks the final launch parameters, GPUs, image, and readable weights on the selected nodes. A successful managed evaluation adds `community_check` with `token`, `hub`, `plan_id`, `release_id`, `source`, `effective_config_sha`, and `risks`. The ticket lasts up to five minutes and expires on restart. Evaluate again after changes to the account, tenant, release, parameters, actual resources, or risks. Ordinary templates omit this field. `risks` covers what this request really starts. Every setting that is not known to be harmless is a high risk; see [Risk rules of templates and managed deployments](#模板与受管部署的风险规则).

After explicit confirmation, send the evaluated deployment body to `POST /api/v1/deployments` with one `X-Community-Check` token, one `X-Accepted-Risks` header and one `Idempotency-Key`. Send every high-risk ID from this evaluation once, sorted and comma-separated, or send an explicit empty risk header if there are none. The key accepts 1–128 visible ASCII characters excluding commas. The server rechecks placement and trust and commits the deployment, original version, launch settings, attachment references and ticket receipt together. A 201 response means the deployment was created. Check `GET /api/v1/deployments/{id}` for instance status before testing inference.

Within 24 hours the same tenant and account can retry the identical request for that template with the same key to retrieve the existing deployment ID, even after a server restart. Changing that request returns 409 `IDEMPOTENCY_CONFLICT`. Reusing the ticket with another key returns 409 `PREVIEW_CONSUMED`. Uncommitted requests with an expired evaluation must be evaluated again.

An edit of a managed deployment always runs the release it was created from. Upgrading or removing the copy later, or its owner changing a private copy, does not affect it, and any account of the tenant that may edit the deployment can do so. `POST /api/v1/evaluate` with `deployment_id` previews that release. It returns no `community_check` and does not require the image and weights to be ready on the node. The preview and `PUT /api/v1/deployments/{id}` (including `dry_run=1`) apply the same checks. When the image, launch parameters or container overrides change, the server verifies the signature, revocations and trust expiry of the original release again. If the change adds a high risk that was not confirmed at creation, it returns `DEPLOYMENT_EDIT_RISK_UNCONFIRMED` with the affected fields in `params.fields`. Deploy the template again to confirm the risks. Launch and container arguments are compared by each risky option with its value, so adding or removing ordinary arguments beside a confirmed one can be saved. Mounts are compared row by row, and making a confirmed writable mount read-only can be saved. A complete start command (`manual_command`) is compared as a whole. Edits that leave the launch configuration as it is, such as a new name or replica count, are not affected. Refreshing the image sources of a managed deployment also verifies the original release again, and new sources that bring an unconfirmed high risk are refused with the same code.

A managed deployment cannot be cloned, as it is or with "Clone and modify": the copy is a new deployment, whose release must be verified and whose risks must be confirmed again. `clone_eligible` in the deployment details, list and draft states this, and `POST /api/v1/deployments/{id}/clone` returns 409 `DEPLOYMENT_CLONE_MANAGED`. Deploy from the template instead.

To save a managed deployment, first call `POST /api/v1/deployments/{id}/catalog-template`. When `managed=true` and `saveable=true`, submit the exact decoded package bytes or original YAML to `POST /api/v1/inference-templates/import?from_deployment={id}` with `save_token` in `X-Template-Save-Token`. This five-minute receipt binds the actor, tenant, running configuration, origin and file. Preview again after changes. The returned `model_id` opens the new private template. When the deployment uses another account’s private template, the YAML preview is still returned with `managed=true` and `saveable=false`, without a receipt. When the source template was deleted, the response is 409 `TEMPLATE_EXPORT_UNAVAILABLE` with `params.reason=template_missing`.

For offline file provisioning, the administrator places `trust.json` under `marketplace/` in the data directory. Set `hub_id` to the preset alias. The `root` and optional `official` keys require distinct `key_id` and Ed25519 `public_key` values in unpadded Base64url. Place the root-signed `keys.json` and optional `revocations.json` alongside it. A standalone server verifies updates on restart. Removing a file never clears known revocations. Cluster members read replicated streams at startup and disable previews if local input files differ from the stored versions. A preview needs trusted verification material. Offline mode without an installed catalog refuses JSON release references with 403.

Before the first settings save on a standalone controller, you can also enable browsing and imports by provisioning `marketplace/online.json` with `{"enabled":true,"hub_id":"flitai","endpoint":"https://hub.example.org"}` and restarting. Replace the example origin with the trusted HTTPS origin for the alias in `trust.json`. At startup the server fetches keys, revocations and the signed index under its outbound policy. It stores verified streams locally and waits 55 to 65 seconds between successful checks. Repeated failures extend the wait to at most 15 minutes. A supporting Hub can confirm all three unchanged streams in one request. The server saves changes immediately and periodically records the verification time for unchanged streams. After a restart, the page shows the last recorded time until the next successful check. Browsing can reuse a successful refresh for up to five minutes or until signed material expires. Background sync never downloads packages or updates imported copies. Set `"import_receipts":true` in the same file to opt in to anonymous receipts on first save. The default is off.

Before saving settings for the first time, if the public market and Hub have different origins, add `"market_origin":"https://market.example.org"` to `marketplace/online.json` and restart. This replaces the default origin from `endpoint` for paste checks only. Use one HTTPS origin without credentials, path, query or fragment. The hostname is case insensitive and an omitted port equals 443. Only the configured Hub endpoint receives verification requests.

With online access enabled, `POST /api/v1/community/imports/resolve-link` requires `templates.read` and accepts only `{"link":"https://market.example.org/import/P2/R20"}` as `application/json` with no query. Each ID starts with an ASCII letter or digit and uses up to 128 ASCII letters, digits, dots, underscores, plus signs or hyphens. A plus is literal in the path. Encode it as `%2B` in a query. Credentials, escapes, extra fields, query strings and fragments return 400 `COMMUNITY_LINK_INVALID`. An untrusted origin returns 422 `COMMUNITY_UNTRUSTED` and offline mode returns 403 `COMMUNITY_OFFLINE`. The result `{"hub":"flitai","plan_id":"P2","release_id":"R20"}` identifies the version for a separate detail request. Parsing does no network or catalog I/O and issues no preview token.

For an exact release, `GET /api/v1/community/plans/{plan_id}?hub=flitai&release_id=…` reports the verification source in `resolution_source`. On an exact match in a valid catalog, a `catalog` response includes `index_revision` and the catalog verification time. If the index is absent, expired or missing the release, the cluster checks the keys, full revocation list and live signed detail independently of index sync. In a `release` response, `last_verified_at` records the time of this release check. The response omits the index revision, titles, engine, quantization, GPU selectors and recommendation flag. Requirements without trusted evidence remain unknown.

Concurrent reads of the same Hub, plan and release share public data. Permissions and local differences are evaluated per request. Each Hub allows up to 60 direct lookups per minute, with up to 12 per account on that Hub. Excess requests return 429 `TOO_MANY_REQUESTS`. A temporary verification failure returns 500 `COMMUNITY_UNAVAILABLE`. Conflicts and withdrawals stop the operation. The cluster never substitutes another release. Detail and preview requests coalesce separately. Confirmations run serially per plan and make fresh checks before and after a transfer. All stages share the direct lookup limits.

For online or offline catalog previews, send `POST /api/v1/community/imports/preview` with `Content-Type: application/json`. The body contains only `{"hub":"flitai","plan_id":"P2","release_id":"R20"}`. Use the exact identifiers for the requested release. No available catalog returns 403, a replaced release 409, delisting or revocation 410 and an unknown alias, expired material or failed verification 422. The `X-Community-Resolution` response header identifies the verification path. With `catalog`, the cluster rechecks the three signed streams, release details and local copy. With `release`, it checks keys, revocations, signed release details and the local copy without fetching the missing index. Hardware and placement stay unknown when evidence is insufficient. Confirm a direct ticket with `intent=import_only`. The saved copy is immediately available through `GET /api/v1/community/copies`. Reading details issues no ticket. Previewing requests no grant, downloads no artifact and writes no copy. An online ticket cannot confirm a file upload.

Pass `limit` (1–100) on the first page. Filters `hub, model_key, q, source, engine, gpu, compatible_only` run locally. Use `model_key` to match an exact model ID before pagination. `q` splits on whitespace and requires every term to match, ignoring case. Terms may span model, plan, publisher, engine and quantization fields. Recognized GPU names and aliases use the plan’s hardware requirements and exclusions. For example, `qwen 5090` finds Qwen plans that support the GeForce RTX 5090. Search terms and the `gpu` filter leave reported cluster hardware and `gpu_match` unchanged. Keep them and the page size unchanged, then send `next_cursor` as `cursor` with `index_revision` until `next_cursor` is null. On 409 `COMMUNITY_CATALOG_CHANGED`, restart from page one. Clients using only `hub, q` retain the unpaged response. Check `last_verified_at`, `expired` and optional `sync_failed` before relying on results. Expired data is for browsing only.

The response reports a one-based `page`. Pass `previous_cursor` or `last_cursor` as the `cursor` with the same `index_revision` to request the previous or last page. Omit both `cursor` and `index_revision` when returning to the first page or changing the page size.

The paged response lists all engines used by non-revoked plans in `engines`, regardless of filters or pagination. The GPU filter accepts a model name. For models outside the hardware catalog, it also checks exact names of visible schedulable GPUs. `compatible_only=true` requires a verified model match against visible schedulable GPUs. Only selecting a release checks memory, card count, images, weights, placement and deployment access. Missing permissions or incomplete requirements leave the affected checks unknown. Unsigned publisher estimates never authorize deployment.

Callers with `templates.manage` submit one original YAML or `.gpuworks-catalog.tar.gz` as the only `file` part in `multipart/form-data`, up to 16,000,000 bytes. Malformed requests return 400, oversized uploads 413, invalid contents or signatures 422, known revocations 410 and release identity conflicts 409. Success returns 200 and `Cache-Control: no-store`.

`hub, plan_id, release_id, publisher_id, source, model_key, spec_name, version` identify the plan. `file_sha, manifest_sha, format, files, image, weights` describe the received file and dependencies. `last_verified_at` is the last local revocation check or null if unknown. `revocations_stale` indicates that the withdrawal status may be outdated. `expected_local_release_id` is null for a first preview. An installed copy supplies its current release ID and a strong ETag. `diff` lists changes and `risks` retains original fields and values. Besides the risks the publisher signed, `risks` includes those the server finds in the template itself, such as manual start commands, pre-start commands, alternative image addresses and bundled files; see [Risk rules of templates and managed deployments](#模板与受管部署的风险规则). If an online source does not serve the template text, the preview lists only the signed risks. Confirmation first requires those to be accepted, then checks the downloaded original. If the original has a high risk that was not accepted, it returns 422 `RISK_ACK_REQUIRED` with every high risk. After reviewing them, submit again with the same preview and a new idempotency key.

`can_import` indicates whether the content can be saved after confirmation. Missing hardware, images, weights or `deployments.create` affect only `blockers` and `can_deploy`. In online previews, `REQUIREMENT_UNKNOWN` blocks configuration until the remaining checks are verified. The local preflight reserves no resources. The `preview_token` binds the account, tenant, file, signed manifest and local copy revision. It expires at `expires_at` within five minutes. Discard it to cancel. Preview again after a restart.

Confirmation requires `templates.manage`. For an online preview, send the `metadata` object itself to `POST /api/v1/community/imports` as `application/json`. Omit files, URLs and download credentials. For offline confirmation, submit `multipart/form-data` with the exact previewed `file` and one JSON `metadata` part (up to 64 KiB). Include all four fields `preview_token, expected_local_release_id, accepted_risk_ids, intent`. For the first import send an explicit null and omit `If-Match`. For an existing copy, send its current release ID and use the strong ETag from the preview as `If-Match`. Missing or stale preconditions return 412 `REVISION_MISMATCH`. The recipient must independently acknowledge every high risk. Send an empty list if there are none. Missing, duplicate or extra acknowledgements return 422 `RISK_ACK_REQUIRED`. `params.required_risk_ids` lists the IDs to accept, and `params.risks` describes those risks in the format of the preview's `risks`.

`intent=import_only` saves a read-only copy and returns `next=copies`. `intent=configure` rechecks `deployments.create` and local resources. A blocker returns 422 `DEPLOYMENT_BLOCKED` with `params.blockers` and saves nothing. Otherwise it returns `next=configure`. Both intents return 200 with `copy_id, release_id, reused, next` on success. When `docker_args` hold an argument an ordinary import refuses, the preview of a signed file and both kinds of confirmation return 400 with the code of that argument and save nothing. The same release imported earlier is not affected. Neither downloads images or weights nor starts a deployment. Upgrades preserve previous assets.

`intent=deploy_only` returns `next=deploy_only`, `template_id` and `local_spec_name` without advancing the visible copy. A new staging lease returns a `stage_id` scoped to this tenant, account and release for 15 minutes. Include the same `stage_id` in the JSON bodies for evaluation and creation. Each tab uses its own lease. Creation consumes it once in the transaction. A cancelled, expired or missing lease cannot authorize a launch from an earlier evaluation. Omit it when reusing the current visible release. Copy responses always include a boolean `can_deploy`. Hide the launch action when older responses omit it.

An ordinary dependency failure returns 500 `COMMUNITY_UNAVAILABLE`. Only an explicit control plane refusal establishing that no work ran returns 503. After 500 `CLUSTER_WRITE_OUTCOME_UNKNOWN`, read the result back before retrying the original request with its original idempotency key.

Online confirmation follows the verification path bound to the ticket. Catalog imports require all three signed streams. Direct imports recheck keys, revocations and the current signed details before and after a transfer without requiring the index. The transaction checks the release digest, signed stream heads and local copy revision without advancing catalog verification time. Catalog sync reuses the same release and stops on conflicting evidence. The server obtains a single-use grant when needed, enforces the size limit and verifies the complete artifact. A matching installation reuses the verified local file. After a lost response or interrupted transfer, retry the same request with its original key. A committed result returns directly. An incomplete transfer needs a fresh grant. Preview again if the release or changes differ. Only the first save of a new copy can send an anonymous receipt. Receipt failures do not undo the import.

Use a unique `Idempotency-Key` (1–128 visible ASCII characters excluding spaces and commas) per confirmation. Within the same tenant, account and plan, identical retries return the original result for 24 hours. The file digest, ticket, preconditions, risk set and intent must match. Changes return 409 `IDEMPOTENCY_CONFLICT`. A spent ticket with another key returns 409 `PREVIEW_CONSUMED`. Expired or mismatched tickets return 403 `PREVIEW_INVALID`. A fresh preview and confirmation of the current version returns `reused=true` and preserves the first received file.

### Risk Rules of Templates and Managed Deployments

Market releases and managed deployments share one set of rules. The import preview, the deployment evaluation, create, edit and the refresh of image sources all apply it. Except for engine arguments and environment variables, of which only known kinds are recognized, every setting that is not known to be harmless is a high risk, listed with what it holds, and has to be accepted. The risks a signature declares are listed as before; the table shows the settings the server judges, some of which the signed rules list too.

A deployment is judged by what it really starts: the command, the entrypoint, the pre-start command and the environment variables are judged and shown after the variables of the template's placement resolver are filled in. A replica added later, or an instance that is scheduled again, may run on other cards and get other values, so the values of the preview are not the only ones that count:

- When the resolver can only answer with numbers, booleans or texts made of numbers, such as `"0,1"` or `"0.25"`, a reference to a variable does not have to be accepted. The server also judges the launch with every variable set to 1, and again with `true`, and lists the high risks this adds.
- With any other resolver, every setting that refers to one of its variables is the high risk `unresolved_variable` and has to be accepted. It shows the setting and the reference as written, followed by the value of the preview, such as `--tokenizer ${TOK} -> qwen/tok`. Variables the platform states itself, such as `${GPU_COUNT}` and `${GPUWORKS_API_PORT}`, do not count. Neither do names in a script that the resolver does not mention: they belong to the shell. The platform fills in variables only in the settings of the template and in a manual command (`command_mode` is `manual`), where it fills in only names with the `GPUWORKS_` prefix. The engine arguments, environment variables and entrypoint a deployment writes itself, its complete command in any other command mode, and names without the prefix in a manual command written as an argument list reach the container as written, so these references are no `unresolved_variable`; a setting that is a high risk by itself, such as `LD_PRELOAD`, is still listed as written.

A resolver counts as one that can answer with a text when its source holds any other text (except the reason of a rejection, a text in a comparison and the name of a variable), uses `gpu.names` or `gpu.vendor` outside a comparison, or is written in a way the server does not recognize. The import preview judges the template as written and fills in no variables. Preparation scripts and variables the platform adds itself do not count. Values the platform fills in, such as ports, node addresses, the model path and the served model name, are shown as variable names like `${GPUWORKS_API_PORT}`.

| Setting | High risk `code` | Not a high risk |
|---|---|---|
| Container arguments, `docker_args` | `docker_option`, one per option with its value; not repeated when the signed rules already list the whole set as `privileged_docker_args` | The option is on the list of decision 9 of [ADR 0129](../adr/0129-container-host-access-refused-by-default.md), its value names nothing of the node, and it does not run a program, affect which code is loaded, change name resolution or send the log elsewhere. So `--health-cmd`, `--workdir`, `--add-host`, `--dns` and the other name resolution options, and `--annotation` are always a high risk; so are a `--label` whose key has a namespace (contains `.` or `/`), a `--log-driver` other than `json-file`, `local`, `journald` and `none`, and a `--log-opt` key for an address, a credential or a certificate |
| Environment variables | `host_access_env`: a variable that makes a vendor's container runtime hand over devices or change the host (ADR 0129 decision 8); `code_loading_env`: one that decides what code is loaded; `download_source_env`: one that changes a download source, or whose value holds a URL | Any other variable |
| Start command | `manual_command`: a manual script, and a complete command (`cmd_display`) in any command mode, shown as the entrypoint with all its arguments; the image's own entrypoint is written `<image entrypoint>`. Choosing the command mode `image-entry` without a command or an entrypoint counts too, with the value `<image entrypoint>` | The engine's own command. When the template has a manual script but the deployment uses the engine's command (`command_mode` is `engine`), the script does not run and is not listed |
| The template's entrypoint | `custom_entrypoint` (`spec.entrypoint`) | No entrypoint is stated, or a manual script replaces it |
| Pre-start command | `pre_start_argv`; the signed rules list a pre-start script as `pre_start_script` | A manual script already includes the preparation (`command_includes_preparation`) |
| Bundled files, `assets` | `bundled_files`, one per file, with the place it is unpacked to | None |
| The image | `third_party_image` (pinned by digest), `third_party_mutable_image` (by tag) | The address belongs to a trusted publisher. The platform's `gpuworks` repository on quay.io or Huawei SWR is not among them, and is a high risk when it is used as the image itself |
| Alternative image addresses, `image_sources` | The same | The address belongs to a trusted publisher, or is the platform's `gpuworks` repository on quay.io or Huawei SWR |
| Host directories and named volumes | `host_mount`, one per row, with source and target | None |
| Mount path of weights (template components, registered models, `model_mount_path`) | `model_mount`: the publisher is not trusted and the path is outside the model directories | The path is `/model`, `/models`, `/draft`, `/engram` or `/cal`, or below one of them, or the publisher is trusted. The primary component is judged by every source that can end up at its path: the weight sources of the template and the component's own; a deployment is judged by the selected model |
| Engine arguments | `trust_remote_code`, `engine_plugin`, `privileged_args`; for the `callable` engine any arguments make the whole command line `custom_entrypoint` (`spec.args`) | Any other argument of an engine other than `callable` |

Only a model from Hugging Face or ModelScope says who published it; any other model counts as untrusted. A mounted registered model counts towards `trust_remote_code` as a template component does.

Engine arguments and environment variables have no list of what is harmless: only the kinds in the table are recognized. The rules for engine arguments cover remote code and the repositories it is loaded from, plugin files, and the options the signed rules list, in abbreviated, dotted and JSON spellings too. They do not recognize an argument that makes the engine load code or read files in another way, nor what a custom entrypoint does with the arguments it receives.

An edit compares the launch before and after by the same rules, and is refused only for high-risk content that is new or wider. In both launches the variables of the placement resolver are judged by the rules above, whether or not the deployment has instances and wherever they are. So when the resolver can only answer with numbers, dropping a harmless override and returning to the template's value can be saved directly, and changing only the nodes, the cards or the number of replicas brings no new high-risk content.

When the resolver can answer with a text, each setting that refers to one of its variables counts as high-risk content: bringing back one that the deployment had removed or replaced is refused. The reference may also stand for a repository or for the option that allows remote code, so while the template's arguments hold one, turning remote code on or adding a repository that is not trusted is refused too. Deploy the template again in that case.

When the previous launch can no longer be built into a start command, there is no confirmed content to compare with, and all high-risk content of the edited launch counts as new.

### Pre-Import Checks

`POST /api/v1/inference-templates/evaluate` accepts the same flat YAML or `.gpuworks-catalog.tar.gz` catalog package as `import`, also supports `?overwrite=true`, and uses the same parsing and validation.

Returns 200 `{valid, errors, warnings}`. Each item in `errors` and `warnings` is `{code, params, error}`: `code` is stable, `error` is English text, and `params` includes `model_id` and `spec`.
When parsing or validation fails, `valid=false` and `errors` contains the same error codes that import would return; parsing errors without a dedicated code use `CATALOG_INVALID`, with the original text preserved in `params.detail`.

This endpoint does not check whether a user spec with the same name already exists (the actual import may return 409), fetch weight sizes, or write to template or catalog package storage. For warning codes, see [Inference Catalog Syntax Reference](inference-catalog-spec.md#导入前检查与警告).

## Deployments / Instances (Deployments and Instances)

| Method | Path | Description | Authentication |
|---|---|---|---|
| GET | `/api/v1/deployments` | List deployments; with `page`/`page_size`, returns paginated list columns, without them every matching deployment object; either way it filters by `q`/`state`, and an unknown `state` is 400 `LIST_FILTER_INVALID` (see “Error and Response Conventions”). `state` includes `sleeping`/`asleep`, and rows also carry `asleep_replicas` and `sleep_level`; see [Deployment Sleep State](#部署的睡眠状态stateasleep_replicassleep_level) | JWT |
| GET | `/api/v1/routing-policies` | Get server-provided multi-replica routing policies and localized descriptions | JWT |
| POST | `/api/v1/deployments/preflight` | Run preflight checks for multi-node inference deployment (rank assignment and network probing). Request `{node_uuids, port?, master_addr?, bandwidth?, seconds?}`; returns `{ok, pairs}`, where each directed node pair is a check result: `id` is `node_pair`, `status` is `pass` or `fail`, `code` is `PREFLIGHT_PAIR_REACHABLE`, `PREFLIGHT_PAIR_UNREACHABLE`, `PREFLIGHT_LISTENER_FAILED`, `PREFLIGHT_PROBE_FAILED`, or `PREFLIGHT_BANDWIDTH_NOT_MEASURED`, `params` holds `source`, `target`, and `address` (plus `port` for a listener failure), and `message` is the English fallback; also `source_uuid`, `target_uuid`, `target`, `reachable`, `rtt_ms_p50`, `rtt_ms_p99`, `gbps`, `bandwidth_tested`, `bytes_sent`, `bytes_received`, and `duration_seconds`. `evidence` and `bandwidth_evidence` are the agent's or RPC's own words, kept only as evidence. `ok` is false when any pair is `fail`. A caller outside the default tenant always gets `403 PREFLIGHT_NODES_NOT_VISIBLE` (no params), before the request, any node or any node call is read: the nodes are the platform's, and a node that exists, one that does not and one that is offline get the same answer | JWT |
| POST | `/api/v1/deployments` | Create a deployment. **Key points**: the least a request needs is `{"model_id": N}`; the server picks the template, spec, image, nodes and parallelism (a single-node request that states no `placement_mode` and names no node is placed automatically). To name a template and spec, send `template_id` and `template_spec_name` (not `spec_name`). Send the same body to `POST /api/v1/evaluate` first: when `ok` is true submit it unchanged, when false fix the fields `errors[].field` names (`model_source` contains only `{storage_id, provider}`: where to store the model and which provider's weights to run; it does not accept an image acquisition method. `placement.pd` specifies a PD disaggregated deployment; see below). Returns 409 `SERVED_NAME_IN_USE` if the served model name is occupied by a deployment of the same tenant that is not being deleted; `params` includes `served_name`, `deployment`, and `deployment_id`. When omitted, the name defaults to the model name and undergoes the same validation. The response may carry `warnings` (code plus params; they do not block the create): the same image advisories evaluate gives for the same nodes, such as `IMAGE_DRIVER_COMPATIBILITY` when a node's driver is below what the image asks for, and the dGPU startup memory advisory `DGPU_STARTUP_MEMORY`, so a caller that creates without evaluating first sees them too. Returns 409 `LIMIT_EXCEEDED` and writes nothing when it would pass the tenant's [count limits](#计数上限). A caller outside the default tenant reads a refusal by the same rule as evaluate: the status, code and node names stay, `params` lose the keys evaluate drops at any depth, and there are no `diagnostics`; when the English text spells a removed value, or the refusal has no code, `error` is an English text that spells none of them; on success the `warnings` params are treated the same way. | JWT |
| GET | `/api/v1/deployments/{id}/candidates` | Query the candidate pool for the next replica; `status` is `room/busy/unmet/cordoned/offline`. Supports `offset` and `limit` (1–200, default 50). Returns overall `counts`, `unmet_by_key`, and one page of `items`; `room` does not guarantee that the model fits. Check the deployment's `placement_status` as well. See [Query the Candidate Pool](#候选池查询) | JWT |
| GET | `/api/v1/deployments/{id}/draft` | Read the deployment back as the request that creates it (`deployment`), with `revision` and the non-editable fields `locked`. It holds environment values and launch arguments as they were typed, so only a caller who may edit the deployment gets it: a `read` token is answered `403 PLATFORM_TOKEN_READ_ONLY`. The deploy page fills its edit and "Clone and modify" forms from it. See [Edit a Deployment](#编辑部署) | JWT |
| GET | `/api/v1/deployments/{id}/example` | An example request that calls the deployment: the first operation its model declares, built for its served model name. Returns `request` (method, endpoint and body), `curl` and `python`, from the same source as the Playground's examples. `?base_url=` names the address the example sends to (an `http`/`https` scheme and a host, optionally with a port; no user, path, query or fragment; at most 512 characters, otherwise 400 `DEPLOYMENT_EXAMPLE_BASE_URL_INVALID`). Without it the example reads the `GPUWORKS_URL` and `GPUWORKS_WS_URL` environment variables. The API key is always the `$GPUWORKS_API_KEY` placeholder. A model that declares no operation answers 409 `DEPLOYMENT_OPERATIONS_UNDECLARED`. The deployment list's "Copy curl" uses it | JWT |
| PUT | `/api/v1/deployments/{id}` | Edit a deployment. **Key points**: the body is the whole draft (`GET /api/v1/deployments/{id}/draft`, which holds environment values and the AI assistant cannot read); to change one thing use its own route: replicas `PUT .../replicas`, and the health check, routing, yield policy, requirements and so on each have `PUT .../<item>`. Submit the modified draft with `base_revision`; `?dry_run=1` returns only the change plan. Launch configuration changes replace instances according to `apply` (`rolling`/`all`/`none`); an omitted `apply` runs the plan's `default_apply`, so check it first with `?dry_run=1`. See [Edit a Deployment](#编辑部署). Returns 409 `LIMIT_EXCEEDED` and writes nothing when an edit that starts the deployment or adds replicas would pass the tenant's [count limits](#计数上限); when the tenant is disabled, an edit that starts, wakes, adds replicas or restarts them returns 409 `TENANT_DISABLED`. An edit that keeps a standing L2 order returns 409 `SLEEP_L2_IMAGE_UNSUPPORTED` (`params.image`) if it selects a runner with a known L2 weight reload failure. | JWT |
| PUT | `/api/v1/deployments/{id}/requirements` | Replace the node requirements and placement strategy of a regular single-node deployment and return its details. Affects only replicas started afterward; running replicas are not migrated. See [Modify Node Requirements](#修改节点条件) | JWT |
| GET | `/api/v1/deployments/{id}` | Get deployment details. Takes no query parameters; returns the deployment object directly, or 404 if not found. Includes `state` (the one state to show, `asleep`/`sleeping` when it sleeps), `asleep_replicas` (replicas the gateway does not dispatch to because of sleep), `sleep_level` (the level an engine reports), `instances`, `node_requirements`, `node_requirement_labels`, `placement_strategy`, `ready_replicas` (two counts of the same replicas as `asleep_replicas`; a PD deployment also gives the per-role breakdown), `health`, `tokenize_enabled`, and `max_replicas`; `placement_status` gives scheduling failure reasons, `retry_exhausted` identifies replicas that have exhausted their retries, and `restart_requested_at` identifies a rolling restart. See `units` for multi-node replicas. See [Query Deployment Details](#查询部署详情) and [Deployment Sleep State](#部署的睡眠状态stateasleep_replicassleep_level) | JWT |
| PUT | `/api/v1/deployments/{id}/routing` | Change the routing policy (`least_request`, `prefix_affinity`, or `failover`) | JWT + administrator |
| PUT | `/api/v1/deployments/{id}/dgpu` | Adjust `vram_limit_gib` for a single-node dGPU deployment. Returns `live` instances where the change takes effect immediately and `pending` instances that require a restart. See [Adjust the GPU Memory Limit](#调整显存上限) | JWT |
| PUT | `/api/v1/deployments/{id}/health-check` | Enable or disable health checks for the deployment and set the threshold: `{"enabled": true, "threshold_sec": 60}` (`threshold_sec` is 1–600; omit it or use 0 to retain the current value). Enabling requires the model to provide chat, completions, embeddings, rerank or System One decisions; otherwise returns 400 `FIELD_INVALID` (`params.field` is `health_check`). An out-of-range threshold returns 400 `FIELD_INVALID`. Does not restart instances; the new settings apply to the next check. Returns deployment details | JWT |
| PUT | `/api/v1/deployments/{id}/tokenize` | Enable or disable gateway forwarding of tokenization requests (`/v1/tokenize`, `/v1/detokenize`) to this deployment: `{"enabled": false}`. `enabled` is required; omitting it returns 400 `FIELD_INVALID` (`params.field` is `enabled`), and a non-boolean value returns 400. Returns 404 if the deployment does not exist. Does not restart instances; takes effect after the gateway routing table is rebuilt in response to the change event. Returns deployment details (including `tokenize_enabled`) | JWT |
| GET | `/api/v1/deployments/{id}/events` | Deployment event timeline (newest first, cursor pagination, collapsed on read; `since`/`until` keep only the entries in a time window) | JWT |
| POST | `/api/v1/deployments/{id}/clone` | Clone the saved deployment configuration, including node requirements and placement strategy. Saved container overrides are copied as they are; returns 400 when they hold a Docker argument the platform manages, see [Disallowed Docker Arguments](deployment-launch-sources.md#docker-参数里不允许的项). The snapshot remains available for cloning after the upstream catalog removes its original template or spec. The clone's served model name is the original name followed by `-` and 4 random lowercase letters or digits. The request body `{"name": ...}` sets both the deployment name and the served model name; returns 409 `SERVED_NAME_IN_USE` if a deployment of the same tenant takes the name. Returns 409 `DEPLOYMENT_CLONE_MANAGED` for a deployment created from a marketplace template. Returns 409 `LIMIT_EXCEEDED` and writes nothing when it would pass the tenant's [count limits](#计数上限). | JWT |
| POST | `/api/v1/deployments/{id}/image-sources/refresh` | Have the deployment pull its image by its template spec's current image sources (only the snapshot's sources change; the next pull uses them, no instance restarts). Available only while the deployment's `image_sources_outdated` is `true`, otherwise 409 `DEPLOYMENT_IMAGE_SOURCES_CURRENT`; 409 `DEPLOYMENT_DELETING` while the deployment is being deleted; 409 `DEPLOYMENT_CHANGED` when other writes keep changing the snapshot meanwhile; 400 `DEPLOYMENT_EDIT_RISK_UNCONFIRMED` when the new sources bring a managed deployment a high risk not confirmed at creation; 404 when the deployment does not exist. Answers the deployment detail | JWT |
| POST | `/api/v1/deployments/{id}/catalog-template` | Write a running deployment as an inference template: first send the smallest request each cheap operation (chat, completions, embeddings, System One decision) takes, then build flat YAML from the launch arguments, weight commit and GPUs the deployment actually ran. Nothing is written to the catalog. See [Save as an inference template](#另存为推理模板) | JWT |
| POST | `/api/v1/deployments/{id}/stop` | Stop the deployment: delete all instances and retain the configuration | JWT |
| POST | `/api/v1/deployments/{id}/start` | Start a stopped deployment and reschedule it using the retained configuration (resetting each replica's retry count). Does nothing if already running; returns 409 `DEPLOYMENT_DELETING` if the deployment is being deleted. A sleepable deployment is checked for host memory on its nodes as a create is: on a Hygon node that cannot back the sleep pool it returns 409 `SLEEP_HOST_BACKING_INSUFFICIENT` (same params as create) and stays stopped. Returns 409 `LIMIT_EXCEEDED` and writes nothing when it would pass the tenant's [count limits](#计数上限). | JWT |
| DELETE | `/api/v1/deployments/{id}` | Delete the deployment | JWT |
| POST | `/api/v1/deployments/{id}/sleep` | Put the deployment to sleep (`?level=1\|2`, default 1; `?mode=wait\|abort`, default wait; `?wake_on_request=true\|false`, whether a request can wake this sleep, defaulting to the deployment's `sleep_wakes_on_request`, any other value returns 400 `SLEEP_INVALID_WAKE_ON_REQUEST`): write the sleep intent to every active instance's desired state. The gateway immediately stops dispatching requests to them. For a held sleep (`wake_on_request` false) the deployment is marked as under a deployment-wide sleep command (instances started afterward also sleep accordingly and are held); when a request can wake it only the awake replicas are named, and the deployment as a whole is not under a command. The response is `{"status":"sleeping","level","mode","wake_on_request"}`, and the timeline's `SLEEP_ORDERED` records `wake_on_request`. `?role=prefill` puts only instances of that PD role to sleep (the response includes `role` and `instances`), without placing the whole deployment under a sleep command. Returns 400 `PD_NOT_PD` for non-PD deployments, 400 `PD_ROLE_UNKNOWN` for a role not in the deployment's mode, or 400 `SLEEP_ROLE_CANNOT_EMPTY` for a role that the mode does not allow to be empty (such as decode). With `level=1`, if the node's host memory cannot hold the weights to be offloaded (available memory minus a headroom of max(5% of total, 4 GiB)), returns 409 `SLEEP_HOST_MEMORY_INSUFFICIENT` (`params.node`, `need_gib`, `available_gib`); use L2. A node with no recent host memory observation is not refused. When an instance runs under a container memory limit and the share of the weights moved into its engine plus the CPU KV tier exceeds the limit, returns 409 `SLEEP_MEMORY_LIMIT_INSUFFICIENT` (`params.node`, `limit_gib`, `need_gib`); use L2 or raise the limit. When a replica to be put to sleep is still waking (ordered awake, its engine still reporting a sleep level), this is a deployment-scoped sleep order that holds back in-flight replicas: those replicas are held back and the others sleep as usual; the 200 response also carries `instances` (the instances put to sleep) and `held_back` (each `{instance, code, params, message}` with code `SLEEP_WAKE_IN_FLIGHT`, `params.instances` that instance, `waited_sec` how many seconds ago its wake was ordered, absent when neither the timeline nor the order the server remembers tells, and `limit_sec` how long a wake has to land), and the deployment as a whole is not under the order; when every one to be put to sleep is still waking, the whole order returns 409 `SLEEP_WAKE_IN_FLIGHT` (same params), as a sleep of a single replica is refused, and nothing changes. A wake not landed within the limit (10 minutes) counts as failed and holds nothing back: the sleep is written as usual and the timeline records `WAKE_NOT_LANDED`. A runner image with a known L2 weight reload failure returns 409 `SLEEP_L2_IMAGE_UNSUPPORTED` (`params.image`) before the sleep intent is written. Use L1 or an image verified for L2. | JWT |
| POST | `/api/v1/deployments/{id}/wake` | Wake the deployment: sleeping instances must fit back on their original GPUs; otherwise returns 409 `WAKE_INSUFFICIENT_GPU_MEMORY` (all or nothing). `?role=` wakes only instances of that PD role. `?partial=true` wakes those that fit, with response `{"status":"waking","woken":[...],"refused":[{"instances","node","gpu_indexes","shortfall_gib","occupants"}]}`; still returns 409 if none fit. The 409 parameters describe the first rejected node, and `refused` lists all rejected replicas. Any wake operation revokes the deployment-wide sleep command and clears the held sleep of the instances it wakes, and a wake that has to wait (202 `waiting`) also clears the hold of the waiting instances. A card held by a process outside the platform returns 409 `WAKE_GPU_HELD_OUTSIDE` (same parameters, `refused[].held_outside` is true). `?wait=true` wakes what fits and makes the rest wait for room; `?yield=true` (optionally `&yield_level=1\|2`, default 1, switched to 2 automatically when the occupant's host cannot hold L1) first puts the occupants to sleep and then waits; see [Waiting Wakes and Yielding Wakes](#唤醒等位与让位唤醒) for the responses | JWT |
| POST | `/api/v1/deployments/{id}/units/suggest` | Suggest nodes for one replica of a multi-node deployment. The request body `{"units":[...]}` lists the replicas already selected. Returns a suggested `unit` or the reason placement is not possible, without saving. See [Suggest Nodes for a Multi-Node Replica](#推荐多机副本节点) | JWT |
| POST | `/api/v1/deployments/{id}/units/retry` | Give a replica a fresh retry allowance: request body `{"role","index"}` (`role` is empty for regular deployments). Remove the replica's failed attempts (clean up containers and retain the timeline); the controller then recreates it without affecting other replicas. Returns 404 `UNIT_UNKNOWN` if the replica does not exist, 409 `UNIT_NOT_FAILED` if there are no failed attempts or instances still exist, or 409 `UNIT_RETRY_NOT_ACTIVE` if the deployment is not running | JWT |
| PUT | `/api/v1/deployments/{id}/replicas` | Change the replica count for a single-node deployment (when growing, `place_on` names the nodes the new replicas start on first), the replica node list for a manually placed multi-node deployment, or the replica count for an automatically placed multi-node deployment (`place_on` names the nodes of the new replicas' ranks). See [Adjust Replicas for Regular Deployments](#普通部署的副本调整) for all fields and conditions. Returns 409 `LIMIT_EXCEEDED` and writes nothing when it would pass the tenant's [count limits](#计数上限). | JWT |
| PUT | `/api/v1/deployments/{id}/placement-mode` | Switch a multi-node or PD deployment between placement modes: body `{"mode":"auto"}` or `{"mode":"manual"}`. Instances are not restarted and units keep their current nodes; switching to `auto` also drops the cards PD units were pinned to. 200 returns the deployment detail (`placement_mode` has the new value). A `mode` other than these two returns 400 `FIELD_INVALID` (`params.field` is `mode`), a single-node deployment returns 400 `PLACEMENT_MODE_SHAPE`, switching a PD deployment to `auto` returns 409 `REPLICAS_CHANGED` if its placement changed during the request, and an unknown deployment returns 404; see [Automatically Placed Multi-Node and PD Deployments](#自动放置多机与-pd-部署) | JWT |
| DELETE | `/api/v1/deployments/{id}/wake-waiting` | Cancel every waiting wake of the deployment; returns `{"items":[instance UUIDs],"total":n}` | JWT |
| POST | `/api/v1/deployments/{id}/wake-on-request` | Let requests wake it: clear the held sleep of every instance of the deployment without waking any instance (the sleep intent is unchanged), and withdraw the deployment-wide sleep command; returns `{"released":[instance UUIDs]}`, an empty list when no instance was held. When something is released the timeline records `SLEEP_HOLD_RELEASED` (`instances`, `actor`). A deployment that cannot sleep returns 400 (the same code as sleep), and a missing deployment 404 | JWT |
| GET | `/api/v1/deployments/{id}/schedule` | The deployment's schedule, `{"items":[schedules],"total":n}`; see [Schedules](#定时计划) | JWT |
| POST | `/api/v1/deployments/{id}/schedule` | Create a schedule entry; 201 returns it. Validation failures return 400 `SCHEDULE_INVALID`, `SCHEDULE_TIMEZONE_UNKNOWN`, `SCHEDULE_REPLICAS_MANUAL_PLACEMENT` (a multi-node or PD deployment placed by hand), `SLEEP_NOT_ENABLED`, or `SLEEP_ENGINE_UNSUPPORTED` | JWT |
| PUT | `/api/v1/deployments/{id}/schedule/{sid}` | Replace one entry; the body is the same as for creating it, 200; an entry that does not belong to the deployment returns 404 | JWT |
| DELETE | `/api/v1/deployments/{id}/schedule/{sid}` | Delete one entry, 204; a missing one returns 404 | JWT |
| PUT | `/api/v1/deployments/{id}/yield-policy` | Set the yield policy and its parameters. The body is `{"policy":"timeslice","idle_sec":30,"sleep_level":"auto","max_serve_sec":120,"unfinished":"wait","unfinished_wait_sec":30,"hold_max_sec":600}`; `policy` (`never` / `idle` / `timeslice` / `anytime`) is required, every other key may be omitted and then takes the policy's default, and inapplicable keys are ignored. 200 returns the stored policy, inapplicable parameters absent; setting `idle` while the cards already hold another `idle` deployment adds `idle_neighbours`. A missing `policy` (`{}`, or parameters only), an invalid value, or an out-of-range number returns 400 `YIELD_POLICY_INVALID` (`params.field`, `reason`: `required` / `invalid_value` / `out_of_range`, which also carries `minimum` and `maximum`); a policy other than `never` on a deployment that cannot sleep returns 400 `SLEEP_NOT_ENABLED` / `SLEEP_ENGINE_UNSUPPORTED`; a policy other than `never` on a multi-node or PD deployment returns 400 `YIELD_POLICY_SHAPE`; see [Yield policy](#出让策略) | JWT |
| PUT | `/api/v1/deployments/{id}/node-replacement` | Set how long a lost node is waited for before its replicas move, `{"after_sec":600}`; 0 is never, otherwise 60–604800. 200 returns the same body; out of range returns 400 `NODE_REPLACEMENT_INVALID` (`params.minimum`, `maximum`); see [Reschedule Replicas on Node Loss](../how-to/node-failover.md) | JWT |
| GET | `/api/v1/scheduling/board` | The scheduling board: nodes paged by `?page=&page_size=&q=` (each GPU's awake usage, sleep residue, free amount, occupants, and outside processes) plus fleet-wide `pending` (deployments refused by the scheduler in the last 30 minutes), `waiting_wakes`, `upcoming` (schedule actions in the next 24 hours); `q` matches a node's name, hostname or UUID; each GPU carries the `state` and `switching` the server derives; there is no `recent` any more (read the scheduling history for the latest automation events); `?node=<uuid>` answers for that one node only (a one-row `nodes` page and empty other lists; 404 for an unknown node), and `?queues=1` answers only the last three lists (an empty `nodes` page, no node is read); see [Scheduling Board](#调度看板) | JWT |
| GET | `/api/v1/scheduling/overview` | The scheduling overview: every node and the compact state of every card of the whole cluster in one response, plus the summary, for the heatmap; served from a cache (rebuilt at most every 2 seconds), with an `ETag` and a 304 for a matching `If-None-Match`; see [Scheduling Overview](#调度总览) | JWT |
| GET | `/api/v1/scheduling/history` | The scheduling history: scheduling events of the whole cluster, newest first, cursor-paged (`limit`, `before`, as for the deployment timeline), filterable by `deployment_id`, `category` (`auto` / `failure` / `manual`, comma separated), and `since` / `until` (RFC 3339); each entry carries the nodes it concerns, `nodes` (`uuid`, `name`); an entry reporting a failed attempt (`REPLICA_REBUILT`, `UNIT_RETRY_EXHAUSTED`) also carries `logs`: that attempt's instance `instance` and a window from 10 minutes before to 1 minute after the failure, `from` / `to` (Unix ms), the parameters of the logs page `/logs?instance=&from=&to=`; an invalid filter returns 400 `FIELD_INVALID` (`params.field`), an invalid cursor or page size 400 `EVENT_CURSOR_INVALID` / `EVENT_LIMIT_INVALID`; see [Scheduling History](#调度记录) | JWT |
| GET | `/api/v1/scheduling/timeline` | The residency timeline: `?node=<uuid>` (repeatable, at most 200, normally the node that was opened) `&window=15m\|1h\|6h\|24h` (default 6h), or a custom range `&since=<RFC 3339>&until=<RFC 3339>` (`until` defaults to now; at most 7 days; `until` is not after now, with a minute of clock skew allowed; not combined with `window` or `hours`). The segments in which each deployment's instance held each card over the window (`awake` / `asleep` / `switching` / `starting`), and the stats of the deployments whose yield policy is not `never` that appear; `?sharing=1&window=15m\|1h\|6h\|24h` (default 6h) without `node` answers only the stats of the cluster's deployments whose yield policy is not `never` (and of deleted ones that took part in a yield in the window) (`nodes` empty, cached for about 30 seconds); the response's `windows` lists the windows each read offers; the older `hours=6\|24` still works and means `window=6h\|24h`; a missing `node` (without `sharing`), a `sharing` that is not 1 or is used with `node`, a `window` not offered, an `hours` that is not 6 or 24, a `since` or `until` that is not an RFC 3339 time, an `until` without `since`, a `since` not before `until`, an `until` after now, a range over 7 days, or `since` / `until` used with `window` / `hours` / `sharing` returns 400 `FIELD_INVALID` (`params.field`, a message such as `window is one of 15m, 1h, 6h, 24h`), unknown nodes are skipped; see [Residency Timeline](#驻留时间线) | JWT |
| GET | `/api/v1/scheduling/activity` | The scheduling activity: `?window=15m\|1h\|6h\|24h\|7d` (default 24h) or `?since=&until=` (RFC 3339, `until` defaulting to now). Per bucket of the length the server picks (`bucket_seconds`), the scheduling events of each reason (`buckets[].counts`, in the order of `reasons`); each reason with its total over the range, `reasons[]` (`key`, `count`); the at most 20 cards that switched most over the range, `top_cards[]` (`node_uuid`, `node`, `gpu_index`, `switches`); `beyond_retention` true when the range begins before the statistics are kept; it never reads the event log and is cached for about 30 seconds; a `window` not offered, a `window` with `since` / `until`, an `until` without `since`, a malformed time, an `until` not after `since`, or a range over 1825 days returns 400 `FIELD_INVALID` (`params.field`); see [Scheduling Activity](#调度活动) | JWT |
| GET | `/api/v1/scheduling/yield-policies` | The dictionary of yield policies: the four policies from the highest rank to the lowest, each with its `defaults` and the parameters that can apply (`applies`), plus the conditions under which a parameter applies only when another has certain values (`applies_when`), the range of each numeric parameter (`bounds`, with `at_most` naming another parameter it may not exceed), `sleep_levels`, and `unfinished`, from which a client edits without keeping its own defaults; see [Yield policy](#出让策略) | JWT |
| PUT | `/api/v1/deployments/{id}/pd` | Adjust replicas for each role (`roles.<role>.units`) and `fallback` in a PD deployment. `mode`, each role's `tp`/`pp`, and `kv_load_failure` are immutable (`PD_IMMUTABLE`). If another write changed the placement during the request, returns 409 `REPLICAS_CHANGED` with no changes written. Returns 400 `PD_NOT_PD` for non-PD deployments | JWT |
| POST | `/api/v1/deployments/{id}/restart` | Recreate the deployment using the current configuration and reset replica retry counts. The request body accepts an optional `strategy` (default `rolling`; `all` interrupts service); 409 `TENANT_DISABLED` when the tenant is disabled. See [Restart Strategies](#重启策略) | JWT |
| POST | `/api/v1/evaluate` | Estimate GPU memory, simulate scheduling, and estimate acquisition (without creating a deployment). The response's `acquisition` includes `present` (storage that already holds the model and is readable by the target node), `targets` (storage to which nodes can save the model when acquiring it), `providers` (the template's weight sources), `image`, `nodes[]` when nodes are specified in the request, and `components[]` for the template's components once the target nodes are known (see "Evaluation Requests and Acquisition Estimates"). A caller outside the default tenant reads node names, uuids, card and partition facts and state, and none of the platform's addresses, host paths, storages or other tenants' work (ADR 0136): `plan` has only `plan`, `ok` and `message` (no `explain`); `acquisition` only `providers`, `image.image` and `image.options`; there are no `eviction` or `diagnostics`; `preflight` checks have no `evidence`; `pool_partition_capability` holds only `backend`, `display_name`, `vendor`, `maturity`, `status` and `reason_code`; `mounts` have no `source` or `volume`, and there are no `docker_args`; `rank_commands` and PD units have no `rank_address` or `address`, and in each launch command and env the node's own address is written `${GPUWORKS_NODE_ADDR}`, rank 0's or its unit's first node's `${GPUWORKS_MASTER_ADDR}`, and any other node's `<address>`; in `selected_node`, `candidates`, `eligible_nodes`, `gpu_candidates`, `warnings`, `errors` and every other code, params lose `address`, `host`, `ip`, `interface`, `network`, `network_id`, `storage`, `storage_id`, `path` and `probe_detail` at any depth (and `expected` under `COMPUTE_NETWORK_MISMATCH`), a `plan_failed` candidate's `message` is an English text that gives no reason, a `detail` that spells a removed value or an address of the answer goes too, and so does an English text that spells one; a refused evaluation reads as a refused create does | JWT |
| GET | `/api/v1/instances` | List instances, newest first; with `page`/`page_size`, returns one page (`{items,page,page_size,total}`, see “Error and Response Conventions”), without them every match (`{items,total}`); either way it filters by `q` (a case-insensitive substring of the instance UUID, its deployment's name or its node's name) and `state` (the instance's own state, comma separated: `pending`, `pulling`, `starting`, `optimizing`, `running`, `draining`, `removing`, `stopped`, `failed`, `pending-removal`; any other value is 400 `LIST_FILTER_INVALID`); a page past the last one, however large, returns empty `items` and the true `total` | JWT |
| GET | `/api/v1/instances/{uuid}` | Get instance details. Server-derived fields: `replica` (the replica `{role,index}` served by this instance; omitted if none), `asleep` (not receiving requests because of sleep: commanded to sleep or still asleep), `desired_sleep` (the commanded level), `sleep_held` (the instance's sleep was ordered by an operator or a schedule, so a request does not wake it; the hold is recorded per instance and a wake clears only the woken instances' holds), and `can_sleep_alone` / `can_wake_alone` (whether it can sleep or wake individually). Followers of a multi-node replica do not report their own sleep level; `sleep_level` is the level of the leader in their generation. For old rows without a recorded role, `dist_role` is inferred from headless and rank. A failed instance carries `runtime_failure` (`{code, params, message}`): `code` is the failure code (such as `CONTAINER_EXITED` or `ENGINE_HEALTH_TIMEOUT`), `params` are the reason's typed fields (`phase`, `exit_code`, `oom_killed`, `port`, `resource`, `detail`, `rank`, `node`, `evidence`; `memory_limit_bytes`, the limit the container was killed at, present only when the code is `CONTAINER_OOM_KILLED` and the killed instance's launch snapshot has a memory limit; and `causes`: the known failures the engine's output showed, each `{code, params, message}`), and `message` is the English fallback; reports from older agents and older rows have no such field, only `message`. `notes` are non-blocking hints the server derives when it reads the instance (`[{code, params}]`, omitted when there are none): the instance's card is shared with processes outside the platform (`INSTANCE_CARD_SHARED_OUTSIDE`, params `gpu_indexes`, `foreign_bytes`, `foreign_gib`; `INSTANCE_CARD_SHARED_OUTSIDE_UNKNOWN` when what they hold is unknown), or the instance's node has no runtime, so the instance can be neither started, checked nor removed there (`INSTANCE_NODE_RUNTIME_UNREACHABLE`, `INSTANCE_NODE_RUNTIME_SETUP_FAILED`, param `node`); they are not persisted. `instances[]` in deployment details includes the same fields, and PD roles include `may_be_empty`. `previous_attempt: true` marks retained failed attempts superseded by a later failure or a filled replica. While a unit class has an unfilled replica, its newest failure remains current and omits this field. The verdict is shared by instance detail, instance list rows (including filtered pages), and deployment `instances[]`; it is derived without storing new state. `resources` are the container CPU and memory limits in the instance's launch snapshot with their sources (`cpu_millis`, `memory_bytes`, 0 for none; `cpu_source`, `memory_source` are `deployment`, `template`, `site_default` or `none`), omitted when unlimited. Only the instance detail adds `next_resources`: the limits the next start would use, resolved from the current deployment, template snapshot and site default for this instance's cards, present only when their values differ from `resources`; when the next start would be unlimited it carries `next_unlimited: true` instead. | JWT |
| GET | `/api/v1/instances/{uuid}/events` | Instance event timeline (newest first, cursor pagination, collapsed on read) | JWT |
| GET | `/api/v1/instances/{uuid}/launch-facts` | Three-layer projection of instance launch facts (intent/resolved/runtime observation; unknown is not replaced by a fallback; sensitive text is redacted) | JWT |
| GET | `/api/v1/instances/{uuid}/logs` | Instance container logs (SSE, through the agent logtail tunnel) | JWT |
| POST | `/api/v1/instances/{uuid}/sleep` | Put only the replica containing this instance to sleep (`?level=`, `?mode=` and `?wake_on_request=` are the same as at deployment level). Any rank of a multi-node replica represents the entire replica; intent is written to all its instances, and the leader's engine puts followers to sleep along with it. The response's `instances` lists all ranks. Other replicas in the deployment continue serving, and the deployment is not considered asleep as a whole (new instances are awake if this replica is recreated). Returns 400 if the deployment cannot sleep (same codes as at deployment level), 409 `INSTANCE_NOT_SERVING` if the instance is not serving a replica, 409 `SLEEP_ROLE_CANNOT_EMPTY` if this is the last awake replica of a role that the PD mode does not allow to be empty, or 409 `SLEEP_WAKE_IN_FLIGHT` if the replica's wake has not landed yet, within the limit (same params as at deployment level); a replica sleeps whole or not at all. A runner image with a known L2 weight reload failure also returns 409 `SLEEP_L2_IMAGE_UNSUPPORTED` (`params.image`). | JWT |
| POST | `/api/v1/instances/{uuid}/wake` | Wake the replica containing this instance (the entire multi-node replica, as above). Checks only whether this replica fits back on its original GPUs (409 `WAKE_INSUFFICIENT_GPU_MEMORY`). Revokes the deployment-wide sleep command; other sleeping replicas remain asleep. Also accepts `?wait=true`, `?yield=true`, and `yield_level`, and can return 409 `WAKE_GPU_HELD_OUTSIDE` | JWT |
| POST | `/api/v1/instances/{uuid}/restart` | Restart the replica containing this instance (a follower represents its entire generation). By default, put the replica's leader into `draining` (the gateway stops dispatching new requests, and it retires after finishing its current requests) while starting replacement instances. `?drain=false` immediately removes the entire generation. Does not consume the replica's retry allowance. Records deployment event `REPLICA_RESTARTED{instance,drain}`. Returns 409 `DEPLOYMENT_NOT_ACTIVE` if the deployment is not active, or 409 `INSTANCE_NOT_SERVING` if the instance is not serving a replica (failed, draining, or being removed); 409 `TENANT_DISABLED` when the tenant is disabled | JWT |

The instance launch facts endpoint provides three layers of information: deployment intent (intent), the resolved launch plan (resolved), and runtime observations (runtime observation).
Missing or unavailable information remains unknown and is not replaced with information from another layer; sensitive text is redacted.

### Save as an Inference Template

The body of `POST /api/v1/deployments/{id}/catalog-template` may be omitted, or be `{"include_env": ["KEY", ...]}`: none of the deployment's own environment variables are exported by default (they often hold tokens and host paths); only the listed keys go into the spec. A non-empty `include_env` requires a caller who may edit the deployment (`deployments.update`, and a token scope that allows `PUT /api/v1/deployments/{id}`): a `read` token is answered `403 PLATFORM_TOKEN_READ_ONLY`, and a request made through the AI assistant or MCP `403 ASSISTANT_LAUNCH_SECRETS_REFUSED` whatever the token's scope. An export without `include_env` is open to a caller who may not edit the deployment, such as a `read` token: secrets in the launch arguments and environment values are written as `<redacted>`, a value inherited from the inference template is kept only when the catalog's spec has the same value now and the caller may read inference templates (`templates.read`), and `saveable` is `false` when anything was masked. Signed-in users can export ordinary YAML. Deployments with assets return a read-only `yaml` preview and `package_base64`. Decode the latter into a gzip file before importing. Accessing packaged assets and calling `POST /inference-templates/import` require `templates.manage`.

It returns 200:

```json
{
  "model_id": "allenai/olmo-2-0425-1b-instruct",
  "spec_name": "vllm-1xnvidia-h20-d12",
  "yaml": "# Saved from GPUWorks deployment \"olmo\" (id 12).\n# Verified on 1 x NVIDIA H20.\n...",
  "verified": true,
  "saveable": true,
  "checks": [{"id": "operation_reply", "operation": "openai.chat", "status": "pass", "code": "TEMPLATE_OPERATION_ANSWERED", "params": {"operation": "openai.chat", "endpoint": "/v1/chat/completions", "http_status": 200}, "message": "openai.chat answered with HTTP 200"}],
  "notes": [{"code": "verified_on", "params": {"gpu": "NVIDIA H20", "count": 1}}],
  "excluded_env": ["HF_TOKEN"],
  "evidence": "GPUWorks template test record\n..."
}
```

- `yaml` imports as it is; the comments at its top state the same facts as `notes`. The comments are in English; the UI localizes `notes` from their `code` and `params`.
- `checks`: one check per operation; every `id` is `operation_reply` and `operation` names the operation. Chat, completions, embeddings and System One decisions each get the same smallest request the health check sends: a 2xx answer is `status: "pass"` (`TEMPLATE_OPERATION_ANSWERED`), anything else is `fail` with `code` `TEMPLATE_OPERATION_HTTP_ERROR`, `TEMPLATE_OPERATION_NO_REPLICA`, `TEMPLATE_OPERATION_TIMED_OUT` or `TEMPLATE_OPERATION_REPLY_INCOMPLETE`, and the gateway's or engine's own words only in `evidence`. Video, image, speech and other operations get no request: `status: "skip"` with `code` `TEMPLATE_OPERATION_NOT_PROBED` (`TEMPLATE_OPERATION_NO_ENDPOINT` when no endpoint is declared), and an `operation_not_tested` note. `params` carries `operation`, `endpoint?` and `http_status?`; `message` is the English fallback.
- When a tested operation fails, `verified` and `saveable` are both `false` and `yaml` is for troubleshooting only.
- When the deployment's command holds a secret or writes out deployment environment variables not kept in the template, those values are redacted, `saveable` is `false`, and `notes` holds `command_redacted` (and `command_env_withheld` with `keys` for the variables not kept).
- `notes` codes: `verified_on`, `local_weights` (`repo_id`), `operation_passed`, `operation_failed`, `operation_not_tested`, `kv_bytes_missing` when there is no `kv_bytes_per_token`, `model_config_missing`, `placement_omitted` (`gpu_count`, `gpu_memory_mib`), `vram_limit`, `env_excluded`, `parameters_dropped` (settings no engine flag carries, such as `cpu_cores`), `container_overrides_omitted`; a deployment on a manual command also gets `manual_command`, `cards_pinned` (`count`, the placement pinned to the tested card count), `command_redacted`, `command_env_withheld` (`keys`), `command_sets_platform_env` (`keys`, the command sets variables the platform sets for each node) and `manual_command_port_unstated` (`flag`, `variable`).
- `evidence` is the plain-text test record to attach when proposing the template upstream.

When the deployment cannot be written as a template, it returns 409 `TEMPLATE_EXPORT_UNAVAILABLE` with `params.reason`: `not_running` (the deployment is not running or has no running instance), `distributed` (multi-node) or `pd` (PD disaggregation, both include `params.topology_issue=topology_incomplete` for incomplete layouts), `role_shape_mismatch` (units of one PD role span different node counts), `no_gpu_facts`, `template_assets` (missing or invalid original assets), `components` (component models referenced by the source template), `weights_not_public` (an unsupported source such as a URL; registered local models use `local`), `revision_unpinned` (the weight revision is not a commit), `revisions_differ`, `template_missing`, `model_missing`, `launch_changed` (configuration or the running instance changed), `launch_snapshot_missing` (no complete verifiable launch record), `heterogeneous_gpus` (different card models), `command_image_entry` (the deployment runs the image's own command), `command_full_argv` (the command is a complete argv), `command_model_mount` (a manual command with a moved model mount, `params.model_mount_path`), `command_mount` (a manual command that uses an extra mount's path, `params.mount_path`), `command_not_importable` (the catalog import would refuse the spec the command is written into). When the exported arguments or command cannot rebuild the original command it returns 409 `LAUNCH_NOT_EXPORTABLE`. An unknown deployment is 404, and a body that is not valid JSON is 400. How the template is built is described in [Save a deployment as an inference template](../how-to/save-deployment-as-template.md).

Local exports use `weights.sources: [{local: <source_id>}]` to reference registered weights, without bundling files or storing a host path. The `local_weights` note carries `repo_id`. Creating a deployment without that registration returns 400 `MODEL_SOURCE_UNAVAILABLE` with `params.reason=local_model_not_registered` and creates no empty model. See [local weight reuse](../how-to/save-deployment-as-template.md).

### Deployment List Filters and Response Fields

`q` matches the deployment name, served model name, and model name. `state` corresponds to the state displayed in the UI: `running`, `starting`, `pulling`,
`pending`, `offline`, `failed`, `stopped`, `deleting`, `sleeping`, or `asleep`; the deleting state takes precedence over runtime states.
A value must be one of these; anything else returns 400 `LIST_FILTER_INVALID` rather than silently matching everything.
`node` filters by node UUID in `runtime_nodes`. Comma-separated values match any selected node and intersect with `q` and `state` before sorting and pagination. Only actual runtime locations match, not placement targets; deployments without runtime nodes do not match. Unknown UUIDs return no results. `node=` disables this filter; an empty comma-separated item returns 400 `LIST_FILTER_INVALID`. Paginated responses also include `node_options: [{uuid, name}]`: actual runtime nodes from the complete deployment snapshot, deduplicated by UUID and sorted by name then UUID, independent of current filters and pagination. With no available nodes this is `[]`.

Sortable columns are `name`, `model`, `state`, `replicas`, and `created_at`; `sort=state` sorts by this same `state`.

`state` is the one state a row should display; `runtime_state` is not, because a sleeping engine is still running and stays `running` there
while the gateway no longer dispatches requests to it. The precedence is:

- A deployment being deleted reads `deleting`, ahead of any runtime state.
- While `runtime_state` is `running`, `state` reads `asleep` or `sleeping` when sleep prevents the gateway from serving requests (see [Query Deployment Details](#查询部署详情)). A PD deployment reads `partial` when some role is ready but the gateway cannot serve without a missing role. Otherwise `state` equals `runtime_state`.
- `offline` is a value of `runtime_state` itself: no replica can serve (no running, non-headless instance on an online node whose multi-node generation is complete), while running instances remain on nodes that went offline.
- An online, running, non-headless instance whose multi-node generation has every follower running makes `runtime_state` `running`. A new replica pulling or starting during a scale-out or rolling restart does not turn it into `starting` / `pulling`. The same holds when every replica sleeps: `state` stays `asleep`. A headless follower's state never keeps a replica alive: when the leader has failed, or an awake leader has a failed follower in the same generation, and no other replica serves, it reads `failed`. A sleeping leader is judged for sleep first, as in the gateway: even while a follower is not ready, `state` stays `asleep` / `sleeping` and `ready_replicas` stays 0.
- A deployment with only some replicas asleep still serves: `state` stays `running` and `asleep_replicas` says how many sleep; such rows also match `state=running`.

Success returns HTTP 200. In the outer response, `items` is an array of deployment objects, and `total` is the total number of matches after filtering (an integer).
When pagination is enabled, integer fields `page` and `page_size` are also included. An empty result is `items: []`; requests beyond the last page also return an empty array.

With pagination, each deployment returns only the following list fields. See [Query Deployment Details](#查询部署详情) for commonly used fields and the deployment route entries for the remaining descriptions:

| Field Group | Fields |
|---|---|
| Identity and creation time | `id`, `name`, `created_at` |
| Template and model | `template_id`, `template_deviated`, `engine`, `image`, `image_sources_outdated`, `model_id`, `model_name`, `served_name` |
| Nodes | `node_uuid`, `node_name`, `node_names`, `runtime_nodes`, `runtime_node_names` |
| State and replicas | `desired_state`, `runtime_state`, `state`, `sleepable`, `asleep_replicas`, `sleep_level`, `replicas`, `ready_replicas`, `health`, `preparation` |
| Operations | `operations` |

The node fields fall into two groups with different meanings, and neither stands in for the other: `node_uuid`, `node_name` and `node_names` are the **placement target** — the node the deployment was asked to run on (the node an operator wrote for manual placement; absent when placement is automatic) — while `runtime_nodes` is **where it runs now**, taken from the instance rows themselves, the same source the GPU inventory attributes cards from, so both pages name the same machine for the same instances.
The two legitimately differ: automatic placement picks the node later, a retried replica is relaunched on another node, and a `spread` deployment runs its replicas on several at once.
`runtime_nodes` is an array of objects, one per node: `node_uuid`, `node_name`, and `instances` (how many instances the node holds).
The order is stable and deduplicated per node, and a multi-replica deployment lists every node rather than one of them. The whole field is omitted when no instance row names a node: nothing has been placed yet, or every replica is stopped.
`runtime_node_names` names the same nodes in the same order.

`state`, `asleep_replicas`, and `sleep_level` mean and carry exactly what the fields of the same name carry in the details (see [Query Deployment Details](#查询部署详情));
reading `runtime_state` alone misses sleep, because a sleeping engine still reports `running`.
When `asleep_replicas` or `sleep_level` is 0 the whole field is omitted, as in the details.

In a paginated list, `preparation` contains information about the first model file that is not yet ready in an active deployment; it is omitted if there is none.
Complete preparation information is in `model_progress` in the details.

Without pagination, the remaining deployment configuration fields are returned, but `instances` and `node_requirement_labels` are still excluded.
Paginated lists also omit details such as launch configuration and catalog selection snapshots. To retrieve instances or full details, query `GET /api/v1/deployments/{id}`.

### Query Deployment Details

`GET /api/v1/deployments/{id}` returns a deployment's configuration and current state and requires management authentication.
The request has no query parameters or body. The path `id` is a positive integer deployment ID obtained from `items[].id` in the list.

Success returns HTTP 200 with the deployment object directly as the response body, without an outer `item` or `items`.
If the deployment is not found, returns 404 with response `{"error":"..."}`. Clients should handle the HTTP status and display the reason in `error`; this endpoint has no dedicated stable error code.
Authentication failures are handled as described in [Authentication Model](#鉴权模型) above.

The following illustrates the key fields of a regular deployment, omitting other configuration and instance fields:

```json
{
  "id": 7,
  "name": "qwen3-chat",
  "served_name": "qwen3",
  "desired_state": "active",
  "runtime_state": "running",
  "replicas": 1,
  "ready_replicas": 1
}
```

| Key Field | Type | Meaning |
|---|---|---|
| `id`, `name` | Integer, string | Deployment ID and display name in the management UI |
| `served_name` | String | The `model` name to specify in inference requests |
| `model_id`, `model_name` | Integer, string | ID and name of the associated registered model |
| `desired_state` | String | Desired state: `active` (keep running), `stopped` (stopped), or `deleting` (being deleted) |
| `runtime_state` | String | Current runtime state: `pending`, `pulling`, `starting`, `running`, `offline`, `failed`, or `stopped`. Derived from instances and the desired state only, never from sleep: a sleeping engine is still `running` |
| `state` | String | The display state and list filter value. `deleting` takes precedence. When sleep prevents the gateway from serving requests, `asleep` means all the sleeping engines reported their level and `sleeping` means at least one has yet to report it. PD deployments with some role ready and a missing role the gateway cannot bypass show `partial`. Otherwise this field matches `runtime_state`. |
| `asleep_replicas` (optional) | Integer | Replicas the gateway does not dispatch to because they sleep, across every role; it and `ready_replicas` are two counts of one set of replicas, and their sum is the number of replicas the gateway can reach. Omitted when 0 |
| `sleep_level` (optional) | Integer | The deepest sleep level an engine reports (1 or 2); omitted while every replica is awake and while a sleep order is still being carried out. An absent field is not awake: ask `state` whether it sleeps |
| `replicas`, `ready_replicas` | Integer | The deployment's replica count and the number of awake replicas with all ranks running. PD deployments sum the units of each role (`replicas` is the sum of `pd.roles[].desired`, `ready_replicas` the sum of `pd.roles[].ready`), the same pair the list row gives; `asleep_replicas` never exceeds `replicas` |
| `health` | Object | Health check status and latest results; see [Health Checks](#健康检查) |
| `instances` (optional) | Array of objects | Instances in the deployment; `uuid` identifies an instance, `state` indicates its state, and `node_uuid` and `gpu_indexes` indicate where it runs |
| `runtime_nodes` (optional) | Array of objects | The nodes the instances are on now, one entry per node: `{node_uuid, node_name, instances}`, with the meaning and value the same field has on a list row. `node_uuid`, `node_name` and `node_names` are the placement target, which can differ from it |
| `model_progress` (optional) | Array of objects | Preparation status of model files; `state` is the file state, `progress` is progress from 0–1, and `message` provides related information; `retry` appears while a download waits to retry the same address, shaped as in [List Filtering and Presence Summary](#列表筛选与就位汇总) |
| `quick_params`, `extra_args` (optional) | Object, string | Saved launch configuration and extra arguments; see [Deployment Launch Parameter Sources](deployment-launch-sources.md) |
| `pd` (optional) | Object | PD deployment mode and replica counts and states for each role; see [PD Disaggregated Deployment](#pd-分离部署placementpd) |
| `node_replacement` | Object | How long a lost node is waited for before its replicas move, `{after_sec}`; default 600, 0 means never |
| `yield_policy` | Object | The yield policy and parameters, shaped like the response in [Yield policy](#出让策略): `policy` and the parameters that apply; see [Yield policy](../explanation/service-levels.md) |
| `sleep_hold` (optional) | String | How the asleep replicas are held, derived from each instance's `sleep_held`: `all` (every one held by an operator or a schedule, a request wakes none), `some` (some held, a request wakes only the others) or `none` (all asleep by the platform's choice, a request wakes them); omitted with no replica asleep |
| `sleep_held` | Boolean | Derived: `true` when the deployment has asleep replicas and every one is held (`sleep_hold` is `all`), so requests do not wake the deployment |
| `sleep_wakes_on_request` | Boolean | Whether a request can wake an operator's sleep that does not give `wake_on_request`: `true` when the deployment is sleepable and its yield policy is not `never`, otherwise `false` (a held sleep). The UI's sleep dialog takes it as the initial value of "Wake it when a request arrives"; a yielding wake applies the same rule to the occupants |
| `wake_waiting_since` (optional) | RFC3339 time | Present when a wake of the deployment is waiting for room; the value is when the wait began |
| `wake_wait_limit_sec` | Integer | How long a waiting wake waits before giving up, in seconds, currently 1800; the console's waiting hints use it and carry no number of their own |
| `yield_policy_eligible` | Object | Whether the deployment may hold a yield policy other than `never`: `{ok}`, and when not, a `reason`: `SLEEP_NOT_ENABLED` (sleep is not turned on), `SLEEP_ENGINE_UNSUPPORTED` (the engine does not support sleep) or `YIELD_POLICY_SHAPE` (a multi-node or PD deployment). The endpoint that sets a yield policy refuses by the same check, and the console uses it to disable policies and show the reason |
| `clone_eligible` | Object | Whether the deployment can be cloned, as it is or with "Clone and modify": `{ok}`, and when not, a `reason`: `DEPLOYMENT_CLONE_MANAGED` (created from a marketplace template or a private derivative of one). List rows and `GET /deployments/{id}/draft` carry the field too |
| `health_checkable` | Boolean | Whether the deployment's health check can be turned on: `true` when the model serves chat, completions, embeddings, rerank or System One decisions. `PUT /deployments/{id}/health-check` refuses to turn it on by the same rule, and the console only reads this to decide whether the switch can be turned on |
| `priority_scheduling` | Boolean | Whether the deployment's engine schedules by request priority: the stored value is the one the launch uses. Create and edit store it on only where the final effective entrypoint and arguments allow it, and a deployment stored on before an upgrade whose launch does not allow it is turned off at the first start after the upgrade (once, with a `DEPLOYMENT_PRIORITY_SCHEDULING_OFF` event on each naming why; only at the start of a server that owns its database: a business generation of a multi-member control-plane cluster skips this step, as it does the launch configuration normalization) (see [Request Priority](../explanation/request-priority.md)) |
| `schedule_capabilities` | Object | What the deployment's schedule may order: `sleep` and `wake` (each `{ok, reason?}`, `reason` being `SLEEP_NOT_ENABLED` or `SLEEP_ENGINE_UNSUPPORTED`; a deployment whose engine cannot sleep allows neither, and the console shows no sleep controls for it), and `replicas[]`: `{role?, minimum, maximum, ok, reason?}`, one entry for a single-node deployment (no `role`) and one per role in the mode's order for a PD deployment; `minimum`/`maximum` are the range of a scheduled replica count (`minimum` is 0 for a PD role its mode allows to be empty), and when `ok` is `false`, `reason` is why it cannot be scheduled (for example `SCHEDULE_REPLICAS_MANUAL_PLACEMENT` for a multi-node or PD deployment placed by hand). Creating a schedule entry validates by the same rules. The deployment list does not carry these three fields |

`active` means the deployment is intended to run, not that it can already serve requests; also check its runtime state, ready replicas, and health checks.
Do not uniformly treat absent optional fields as `0` or empty arrays. Use the following fields to determine placement and retry status:

- `node_requirements` is always present and is `{}` when there are no requirements. Fixed nodes are stored in `gpuworks.ai/node`; deleted nodes remain in the requirements but cannot match.
  Details additionally return `node_requirement_labels[]`: `{key,value,display,display_code?,nodes}`. Nodes and networks display names; `nodes` is the current match count. A value of 0 does not mean the requirement is invalid, only that no nodes currently match. Lists do not include these display fields.
- `placement_strategy` is `spread` or `binpack`. When a regular single-node replica has no instance yet, `placement_status{unscheduled,reason,at}` provides the waiting count and latest reason: `pool_empty`, `pool_no_fit` or `waiting_for_yield` (waiting for deployments that share its cards to give them up by yield policy; see [Use Scheduling Analysis](../how-to/scheduling-center.md#新部署怎样放到共用的卡上)).
  Reason parameters include counts by category, up to 3 closest candidates, and rejection reasons; at most one event is recorded per waiting timeout window.
- `placement_mode` appears only on multi-node and PD deployments: `auto` means the platform picks the nodes (at creation from free cards, and again when a unit starts and no longer fits), `manual` means the operator wrote them; deployments that existed before the upgrade are all `manual`. Single-node deployments do not carry this field; their placement is in the node requirements (`placement_mode` and `node_uuid` in `GET /deployments/{id}/draft`).
- `max_replicas` is the upper limit when adjusting replica counts; `restart_requested_at` appears only while a rolling restart is in progress.
- `launch_config_changed_at` is when the latest `restart`-layer edit wrote the configuration, omitted when there has been none. `outdated_instances` is the number of instances still running a configuration from before it (created earlier and not being retired, a retired row that has stopped and waits for deletion not counted either; sleeping instances and failed ones not yet removed count), omitted at 0; such instances in `instances[]` carry `launch_config_outdated: true`, otherwise it is omitted. A configuration saved with `apply: "none"` takes effect only when the instances are replaced; see [Edit a Deployment](#编辑部署) and [Restart Strategies](#重启策略).
- `image_sources_outdated: true` means the deployment still pulls its image by the image sources its template spec declared when it was created, and the spec declares different ones now (the deployment still runs the spec's `image`; nothing is compared when the spec is gone, the deployment runs another image or it is being deleted). It is derived on read by comparing the deployment's snapshot with the template's current spec, not stored; omitted when `false`. `POST /api/v1/deployments/{id}/image-sources/refresh` replaces the snapshot's sources with the spec's current ones, which the next image pull uses (a new replica, a restart, a rebuild); no instance restarts. With nothing to refresh it returns 409 `DEPLOYMENT_IMAGE_SOURCES_CURRENT`; the timeline records `DEPLOYMENT_IMAGE_SOURCES_REFRESHED{before,after}`. See [ADR 0038](../adr/0038-template-image-sources.md).
- For regular deployments, `retry_exhausted{index,failed_attempts,last_failure,last_runtime_failure}` identifies replicas that have exhausted their retries; use `units/retry` to retry them. `last_runtime_failure` is the newest failed attempt's structured reason (the shape of an instance's `runtime_failure`; the console words it from its code), and `last_failure` is its English fallback; an older row without a structured reason has `last_failure` only. For multi-node deployments, `units[]` gives each replica's leader and `followers[]`. See [Adjust Replicas for Regular Deployments](#普通部署的副本调整) for adjustment methods.

For a request example, see [Query Details of One Deployment](api-conventions.md#3-查询一个部署的详情).

For a deployment with no instance, image preparation does not count as a scheduling timeout while its latest scheduling reason remains `image_delivery_waiting` and its image is actively pulling or syncing on a preparation target. Transfers for other images or nodes do not qualify. Completion, failure, cancellation or a changed scheduling reason restores the existing state derivation. Lists and details return 500 if these image facts cannot be read, rather than presenting an unknown state as failed.

### Deployment Sleep State (`state`, `asleep_replicas`, `sleep_level`)

A sleeping deployment is indistinguishable in `runtime_state`: the engine process is still running and the gateway simply refuses to dispatch to it.
The fields that answer "is this deployment asleep right now" are `state`, `asleep_replicas`, and `sleep_level`. They mean the same and carry the same values
in deployment details and in list rows (the paginated list's `items[]`), and the `state` filter matches the same `state`.

All three are **derived at read time**, never stored: the only persisted facts are each instance's ordered sleep intent and the `sleep_level` it reports,
and the judgement is the same one the gateway itself uses to refuse requests.

- **`asleep_replicas`**: replicas the gateway does not dispatch to because of sleep, across every role (PD deployments count each role's units).
  A replica is judged by its leader: if the leader is running and has been ordered to sleep (intent alone counts) or still reports a sleep level, the replica is asleep.
  So **in the seconds after the order is placed, while the engine is still swapping memory out, the replica already counts in `asleep_replicas`**, because it really is not receiving requests.
  It and `ready_replicas` are two counts of one set of replicas: their sum is the number of replicas the gateway can **reach**; a replica it cannot reach for another reason
  (stopped, failed, its node gone, a multi-node replica missing a rank) counts in neither. A replica down for another reason never reads as asleep.
- **`state`**: the precedence above. `asleep` and `sleeping` appear only when the gateway answers **no request at all** — some role it needs has no awake replica,
  and every role refusing it refuses because of sleep (it has sleeping replicas and none awake), not because it is down. A deployment with only some replicas asleep
  still serves: `state` stays `running`, the awake replicas keep receiving requests, and `asleep_replicas` says how many the rest are; such a row neither poses as
  entirely healthy nor as entirely asleep. `deleting` outranks all of the above.
- **Where `sleeping` ends and `asleep` begins**: it is `asleep` once every asleep replica's engine reports the level it was ordered to; a single engine not there yet makes it `sleeping`.
  Changing levels (say L1 to L2) goes through awake before sleeping again, and the row reads `sleeping` during it rather than an unchanging `asleep`, so the click visibly takes effect.
- **`sleep_level`**: the deepest level an engine reports (1 or 2). It is 0 (field omitted) while every replica is awake; a sleep order not yet carried out also has no value —
  **do not read an absent field as "not asleep"**. Ask `state` and `asleep_replicas` whether it sleeps; `sleep_level` only answers how deep.
- **A deployment with nothing left is not asleep**: with no serving replica at all (instances stopped or failed) there is nothing to wake, so `state` gives the failure's or
  stopped state itself and `asleep_replicas` is 0, even if a sleep intent remains on the instances.
- **PD deployments**: `pd.roles[].asleep` is the same replicas split by role (`ready` + `asleep` is the role's units the gateway can reach).
  A role the mode runs without and that is entirely asleep (vLLM NIXL's prefill, for example) does not count as refusing service; the deployment reads
  `asleep`/`sleeping` only when a role that must exist, such as decode, is entirely asleep.

For the instance-level sleep fields (`instances[].asleep`, `instances[].sleep_level`, `instances[].desired_sleep`,
`can_sleep_alone` / `can_wake_alone`), see the [Deployments and Instances route entries](#deployments--instances部署与实例).
For the procedure, see [Sleep and Wake Operations](../how-to/sleep-wake.md).

### Query the Candidate Pool

`GET /api/v1/deployments/{id}/candidates`

Provides the deployment candidate pool's live state. From the perspective of the "next replica," each cluster node is categorized by the first check it fails (`room`: appears to have free GPUs; `busy`: GPUs occupied by awake instances; `unmet`: does not meet node requirements; `cordoned`: scheduling stopped or eviction in progress; `offline`: offline). `counts` covers all nodes and sums to `nodes`; `unmet_by_key` counts nodes by the first unmet requirement key. A node that meets the requirements but has no card that can run the launch (host runtime mismatch, or the accelerator does not support a requested feature) is also `unmet`, counted under the `accelerator` key; its item carries a structured `reason` (`code` and `params`, rendered by the client in the reader's language) instead of `detail`.

`items` contains one page of details (candidates include `rank` in replica attempt order, followed by nodes with unmet requirements and offline nodes). Filter with `?status=` and paginate with `?offset=` and `?limit=` (1–200, default 50). Invalid parameters return 400 `FIELD_INVALID`.

This endpoint does not simulate placement. Whether nodes that "appear to have free GPUs" actually have enough capacity is determined by the controller's simulation; see `placement_status` in deployment details.

### Secrets in the Launch Configuration

A deployment's environment, launch arguments and scripts may hold secrets its deployer typed, such as `HF_TOKEN` or the value of `--api-key`. A caller who may edit the deployment reads them as stored: the role and the action restrictions allow `deployments.update`, and a platform token's scope also allows `PUT /api/v1/deployments/{id}` (`recoverable` and `write`). Every other caller, including a `read` token, the AI assistant and MCP tools (whatever the token's scope), reads every environment value and every secret as `<redacted>`; variable names, flag names and everything else are unchanged:

- Instances (`GET /instances`, `GET /instances/{uuid}` and a deployment object's `instances`): `env`, `argv`, `entrypoint`, `pre_start_argv`, `pre_start_script`, `docker_args`, `model_mount_path`, `mounts`.
- Deployment objects: `extra_args`, `quick_params`, `catalog_selection_snapshot`.
- Launch facts (`GET /instances/{uuid}/launch-facts`): the environment, commands, scripts and `docker_args` of every layer (`intent`, `resolved` and `runtime_observation`). Secrets are masked here for everyone; a caller who may not edit reads no environment value either.
- A benchmark run's `target_snapshot`, and the launch command in its report.
- An edit plan's `changes[]`: `extra_args` and `quick_params.*` when the old or the new value holds a secret or an environment value, and every `container_overrides.*`, have `masked` `true` and empty `from` and `to`.

The value of an environment variable is masked whatever its name or content; only an empty value stays empty. A value written elsewhere is masked too: `-e NAME=value`, `--env NAME=value`, `--env=NAME=value` and `-eNAME=value` in `docker_args`, and an assignment of one of the deployment's own variables in a command or a script (`export NAME=value`, `NAME=value cmd`), which reads `NAME=<redacted>`. A script that mentions such a variable in any other way (a `$NAME` or `${NAME}` reference aside), or in which the end of the value is not plain, is returned as `<redacted>` whole. An assignment of a variable that is not the deployment's own is subject only to the secret rule below.

Other secrets are recognised by the name of the flag or variable (such as one ending in `_TOKEN`, `_PASSWORD`, `_SECRET` or `_API_KEY`) and by the format of common tokens. A script that assigns a variable so named is returned as `<redacted>` whole.

The deployment and instance records of a diagnostics collection are masked by this secret rule for everyone; an environment variable whose name does not suggest a secret keeps its value there. A collection kept from an earlier version may still hold the stored values, so downloading one needs a token scope of at least `recoverable`.

Instance logs (`GET /instances/{uuid}/logs`, `GET /logs/search`, `GET /logs/context`) and the text quoted in an instance's failure reason (log lines, an error the engine answered with, the container runtime's error) are masked by the agent before they leave the node, the same for every caller, including one who may edit the deployment:

- The secret values of the instance's launch configuration (recognised by the rules above) are written as `<redacted>` wherever they occur in a line, including the forms in which JSON, Python, a shell or a URL escapes them.
- The line on which an engine prints its own launch arguments (vLLM's `non-default args`, SGLang's `server_args`, `Namespace(...)`) is also masked by argument name, so a key the engine generated or read from a file does not show on that line either.

The following is not masked:

- Values shorter than 8 bytes, common words such as `password` and `changeme`, special tokens such as `<|im_end|>`, and values equal to the served model name, the image or the model path: they also occur in ordinary log text. Only the line that prints the launch arguments still masks them, by argument name.
- A secret the launch configuration does not hold (generated by the engine, or read from a file or from the image's own environment) when it appears on any other line.
- Instances whose launch configuration the agent does not know: after an agent restart, until the server has sent its instances, and those it no longer sends after the restart (failed, stopped or waiting for removal) while their container still exists. Their secret values are read from the container's own environment and command instead; where the container runtime cannot tell (udocker and host processes, for example), only variable names, flag names and token formats are masked.
- Lines stored before the upgrade, which stay until retention removes them, and lines sent by agents that have not been upgraded.
- The output of the web terminal and of commands run in a container, which is raw by design.

### Edit a Deployment

`GET /api/v1/deployments/{id}/draft` returns `{"deployment": {...}, "revision": "...", "locked": [...], "template_param_keys": [...], "extra_arg_param_keys": [...], "composite_flag_params": [...], "clone_eligible": {"ok": true}}`:

- `deployment` has the same shape as the `POST /api/v1/deployments` request. In an edit, `name` sets the deployment’s display name. Omitting it or passing an empty string keeps the current name. `quick_params` is the complete launch configuration the deployment stores, less the keys a request states in a field of its own: the engine-name marker a deployment created without a served name keeps is not in the draft, and an edit keeps it. A manual placement of a single-node deployment is written as `placement_mode: "manual"` with `node_uuid`, and the vendor as `target_vendor`; neither appears in `node_requirements`.
- For a template deployment, `model_source.provider` is the weight source the deployment mounted, provided the template spec declares it. A spec is satisfied by any ready copy of its repository, and a model imported into a storage has the source `local`, which is not a choice the spec offers: the draft then states no `provider` and the evaluation picks the ready copy again (stating it would have the evaluation refuse it with `ACQUISITION_CANDIDATE_STALE`, and the field cannot change in an edit).
- `revision` identifies the configuration the draft was read from. Send it back as `base_revision` when editing. It is a fingerprint of the draft's content, not a version number: once the configuration returns to what it was when the draft was read, the old revision matches the current one again.
- Ordinary deployment details and drafts return `gpu_selection`. Its `indexes` lists configured cards per node and is omitted for automatic selection. `editable` controls access to the picker and `cloneable` allows carrying explicit choices into a new deployment. Previewing or saving the same planned cards on the same node preserves their `gpu_indexes` origin without granting sharing consent. On PD ranks, `selected_gpus` lists only configured cards while `gpus` retains the current assignment.
- `locked` lists the request fields this deployment cannot edit: model, template, engine, vendor, served model name, weight source, and node count. Multi-node and PD deployments also lock the per-rank nodes, replica count, the nodes each replica runs on (`placement.units`), dGPU quota, and related fields (change them with [Replica Adjustment for Regular Deployments](#普通部署的副本调整) and the PD API, which rewrite the deployment's node list with them); a PD deployment's `placement` is locked too. To change these fields, clone the deployment.
- `template_param_keys` lists the dictionary keys of the flags the deployment's template snapshot keeps whole. A flag several keys share (such as vLLM's `--speculative-config`) is not split into `quick_params`; it stays verbatim in the template snapshot and the deployment runs with it. Every key of such a flag is listed, including keys its value does not set (a dspark spec without a draft model still lists `speculative_draft_model`). The deploy page initializes its form from this and does not treat these keys as removed; a request may still name them in `quick_params_unset`, and the server judges the removal by its unset rules. A flag of a single key is not listed. Omitted when the snapshot keeps no such flag.
- `extra_arg_param_keys` lists the dictionary keys that share a flag in the deployment’s own `extra_args`. Editing or cloning preserves the original custom arguments. For example, an MTP `--speculative-config` still covers the algorithm, draft model and token count when its JSON omits the model. The field is omitted when there are no matches.
- `composite_flag_params` lists each dictionary key currently governed by a composite flag kept verbatim in `extra_args` or the template snapshot (such as vLLM's `--speculative-config` or a custom `--kv-transfer-config`), with `{key, flag, value?, source}` (`source` is `extra_args` or `template_args`, with `extra_args` winning when both specify the same flag). The deploy form renders this ownership directly instead of parsing argument text. Omitted when no composite flag is active.

`PUT /api/v1/deployments/{id}` request body:

```json
{"deployment": {...}, "base_revision": "...", "expected_generated_task_args": "--runner pooling", "apply": "rolling", "start": false, "wake": false}
```

`deployment` is the modified draft. A `locked` field, when stated, must match the draft (omitted means unchanged); otherwise the response is 400 `DEPLOYMENT_FIELD_NOT_EDITABLE` (`params.field`). Other fields are validated by the create rules (parameter dictionary, node requirements, health checks, the "never fits" check `DEPLOYMENT_NEVER_FITS`, and so on). A new multi-node deployment has exactly one replica (`DISTRIBUTED_REPLICA_COUNT`), and more are added with [Replica Adjustment for Regular Deployments](#普通部署的副本调整); an edit of such a deployment keeps the replica count it has and is not refused for having more than one, and neither is the edit preview (`POST /evaluate` with `deployment_id`). A single-node deployment whose edited replica count exceeds what its pinned whole cards hold at once is refused with 400 `PINNED_GPUS_TOO_FEW`; an edit that changes none of the cards, the parallelism, the node or the dGPU quota and does not raise the replica count (only lowering replicas, for example) is not subject to it. While the yield policy is not `never`, `sleepable` cannot be turned off (yielding is sleeping): 400 `YIELD_POLICY_NEEDS_SLEEP` (`params.policy`); set the policy back to `never` with `PUT /deployments/{id}/yield-policy` first. A sleepable edit is checked for host memory as a create is, on every node the edited deployment runs on (for a single-node deployment, the node it is pinned to or runs on, plus the nodes its replicas run on): on a Hygon node that cannot back the sleep pool it returns 409 `SLEEP_HOST_BACKING_INSUFFICIENT`. A deployment that is already sleep-capable, stays on its nodes and does not grow its share per card (`gpu_memory_utilization`, `vram_limit_gib`, the cards it may take) is not checked again, since its own engine already holds that memory; moving it to another node or growing its share is checked. A stopped deployment has no engine holding that memory, so an edit with `start` is checked as `POST /deployments/{id}/start` is.

Change the yield policy through `PUT /api/v1/deployments/{id}/yield-policy`. An edit or dry run with `deployment.yield_policy` returns 400 `REQUEST_FIELD_MISPLACED`. An edit preview reports the error on `yield_policy`. The `params.use` value names the route for changing the policy.

The launch configuration starts from the configuration the deployment stores and does not reapply the template: values sent back unchanged from the draft stay as they are, and only changed values are checked against the parameter dictionary's ranges. Template changes made after the deployment are not brought in by an edit, and dictionary defaults the deployment never had are not added.

An edit that leaves out `deployment.container_resources` keeps the deployment's current limits; stating it replaces them as a whole: `0` returns a resource to inheriting the template and the site default, `-1` is an explicit no limit, and a positive value is the new limit. A client that does not know the field therefore cannot clear a deployment's limits by editing it. A limit change is a restart change (`container_resources.cpu_millis`, `container_resources.memory_bytes`).

Edit preview and save check affected parameter dependencies against the merged launch configuration. Enabling `kv_disk_offload` can reuse an existing positive `kv_offloading_size`. The disk tier requires `shared_kv_dir` to be a non-root absolute container path. To turn off the disk tier while retaining the CPU tier, explicitly remove `kv_disk_offload` and its stored companion fields with `quick_params_unset`. Omitting a stored `quick_params` key retains its value.

`?dry_run=1` returns only the plan and writes nothing:

| Field | Description |
|---|---|
| `changes[]` | Per-field changes `{field, layer, from, to}`, named as in the request (launch parameters are `quick_params.<key>`, container parameters `container_overrides.<key>`). Environment variables are listed one by one as `container_overrides.env.<NAME>` with only `masked: true` and no values |
| `changes[].layer` | `live`: takes effect at once (deployment name, replica count, routing, health check, tokenize, start timeout, node requirements and placement strategy); `restart`: read when an instance starts (launch parameters, extra arguments, image, container parameters, parallelism, sleep capability, dGPU quota), so running instances keep the old value until they are replaced. If only the source changes between manual and generated and the arguments stay the same, `extra_args` is a `live` change |
| `restart` | Whether any change is in the `restart` layer |
| `outdated_instances` | How many instances ran an earlier configuration before the edit (the deployment field of the same name), omitted at 0 |
| `apply_options`, `default_apply` | The apply modes available in the current state and the default; see the table below |
| `can_start` | The deployment is stopped and can be started with the edit (`start: true`) |
| `can_wake` | The deployment is under a sleep order that `apply: "all"` can withdraw at the same time (`wake: true`), so the replacement instances start awake |
| `apply_note` | Why the apply modes are fewer than the deployment's state alone allows; `partition_change` is described below |
| `revision` | The configuration the plan was judged against |
| `generated_task_args` | Task arguments generated for this edit, or an empty string if none. Send this value, including the empty string, as `expected_generated_task_args` when saving. If changes to model operations or image metadata produce a different selection, the server returns 409 `DEPLOYMENT_CHANGED` without writing. Preview the edit again. Clients editing directly may omit this field. |

| Deployment state | `apply_options` | Default |
|---|---|---|
| Partition shape changes (dGPU turned on or off, another partition backend), `apply_note` is `partition_change` | `all`, `none` | `all` (`none` under a sleep order) |
| Running with at least two replicas, at least one serving | `rolling`, `all`, `none` | `rolling` |
| One replica, or no replica serving (starting, failed) | `all`, `none` | `all` |
| Under a sleep order | `none`, `all` | `none` |
| Stopped | `none` | `none` |

- `rolling` is the rolling restart of [Restart Strategies](#重启策略): replicas are replaced one at a time, failed attempts are retired, and retry counts are reset.
- `all` replaces every instance at once and interrupts service; failed attempts are also retired.
- `none` only writes the configuration, which takes effect the next time an instance starts.
- When the partition shape changes, every old instance must exit before the new ones start (dGPU caches and card claims are recorded per instance, so the old and new generations cannot coexist). The replicas therefore cannot be replaced one at a time, and service is interrupted until the new instances are ready. Resizing a dGPU slice alone does not change the partition shape and can roll.
- When nothing changes or only `live` changes are present and no instance lags (`outdated_instances` is 0), `apply` must be omitted or `none`. While instances still run an earlier configuration, the options of the table above for the deployment's state are offered (except the partition-shape row), but the default stays `none`: replacing takes an explicit `rolling` or `all`, and an omitted `apply` does not restart; every replica is replaced, including those already up to date, as the restart endpoint does.

An `apply` not in `apply_options`, `start` on a deployment that is not stopped, or `wake` without a sleep order or without `all` returns 400 `DEPLOYMENT_EDIT_APPLY_INVALID` (`params.apply`, `params.options`). An edit that changes nothing is checked the same way.

Without `dry_run`, the configuration, node requirements, and apply mode are written in one transaction, and the response is 200 `{"plan": {...}, "deployment": {...}}`, where `plan.revision` is the new revision after the edit. When nothing changes and no instance is replaced, the response returns at once without writing or recording anything; replacing lagging instances with nothing changed records no edit but a restart, as the restart endpoint does: `DEPLOYMENT_RESTARTED{instances}` (`all`) or `DEPLOYMENT_ROLLING_RESTARTED{replicas}` (`rolling`); a stopped deployment sent with `start: true` still starts, and no edit is recorded.

Conflicts and limits:

- A missing `base_revision` returns 400 `FIELD_INVALID`. The server returns 409 `DEPLOYMENT_CHANGED` if `base_revision` no longer matches the current configuration, if the configuration, node requirements or desired state change during the write, or if the submitted `expected_generated_task_args` differs from the newly generated task arguments. State the controller advances on its own, such as rolling restart progress or the sleep level, is not a conflict.
- When a restart is needed, shared storage is checked as by the restart API; unreachable storage returns 409.
- A deployment being deleted returns 409 `DEPLOYMENT_DELETING`; a missing one returns 404.

The timeline records `DEPLOYMENT_EDITED` with `fields` (the changed fields, comma-separated), `count`, and `apply`. An edit with `wake` that withdraws a sleep order also records `WAKE_ORDERED` in the same transaction (`instances` lists the instances that were under the sleep order), as the wake API does.

`POST /api/v1/evaluate` accepts `deployment_id`: the evaluation is treated as an edit of that deployment, so placement does not count the GPU memory its existing instances hold, and its own instances are not suggested for sleep.

### Modify Node Requirements

`PUT /api/v1/deployments/{id}/requirements`

Replace the node requirements and placement strategy of a regular single-node deployment without redeploying: `{"node_requirements": {...}, "placement_strategy": "spread"}` (omit the strategy to retain it). Affects only replicas started afterward; running replicas are not migrated (restarting a replica places it again according to the new requirements).

The vendor is determined by the deployment image: omitting it retains the current vendor; specifying a different vendor returns 400 `NODE_REQUIREMENTS_INVALID`. Requirements are validated as during creation. The same "never fits" check as at creation applies: if no node under the new requirements can fit one replica even when idle, returns 400 `DEPLOYMENT_NEVER_FITS` and leaves the original requirements unchanged.

Multi-node and PD deployments list nodes per rank and return 400 `NODE_REQUIREMENTS_NOT_EDITABLE` (`params.shape` is `multi_node` or `pd`). Returns 409 `DEPLOYMENT_DELETING` if deletion is in progress. Success returns deployment details.

### Adjust the GPU Memory Limit

Example `PUT /api/v1/deployments/{id}/dgpu` request: `{"vram_limit_gib":12}`. Applies only to single-node dGPU deployments.
New instances use the new limit; running instances are adjusted immediately without restarting where possible. Returns 200 `{deployment,live,pending}`:

- `live`: UUIDs of instances where the change takes effect immediately.
- `pending`: `{instance_uuid,reason,used_bytes}` for instances that require a restart for the change to take effect.
  `reason` is `backend` (the backend reads it only at startup), `in_use` (usage exceeds the new limit), `starting`, `asleep`, or `no_usage`.

Call restrictions:

- Full-GPU deployments: 400 `DGPU_QUOTA_NOT_PARTITIONED`; multi-node/PD: 400 `DGPU_QUOTA_NOT_EDITABLE` (`params.shape`).
- Non-positive limit: 400 `DGPU_QUOTA_INVALID`; no node can fit the deployment with the new limit: 400 `DEPLOYMENT_NEVER_FITS`.
- When increasing the limit, the GPU still cannot accommodate it after excluding the instance's own usage: 409 `DGPU_QUOTA_NO_ROOM` (`params.node`, `gpu`, `free_gib`, `need_gib`).
- Deployment is being deleted: 409 `DEPLOYMENT_DELETING`.

The timeline records `DEPLOYMENT_DGPU_QUOTA_CHANGED`, including `from_bytes`, `to_bytes`, `live`, and `pending`.

### Suggest Nodes for a Multi-Node Replica

`POST /api/v1/deployments/{id}/units/suggest`

Suggest nodes for one more replica of a multi-node deployment. You confirm the suggestion in "Adjust Replicas" and save it with the list (this endpoint writes nothing). The request body `{"units": [...]}` lists replicas already in the editor (their leaders cannot serve as leaders again; replicas that do not yet exist in the deployment occupy these nodes according to the GPU count per rank).

Suggested nodes share the same compute network and GPU architecture, each have enough free GPUs for one rank, are schedulable and online, and meet the deployment's node requirements. Each rank is evaluated using the deployment's saved configuration; at most the best 3 groups are considered, with 3 nodes tried per rank.

Returns `{"unit": {"node_uuid", "followers"}, "network": {"id","name"}, "arch", "nodes": [{"uuid","name","free_gpus","model"}]}`. If placement is not possible, `unit` is `null`, and `reason.code` is `unit_none` (node counts excluded by category and the maximum number of nodes that can form a group) or `unit_no_fit` (the first rejected node and its reason). Non-multi-node deployments return 400 `REPLICAS_BODY_SHAPE`.

### Restart Strategies

`POST /api/v1/deployments/{id}/restart` applies to all deployment shapes. It recreates the deployment using the current network and image, resets each replica's retry count, and retires failed attempts.
Omit the request body or submit `{"strategy":"rolling"}` / `{"strategy":"all"}`:

- `rolling` (default): Replace replicas one at a time. The old replica enters `draining` and exits after finishing existing requests, while replacement instances start; the next replica is processed after service recovers.
  A regular multi-node replica reuses the leader's master port, so replacement instances must wait for the old generation to exit before starting on the same node.
  Returns `restart_requested_at` while in progress and records `DEPLOYMENT_ROLLING_RESTARTED{replicas}` in the timeline.
- `all`: Immediately stop all instances, then recreate them together, interrupting service in the meantime. Records `DEPLOYMENT_RESTARTED{instances}`.

An unknown strategy returns 400 `RESTART_STRATEGY_INVALID`; a non-active deployment returns 409 `DEPLOYMENT_NOT_ACTIVE`.

### Waiting Wakes and Yielding Wakes

`?wait=true` and `?yield=true` on `POST /api/v1/deployments/{id}/wake` and `POST /api/v1/instances/{uuid}/wake`:

- `wait`: replicas that fit wake first and the rest wait for room; the server wakes them automatically once capacity frees up, and gives up after 30 minutes (timeline `WAKE_WAIT_TIMEOUT`). The start of the wait is kept on the instance, and the deployment's `wake_waiting_since` is the earliest of them. The answer 202 `waiting` also clears the held sleep of the waiting instances (the instance's `sleep_held`): they are meant to be awake, so a request that arrives while it waits is held by the gateway for that wake (and the residency arbiter may make room for it under the yield policies) instead of getting a 503; before, the hold stayed until the wake landed.
- `yield`: first puts the awake deployments holding the needed GPUs to sleep (`yield_level` is 1 or 2, default 1; 1 is the yield policy's `auto`: when the occupant's host memory cannot hold L1 it switches to 2 automatically and is not refused for it), then waits. When the occupant's yield policy is not `never` this sleep can be woken by a request (it is not held), and an occupant that is `never` is held asleep (the same rule as `sleep_wakes_on_request`). The occupant's sleep is recorded as `YIELDED_FOR_WAKE` with `for_deployment` (whom it gave way to) and `wake_on_request`, and it counts as a yield in the scheduling history and the statistics. When it gave way to another tenant's deployment, the timeline of the occupant's tenant does not name that deployment: the `params` of this entry (and of an `AUTO_SLEEP` the residency arbiter records when it preempts for another tenant, or a `SCHEDULE_ACTION_FAILED` of such a preempting sleep) drop `deployment` and `for_deployment` and carry `for_other_tenant: true`.
- When everything fits the response is 200 `{"status":"waking","woken":[…],"waiting":[],"yielded":[],"yielded_held":[]}`; when some must wait it is 202 `{"status":"waiting",…}`, where `waiting` lists the instance UUIDs waiting and `yielded` the names of the deployments put to sleep, and `yielded_held` those of them held asleep. Cards are shared by every tenant, but both lists name only deployments of the woken deployment's tenant; deployments of other tenants put to sleep are only counted in `yielded_other_tenants`, absent when there are none.
- When an occupant cannot sleep (a deployment that is not sleep-capable, the last awake role of a PD deployment, or a process outside the platform) the response is 409 `WAKE_YIELD_BLOCKED` (`params.occupants` names, `woken`; occupants of other tenants that cannot sleep are not named, only counted in `params.other_tenants`, absent when there are none) and nothing changes; a `yield_level` other than 1 or 2 returns 400 `SLEEP_INVALID_LEVEL`.
- When an occupant that has to give way is itself still waking (ordered awake, its engine still reporting a sleep level, within the 10-minute limit) the response is 409 `SLEEP_WAKE_IN_FLIGHT` (`params.occupants` and `other_tenants` as above, `woken`, `waited_sec`, how many seconds ago the longest-waiting of those wakes was ordered, absent when it cannot tell, and `limit_sec`, how long a wake has to land) and nothing is put to sleep; try again once it is awake. Put to sleep now, its sleep would read as landed on the report from before its wake, and the card would read as free while its engine is taking it back.
- Without `yield`, the 409 `WAKE_INSUFFICIENT_GPU_MEMORY` and `WAKE_GPU_HELD_OUTSIDE` of a wake that does not fit likewise name only deployments of the woken deployment's tenant: the names in `occupants`, `sleepers`, `shortfalls[]` and `refused[]` are the tenant's own; deployments of other tenants awake or asleep on those cards are only counted, in `other_tenants` on the answer and on each `shortfalls[]` entry, and in `other_tenants` on each `refused[]` entry (the awake ones), absent when there are none. They hold the memory all the same, so `held_by` and `can_yield` count them.

A wake without these parameters behaves as before. For usage see [Sleep and Wake Operations](../how-to/sleep-wake.md#放不下时等位与让位).

### Yield Policy

`PUT /api/v1/deployments/{id}/yield-policy` sets how a deployment gets along with the other deployments that share its cards. The yield policy is the only thing to choose. For the rules see [Yield Policy: How Deployments Share a Set of GPUs](../explanation/service-levels.md), and for the steps see [Use Scheduling Analysis](../how-to/scheduling-center.md#出让策略). The body:

```json
{"policy":"timeslice","idle_sec":30,"sleep_level":"auto","max_serve_sec":120,"unfinished":"wait","unfinished_wait_sec":30,"hold_max_sec":600}
```

Every key but `policy` may be omitted and then takes the policy's default; inapplicable keys are ignored (so is `idle_neighbours`), so a response can be sent back as a request body as it is.

| Field | Values | Applies to |
|---|---|---|
| `policy` | `never` never yield automatically, `idle` yield when idle, `timeslice` yield on a turn, `anytime` yield anytime; from the highest rank to the lowest | Always required |
| `idle_sec` | 15–604800 s: how long without a request counts as idle; once idle this long the deployment yields if another one waits for its cards; with `timeslice` it may not exceed `max_serve_sec` | `idle`, `timeslice`, `anytime` |
| `sleep_level` | `auto` (L1, falling back to L2 when host memory cannot hold the weights), `l1` (strict L1, refused where it does not fit), `l2`; applies to every sleep the platform chooses for the deployment (a yield); sleeps ordered by an operator or a schedule are unaffected | A policy other than `never` |
| `max_serve_sec` | 30–86400 s: when taking turns with another `timeslice` deployment, how long one wake may serve before giving way | `timeslice` |
| `unfinished` | `abort` cuts them off at once; `wait` lets them finish, for at most `unfinished_wait_sec` seconds, then cuts off what is left | `timeslice`, `anytime` |
| `unfinished_wait_sec` | 1–600 s | `unfinished` is `wait` |
| `hold_max_sec` | 10–3600 s: how long the gateway holds a request for the deployment to wake; on timeout 503 with `Retry-After` | A policy other than `never` |

The defaults of each policy:

| Policy | Defaults |
|---|---|
| `never` | No parameters |
| `idle` | `idle_sec` 60, `sleep_level` `auto`, `hold_max_sec` 300 |
| `timeslice` | `idle_sec` 30, `max_serve_sec` 120, `unfinished` `wait` with `unfinished_wait_sec` 30, `sleep_level` `auto`, `hold_max_sec` 600 |
| `anytime` | `idle_sec` 30, `unfinished` `abort`, `sleep_level` `auto`, `hold_max_sec` 3600 |

Success returns 200 with the stored policy, with inapplicable parameters absent. The `yield_policy` in deployment details has the same shape. Example responses:

```json
{"policy":"never"}
{"policy":"idle","idle_sec":60,"sleep_level":"auto","hold_max_sec":300}
{"policy":"timeslice","idle_sec":30,"sleep_level":"auto","max_serve_sec":120,"unfinished":"wait","unfinished_wait_sec":30,"hold_max_sec":600}
{"policy":"anytime","idle_sec":30,"sleep_level":"auto","unfinished":"abort","hold_max_sec":3600}
```

Setting `idle` while the cards already hold another `idle` deployment is still 200, and the response carries one more field, `idle_neighbours` (an array of the other deployments' names; cards are shared by every tenant, but only the tenant's own deployments are named, never another tenant's): while both `idle` deployments are busy neither yields, so one side's requests are held by the gateway until the other is idle, or until they reach `hold_max_sec` and get a 503; to make them take turns, use `timeslice`.

Errors:

| Case | Response |
|---|---|
| `{}`, or parameters without a `policy` | 400 `YIELD_POLICY_INVALID`, with `params` of `{"field":"policy","reason":"required"}` |
| An invalid value | 400 `YIELD_POLICY_INVALID`; `params.reason` is `invalid_value` and `params.field` is `policy`, `sleep_level`, or `unfinished` |
| A number out of range | 400 `YIELD_POLICY_INVALID`; `params.reason` is `out_of_range` and `params.field` is `idle_sec`, `max_serve_sec`, `unfinished_wait_sec`, or `hold_max_sec`, with `params.minimum` and `params.maximum`; when the `idle_sec` of a `timeslice` deployment exceeds `max_serve_sec`, the `maximum` of `idle_sec` is `max_serve_sec` |
| The policy is not `never` and the deployment is not sleep capable / the engine does not support sleep | 400 `SLEEP_NOT_ENABLED` / `SLEEP_ENGINE_UNSUPPORTED` |
| A multi-node or PD deployment with a policy other than `never` | 400 `YIELD_POLICY_SHAPE` |

When creating a deployment (`POST /api/v1/deployments`), `yield_policy` takes the same request object and defaults to `never` when omitted; validation is the same.

`GET /api/v1/scheduling/yield-policies` (JWT, read-only) is the dictionary of policies, from which a client edits without keeping its own copy of the defaults or ranges:

```json
{
  "policies": [
    {"policy": "never", "defaults": {"policy": "never"}, "applies": []},
    {"policy": "idle", "defaults": {"policy": "idle", "idle_sec": 60, "sleep_level": "auto", "hold_max_sec": 300}, "applies": ["idle_sec", "sleep_level", "hold_max_sec"]},
    {"policy": "timeslice", "defaults": {"policy": "timeslice", "idle_sec": 30, "sleep_level": "auto", "max_serve_sec": 120, "unfinished": "wait", "unfinished_wait_sec": 30, "hold_max_sec": 600}, "applies": ["idle_sec", "sleep_level", "max_serve_sec", "unfinished", "unfinished_wait_sec", "hold_max_sec"]},
    {"policy": "anytime", "defaults": {"policy": "anytime", "idle_sec": 30, "sleep_level": "auto", "unfinished": "abort", "unfinished_wait_sec": 30, "hold_max_sec": 3600}, "applies": ["idle_sec", "sleep_level", "unfinished", "unfinished_wait_sec", "hold_max_sec"]}
  ],
  "applies_when": {"unfinished_wait_sec": {"unfinished": ["wait"]}},
  "bounds": {
    "hold_max_sec": {"minimum": 10, "maximum": 3600},
    "idle_sec": {"minimum": 15, "maximum": 604800, "at_most": "max_serve_sec"},
    "max_serve_sec": {"minimum": 30, "maximum": 86400},
    "unfinished_wait_sec": {"minimum": 1, "maximum": 600}
  },
  "sleep_levels": ["auto", "l1", "l2"],
  "unfinished": ["abort", "wait"]
}
```

| Field | Meaning |
|---|---|
| `policies[]` | From the highest rank to the lowest; `defaults` are the values filled in when a policy is chosen (every policy to which `unfinished` applies carries `unfinished_wait_sec`, for a client that turns waiting on); `applies` names the parameters that can apply, in the order an editor lists them |
| `applies_when` | The parameters that apply only when another parameter has certain values: `{parameter: {other parameter: [values…]}}`; currently only `unfinished_wait_sec`, when `unfinished` is `wait`. A parameter that is in `applies` and not named here always applies. The editor reads it and does not keep the rule itself |
| `bounds` | The range of each numeric parameter, in seconds; `at_most` names another parameter it may not exceed when both apply |
| `sleep_levels`, `unfinished` | The values of the two enumerated parameters |

Without a token the answer is 401, and other methods such as `POST` are 405.

The `trigger` of the timeline event `AUTO_SLEEP` is `schedule` (a schedule) or `preempt` (yielding cards, with `reason` `idle` / `rank` / `turn`); `level` is always the level the platform actually chose (1 or 2). For event codes see [Use Scheduling Analysis](../how-to/scheduling-center.md#时间线事件).

### Schedules

`/api/v1/deployments/{id}/schedule` manages a deployment's schedule. A schedule entry:

```json
{"id":3,"action":"sleep","weekdays":[1,2,3,4,5],"time":"22:00","timezone":"Asia/Shanghai","sleep_level":2,"enabled":true,"next_at":"2026-10-26T14:00:00Z"}
```

| Field | Meaning |
|---|---|
| `action` | `sleep`, `wake`, or `replicas` |
| `weekdays` | Array, 0 for Sunday through 6 for Saturday, at least one, no repeats |
| `time` | `HH:MM`, 24-hour |
| `timezone` | An IANA time zone name; an empty string uses the server's time zone |
| `sleep_level` | Required for `sleep`, 1 or 2; not accepted for other actions |
| `replicas` | Required for `replicas`, 1 to `max_replicas` (1 to 32 for a PD role, 0 allowed for a role the mode lets be empty); single-node deployments and automatically placed multi-node and PD deployments; not accepted for other actions. The response always states it for a `replicas` entry (0 included) and omits it for the others |
| `role` | The PD role a `replicas` entry scales (a role of its mode, such as `prefill` or `decode`): required for a PD deployment, not accepted for any other deployment or action (400 `SCHEDULE_INVALID`, `params.field` `role`); omitted from the response of an entry that is not PD |
| `enabled` | May be omitted in a request, default true |
| `next_at` | Response field, the next time it runs; omitted when disabled, and also when the server does not know the time zone (it is refused at creation, so this only happens when the server later loses that zone's data); the evaluator does not run such an entry either, so the two agree |

Each occurrence runs once; after a server outage only the newest missed occurrence runs, and only if it is within 12 hours; manual operations are not overridden; a new or edited entry takes effect from its next occurrence. See [Use Scheduling Analysis](../how-to/scheduling-center.md).

### Scheduling Board

`GET /api/v1/scheduling/board?page=1&page_size=20&q=` is read-only. The response (there is no `recent`; read the [scheduling history](#调度记录) for the latest automation events):

| Field | Meaning |
|---|---|
| `nodes` | A paged object (`items`, `page`, `page_size`, `total`) with nodes sorted by name; `q` matches part of the name, hostname or UUID (case-insensitively, as the node list does). Each node has `uuid`, `name`, `online`, and `gpus[]`: `index`, `name`, `memory_bytes`, `awake_bytes`, `sleeping_bytes`, `free_bytes`, `state` (the card's state, with the values of `states` in the [Scheduling Overview](#调度总览): `offline`, `unhealthy`, `held_outside`, `awake`, `asleep`, `free`, derived by the server), `held_outside`, `switching` (an instance on the card is starting, going to sleep, waking or draining), and `occupants[]` (`deployment_id`, `deployment`, `yield_policy`, `instance`, `state`: `awake` or `asleep`, `sleep_level`, `claim_bytes`, `residue_bytes`) |
| `pending` | Active deployments refused by the scheduler in the last 30 minutes: `deployment_id`, `deployment`, `reason{code,params}`, `at` |
| `waiting_wakes` | Wakes waiting for room: `deployment_id`, `deployment`, `instances`, `since` |
| `upcoming` | Schedule actions in the next 24 hours: `deployment_id`, `deployment`, `schedule_id`, `action`, `sleep_level`, `replicas` (only for a `replicas` action, 0 included), `role` (a `replicas` action of a PD role), `at` |

`?node=<uuid>` reads only that node: `nodes` is a one-row page (`page` and `page_size` 1, `total` 1; `page`, `page_size` and `q` are ignored) and `pending`, `waiting_wakes` and `upcoming` are empty arrays; an unknown node returns 404. The console reads it when a node's drawer is open, at a cost independent of the cluster size. `?queues=1` is the opposite: it answers only `pending`, `waiting_wakes` and `upcoming`, with an empty `nodes` page, and reads no node.

For timeline event codes see [Use Scheduling Analysis](../how-to/scheduling-center.md#时间线事件) and [Reschedule Replicas on Node Loss](../how-to/node-failover.md#时间线事件).

### Scheduling Overview

`GET /api/v1/scheduling/overview` is read-only and returns every card of every node of the cluster at once, each as the few small integers a heatmap needs and without the detail of its occupants (read that with `GET /scheduling/board?node=`). For 1000 nodes of 8 cards and about 3000 instances the response is about 290 KB (about 25 KB gzipped).

```json
{
  "summary": {
    "nodes": 3, "online_nodes": 2, "cards": 6,
    "awake": 2, "asleep": 1, "free": 1, "held_outside": 1, "unhealthy": 0, "offline": 1,
    "contention": {"waiting_wakes": 1, "held_requests": 3, "yields_last_hour": 1}
  },
  "states": ["offline", "unhealthy", "held_outside", "awake", "asleep", "free"],
  "models": ["L20", "H100"],
  "deployments": [{"id": 7, "name": "qwen", "yield_policy": "never"}, {"id": 9, "name": "night", "yield_policy": "idle"}],
  "nodes": [{
    "uuid": "…", "name": "gpu-a", "online": true, "labels": {"zone": "a"}, "contention": 5,
    "cards": [[0, 0, 49152, 100, 0, 3, 0, [0]], [1, 0, 49152, 25, 4, 3, 1, [2, 1]]]
  }]
}
```

| Field | Meaning |
|---|---|
| `summary` | The card counts of the whole cluster. A card is counted once, in the first bucket that holds, in this order: `offline` (its node is not online), `unhealthy` (the card is faulty or unusable because of ownership or health), `held_outside` (a process outside the platform uses it), `awake` (an instance holds memory on it), `asleep` (only sleepers' residue is on it), `free`; the six buckets add up to `cards` |
| `summary.contention` | `waiting_wakes`: deployments with a sleeping instance waiting for room to wake; `held_requests`: requests the gateway holds for a wake right now; `yields_last_hour`: sleeps in the last hour that made room for another deployment. A yield is counted one way: the residency arbiter's preemption (`AUTO_SLEEP` with `trigger` `preempt`) and an operator's yielding wake (`YIELDED_FOR_WAKE`) both count, and the timeline's `yielded` and `yielded_to` count the same events; a yielding wake records `for_deployment` too |
| `states` | The names of the card states, in the order of the disjoint buckets above: `offline`, `unhealthy`, `held_outside`, `awake`, `asleep`, `free`; a card refers to one by its index. Which state a card is in is decided by the server (the board's `gpus[].state` is the same result); a client only maps it to colour and words and does not work it out again |
| `models`, `deployments` | The dictionaries the cards refer to: GPU model names, and the deployments that occupy a card (`id`, `name`, `yield_policy`: `never`, `idle`, `timeslice`, or `anytime`), each in order of first appearance |
| `nodes[]` | Sorted by name. `labels` are the node labels an operator wrote (omitted when none); `contention` is the number of the node's sleepers waiting to wake, plus the requests held for deployments asleep on it, plus the yields of the deployments that have cards on it (omitted when 0) |
| `nodes[].cards[]` | The array `[index, model, memory_mib, awake_pct, sleeping_pct, state, switching, occupants]`: `index` is the card's device index on the node; `model` an index into `models`; `memory_mib` the memory in MiB; `awake_pct` / `sleeping_pct` the shares of the memory claimed by awake instances and kept by sleepers (0 to 100, a non-zero share is never rounded to 0, and the two never add up to more than 100); `state` an index into `states`; `switching` 1 when an instance on the card is switching (starting, going to sleep, waking, draining), otherwise 0 (it replaces the old `flags` bits); `occupants` is left out when empty (the array then has only 7 elements), otherwise a list of integers `index * 2` (`+ 1` when asleep) where the index is into `deployments` |

`nodes[].cards[]` lists only the cards the node owns that the vendor tool numbers, as on the board; owned cards the vendor tool does not list (without a valid device index) omit heatmap cells but still count in `summary` (as `unhealthy` when online and not held outside the platform, or `offline` when the node is offline), so `summary.cards` can exceed the total number of cells across `nodes[].cards[]`.

The response comes from a cache in the server's memory and is not recomputed for each request: events of nodes, instances and deployments invalidate it, but it is rebuilt at most every 2 seconds (nodes report status often), and with no events every 10 seconds to pick up the requests the gateway holds and the hour of yields. A rebuild reads the nodes once, the live instances once and the deployments once, and charges all the cards in one pass with the same ledger arithmetic as the board, not node by node. The response carries an `ETag` (a hash of the content), and a request with a matching `If-None-Match` gets a 304.

### Residency Timeline

`GET /api/v1/scheduling/timeline?node=<uuid>&node=<uuid>&window=6h` is read-only. It is separate from the board because the board refreshes every few seconds while the lanes read the event log over a window; the console reads it once per opened node and chosen window, and refreshes it about every minute. With `node` the window is `15m`, `1h`, `6h` or `24h` (default `6h`), or a custom range read with `since` and `until` (RFC 3339, `until` defaulting to now, at most 7 days); a custom range is fixed, so the console reads it once and does not refresh it, while quick windows refresh every minute. `?sharing=1&window=6h` has no `node`: it answers only the stats of the cluster's deployments whose yield policy is not `never`, and of those deleted since that took part in a yield in the window (`deployments[]`, `nodes` an empty array), over `15m`, `1h`, `6h` or `24h` (default `6h`), cached for about 30 seconds; the console uses it for the "Deployments sharing cards" table. Neither read takes the stats from the event log: `sharing=1` gives each deployment's figures across the cluster, a `node` read counts only its replicas on those nodes, and the response's `scope` says which; the windows offered come in the response's `windows`, which the console shows rather than keeping a list of its own. The older `hours=6|24` still works and means `window=6h|24h`. The response:

```json
{
  "scope": "node",
  "window": {"from": "2026-10-28T06:00:00Z", "to": "2026-10-28T12:00:00Z", "hours": 6, "key": "6h", "seconds": 21600, "custom": false},
  "windows": [{"key": "15m", "seconds": 900}, {"key": "1h", "seconds": 3600}, {"key": "6h", "seconds": 21600}, {"key": "24h", "seconds": 86400}],
  "nodes": [{
    "uuid": "…", "name": "host2",
    "gpus": [{
      "index": 0, "truncated": false,
      "segments": [
        {"deployment_id": 7, "deployment": "qwen", "instance": "…", "state": "awake",
         "from": "2026-10-28T06:00:00Z", "to": "2026-10-28T09:00:00Z"},
        {"deployment_id": 7, "deployment": "qwen", "instance": "…", "state": "asleep", "level": 2,
         "from": "2026-10-28T09:01:00Z", "to": "2026-10-28T12:00:00Z"}
      ]
    }]
  }],
  "deployments": [{
    "deployment_id": 7, "deployment": "qwen", "yield_policy": "timeslice",
    "awake_seconds": 10800, "awake_share": 0.5, "present_seconds": 21600,
    "switches": 3, "yielded": 1, "yielded_to": 1, "wakes": 2,
    "held_requests": 4, "wait_p50_ms": 4200, "wait_p95_ms": 31000,
    "cards": [{"node_id": 3, "node_uuid": "5f0c…", "node": "gpu3", "gpus": [0]}]
  }],
  "switches_available": true
}
```

The `window` of a custom range is `{"from": "2026-10-28T08:30:00Z", "to": "2026-10-28T10:00:00Z", "hours": 1, "key": "custom", "seconds": 5400, "custom": true}`.

| Field | Meaning |
|---|---|
| `scope` | What the figures in `deployments[]` count: `node` for a `node` read (only the deployment's replicas on those nodes), `fleet` for `sharing=1` (all its replicas); the console shows its "these figures count only this node's replicas" hint from it and does not work it out |
| `window` | The range actually answered: `key` (one of `windows`; `custom` for a custom range), `custom` (whether it is a custom range), `seconds` (its length), `hours` (its whole hours, 0 under an hour), `from`, `to` (now for a quick window, the requested `until` for a custom range) |
| `windows` | The windows this read offers (`key`, `seconds`), in the order the console shows them: `15m`, `1h`, `6h`, `24h` for both reads; a custom range is not among them |
| `switches_available` | Whether `switches`, `yielded`, `yielded_to` and `wakes` in `deployments[]` are known. They come from the scheduling activity's memory, which keeps the last 24 hours only, so a `node` range that begins earlier answers `false`: the four are 0 without meaning zero, and the console shows a dash; the other figures are unaffected. Quick windows and `sharing=1` are always `true` |
| `nodes[].gpus[]` | The same cards as the board (`index`); `segments[]` run oldest to newest, at most 200. When a card changed hands too often to fit, the newest 200 segments are kept and the earlier time is summarized in `summary[]`: `summarized_before` is where summaries and segments meet (the summaries cover the window start up to this instant and `segments[]` begin at it); a segment that runs across it is split there, the part before going into the summaries and the part after staying a segment; `truncated` true means some earlier history is not listed segment by segment (it is always true when `summarized_before` is present). Without a summary, `summarized_before` and `summary` are absent and the card has the shape it always had; a client that does not know `summary` reads only the newest `segments[]` and `truncated`, as before. A card lists at most 200 segments plus 50 summaries |
| `summary[]` | One summarized stretch, the time from the window start to `summarized_before` cut into at most 50 equal slices (`kind` is always `summary`; segments carry no `kind`): `from`, `to`; `switches`, the times the card changed hands in the slice; `dominant_deployment_id`, `dominant_deployment`, the deployment awake longest in the slice (the lower id on a tie, absent when none was awake; kept for older clients, the console no longer reads it and draws each deployment's own `state` instead); `deployments[]`, each deployment that held the card in the slice with the seconds it spent in `awake_seconds` (serving), `asleep_seconds` (any level), `switching_seconds` and `starting_seconds`, longest awake first, and its `state`: the state it spent the most time in during the slice, in the words of a segment's `state` (`awake`/`asleep`/`switching`/`starting`), compared in unrounded milliseconds, the first of `awake`, `switching`, `starting`, `asleep` winning a tie; when `state` is `asleep` and the slice's asleep segments name a level it also carries `level` (1 or 2, as on a segment), the level with the most asleep time (the shallower on a tie; asleep time of unknown level does not compete), omitted when none is known. The server computes it and the console only colours the slice by `state`. The number of slices is the length from window start to the boundary divided by 1 minute, at most 50 and at least 1, all of equal length; a slice in which no deployment held the card is not listed. A **change of hands** is the awake deployment on the card becoming another one: following the awake segments in order of their start, each one whose deployment differs from the previous awake segment's counts once, in the slice the new holder began in; a deployment sleeping and waking again, or another instance of the same deployment taking over, is none. It counts the card's hand changes and differs from `switches` (`yielded` + `wakes`) in `deployments[]`, which count each deployment's own yields and wakes: one swap of A for B is 1 here, and one yield of A plus one wake of B there. Each deployment's seconds are rounded to whole seconds, overlapping segments of one deployment in one state count once, and different deployments' seconds overlap when they hold the card at the same time and fall short of the slice where none does, so they need not add up to the slice's length |
| `segments[]` | One instance holding the card for a stretch: `deployment_id`, `deployment`, `instance`, `state` (`awake` / `asleep` / `switching` / `starting`), `level` (1 or 2) while asleep, `from`, `to` (both inside the window); an instance on several cards appears once on each |
| `segments[].deployment_deleted`, `summary[].deployments[].deployment_deleted` | `true` when the deployment has been deleted; omitted while it exists. `deployment` keeps the name from the deletion record. This flag is independent of the top-level sharing statistics, so clients can mark the name as “(deleted)” and omit its detail link |
| `deployments[]` | Deployments that held these cards in the window and whose yield policy is not `never` (each with its `yield_policy`), and deployments deleted since that gave a card up or were given one in the window (`deployment_deleted: true`, `deployment` the name they left behind, `yield_policy` an empty string because it is not kept after deletion): `awake_seconds` (time at least one replica was awake), `present_seconds` (`fleet`: how long the deployment existed in the window, from max(window start, the earlier of its creation and its first instance) to min(now, its deletion); a deleted deployment's creation is not kept, so the earliest time its instances appear in the window is used, and the end of its last segment when its deletion time is unknown; `node`: how long at least one of its replicas held cards on those nodes in the window, the union of its segments in those nodes' lanes), `awake_share` (`awake_seconds` / `present_seconds`, 0 to 1, 0 when `present_seconds` is 0), `switches` (`yielded` + `wakes`), `yielded` (put to sleep to give a card to another deployment; the residency arbiter's preemption and an operator's yielding wake both count, the same basis as the overview's `yields_last_hour`), `yielded_to` (another deployment gave a card to it, counted by the event's `for_deployment`, also when the one that gave way has been deleted), `wakes` (the platform woke it), `held_requests` (requests the gateway held while it woke), `wait_p50_ms` / `wait_p95_ms` (the waits of those requests, approximate; omitted when no request was held or the gateway keeps no metrics), `cards` (where its replicas are now, by node: `node_id`, `node_uuid` (omitted for a node no longer known), `node` (the node's display name, empty for a node no longer known) and `gpus`; an empty array when none is placed). With `scope` `fleet` these figures (the switch counts, `awake_seconds`, `present_seconds`) are the deployment's own across the cluster, from the in-memory rollups of the [scheduling activity](#调度活动); with `node` they count only its replicas on those nodes: `awake_seconds` and `present_seconds` come from the same segments as the lanes, and `yielded`, `yielded_to` and `wakes` from the scheduling activity's in-memory counts by node (an event counts when the cards it concerns are on those nodes, and once when it concerns several of them; the last 24 hours are all in memory, and nothing new is persisted). A `node` read lists only the deployments that appeared on those nodes' cards; `held_requests`, the wait quantiles and `cards` are the same in both scopes: the gateway holds a request for a deployment, not for one replica, and `cards` lists where all its replicas are now |

The lanes of a custom range [`since`, `until`] are derived like this: the events of the window are read up to `until` only; an instance created after `until` is not there; one removed after `until` still holds its cards until `until`; and each instance's state at `since` comes from the newest events before it, as for a quick window. The read is made once per page of nodes and range, and the answer is cached in the server's memory: a quick window (15m / 1h / 6h / 24h) is cached for about 30 seconds per window and page of nodes, so several people polling the same page every minute share one read; a custom range whose `until` is more than a minute in the past is cached for about 5 minutes; a range that just ended is read every time. The cache holds at most 32 answers (when full, expired ones go first, then the oldest; one with very many elements, segments plus summaries, is not cached), and concurrent requests for the same key wait for one read. A quick window's answer can therefore be up to 30 seconds behind: `window.to` (where a segment still open ends), the cards the deployments are on now (`cards`), the yields and wakes counted so far, and the nodes and their GPUs are the values of up to 30 seconds ago, which the page, refreshing once a minute, does not tell apart. The summaries are computed from the segments of the same read, with no further store read; all reads are index ranges, with no sort or table scan. Events past the retention have been cleaned up, so in an older range only the instance rows that still exist say what those instances were doing.

The lanes are derived from instance records and the event log; the `INSTANCE_REMOVED` event written when an instance is removed (`kind` `residency`, params `node_id`, `gpus`) says which node and cards it held. For the semantics and limits see [Use Scheduling Analysis](../how-to/scheduling-center.md#驻留时间线).

### Scheduling Activity

`GET /api/v1/scheduling/activity?window=24h` is read-only: the scheduling activity stacked by reason, and the cards that switched most. `window` is `15m`, `1h`, `6h`, `24h` (the default) or `7d`, with buckets of 1 minute, 1 minute, 5 minutes, 15 minutes and 1 hour; a custom range is given by `since` and `until` (RFC 3339; `until` defaults to now, a later one counts as now, and the range is at most 1825 days), for which the server takes the shortest bucket that keeps the range within about 200 buckets (1, 5, 15, 30 minutes; 1, 3, 6, 12 hours; 1 day), never finer than the figures where the range begins: by the minute for the last 24 hours, by the hour within the hourly retention, by the day before. Answers are cached for about 30 seconds.

```json
{
  "from": "2026-10-30T12:00:00Z", "to": "2026-10-31T12:03:21Z", "bucket_seconds": 900,
  "reasons": [
    {"key": "idle_yield", "count": 120}, {"key": "rank_preemption", "count": 34},
    {"key": "timeslice_turn", "count": 410}, {"key": "operator_yield", "count": 2},
    {"key": "scheduled", "count": 8}, {"key": "placement", "count": 5}, {"key": "failure", "count": 3},
    {"key": "queued", "count": 17}
  ],
  "buckets": [{"start": "2026-10-30T12:00:00Z", "counts": [1, 0, 5, 0, 0, 1, 0, 0]}],
  "top_cards": [{"node_uuid": "5f0c…", "node": "gpu3", "gpu_index": 2, "switches": 61}],
  "beyond_retention": false
}
```

| Field | Meaning |
|---|---|
| `from`, `to`, `bucket_seconds` | The first bucket's start (aligned to the bucket, so possibly a little before the start asked for; day buckets align to the statistics time zone's midnight), the range's end, the bucket length in seconds |
| `reasons[]` | Every reason, in stacking order, with its total over the range: `idle_yield` (the residency arbiter put an idle holder to sleep for a waiter), `rank_preemption` (a higher-ranked deployment preempted a preemptible holder; a preemption that names no reason counts here too), `timeslice_turn` (equals took turns and the holder had used its time slice), `operator_yield` (an operator's yielding wake, `YIELDED_FOR_WAKE`), `scheduled` (a schedule's sleeps, wakes and replica changes), `placement` (placement and moves: the platform placed a new replica on a node, `UNIT_PLACED`, or moved one off a node an operator drains, `NODE_DRAIN_MOVED`), `failure` (replicas rebuilt, node failover moves with their reverts and the moves with nowhere to go, retry budgets exhausted, rolling restarts stalled, wake waits that timed out, automatic orders that failed), `queued` (a deployment that cannot be placed, `DEPLOYMENT_UNSCHEDULABLE`, and a wake that starts waiting, `WAKE_WAITING`). Wakes a request or a resume brought (the other half of a yield, already counted on the side that gave way, and still counted as the card's switch) and operator orders count under no reason; a move off a lost node, `NODE_REPLACED`, is a `failure` |
| `buckets[]` | One per bucket from `from`, empty buckets included; `counts` follows the order of `reasons` |
| `top_cards[]` | The at most 20 cards that switched most over the range, most first: `node_uuid`, `node` (the node's display name, empty for a node no longer known), `gpu_index`, `switches` (yields plus wakes on the card, by the cards the event's instances held at the time) |
| `beyond_retention` | The range begins before the daily statistics are kept; that part has no figures |
| `recomputing_before_ms` | Optional (Unix ms): present while the leader is still recomputing historical scheduling activity day-by-day from retained events after an upgrade from local `stats.db`; history before this boundary may be incomplete, omitted once finished |
| `local_merged_before_ms` | Optional (Unix ms): older scheduling history before this boundary was merged by per-metric MAX from pre-upgrade member-local `stats.db` files because their raw events had already aged out; omitted when 0 |

Where the figures come from: as each event is written, the store hands the scheduling events and the instances' state, sleep and removal events to the in-memory rollups; each event adds a few numbers to the minute it fell in (the reason's count, the cards it concerns, the deployment's yields, yields to it and wakes and the nodes they were on), and the instances' state changes keep each deployment's stretches with at least one replica awake and with a replica holding cards; nothing is written per event. The memory holds about the last 25 hours; at the start of each leadership term the leader replays the window's events clamped to the event retention cutoff, by the `(kind, id)` and instance indexes. After each hour, the leader writes the hour whole idempotently to the replicated database's three hour tables (events per reason, switches per card, each sharing deployment's awake and present seconds and yields, yields to it and wakes); writing an hour again gives the same rows. When the leadership term ends it writes the hour in progress. The hour and day tables are kept by the data retention setting (`GET /api/v1/data-retention`), `stats_hourly_days` / `stats_daily_days` (31 and 400 days by default), and a day's rows are rolled up from its hours on the leader once it is over. A read of the last 24 hours reads only the memory; older parts read the replicated hour or day tables (the per-card sums by a primary key range), so reads do not slow down as the event log grows and history stays continuous across leader changes.

### 调度记录

`GET /api/v1/scheduling/history` is read-only and returns scheduling events across deployments, newest first:

```bash
curl --fail-with-body -sS \
  "$API_URL/api/v1/scheduling/history?category=failure,manual&since=2026-10-27T00:00:00Z&limit=50" \
  -H "Authorization: Bearer $TOKEN"
```

```json
{"items":[
  {"id":812,"created_at":"2026-10-28T09:14:03Z","deployment_id":7,"deployment":"qwen","instance":"9b1e…","kind":"lifecycle",
   "code":"REPLICA_REBUILT","category":"failure",
   "params":{"replica":1,"attempt":2,"reason":"CUDA out of memory","node":"gpu-3","node_uuids":["5f0c…"]},
   "nodes":[{"uuid":"5f0c…","name":"gpu-3"}],
   "logs":{"instance":"9b1e…","from":1792919043000,"to":1792919703000}},
  {"id":810,"created_at":"2026-10-28T09:10:41Z","deployment_id":7,"deployment":"qwen","kind":"schedule",
   "code":"REPLICAS_CHANGED","category":"manual","params":{"from":1,"to":3,"actor":"alice"},"actor":"alice"}
]}
```

| Parameter | Meaning |
|---|---|
| `limit`, `before` | As for `GET /api/v1/deployments/{id}/events`: `limit` defaults to 100 and is capped at 500; pass the `id` of the last item of the previous page as `before` for the next page |
| `deployment_id` | Only one deployment |
| `category` | `auto`, `failure`, `manual`; give several separated by commas; omitted means all |
| `since`, `until` | RFC 3339 times, inclusive |

| Response field | Meaning |
|---|---|
| `id`, `created_at` | The event id (the paging cursor) and its UTC time |
| `deployment_id`, `deployment` | The deployment and its name; for a deleted deployment the name comes from what it left behind and `deployment_deleted: true` is set; when not even a name is known, `deployment` is omitted |
| `instance` | The instance UUID when the event hangs on an instance, otherwise omitted |
| `kind`, `code` | The event kind (`schedule` / `automation`) and the event code |
| `category` | `auto`: the platform acted on its own settings or schedules; `failure`: something went wrong and the platform is dealing with it or has given up; `manual`: an operator's order |
| `params` | The event code's params, as on the deployment timeline; an entry reporting a failed attempt (`REPLICA_REBUILT`, `UNIT_RETRY_EXHAUSTED`) carries that attempt's structured failure reason in `failure`, the shape of an instance's `runtime_failure` |
| `actor` | The user who gave the order; present only on `manual` events whose request carried an identity, and also in `params.actor` |
| `nodes` | The nodes the event concerns, `[{uuid?, name}]`, from the first of these that yields any: the nodes the event's params recorded (`node_uuids`; an older event's `node` is a node UUID or name, its `nodes` are names), and the nodes the instances the event names (`instance`, `instances`, or the instance the event is on) are on now; the whole field is omitted when there are none. Only a node the server still knows carries `uuid` (the UI opens its drawer by it); for a node that no longer exists `name` is the first 8 characters of its UUID, and an older event that kept only a name gives that name. The nodes of a whole page are found in one query |
| `target` | The deployment the event acted for, `{id, name?, deleted?}`, taken from `params.for_deployment` (for example the deployment a yield gave the cards to); the whole field is omitted when there is none. A deleted deployment carries `deleted: true` with the name taken from what it left behind, and `name` is omitted when not even a name is known. The UI uses it to show a clickable yield target next to the deployment name |

The server decides in one place which event codes belong to the history and in which category:

| Category | Event codes |
|---|---|
| `auto` | `AUTO_SLEEP`, `AUTO_WAKE`, `AUTO_SCALE`, `WAKE_WAITING`, `WAKE_WAIT_TIMEOUT`, `SCHEDULE_ACTION_FAILED`, `SCHEDULE_ACTION_SKIPPED`, `YIELDED_FOR_WAKE`, `RESIDENCY_OVERLAP`, `UNIT_PLACED`, `NODE_DRAIN_MOVED` |
| `failure` | `NODE_REPLACED`, `NODE_REPLACE_REVERTED`, `NODE_REPLACE_NO_CANDIDATE`, `WAKE_NOT_LANDED`, `REPLICA_REBUILT`, `UNIT_RETRY_EXHAUSTED`, `DEPLOYMENT_UNSCHEDULABLE`, `DEPLOYMENT_ROLLING_STALLED` |
| `manual` | `REPLICAS_CHANGED`, `REPLICA_RESTARTED`, `UNIT_RETRIED`, `DEPLOYMENT_RESTARTED`, `DEPLOYMENT_ROLLING_RESTARTED`, `SLEEP_ORDERED`, `WAKE_ORDERED` |

An order an operator gives through the API leaves an event on the deployment timeline with `params.actor`:

| Event code | When it is recorded | Main params |
|---|---|---|
| `REPLICAS_CHANGED` | `PUT /deployments/{id}/replicas` or `PUT /deployments/{id}/pd` changed the replica count (no event if the count is unchanged). Unrelated to the 409 error code of the same name | `from`, `to`, and `role` for PD |
| `SLEEP_ORDERED` | A deployment, a PD role, or one replica was ordered to sleep | `level`, `mode`, `scope` (`deployment` / `role` / `replica`), `role`, `instances` |
| `WAKE_ORDERED` | A wake started waking at least one instance; a wake in which every instance waits for room records nothing here (it has `WAKE_WAITING`) | `instances` |
| `DEPLOYMENT_RESTARTED`, `DEPLOYMENT_ROLLING_RESTARTED`, `REPLICA_RESTARTED`, `UNIT_RETRIED` | Restarts and retries | Their existing params |

The platform's own actions (the controller, the automation) carry no `actor`.

When a failed replica is rebuilt, the controller records `REPLICA_REBUILT` (deployment timeline, `kind` `schedule`), one per rebuild, so their number is bounded by the retry budget (see [Retry After a Fix](../how-to/troubleshooting.md#修复后重试)); when the budget runs out it records `UNIT_RETRY_EXHAUSTED` (`attempts`, `reason`, and `failure` with the same meaning):

| Param | Meaning |
|---|---|
| `replica` | The replica number, counting from 1 |
| `role` | The role of a PD deployment |
| `attempt` | Which attempt this is |
| `reason` | The message of the previous failed attempt, cut off after 200 characters; the English fallback of `failure` |
| `failure` | The previous attempt's structured failure reason (the shape of an instance's `runtime_failure`), which the console words from its code; its `message` is the `reason` above, cut off after 200 characters; omitted when the attempt's row has none (an older agent's report) |
| `node` | The name of the node of the new attempt's leader |
| `node_uuids` | The UUID of the same node (a list) |

The events the scheduling history lists carry `node_uuids` (the list of node UUIDs the event concerns) when they are written: an event that names instances records the nodes those instances were on, and the controller's node events record the nodes they concern (moved from and to, lost, the placements before and after, where the failed attempts ran); `DEPLOYMENT_UNSCHEDULABLE` uses its existing `node` (a node UUID). Orders for the whole deployment (a scheduled sleep, a replica count, a rolling restart) do not carry it. See [Use the scheduling center](../how-to/scheduling-center.md#时间线事件) for each code.

The read goes through the `(kind, id)` index of `instance_events`: one page per event kind, merged, without scanning the whole timeline.

### Adjust Replicas for Regular Deployments

`PUT /api/v1/deployments/{id}/replicas` adjusts replicas of regular deployments. Multi-node and single-node deployments use different request bodies.

For **manually placed multi-node deployments**, submit all desired replicas: `{"units":[{"node_uuid":"<leader>","followers":[{"node_uuid":"..."}]}]}`.

- Each replica must have exactly `nnodes` ranks, each on a different known node; otherwise returns `REPLICA_UNIT_RANKS` / `REPLICA_UNIT_NODE`.
- GPUs cannot be specified; otherwise returns `REPLICA_UNIT_GPUS`.
- Leaders of different replicas cannot be on the same node; otherwise returns `REPLICA_LEADER_SHARED`. This is because leaders listen on the deployment's master port.
- The total number of GPUs required by all ranks listed on a node, regardless of which replica they belong to, cannot exceed that node's GPU count; otherwise returns `REPLICA_UNIT_GPUS_INSUFFICIENT`.
- Nodes for new replicas or replicas whose nodes have changed must also be online (`REPLICA_UNIT_NODE_OFFLINE`), meet the deployment's node requirements (`REPLICA_UNIT_REQUIREMENTS`), and have ranks of one GPU vendor (`REPLICA_UNIT_VENDOR_MISMATCH`). Already listed replicas whose nodes and order remain unchanged are retained as-is, so offline nodes or changed labels do not block changes to the entire list.
- When the first replica's leader changes, the master address stored on the deployment is cleared; each replica rendezvouses at its own leader's parameter-network address.
- Replicas removed from the list drain and then retire. New replicas form separate groups and rendezvous at their own leaders. The response's `units` lists current replicas and their retry status.

For **automatically placed multi-node deployments** (`placement_mode` is `auto`), submit the replica count: `{"replicas":N,"place_on":["<node uuid>"],"remove":["<uuid>"]}`, without `units` (with `units`, the list is written as given, as above).

- When growing, the server picks nodes for the new replicas by the placement strategy (within a replica, one compute network and one GPU architecture, a free-card slot for one rank on each node, and a leader that does not share a node with another replica's leader) and writes them into the deployment's replica list; the rules are those of [how nodes are chosen at creation](../how-to/multi-node-inference.md#创建时怎样挑节点).
- `place_on` is optional and used only when growing: it names nodes for the new replicas' ranks in order (the first new replica's ranks 0…N-1, then the next replica's). You may give only some, and the server fills in the rest. More entries than the new replicas have ranks returns 400 `REPLICAS_PLACE_ON_TOO_MANY` (`params.count`, `maximum`); named nodes that cannot form a replica that fits return 409 `REPLICAS_PLACE_ON_REFUSED` (`params.node`, `reason` is `no_group`); when no group fits at all, 409 `UNIT_PLACEMENT_NONE`.
- `remove` is used only when shrinking; with it on a grow, the request returns 400 `REPLICAS_REMOVE_TOO_MANY` (`params.maximum` is 0).
- When shrinking, the replicas of the instances listed in `remove` go first (an instance that is not in this deployment returns 400 `REPLICAS_REMOVE_INVALID`, more than the reduction returns 400 `REPLICAS_REMOVE_TOO_MANY`); without it the most recently added go. At least one replica remains, otherwise 400 `REPLICAS_TOO_FEW`.

For **single-node deployments**, submit the replica count: `{"replicas":N,"remove":["<uuid>"]}`.

- `place_on` is optional and used only when adding replicas: a list of node UUIDs the new replicas start on first. It decides only the first placement, and the hint is kept in server memory. Naming more nodes than replicas added returns 400 `REPLICAS_PLACE_ON_TOO_MANY` (`params.count`, `maximum`); a node that cannot take a replica returns 409 `REPLICAS_PLACE_ON_REFUSED` (`params.node`, `reason`: `unknown`, `offline`, `cordoned`, `requirements`, `no_room`, with `detail` or `code` / `params` where relevant).
- `remove` is optional and specifies which instances' replicas to remove when scaling down. These replicas enter `draining` and retire after finishing requests. If omitted, the server selects replicas, choosing unready replicas first, then the most recently created.
- The count must satisfy 1 ≤ N ≤ the deployment's `max_replicas` (currently 1024); otherwise returns `REPLICAS_TOO_FEW` / `REPLICAS_TOO_MANY`.
- A manually placed single-node deployment that pins whole cards with `placement.gpus` runs every replica on TP×PP of those cards; growing it to more replicas than those cards hold at once returns 400 `PINNED_GPUS_TOO_FEW` (`params.gpus`, `per_replica`, `replicas`, `maximum`). Scaling down is not limited. A deployment with a dGPU memory limit, or on a node whose vendor shares cards by memory share (Apple, for example), fits several replicas on one card and is not subject to this.
- Returns 400 `REPLICAS_REMOVE_TOO_MANY` if `remove` contains more entries than the number of replicas being removed; returns 400 `REPLICAS_REMOVE_INVALID` if a specified instance is not serving a replica of this deployment.
- If the replica count or specified instances change during the request, for example because of concurrent scaling or an instance that has just failed: 409 `REPLICAS_CHANGED`, with no changes written.

**Error conditions shared by both requests:**

- Request body does not match the deployment shape (PD, a count for a manually placed multi-node deployment, a list for a single-node deployment, or `place_on` on a manually placed multi-node deployment): 400 `REPLICAS_BODY_SHAPE`.
- Deployment is being deleted: 409 `DEPLOYMENT_DELETING`.
- Another write changed the multi-node deployment's replica list during the request (a concurrent change, a schedule, or re-placement after a node was lost): 409 `REPLICAS_CHANGED`, with no changes written. Read it again before resubmitting.
- While the whole server is limited (read-only or locked), only fewer replicas for a single-node deployment work: the body is `{"replicas":N}` (`remove` allowed), with N at least 1 and below the current count. Scaling up, the same count, `place_on` or `units`, any change to a multi-node deployment (other than a PD deployment, see below), and a body that cannot be read or decoded all return 403 with the limit's code (`PLATFORM_READ_ONLY` / `PLATFORM_LOCKED`, or the limiting module's notice), and nothing is written ([ADR 0091](../adr/0091-reducing-writes-under-a-platform-limit.md)). While limited, a request whose body is a count is still judged against the deployment first, as without a limit: a deployment that does not exist returns 404, one being deleted 409 `DEPLOYMENT_DELETING`, and a PD deployment 400 `REPLICAS_BODY_SHAPE`, none of them 403; a PD deployment adjusts its roles with `PUT /api/v1/deployments/{id}/pd`, which is refused as a change while limited.

### Configuration Fields for Evaluation and Creation

`POST /evaluate` and `POST /api/v1/deployments` share the same deployment configuration request; evaluation results do not reserve resources. Configuration fields are as follows:

| Field | Semantics |
|---|---|
| `quick_params` | Submit values in the types declared by the `/engines` parameter dictionary; explicit `false` differs from omission. The model name the engine serves under is `served_name`: `quick_params.served_model_name` returns 400 `REQUEST_FIELD_MISPLACED` (`params.field` is the key's path, `params.use` is `served_name`), on evaluate, create and edit alike. A deployment an older server let an edit store that key on does not show it in its draft; an edit removes it with `quick_params_unset: ["served_model_name"]`, and the engine then serves under `served_name`. A create that states this returns 400. A key that neither the parameter dictionary nor the launch configuration has (a misspelt key, or an engine flag the dictionary does not carry, such as vLLM's `block_size`) returns 400 `REQUEST_FIELD_UNKNOWN`; `params.field` is the key's path in the request body (for example `quick_params.block_size`, and `deployment.quick_params.block_size` in an edit), the first by key name when there are several, and evaluate reports it in `errors` on the same path. Write an engine flag the dictionary does not carry in `extra_args`. A deployment an older server stored such a key on does not show it in its draft, and its draft written back unchanged is unaffected. On an edit the two codes currently write the path differently: `REQUEST_FIELD_UNKNOWN` reports the full path in the request body, `deployment.quick_params.<key>`, while `REQUEST_FIELD_MISPLACED` reports `quick_params.served_model_name` without `deployment.` (and so does its `params.use`) |
| `quick_params_unset` | Array of parameter keys explicitly disabled or cleared from stored, template, and default layers; supplying the same key in `quick_params` or `extra_args` in the same request returns 400 `LAUNCH_CONFIG_UNSET_CONFLICT`; not written to persistent configuration |
| `quick_params_no_inherit` | Array of parameter keys excluded from template and dictionary-default backfill (untouched blank keys from an opened edit/clone draft); if the same request states the key in `quick_params` or `extra_args`, the request's value wins without conflict; not written to persistent configuration |
| `placement_mode` | `auto` lets the server select nodes; `manual` uses explicit nodes. When omitted, a single-node request that names no node (`node_uuid`, PD units) is `auto` and any other is `manual`; create and evaluate follow the same rule. Single-node: only request terminology, the deployment does not store this field, and manual placement is stored as node requirement `gpuworks.ai/node: [node_uuid]`; an automatically placed create may omit `node_uuid`, in which case the server first picks a node by the same rules as evaluation and then creates as usual, answering 409 `AUTOMATIC_PLACEMENT_UNAVAILABLE` when no node fits (`params.candidates` is the number of candidate nodes, `reasons` each candidate's reason code); a create that carries the `node_uuid` evaluation selected is re-checked as before and answers `AUTOMATIC_PLACEMENT_STALE` when resources changed. Multi-node and PD: with `auto` the server picks nodes for the ranks or units the request leaves out at creation (see [Automatically Placed Multi-Node and PD Deployments](#自动放置多机与-pd-部署)), the deployment is stored as automatically placed, and `placement_mode` in the detail is `auto` |
| `target_vendor` | Evaluation and creation use the same accelerator vendor; stored as node requirement `gpuworks.ai/vendor`. If omitted, creation fills it in using the destination node's vendor; under automatic placement with an `image` whose catalog row implies a vendor, an omitted vendor is that image's, and another vendor stated here or in `node_requirements` is 400 `NODE_REQUIREMENTS_INVALID` (ADR 0019, 2026-12-04 amendment) |
| `node_requirements` | Node requirements: `{"<key>": ["<value>", …]}`. Multiple values for one key mean "any of these"; different keys must "all match." Keys can be node labels or system labels (see "Node Labels" above). Any key in the reserved domain other than the system keys in the table above is rejected (a misspelled key does not silently match 0 nodes). `gpuworks.ai/vendor` can have only one value; network key values are network IDs or `management`. Multi-node and PD deployments list nodes per rank and do not accept `gpuworks.ai/node`. Errors: `NODE_REQUIREMENTS_INVALID`; selected nodes do not meet requirements: `NODE_REQUIREMENTS_UNMET` (`params.detail` identifies the key) |
| `yield_policy` | The yield policy, an object shaped like the body of `PUT /deployments/{id}/yield-policy` (`policy` plus parameters); when omitted it is `never`. A policy other than `never` requires `sleepable`, and a policy other than `never` also a single-node deployment, otherwise 400 `YIELD_POLICY_INVALID` / `SLEEP_NOT_ENABLED` / `YIELD_POLICY_SHAPE`. Evaluation computes placement from it: while a deployment that shares cards by yield policy is asleep, deployments it does not share with still count it at full usage |
| `placement_strategy` | `spread` or `binpack`, saved with the deployment; other values return `PLACEMENT_STRATEGY_INVALID`. When omitted it is `spread` for single-node and `binpack` for multi-node and PD (automatic or manual) |
| `placement.gpus`, `placement.tp`, `placement.pp` | Explicit physical GPU indexes; TP and PP are parallelism for the entire deployment (TP × PP ÷ `nnodes` GPUs per node, which must divide evenly). `placement` takes only `gpus`, `gpu_indexes` (the spelling an older client echoes a plan back in, which is not the operator's card choice), `tp`, `pp`, `pd` and `units`; any other key (such as `placement.nnodes`) is answered 400 `REQUEST_FIELD_UNKNOWN`. `tp` and `pp` are integers (a fraction or a string is answered 400 `REQUEST_FIELD_TYPE`, `params.expected` `integer` or `number`), at least 1 when stated, and a GPU index is at least 0; otherwise 400 `PLACEMENT_NUMBER_INVALID` (`params.field`, `value`, `minimum`; the evaluation puts it on that field), never read as omitted. A card stated twice in one list (`placement.gpus`, `gpu_indexes`, or one rank's `gpus` in a multi-node or PD unit) is answered 400 `PLACEMENT_GPU_DUPLICATE` (`params.field` the path of the second statement, `params.gpu` the card); a stored row that repeats a card reads it once. With a stated TP and cards pinned by a manual placement (an automatic placement's cards are the scheduler's pick and pin nothing; PD roles follow the PD rules), the degrees must fit the pinned cards, otherwise 400 `PLACEMENT_PARALLEL_CARDS_MISMATCH` (`params.field` is `placement.tp`, with `tp`, `pp`, `dp` (the launch configuration's data parallel degree, 1 when unstated), `gpus` (cards pinned per node), `nnodes`, `required` (TP×PP×DP) and `pinned` (pinned cards in all)): across nodes TP×PP×DP must equal the cards pinned per node × `nnodes`, every pinned card running one rank; on one node the pinned cards are a pool the replicas take their cards from, not a reservation: one replica's TP×PP×DP must not exceed them, a spare pinned card is allowed, and how many replicas the pool holds is judged by `PINNED_GPUS_TOO_FEW`. The evaluation, the create and an edit that changes the placement or the launch configuration judge the same rule. When the template's placement rule takes only fixed card counts per node and the stated count (TP×PP×DP ÷ `nnodes`, or the pinned cards when TP is not stated) is not one of them, the create is answered 400 `PLACEMENT_GPU_COUNT_REJECTED` (`params.field` is `placement.tp` or `placement.gpus`, `requested` the cards per node, `accepted` the counts the rule takes on that node's kind of card that are no more than `node_gpus`, `node_gpus` the node's cards that meet the template's GPU requirement and have the same memory as the one judged, `node` and `detail` the node judged and the rule's own words; when the rule refuses several nodes, the node reported is one that can take some count, of those the one with the most cards usable together, whatever order the nodes are in); when every count the rule takes is more than `node_gpus` it is 400 `PLACEMENT_GPU_COUNT_EXCEEDS_NODE` instead (the same params, `accepted` all the counts the rule takes). The evaluation puts the same code on that field; a rule that takes no count at all is still `DEPLOYMENT_NEVER_FITS`. TP and PP are stated in `placement`: `quick_params.tensor_parallel_size` and `quick_params.pipeline_parallel_size` are answered 400 `REQUEST_FIELD_MISPLACED` (`params.field` the key's path, `params.use` `placement.tp` / `placement.pp`). If TP or PP is omitted for a manually placed multi-node deployment that pins cards, it is derived from them (the cards pinned per node × `nnodes`); if it pins none, the platform tries layouts against the model and the cards currently free on each node and recommends the fewest cards that fit, trying 1, 2, 4, 8 cards per node and then every card a node has, or every count per node that gives a stated TP: at equal size one pipeline stage per node is preferred, a template placement preference comes first when present, and layouts whose KV estimate cannot hold the context rank last. When no layout fits, both evaluation and creation return `DISTRIBUTED_PARALLELISM_UNAVAILABLE` (`params.node` names the refusing node; `params.reason` is a scheduler reason code or `no_layout`, with that reason's own params in `params.reason_params`; evaluation attaches it to the blank TP or PP) instead of waiting for cards. When the model weight size is unknown, the default applies: one pipeline stage per node, with TP set to the smallest GPU count among the selected nodes. When both TP and PP are given, the fixed layout is validated and may wait for cards. Effective values are written back to placement. If TP is omitted for single-node deployment, the scheduler selects a GPU count that is an integer multiple of PP (TP = GPU count ÷ PP). Automatic placement also selects nodes according to the supplied TP and PP. Evaluation returns the effective values in `parallelism` (`tp`, `pp`, `nodes`, `gpus_per_node`); `form_values.tp/pp` does not echo the degrees a manual multi-node recommendation left blank; `acquisition.nodes` in multi-node evaluation and manual placement provides acquisition estimates for each node |
| `routing_policy` | Multi-replica gateway policy: `least_request` (default), `prefix_affinity`, or `failover`; not an engine launch parameter |
| `tokenize_enabled` | Whether the gateway forwards `/v1/tokenize` and `/v1/detokenize` to this deployment (see [OpenAI-Compatible Gateway](openai-gateway.md#分词tokenize)). Enabled if omitted; `false` disables it. Independent of the engine; if the engine does not provide these endpoints, the engine itself returns an error |
| `priority_scheduling` | Whether the engine schedules by request priority (see [Request Priority](../explanation/request-priority.md)): if omitted, it is on when the effective LLM entrypoint and arguments allow it, otherwise off; an explicit `true` where they do not is refused by create and edit with 400, the code being the reason (`PRIORITY_SCHEDULING_ENGINE_UNSUPPORTED`, `PRIORITY_SCHEDULING_LAUNCH_UNSUPPORTED`, `PRIORITY_SCHEDULING_PD_UNSUPPORTED` or `PRIORITY_SCHEDULING_POLICY_CONFLICT`, with `params.field` `priority_scheduling`). An edit that omits it keeps the stored value (turned off when the arguments no longer allow it); changing it rebuilds replicas |
| `health_check`, `health_check_threshold_sec` | Service health checks (see "Health Checks" below): when `health_check` is omitted, enabled if the model provides chat, completions, embeddings, rerank or System One decisions, otherwise disabled. If explicitly `true` and the model provides none of them, creation returns 400 `FIELD_INVALID`. The threshold is 1–600 seconds; omission or 0 means 60. For out-of-range values, evaluation reports a field error and creation returns 400, both with code `FIELD_INVALID` |
| `start_timeout_sec` | Startup health check budget (seconds) for instances of this deployment: the maximum time after an instance starts to wait for the engine health check to pass. Omission or 0 selects an automatic budget (cluster default → the template spec's `start_timeout_sec` → raised to the engine deadline; see [Startup Wait Limit](deployment-launch-sources.md#启动等待上限)); a stated value replaces it and must be 60–86400. For out-of-range values, evaluation reports a field error and creation returns 400, both with code `FIELD_INVALID`. Saved with the deployment and returned under the same field name in deployment details when a value is set. The value is fixed when an instance is created; changes affect only instances started afterward |
| `container_resources` | This deployment's own container limits `{cpu_millis, memory_bytes}`: CPU in millicores (a CFS quota, not pinning), memory in bytes. For each, `0` inherits the template spec's and then the site default, `-1` is an explicit no limit, and a positive value is the limit; a value below `-1` produces a field error in evaluation and a 400 on create and edit, both with code `CONTAINER_LIMIT_INVALID` (`params.resource` is `cpu` or `memory`). Omitted on create, both inherit; omitted on an edit, the deployment keeps its current values, and stating it replaces them. Stored with the deployment and returned in the draft when it states any; the values are fixed when a container is created, so a change is a restart change. Resolution rules: [Container CPU and Memory Limits](deployment-launch-sources.md#容器-cpu-与内存上限) |

`quick_params.enforce_eager` preserves three states: omission inherits the template or engine default, `false` explicitly disables it even if the template enables it, and `true` explicitly enables it. Evaluation `form_values`, repeated evaluation and creation preserve that choice. The eager flag is `--enforce-eager` for vLLM and `--disable-cuda-graph` for SGLang.

Instance and evaluation responses expose the actual budget and conflicts as `start_timeout_sec`, `start_timeout_source`, `engine_start_timeout_sec` and `start_timeout_conflict`; `start_timeout_source` is the step that decided it: `cluster`, `template`, `engine` or `deployment` (see [Startup Wait Limit](deployment-launch-sources.md#启动等待上限)), and is omitted for older instances that recorded none. `startup_estimate` provides only a rough formula estimate: when `method=weight_reference`, `estimated_seconds = weight_bytes / (reference_mib_per_sec × 1024 × 1024) + initialization_seconds`. The reference loading rate is `512 MiB/s`. The aggregate initialization allowance follows the effective engine/mode: `240 seconds` for SGLang, `300 seconds` for ordinary vLLM and `420 seconds` for vLLM with an explicit final `--omni` flag. These are project reference profiles, not paper coefficients or node measurements; no extra adjustment is inferred from runtime, GPU count or eager settings. Missing weights use `method=missing_weight`; unsupported configurations use `unsupported`. Unknown numeric estimates and reference parameters are omitted instead of reported as zero. The estimate does not change the startup budget. Optional instance `measured` fields `StartupSeconds`, `StartupTimeoutSeconds`, `ModelLoadingSeconds`, `CompilationSeconds` and `GraphCaptureSeconds` represent successful health wait, unfinished-wait lower bound and explicitly logged durations; they must not be added together.

### Health Checks

When enabled, the server sends one minimal request through the gateway every minute, selects a replica according to the gateway policy, and waits up to the threshold.
If the model declares both chat and rerank, the check uses rerank because a reranker's chat template may require both a query and a document.
For other combinations, the check tries to select chat first, then completions, embeddings, System One decisions and finally rerank. It sends a request only to the first available operation.

Chat and completions use `1` with `max_tokens:1`. Embeddings use `1`. System One gets one yes/no question about the state `1`.
For rerank, the check sends `{"query":"1","documents":["1"]}` to the declared endpoint (`/v1/rerank` or `/rerank`). The gateway adds `model`.

- Checks only report results; they do not restart or remove replicas from service. No request is sent if no replica is awake and running.
- The 32-check concurrency limit applies to each dispatch batch: regular rounds and recovery passes can overlap, each with up to 32 checks. A deployment is deduplicated across batches and has at most one queued or in-flight check.
- The gateway excludes checks from request counts, token counts, and TTFT/TPOT metrics. It does not save request records or update the last request time.
  The engine's own metrics may still include these requests.
- Only the 10 most recent results are retained in memory. New results appear within one minute after the server restarts.

The `health` field in deployment details, deployment lists, and the monitoring service page contains:

| Field | Meaning |
|---|---|
| `status` | `ok` (responded within the threshold), `timeout` (no response within the threshold), `failed` (returned an error, or the gateway could not connect to the replica), `off` (not enabled), `no_replica` (no replica available to check; no request sent. Also shown when the latest check succeeded but no replica is ready now; that check stays in `last`), `pending` (enabled but not yet checked; also shown when the latest check returned `no_replica` or `failed` while no replica was ready and a replica is ready now: the checker revisits it on recovery passes, which run about every 10 seconds; if a check for the deployment is already queued or in flight, it is deduplicated and a later pass handles it. Until a check returns, the status is `pending`; the previous check stays in `last`) |
| `threshold_sec` | Threshold |
| `last` | Most recent check, `{at_ms, seq?, member_id?, status, latency_ms, http_status?, instance_uuid?, message?}`: `seq` is the strictly increasing check sequence number for this deployment within the active checker lifetime (preserving order across backward wall-clock jumps); `member_id` is the cluster member ID that ran the check (omitted on a single server); `instance_uuid` identifies the replica that responded; `message` is the beginning of the error response or the reason for no response. For timeouts, `latency_ms` is recorded as the threshold. `null` if no check exists |
| `recent` | Up to 10 most recent checks, oldest first |
| `recent_mean_ms`, `recent_ok` | Mean latency and count of checks that responded within the threshold; `null` and `0` if none |

### Automatically Placed Multi-Node and PD Deployments

Create and evaluate requests for multi-node and PD deployments take `placement_mode: "auto"`, and the server picks the nodes for the ranks or units the request leaves out. With it omitted or `manual`, the request supplies the nodes (omitted means `auto` only for a single-node request).

Multi-node request (`nnodes` > 1):

```json
{
  "model_id": 3, "nnodes": 2, "placement_mode": "auto",
  "placement": {"tp": 8, "pp": 2},
  "node_uuids": ["<node uuid of rank 0, optional>"]
}
```

- `placement.tp` is required, otherwise 400 `AUTO_PLACEMENT_TP_REQUIRED`; the free cards each node needs are TP × PP ÷ `nnodes`.
- `node_uuids` may be omitted or may name only the first ranks' nodes (more than `nnodes` entries return 400 `DISTRIBUTED_NODE_COUNT`); the rest are filled in from the compute network and GPU architecture those nodes are in. Named nodes that are not in one compute network and one architecture are treated as no group fitting (409 `UNIT_PLACEMENT_NONE`).
- A multi-node deployment still has exactly one replica at creation (`replicas` is 1); scale it afterwards with `PUT /replicas` by replica count (see [Adjust Replicas for Regular Deployments](#普通部署的副本调整)).

PD request (`placement.pd`): a unit may omit `node_uuid`. Units that name a node stay where they are, and the platform fills in only the rest; units placed automatically pin no cards (the scheduler picks `gpus` at launch), and the cards that units already naming a node will use are subtracted first when nodes are picked for the others. When a unit without a node has `followers`, the request returns 400 `AUTO_PLACEMENT_PD_MULTI_NODE` (`params.role`): automatically placed units must fit one node. Adding units through `PUT /deployments/{id}/pd` works the same way, and new units may omit their nodes.

Selection rules (a multi-node request is chosen per replica, a PD request for the whole deployment; only online, schedulable nodes that meet the node requirements and have free cards are considered):

1. The nodes within one replica (the whole deployment for PD) share one compute network and one GPU architecture; when a PD deployment already has units, new units join the network and architecture those are in.
2. Between groups: RDMA networks (host RDMA, accelerator RDMA) before Ethernet, then the group with more nodes that already hold the model file.
3. Within a group: nodes with the model first, then `placement_strategy` (multi-node and PD default to `binpack` when it is omitted): `binpack` takes the node with the fewest free cards that still fit, `spread` the most, and ties go to the lower node ID. For PD under `binpack`, if one node can take every unit they all go on that node; under `spread`, prefill and decode avoid sharing a node where they can.

When no group fits, the request returns 409 `UNIT_PLACEMENT_NONE`, with `params` `nodes` (total nodes), `unmet` (node requirements not met), `cordoned`, `offline`, `busy` (not enough free cards), `no_network` (no usable compute network), `no_peer_memory` (a PD mode moves KV over RDMA and the node has not loaded the peer memory module), and `largest` (how many nodes the largest group has); when a PD mode moves KV over UCX on a network that is not host RDMA and nodes were skipped because their kernel hangs UCX (the node's `ucx_netlink_hang`), it also has `ucx_netlink_hang` (how many) and `ucx_netlink_nodes` (the first few names), and otherwise neither field. When a PD mode moves KV over RDMA and nodes were left out for the peer memory module, the answer is 409 `PD_PEER_MEMORY_NONE` instead (`params`: `mode`, `nodes`, `no_peer_memory`, `module`, `fix` with the fix command); a manual placement on such a node returns `PD_PEER_MEMORY_MISSING` (`mode`, `role`, `node`, `module`, `fix`, `state`). Evaluation does not answer these failures with an HTTP error; it returns `ok=false` with an entry in `errors[]` whose `field` is `placement_mode`, and the response carries `auto_placed: true`.

A successful evaluation carries `auto_placed: true` and previews the nodes picked now; creation picks again, so the two can differ. Creation does not submit the nodes evaluation selected, so it has none of single-node automatic placement's `AUTOMATIC_PLACEMENT_STALE`; when resources are taken after evaluation, the re-pick when the unit starts handles it. The deployment stores the nodes that were picked (in the multi-node `node_uuids` or in the PD units), and `placement_mode` in the detail is `auto`.

When a unit starts, the controller plans its nodes against the current free cards. If all nodes are online and fit, it starts. If nodes were cordoned, no longer meet the node requirements, or would be refused by scheduling (another deployment holds the cards), only those ranks move to other nodes and `UNIT_PLACED` is recorded (`params`: `unit` (from 1), `role`, `from`, `to` (node names by rank), `reason`). With nowhere to go the unit keeps its nodes and waits, trying again about every minute. Offline nodes belong to node-loss rescheduling and draining nodes to drain, regardless of the placement mode. Manually placed units do not do this; when pinned cards (of a PD unit or a single-node replica) are held by other deployments the scheduling reason is `pinned_gpus_unavailable` (`params`: `node`, `gpus`, `holders`, each holder a `deployment` with its instance `state`; only holders of the deployment's tenant are named, and other tenants' are counted by deployment in `other_tenants`, absent when there are none).

`PUT /deployments/{id}/placement-mode` switches between automatic and manual; existing deployments are manual.

Node requirements for Mooncake RDMA

| Code | Parameters | Meaning |
|---|---|---|
| `PD_MOONCAKE_RUNTIME` | mode, node, runtimes | The node runtime does not support the mode. |
| `PD_RDMA_ENDPOINT` | node, network | All Mooncake RDMA modes require a routable address and an HCA on the selected network. |

### Evaluation Requests and Acquisition Estimates

Deployment requests do not select where images or models come from ([ADR 0048](../adr/0048-pull-settings.md)): `model_source` contains only `{storage_id, provider}`. The former is the storage where a node saves the model it acquires; the latter selects the weight provider for the running template (`huggingface` / `modelscope`). `acquisition.nodes[]` provides estimates for the nodes specified in the request (manual placement or multi-node, in rank order). These are estimates only; the node reassesses acquisition when it starts:

| Field | Meaning |
|---|---|
| `image_plan` | `present`: already on the node; `copy`: copy from the `image_copy_from` node in the sync group; `pull`: pull from `image_pull_refs`. The first `image_pull_fixed` entries are alternative addresses from source rules, tried first in order. The remaining entries are the image's own replicas (when `image_pull_ranked` is true, the node orders them by probe latency). If the rules leave the node with no available pull source, `image_pull_error` is included (`{code, params, message}`; code is usually `IMAGE_SOURCE_FORBIDDEN`, and params contains `node` and `route`) |
| `weights_plan` | `present`: already present; `copy`: copy from the `weights_copy_from` node; `storage`: read or cache from shared storage `weights_storage`; `download`: download from `weights_provider` |
| `image_cached`, `image_cache_reason`, `weights_present` | Whether the image is cached (with a reason if unknown) and whether the model is already on the node |

Single-node automatic placement does not provide per-node estimates before the scheduler selects a node; after scheduling, the selected node acquires the assets itself. Automatic placement of multi-node and PD requests is first resolved to the nodes picked now in evaluation, as if those nodes had been written by hand.

`acquisition.components[]` forecasts, for each template component other than the primary model (a separately published text encoder, a speculative-decoding draft model, and so on), how the target nodes get it; creating the deployment acts on the same plan ([ADR 0062](../adr/0062-template-components-follow-the-primary-storage.md)):

| Field | Meaning |
|---|---|
| `name`, `role`, `model`, `size_bytes` | Component name, role, model (repository ID) and the size the template declares; a [rank-scoped](inference-catalog-spec.md#按-rank-拆分的权重) component has one entry per rank, whose `model` carries that rank's subfolder (such as `org/repo/rank1`), whose `size_bytes` is one rank's size, and whose `nodes` count only that rank's node |
| `plan` | `ready`: every target node has it; `shared_download`: the create downloads one copy into the shared storage `storage` (`storage_id`) through one node, and the target nodes read it; `follows_primary` is true when the request selected no **Save to** and this is the shared storage the primary model is on; `node_download`: each node without it downloads it into its own storage |
| `nodes`, `ready_nodes` | Number of target nodes, and of those that can read it already |

When the create starts a component write, the timeline records `DEPLOYMENT_COMPONENT_DOWNLOAD` with `component`, `model`, `bytes`, `storage`, `node` (the writer node) and `follows_primary`.

When hardware capabilities are not met, assembly returns `ACCELERATOR_FEATURE_UNSUPPORTED` (`vendor`, `feature`); final AMD placement without an assigned device returns `ACCELERATOR_DEVICE_SELECTION_REQUIRED`. Automatic placement does not return the latter before device selection is complete. Candidate hardware or runtime restrictions use structured refusal reasons; mixed-vendor nodes are evaluated against the cards matched by the template.

### Evaluation Field Errors (`errors[]`) and `ok=false` Semantics

When the final vLLM command includes `--omni`, evaluation checks the selected image. An explicit declaration that the extension is missing produces `VLLM_OMNI_MISSING` with `severity: "error"`. An unknown declaration produces `VLLM_OMNI_UNVERIFIED` with `severity: "warning"`. Both appear in `warnings[]` with `params.image`. With either finding alone, `ok` stays `true` and the user can submit the selected image.

`POST /evaluate` is an interactive endpoint:
validation failures attributable to request fields return HTTP 200 with `ok=false`, and errors appear in the response's
`errors[]` (each entry is `{field, code, params?}`; `code` is a stable ProductError code that maps one-to-one to the error code on the corresponding create
400 path, and `params` contains interpolation parameters for the client's locale). The form retains the draft and displays
errors beside the corresponding controls; `POST /api/v1/deployments` (create) continues to return 400/409. Failures that cannot be attributed to a field
(authentication, template resolution failures, server errors) retain their original status codes.

Independent request-level checks report their errors together. Request-level field errors stop later launch planning while retaining template and eligible-node facts, together with health-check facts that can be resolved. A missing model ID at the model-resolution stage is attributed to `model_id`; health-check eligibility may be absent before a model is resolved. When automatic multi-node placement needs TP, cannot divide parallelism evenly, or finds no usable group, the response retains the template match, node eligibility, and form values that can be determined. A missing TP (`AUTO_PLACEMENT_TP_REQUIRED`) or an unavailable group (`UNIT_PLACEMENT_NONE`) is attributed to `placement_mode`. `DISTRIBUTED_PARALLEL_INDIVISIBLE` is attributed to the parallelism field to adjust. Until a group is selected, the response omits `preflight` and per-rank launch previews. For hardware-selected specs, preliminary node eligibility checks node requirements, runtime, the explicit image's driver floor, and the candidate specs that match the request filters. The `candidate_specs` parameter on `chip_mismatch` lists their names. Launch commands and template form values follow once a group and its spec have been selected. A missing template ID, unavailable named spec, or empty spec filter result returns HTTP 400 with `INFERENCE_TEMPLATE_NOT_FOUND` (`template_id`), `INFERENCE_SPEC_NOT_FOUND` (`source`, `name`), or `INFERENCE_SPECS_NO_MATCH` (`source`, `engine`, `scenario`). A template read failure returns a server error. Automatic PD placement refusals continue to return a field error at the placement step. Field path conventions:

- Quick parameters use the dictionary key directly (the form field name), such as `max_model_len` and `gpu_memory_utilization`.
- Request-level fields use their names in the request JSON: `replicas`, `nnodes`, `engine`, `target_vendor`, `extra_args`,
  `quick_params_unset`, `quick_params_no_inherit`, `master_port`, `placement`, `placement.gpus`, `placement.tp`, `placement.pp`, `node_requirements`,
  `placement_strategy`, `partition_backend`, `start_timeout_sec`, `health_check_threshold_sec`, and `container_resources`.
- `node_uuids` (the multi-node list) maps to the `distributed_nodes` control in the form; when an automatic multi-node request cannot pick nodes or lacks `placement.tp`, the error is attributed to `placement_mode`.
- All additional mount rows map to `container_mount_rows` (the request carries only user-added mounts, without row numbers).
- A key `container_overrides` does not declare, a value of the wrong type and a key stated twice (`REQUEST_FIELD_UNKNOWN`/`REQUEST_FIELD_TYPE`/`REQUEST_FIELD_DUPLICATE`), and a mount key recognised as misplaced (`REQUEST_FIELD_MISPLACED`), carry their full path in the request as both `field` and `params.field`, for example `container_overrides.extra_mounts[0].readonly`; create and edit answer the same request with 400 and the same code and path.
- Conflicts between `env` and `env_unset` map to `container_env_rows`, with one error per conflicting variable.
- Docker argument errors map to `container_docker_args`, and shared memory size errors map to `container_shm_gib`.
- **Errors with an empty `field` string do not belong to any control**: failures unrelated to an individual parameter, such as launch assembly or placement simulation failures
  (for example, no runtime image is available), use this form. Clients must merge them into page-level
  messages and must not attach them to parameter controls.

The rules cover replica shape (`REPLICAS_NEGATIVE`/`REPLICAS_TOO_MANY`/`DISTRIBUTED_REPLICA_COUNT`, and `PINNED_GPUS_TOO_FEW` when the pinned whole cards hold fewer replicas than requested, on `replicas`),
node requirements (`NODE_REQUIREMENTS_INVALID`/`NODE_REQUIREMENTS_UNMET`), placement strategy (`PLACEMENT_STRATEGY_INVALID`),
named cards (`PLACEMENT_GPU_NOT_ON_NODE`: `placement.gpus` names an index the selected node does not have, `params.node`/`gpu_index`/`node_gpus`),
vendor (`TARGET_VENDOR_INVALID`), engine (`ENGINE_INVALID`),
extra_args parsing (`EXTRA_ARGS_INVALID`), command and entrypoint override text (`FIELD_INVALID`, `params.field` is `container_overrides.cmd_display` or `container_overrides.entrypoint_display`, attributed to `container_cmd`/`container_entrypoint`; both parse failures carry `params.reason`: `unterminated_quote` a quote is never closed, `trailing_escape` the text ends with a backslash that escapes nothing, `json_array_invalid` text starting with `[` is not a JSON array of strings, `empty` the command box is empty (command and entrypoint only); `params.detail` is the English text, kept only as a fallback; create and edit answer 400 with the same params), mounts (`MOUNT_CONTAINER_PATH`/`MOUNT_HOST_PATH`/
`MOUNT_TARGET_DUPLICATE`/`MOUNT_TARGET_NESTED`/`MOUNT_VOLUME_INVALID`), JSON parameters (`QUICK_PARAM_JSON_INVALID`),
container path parameters (`QUICK_PARAM_PATH_INVALID`), setting and removing the same environment variable (`CONTAINER_ENV_SET_AND_UNSET`, with the variable name in `params.key`), Docker arguments that duplicate platform-managed settings or dedicated fields
(`DOCKER_ARG_PLATFORM_MANAGED`/`DOCKER_ARG_USE_SHM_FIELD`/`DOCKER_ARG_USE_ENV_FIELD`/
`DOCKER_ARG_USE_MOUNT_FIELD`/`DOCKER_ARG_USE_ENTRYPOINT_FIELD`/`DOCKER_ARG_USE_RESOURCE_FIELD`), a Docker argument that is neither an option nor the value of one (`DOCKER_ARG_NOT_AN_OPTION`, `params.arg`/`argument`, see [Disallowed Docker Arguments](deployment-launch-sources.md#docker-参数里不允许的项)), an option that takes a value and ends its layer without one (`DOCKER_ARG_VALUE_MISSING`, `params.arg`/`option`, see the same section), Docker arguments and mounts of the deployment's own that take host access while the security setting `container_host_access` is off (`DOCKER_ARG_HOST_ACCESS_REFUSED`, `params.arg`/`option`; `MOUNT_HOST_PATH_HOST_ACCESS_REFUSED`, `params.host_path`/`protected`, see [Items That Take Host Access](deployment-launch-sources.md#取得宿主访问的项); create, edit and clone answer 400), vendor device switches turned on in the deployment's own environment keys (`ENV_HOST_ACCESS_REFUSED`, while the same setting is off) and platform-owned keys (`ENV_PLATFORM_OWNED_REFUSED`, whatever the setting), `params.key`, see [Environment Variables Vendor Runtimes Read](deployment-launch-sources.md#厂商运行时读取的环境变量), host access items, host paths and named volumes stated by a deployment outside the default tenant (whatever the setting, `DOCKER_ARG_HOST_ACCESS_TENANT_REFUSED`/`MOUNT_HOST_PATH_TENANT_REFUSED`/`MOUNT_VOLUME_TENANT_REFUSED`/`ENV_HOST_ACCESS_TENANT_REFUSED`, see [Items That Take Host Access](deployment-launch-sources.md#取得宿主访问的项)), setting both shared memory size and `--ipc=host`
(`SHM_SIZE_WITH_HOST_IPC`), shared memory size below the CPU memory tier (`SHM_BELOW_KV_CPU_TIER`), parameter conflicts (`LAUNCH_CONFIG_CONFLICT`/
`LAUNCH_CONFIG_UNSET_CONFLICT`/`LAUNCH_CONFIG_TEMPLATE_CONFLICT`), and numeric bounds
(`FIELD_INVALID`, with English fallback text in `detail`). The response also includes the contract version `schema_version` (currently 1).

In addition to `errors[]`, the evaluation response includes the following fields as needed:

| Field | Meaning |
|---|---|
| `form_values` | Complete values for the form to display: the effective configuration (including dictionary defaults and template projections) and the `extra_args` text after recognized parameters have been moved into structured fields |
| `composite_flag_params` | Dictionary keys governed by composite flags kept verbatim in `extra_args` or template arguments (such as `--speculative-config` or a custom `--kv-transfer-config`), each `{key, flag, value?, source}` (`extra_args` wins when both layers specify the same flag). When `quick_params` (or stored values kept by an edit) also states an active key owned by a composite flag, evaluate, create, and edit reject the request with `LAUNCH_CONFIG_CONFLICT` (when owned by `extra_args`) or `LAUNCH_CONFIG_TEMPLATE_CONFLICT` (when owned by `template_args`). Omitted when none is active |
| `defaults` | Form defaults: `model_mount` (`/model`), `master_port` (29500), and `engine` (the default engine) |
| `breakdown` | Per-GPU memory estimate (for PD, per unit in `pd.roles[].units[]`). `tp` and `pp` are the degrees it was sized for; `tensor_parallel` is the number of weight shards (TP × PP). `cpu_offload_bytes_per_gpu` is the weight kept in host memory, already deducted from each GPU's weights; `weight_padding_bytes_per_gpu` is what the engine's padding of the expert width adds to them; `weight_bytes` stays the full size. `offload_uncounted: true` means weights are kept in host memory but were not deducted, so the estimate may be high |
| `resources` | The container limits this draft's launch resolves `{cpu_millis, memory_bytes, cpu_source, memory_source}`: a value of 0 is no limit on that resource, and the source is the layer that decided it (`deployment`, `template`, `site_default`, or `none` when no layer states one); with source `site_default` the value is already multiplied by this draft's card count. Absent when neither resource is limited |
| `eligible_nodes` | Each node is evaluated against the draft's node requirements (including vendor; the manually selected node itself is not a requirement, because the dropdown is used to select it), the template's GPU predicate, and online status. When `eligible=false`, `reasons[]` provides the reasons (`node_offline`, `node_requirements_unmet`, `vendor_mismatch`, `chip_mismatch`; when the node requirements themselves are invalid, every node has `node_requirements_invalid`, rather than all nodes appearing eligible). In a single-node draft with no memory limit, a node that could not fit a replica even with nothing else on it is also `eligible=false`: the scheduler's `no_fit` (with the memory needed and available) when its card count or per-card memory cannot hold the replica, `placement_rejected` (`params.detail` is the error text a create naming it returns) when the launch command cannot be resolved on the cards it gives, and `model_exceeds_cache_limit` when the model is larger than the cache limit of a storage on that node. The verdict does not depend on the placement mode or on which node the draft currently has; it reads what the node is, not what runs on it (busy cards, an offline node or a full disk never make a node ineligible this way). Nodes of one hardware shape with the same applicable storages and cache limits are judged once together; one evaluation judges at most 16 such kinds, and nodes of further kinds, or of a kind whose judging failed, stay eligible. Drafts with a memory limit, multi-node drafts and PD drafts are not judged, so `eligible=true` does not guarantee that a create succeeds. The node dropdown renders only this list. The node picker and count use `selectable` for the current mode. In manual mode, a node refused solely because of estimated whole-GPU startup memory also has `manual_gpu_selection: true` and a suggested GPU count in `manual_gpu_count`. With the whole group selected explicitly, evaluation and creation can succeed with a `PLANNING_MANUAL_GPU_STARTUP` warning carrying `required_gib` and `available_gib`. Distributed and PD launches include `node` and `rank`. PD adds `role` and a zero-based `unit` for roles with multiple replicas. The `breakdown.fits` field still describes the estimate. With `breakdown.hide_fit_summary: true`, show the warning and the memory breakdown alone |
| `gpu_candidates` | Manual single-node feedback: `{node_uuid, items}` with `index`, `available`, and a structured `reason` for each unavailable card. This reports current resource availability, not single-card model fit or permission to select. The UI continues to gate new selections on the node card's `schedulable` state. An absent field means not evaluated; `plan` still checks model fit, GPU groups and topology. |
| `weight_sources` | Weight sources declared by the template spec (`provider`/`repo_id`/`revision`/`subfolder`), plus `suggested` (server recommendation) and `registered` (a registration already exists in this cluster, identified by repo id). After selection, the client still calls the registration API |
| `preflight` | Only for `nnodes>1`: request-level preflight `{ok, checks}`. `checks` lists every check made, passing ones included: `id` is `node_count`, `node_list`, `port_range`, `node_online` (one per node, `params.node` naming it), or `shared_network`; `status` is only `pass`/`warn`/`fail`/`skip`/`na`; `code` and `params` give the result, and `message` is the English fallback; a check not run because an earlier one failed is `skip` with `code` `PREFLIGHT_BLOCKED`, and `blocked_by` names the check that stopped it; `evidence` carries the raw error only when no code explains the cause. `ok` is true when nothing is `fail`. Deep network probing remains in the separate preflight RPC (retained by the CLI); the frontend no longer orchestrates it |
| `diagnostics` | The model-acquisition checks behind the answer `{checks, truncated?}` (also in the error body when create is refused): each has `id`, `status` (only `pass`/`warn`/`fail`/`skip`/`na`; `warn` means a copy or transfer is still under way, or the cache must be filled at launch; `skip` means not checked or not observed, with `blocked_by` when an earlier check stopped it; `na` means it does not apply), and `message` (`{code, params, message}`, where `params.reason` is the specific cause and `params.observer` the source of the evidence); at most 128 checks and 64 KiB, with `truncated` true beyond that |
| `eviction` | Returns candidates when GPU memory is currently insufficient but space can be freed by putting awake deployments to sleep, only of the caller's tenant (another tenant's instances are neither listed nor counted toward the space freed). Each entry includes `instance_uuid`, `deployment_id`, `deployment`, `gpu_indexes`, and `frees_gib` |

The server fills parameter defaults from the current engine dictionary, including engine-specific defaults. Parameters whose dependencies are not enabled receive no default.
Clients use `layout` (`quick`, `expert`, `hidden`; an empty string means `expert`) and `order` from `/engines` to arrange the parameter form.

`quick_params_unset` can contain only keys in the current engine dictionary. If the same request also supplies a value for that key in
`quick_params` or `extra_args`, it returns an unset conflict. The existing `null`
semantics remain unchanged; `null` cannot replace an explicit unset. Composite engine parameters can be removed from a template only when the adapter can recognize them without loss
and fully disable the corresponding configuration. Unknown connectors or mixed configurations return a conflict to avoid accidentally removing other capabilities.

Evaluation in automatic mode returns `selected_node`, per-node `candidates`, and the selected node's `plan`. When it does not fit, the `plan` and each candidate's `reason` say what the controller says: `waiting_for_yield` when it would fit once the holders yield, and `reserved_for_sleepers` when it does not fit only because sleepers keep the cards (both worked out with the draft's yield policy), instead of always "does not fit". When it would fit once the holders slept but yield policy keeps the draft from waiting for them, evaluation says so as well: `does_not_wait_for_yield` when the draft never yields, and `held_by_non_yielding` when some holder never yields, with the parameters `node`, `gpus`, `holders` and `blockers`, which name only deployments of the caller's tenant, while other tenants' holders are only counted in `other_tenants` (absent when there are none; see [How a New Deployment Gets onto a Shared Card](../how-to/scheduling-center.md#新部署怎样放到共用的卡上)); these two reasons appear in evaluation only.

The evaluate response also has `yield_policy_eligible` (`{ok, reason?}`, shaped like the field of that name in the deployment details, with `reason` `SLEEP_NOT_ENABLED`, `SLEEP_ENGINE_UNSUPPORTED` or `YIELD_POLICY_SHAPE`), worked out from the draft's sleep capability, engine, node count and whether it is PD: the very check that create makes, which the deployment form uses to decide whether a yield policy can be chosen; it is absent until the draft's engine is known. When creating, the form sends the chosen yield policy as it is, and the server refuses it when it does not hold (`SLEEP_NOT_ENABLED` / `SLEEP_ENGINE_UNSUPPORTED` / `YIELD_POLICY_SHAPE`). The evaluate response also has `health_checkable` (Boolean): whether a deployment created from this draft can have a health check, by the same rule as create and judged on the operations the deployment will get - for a template draft, the template's declared operations when the model's own are still empty; the deployment form uses it to decide whether the health check switch can be turned on, and it is absent until the model is resolved. The evaluate response also has `priority_scheduling` (`{ok, refusal?, fix_args?}`): whether this draft may turn on request priority scheduling, judged on the arguments the engine will receive, by the same rule as create; `refusal` is `{code, params}` with `code` one of the reasons listed for `priority_scheduling` above, and when the conflict comes from the inference template's arguments, `fix_args` gives the arguments that clear it once added to the custom arguments (such as `["--schedule-policy","fcfs"]`). It is absent until the draft's engine is known.
When creating the deployment, submit `selected_node.uuid` as `node_uuid`, together with `plan.plan.gpus`
and `plan.plan.tp`, and retain the original constraints, such as labels. Creation revalidates the request. If the original node, GPUs, or constraints are no longer valid,
it returns a conflict requiring reevaluation. This confirm-what-was-evaluated flow applies only to a single node and a single replica; automatic placement of multi-node and PD requests does not use it (see [Automatically Placed Multi-Node and PD Deployments](#自动放置多机与-pd-部署)). Evaluation with an explicit node and multi-replica
evaluation for legacy requests still use `plan_scope=per_replica`; this does not imply that the entire replica group can be allocated successfully.

In template details and evaluation responses, `engine_decides_param_keys` lists dictionary keys for which the current effective launch leaves defaults to the engine
instead of filling them for the user: the launch entrypoint or the engine version in the image may not recognize the flag (see the rules in
[Launch Configuration](../explanation/launch-config.md)). Only keys with dictionary defaults are listed. The form displays them as
“Auto.” You can still explicitly enable or disable them; explicit values are emitted as usual and are not rejected. The engine adapter makes this determination;
it cannot be inferred from whether a template specifies a flag. A user's entrypoint override for a new deployment takes precedence over the template entrypoint. Manual commands are not interpreted as
structured engine parameters.

Set `sleepable` at the top level of the deployment request and set `env_unset` under `container_overrides`. If either key appears in `quick_params`, evaluation reports a field error and create and edit return 400 `REQUEST_FIELD_MISPLACED`. The `params.use` value names the correct request field.

**Submit parameters according to the selected engine's dictionary.** If a request explicitly supplies a value for a key in
`quick_params` but the selected engine's dictionary has no flag for that key (or the key is a
platform parameter that applies only to other engines), the value is rejected (`invalid quick_params: <key> is not supported by <engine>`).
Evaluation returns HTTP 200, `ok=false`, and a field error; deployment creation and clone configuration diff calculation return 400. The only exception is the key's **neutral default value**, which is equivalent to omitting it, such as
`performance_mode=balanced` for SGLang.

Unsupported explicit combinations include:

- SGLang: `enable_chunked_prefill` (both polarities), `rope_scaling`, multimodal JSON keys
  (`limit_mm_per_prompt`, `mm_processor_kwargs`, `media_io_kwargs`, `allowed_local_media_path`),
  `shared_kv_dir`, `kv_offload_read_threads`/`kv_offload_write_threads`, `kv_disk_limit_gib`,
  `async_scheduling=true`, and all vLLM-specific keys in the `performance_advanced` group.
- vLLM: `log_level` (except `info`; this engine's logging level is controlled through env), `enable_metrics=true`,
  `speculative_num_steps`, and `speculative_eagle_top_k`.
- callable: does not publish `param_specs` and accepts no dictionary parameters other than neutral values.

Scripts and third-party clients cannot directly reuse vLLM parameters for SGLang. `engine_decides_param_keys`
(which only removes defaults based on the entrypoint and engine version) complements this rule: the former does not reject any value; the latter rejects values the **engine** cannot express.

### PD Disaggregation Deployments (`placement.pd`)

```json
{"placement": {"pd": {
  "mode": "vllm-nixl-ucx",
  "roles": {
    "prefill": {"tp": 1, "units": [{"node_uuid": "n1", "gpus": [0]}]},
    "decode":  {"tp": 2, "pp": 1, "units": [{"node_uuid": "n2", "followers": [{"node_uuid": "n3"}]}]}
  },
  "kv_load_failure": "fail",
  "fallback": "decode"
}}}
```

- `mode`: use a mode from the engine profile’s `pd_modes`. See [PD disaggregation](../how-to/pd-disaggregation.md) for the modes. Existing clients can still send legacy IDs. All unknown fields are rejected.
- Each `unit` is a replica; `gpus` can be omitted. `followers` makes the replica span multiple nodes (ranks 1…N), in which case the role must specify `tp`.
  For each rank, the GPU count is `tp × pp` divided by the number of ranks.
- Allowed values and defaults for `fallback` and `kv_load_failure` depend on the mode: for `vllm-nixl-ucx`, `vllm-ascend-mooncake-hccl`, and `vllm-mooncake`, `fallback`
  is `decode` (default) or `fail`, and `kv_load_failure` is `fail` (default) or `recompute`. For `sglang-nvidia-nixl-ucx`, `sglang-hygon-mooncake-rdma`, `sglang-nvidia-mooncake-rdma`, `sglang-ppu-mooncake-ipc`, `sglang-ppu-mooncake-rdma`, and
  `vllm-ppu-mooncake-rdma`, `fallback` only accepts `fail`, and there is no `kv_load_failure`. Values disallowed by the mode return `PD_FALLBACK_INVALID` /
  `PD_KV_LOAD_FAILURE_INVALID`. For `PD_FALLBACK_INVALID`, `params` includes `mode`, `value`, and `allowed` (a comma-separated string of allowed values).
- In `GET /api/v1/engines`, each engine's `pd_modes[]` provides these rules: `name`, `vendors`, `roles`, `scalable_to_zero` (roles that can scale to 0
  while running), `tp_rule`, `max_units_per_role`, `fallbacks`, `kv_load_failures` (the first entry is the default), and `unverified`.
- Specifying it together with `nnodes`, `node_uuids`, or `replicas > 1` returns `PD_SHAPE_CONFLICT`. For automatic placement, use `placement_mode: "auto"` with units that omit `node_uuid` (see [Automatically Placed Multi-Node and PD Deployments](#自动放置多机与-pd-部署)).
- When the image explicitly lacks support for the selected same-host IPC mode, evaluation returns `PD_IMAGE_UNSUPPORTED` on `errors[].field` = `image` with parameters `image` and `mode`. Creating a deployment or switching to an unsupported image during an edit returns the same HTTP 400 error. The saved deployment is unchanged.
- In the evaluation response, `errors[].field` is `placement.pd.mode` for `PD_SPEC_MODE_MISMATCH`, `PD_MODE_UNKNOWN`, and `PD_MODE_ENGINE_MISMATCH`.
  The field for `PD_FALLBACK_INVALID` is `placement.pd.fallback`. Number and GPU validation errors use the path in `params.field`,
  for example `placement.pd.roles.prefill.units[0].gpus[0]`. Other PD validation errors without a specific field use `placement.pd`.
- When the deployment is sleepable (`sleepable`) and KV uses the host RDMA network through UCX, creation and evaluation return
  `PD_SLEEP_RDMA_UNSUPPORTED` (`params`: `mode`, `network`).
  When a node of a **manually named** placement has a kernel that hangs UCX (the node's `ucx_netlink_hang` above) and the mode moves the KV over UCX (automatic placement simply skips such nodes): nothing is refused and create proceeds, while evaluate warns: `PD_UCX_NETLINK_HANG` on an Ethernet parameter network (the management network
  included; the engine will likely never finish starting until IPv6 is off), the softer `PD_UCX_NETLINK_HANG_RDMA` on a host RDMA network.
  Both carry the same `params`: `mode`, `network`, `nodes` (`[{node_uuid, node_name, kernel}]`, only the affected nodes), `names` (their names, comma-separated),
  `fixes` (`[{code, commands[]}]`, the same as the node's `fixes`) and `fix` (the first fix command).
- The `pd` field in deployment details contains `mode`, `fallback`, `kv_load_failure`, `state` (`not_ready|partial|running`), `short`,
  and `roles[]` (`role`, `tp`, `pp`, `desired`, `ready`, `may_be_empty` (the mode allows this role to be empty, meaning it can sleep independently), and `units[]`, including `followers[]`). Instances carry `role`.
  Each unit also has `failed_attempts`, `last_failure`, `last_runtime_failure` (the newest failure's structured reason, the shape of an instance's `runtime_failure`; `last_failure` is its English fallback), and `retry_exhausted` (the controller has given up rebuilding it; use the retry endpoint above to retry).
- The `POST /api/v1/evaluate` response also includes `pd.roles[].units[]`: placement, addresses, GPU memory breakdown, and commands for each replica's leader and its `followers[]`.

## Benchmarks

| Method | Path | Description | Authentication |
|---|---|---|---|
| GET | `/api/v1/benchmarks` | List benchmark tasks, newest first, always as the paged structure `{items,page,page_size,total}`: without `page` and `page_size` it is page 1 of 50 per page (`page_size` is 1–200), `total` counts every task the filter matches, and reading the whole history means reading it page by page. `state` is one of the statuses in the benchmark dictionary's `statuses`; separate several values with commas; an invalid value returns 400 `LIST_FILTER_INVALID` and invalid page parameters return 400 `LIST_PAGE_INVALID`; `q` is not supported and also returns 400 `LIST_FILTER_INVALID`. List items do not include `points`. Queueing, admission and the actions a run allows are described in [Benchmark conflicts and the queue](#评测冲突与排队) | JWT |
| GET | `/api/v1/benchmarks/meta` | Benchmark dictionary (dataset/metric metadata); also `queue_max_wait_s` (the longest a run may wait in the queue on this site, in seconds) and `conflict_kinds` (the kinds of conflict, with a name and description per language); `statuses` includes `queued`; `server_origin_only: true` when the caller may start benchmarks from the server only | JWT |
| POST | `/api/v1/benchmarks` | Create a benchmark task; the optional `priority_class` is the request priority class every request asks the gateway for (not case-sensitive), allowed only for a managed deployment measured from the server, otherwise 400 `BENCHMARK_PRIORITY_CLASS_GATEWAY`, 400 `PRIORITY_CLASS_NOT_FOUND` for a class that does not exist and 403 when the caller is not an administrator; the task object returns it (omitted when none), and the per-request detail's `priority_class` is the class the gateway ran the request at; when `tokenizer_ref` names a file, a run sent from the server takes only the `artifact://` reference `tokenizers/import` answered (fetched from a cluster member that holds it when this member does not have the file yet) or an uploaded file already in this server's benchmark artifact directory, and a run sent from a node only an absolute path on that node, otherwise 400 `BENCHMARK_TOKENIZER_NOT_MANAGED`; an `artifact://` reference for a run sent from a node answers 400 `BENCHMARK_TOKENIZER_NOT_ON_NODE` (parameter `tokenizer_ref` for both); a `search` without `request_rates` (concurrency load) that sets `burstiness`, `max_in_flight` or `point_duration_s`, which only arrival-rate load reads, returns 400 `BENCHMARK_LOAD_FIELD_NOT_APPLICABLE` (parameters `field`, `load_model`) and writes nothing; a conflict with a run not yet finished is handled by `conflict_policy`, see [Benchmark conflicts and the queue](#评测冲突与排队); accounts outside the default tenant send load from the server only, see [Load origin](#发压位置) | JWT |
| POST | `/api/v1/benchmarks/probe` | Probe an external benchmark target (connectivity/authentication), sent from the node `node_uuid` names; for accounts outside the default tenant the server sends it, see [Load origin](#发压位置) | JWT |
| POST | `/api/v1/benchmarks/models` | List models available for benchmarking; read by the server when `node_uuid` is `server`, `auto` or absent, see [Load origin](#发压位置) | JWT |
| POST | `/api/v1/benchmarks/datasets/import` | Import a benchmark dataset (JSONL, up to 5 MiB). Each line may be plain text, `{"prompt":...}`, a messages array or `{"messages":...}`, and is answered in the messages format; the dataset it returns goes into a benchmark create's `dataset` as it is (a create takes up to 15 MiB). An answer that would exceed 15 MiB less 256 KiB is not returned: 400 `BENCHMARK_DATASET_TOO_LARGE` (`params.bytes` the converted size, `limit` the limit, `samples` the sample count), so a dataset that imports always creates | JWT |
| POST | `/api/v1/benchmarks/tokenizers/import` | Import a benchmark tokenizer (a `tokenizer.json` or a tiktoken vocabulary, at most 20 MiB); it is stored under a name derived from its content and the answer is `{"tokenizer_ref":"artifact://<name>","name":"<name>"}`, the same content getting the same name | JWT |
| GET | `/api/v1/benchmarks/{id}` | Benchmark task details | JWT |
| GET | `/api/v1/benchmarks/{id}/curve` | Benchmark load curve data | JWT |
| GET | `/api/v1/benchmarks/{id}/report` | Download the benchmark report | JWT |
| DELETE | `/api/v1/benchmarks/{id}` | Delete a benchmark task; a run that is queued, waiting to start or running returns 409 `BENCHMARK_ACTIVE`, cancel it first | JWT |
| GET | `/api/v1/benchmarks/{id}/points/{seq}/detail` | Download detailed data for a load point (a whole gzip JSONL stream); 404 when the point has no detail or its detail is not a whole gzip stream | JWT |
| GET | `/api/v1/benchmarks/{id}/points/{seq}/timeline` | Read a point request timeline (bounded, redacted timings and request identities); `status` is `complete`, `disabled`, `unavailable`, `truncated` or `incomplete` (the evaluation ended without whole detail) | JWT |
| POST | `/api/v1/benchmarks/{id}/cancel` | Cancel a benchmark not yet finished; a queued run becomes `canceled` at once and returns 200, with no execution to stop | JWT |

### Load origin

`load_origin` of a create, and `node_uuid` of `probe` and `models`, say where the requests are sent from. Accounts outside the default tenant may only use the server: `auto` and an absent value are taken as `server`; naming a node, or naming a single instance with `instance_uuid` on a create (it is measured only from its own node), answers 403 `BENCHMARK_NODE_ORIGIN_NOT_ALLOWED`. The answer is the same whether or not the node exists, and no node is called.

### Benchmark conflicts and the queue

Two benchmarks conflict when they send load from the same place, measure the same deployment, or measure deployments on the same node (the kinds are in the dictionary's `conflict_kinds`). A create that conflicts with a run not yet finished is handled by the body's `conflict_policy`:

| `conflict_policy` | Behaviour |
|---|---|
| `refuse` (the default when omitted) | 409 `BENCHMARK_RUN_CONFLICT`; `params` carries the oldest run holding it back (`run_id`, `run_name`), the conflict kind `kind`, the number of conflicting runs `count`, and the place it would take if it queued, `queue_position`. Two server-origin benchmarks get 409 `BENCHMARK_SERVER_ACTIVE`, with `run_id`, `run_name` and `queue_position` in `params`. The conflict check reads the open runs of every tenant; when the run holding it back is another tenant's, `params` leaves out `run_id` and `run_name` and keeps the rest |
| `queue` | 202 with `state` `queued`; conflicting runs are admitted in creation order, and the run starts once every run holding it back has ended |
| `start` | Starts at once; the run records the warning `BENCHMARK_CONFLICT_OVERRIDDEN` |

`allow_conflict: true` means `start`. Sending `allow_conflict` together with a `conflict_policy` other than `start` returns 400 `BENCHMARK_CONFLICT_POLICY_AMBIGUOUS`; an unknown value returns 400 `BENCHMARK_PARAMETER_INVALID` (`params.field` is `conflict_policy`).

The queue and lifecycle fields of a benchmark object, all computed by the server:

| Field | Meaning |
|---|---|
| `queue` | Present only while `queued`: `position` (its place among the queued runs it conflicts with; 1 means next), `blockers[]` (for each kind of conflict, the oldest run holding it back: `run_id`, `run_name`, `kind`; a run of another tenant has `run_id` 0 and an empty `run_name`), `expires_at` (if it is still not admitted at this time, it ends) |
| `admitted_at` | When the server admitted it (the server's clock); omitted for a run not admitted yet and for runs from before admission was recorded |
| `queue_wait_ms` | The observed queue wait, `admitted_at − created_at`; `null` for a run not admitted yet or from before admission was recorded, meaning unknown rather than 0 |
| `can_cancel`, `can_delete` | Whether the run can be canceled, or deleted, now |
| `ended` | Whether the run has finished (`done`, `failed` or `canceled`); its points and verdict no longer change |

A queued run's target is checked again at admission. When its deployment, measured instance or load-origin node was deleted, the run fails with `BENCHMARK_TARGET_GONE` (`params.what` is `deployment`, `instance` or `node`, `params.id` its identifier); a node that is only offline is not deleted. For a run that loads through the gateway (a managed instance with the server as load origin), admission also checks the gateway credential stored at creation: when the gateway would refuse it now, the run fails with `BENCHMARK_CREDENTIAL_EXPIRED`, and `params.reason` says why: `token_expired` (the session token expired), `token_invalid` (the session token does not verify), `session_ended` (the sign-in session was signed out, timed out, or ended by disabling or locking the account), `platform_token_invalid` (the platform token expired or was deleted), `account_disabled` (the account is disabled) or `account_locked` (the account is locked). When the credential cannot be checked for the moment, the run stays queued and is checked again next round. When the tenant is disabled, every queued run (through the gateway or not) fails at admission with `BENCHMARK_CREDENTIAL_EXPIRED` and `params.reason` `tenant_disabled`; when the tenant's state cannot be read for the moment, the run stays queued. The target snapshot is retaken at admission into `target_snapshot`, and when the image, launch arguments, resource limits or cards differ from creation the run records the warning `BENCHMARK_TARGET_CHANGED_WHILE_QUEUED`. A run that waits longer than `max_wait_s` of the site setting `benchmark_queue` (86400 by default, 60 to 604800) becomes `canceled` with the code `BENCHMARK_QUEUE_EXPIRED` (`params.waited_s`), and `failure` carries the code and params; a run canceled by a user has no `failure`. Server-origin benchmarks are executed by the leader; when the server executing one stops (a restart or a leader change) the run fails with `BENCHMARK_SERVER_RESTARTED`, keeping the points it completed.

## Profiles / GPUs (Estimation Calibration and GPU Inventory)

| Method | Path | Description | Authentication |
|---|---|---|---|
| GET | `/api/v1/gpus` | Cluster GPU inventory and latest metrics, from a snapshot at most 20 seconds old; after an instance, deployment or node change (a card's health, a stopped card, a node going on or offline) it is rebuilt once the 2-second refresh floor has passed. Supports `page`/`page_size`, `q`, `node`, `vendor`, and `model`. `allocation_state` is `available/partial/allocated/unusable/unknown`, distinct from health level. `q` matches substrings of node names/UUIDs, GPU model names, GPU UUIDs, and PCIe addresses; the other filters accept comma-separated values. For `unusable` reasons, see `schedulable/health_status/ownership/foreign_processes/runtime_refusal`. `sort` is `node/model/vendor/allocation_state/occupants/utilization/memory/temperature/power/fan/bdf/numa`; paginated results include the full `overview` and `facets`. See [GPU Filters and Allocation States](#gpu-筛选与分配状态) | JWT |
| GET | `/api/v1/dgpus` | dGPU instance inventory | JWT |

### GPU Filters and Allocation States

Without pagination parameters, all results are returned. With `page` or `page_size`, the response is `{items,page,page_size,total,overview,facets}`.
`overview` and `facets{nodes[{uuid,name}],models,vendors}` cover all GPUs and are unaffected by filters.

- `q`: a substring of a node name/UUID, GPU model name, GPU UUID, or PCIe address.
- `node` (node UUID), `vendor`, `model`, and `allocation_state`: multiple values are comma-separated.
- `sort`: `node`, `model`, `vendor`, `allocation_state`, `occupants`, `utilization`, `memory`, `temperature`, `power`, `fan`, `bdf`, or `numa`; entries without readings sort first.

`allocation_state` indicates a GPU's allocation state and must not be treated as a health level:

- `available`, `partial`, `allocated`: distinguished by occupancy.
- `unusable`: accepts no tasks at all; see the GPU's `schedulable`, `health_status`, `ownership`, `foreign_processes`, and `runtime_refusal` for reasons.
- `unknown`: the node is offline, and readings are from its last report. `available_bytes` is 0, and the GPU is excluded from the allocatable count. Existing allocations and hardware health information are retained.

Memory is booked as `allocated_bytes` (held by awake instances), `sleeping_bytes` (the residue sleeping instances keep), `foreign_bytes` (the memory of processes outside the platform that is counted; 0 when their memory is not known) and `available_bytes` (still allocatable). When the four add up to less than `memory_total_bytes`, the difference is memory withheld for another reason: on a card of an online node it is the headroom kept beside processes outside the platform (the deployment policy's `foreign_headroom_pct` and `foreign_headroom_min_bytes`; no difference when both are 0), and the whole card when the outside processes' memory is not known or the node is offline.

`overview.health` counts GPUs by health level: `ok`, `warning`, and `error`. GPUs with warnings may still serve workloads; GPUs passed through or occupied by processes outside the platform may also have health `ok`.
States refresh with the 20-second snapshot.

## API Keys (Gateway Keys)

New inference tokens belong to the signed-in user; the request body cannot choose their owner. Non-administrators can list, change the call scope of, or revoke only their own tokens. Administrators retain management access to every token. The list carries the recorded owner in `user_id`; `0` explicitly identifies a historical token without a recorded user and is not automatically assigned to an administrator.

Historical tokens retain their existing inference scope and can read only the historical zero-user batch resources created by that same token. To replace one, use the existing creation operation for a personal token, then have an administrator explicitly revoke the old token. Reissuing does not transfer its old batches; administrators can still manage them in the console. Deployment scope restricts inference execution; batch history visibility follows [user ownership](../how-to/batch-api.md#范围与限制).

| Method | Path | Description | Authentication |
|---|---|---|---|
| GET | `/api/v1/apikeys` | Role-aware API key list: administrators see every key of their tenant, other users only their own. A key of another tenant does not exist for any of these routes: its prefix returns 404. Each item includes a read-only numeric `id` for usage filters and never a secret or hash. Includes revoked keys. Revoked keys include `revoked_at` (UTC time); active keys omit this field. When `all_deployments` is true, the key can call every model service; when false, it can call only the deployments in `deployments` (`[{id,name,served_name}]`). If all of those deployments are deleted, the list is empty and the key can call nothing. `priority` is the key's request priority binding `{class, ceiling, policy}`: an empty `class` means the default class, an empty `ceiling` caps at the key's own class, and `policy` is `within_ceiling` (the default), `fixed` or `down_only`; see [Request Priority](../explanation/request-priority.md) | JWT |
| POST | `/api/v1/apikeys` | Create an API key. `name` must not be empty after trimming leading and trailing whitespace; otherwise, returns 400 `API_KEY_NAME_REQUIRED`. The plaintext value is returned only once, in the creation response. Optional `all_deployments` and `deployment_ids` limit which deployments the key can call: when `all_deployments` is omitted, an empty `deployment_ids` means all deployments and a non-empty one means only those. Contradictory values (true with IDs, or false without) return 400 `API_KEY_SCOPE_INVALID`; deployments that do not exist, another tenant's included, return 400 `API_KEY_DEPLOYMENT_UNKNOWN` (`params.ids`). An optional `priority` (shaped like the list item's) also binds the request priority; the classes are platform data, so only an administrator of the default tenant may send it, and another user gets 403 (a member `ADMINISTRATOR_REQUIRED`, an account outside the default tenant `ACTION_NOT_ALLOWED`). An unknown class returns 400 `PRIORITY_CLASS_INVALID` and an unknown policy 400 `PRIORITY_POLICY_INVALID`, and no key is created | JWT |
| PUT | `/api/v1/apikeys/{prefix}/scope` | Change which deployments an active key can call, `{"all_deployments":bool,"deployment_ids":[...]}`. `all_deployments` is required; validation is the same as on creation. Returns the updated key (same shape as a list item). Takes effect from the next request; an unknown or revoked prefix returns 404 `API_KEY_NOT_FOUND` | JWT |
| PUT | `/api/v1/apikeys/{prefix}/priority` | Bind an active key's request priority, `{"class":"gold","ceiling":"","policy":"fixed"}` (shaped like the list item's `priority`). Administrators of the default tenant only; other users get 403, as on creation. A policy outside `ceiling_policies` drops `ceiling`; a ceiling below the key's own class (the default class when it binds none) returns 400 `PRIORITY_CLASS_INVALID`. Returns the updated key. Takes effect from the next request; an unknown class returns 400 `PRIORITY_CLASS_INVALID`, an unknown policy 400 `PRIORITY_POLICY_INVALID`, and an unknown or revoked prefix 404 `API_KEY_NOT_FOUND` | JWT (administrator) |
| DELETE | `/api/v1/apikeys/{prefix}` | Revoke an API key using the listed 12-character `prefix` (the first 12 characters of the full key, not the full secret). New requests after revocation completes can no longer authenticate with that key, but the record remains to identify historical usage; the prefix is not reused. Success returns `{"status":"revoked"}`. An unknown prefix returns 404 `API_KEY_NOT_FOUND`; revoking an already revoked prefix again returns 200 without changing its original `revoked_at`. After all keys are revoked the gateway does **not** fall back to anonymous access: `/v1` still requires a key and refuses every request until another key is created or an administrator turns on the `inference_open_access` security setting (see [Gateway Authentication](openai-gateway.md#认证)) | JWT |

## Priority Classes (Request Priority)

A priority class decides the priority the gateway gives a request; see [Request Priority](../explanation/request-priority.md).

| Method | Path | Description | Authentication |
|---|---|---|---|
| GET | `/api/v1/priority-classes` | The classes, largest value first: `items[]` (`name`, `display_name`, `description`, `value`, `builtin`, `default`, `deletable` (whether it can be deleted: not built in, not the default, and bound to no unrevoked key), `created_at`), with `min_value`/`max_value` (the value range, -100 to 100), `policies` (the policies a key may take, which the console shows as given), `default_policy` and `ceiling_policies` (the policies that have a ceiling) | JWT |
| POST | `/api/v1/priority-classes` | Create a class `{"name":"gold","display_name":"Gold","description":"","value":30}`. `name` takes lowercase letters, digits and hyphens, starts with a letter and has at most 32 characters, and `value` is required and within range; otherwise 400 `PRIORITY_CLASS_INVALID` (`params.field`). A duplicate name returns 409 `PRIORITY_CLASS_EXISTS`. Returns 201 with the new class | JWT (administrator) |
| PUT | `/api/v1/priority-classes/{name}` | Change `display_name`, `description` or `value` (omitted fields stay). Changing a built-in class's value returns 409 `PRIORITY_CLASS_BUILTIN`; an unknown class 404 `PRIORITY_CLASS_NOT_FOUND` | JWT (administrator) |
| DELETE | `/api/v1/priority-classes/{name}` | Delete a class; 204 on success. A built-in class returns 409 `PRIORITY_CLASS_BUILTIN`, the default class, one an active key is bound to (as its class or ceiling) or one a batch or evaluation that has not finished uses 409 `PRIORITY_CLASS_IN_USE` (`is_default`, `api_key_count`, `batch_count`, `benchmark_count`), an unknown class 404 `PRIORITY_CLASS_NOT_FOUND` | JWT (administrator) |
| PUT | `/api/v1/priority-classes/{name}/default` | Make the class the default (used by keys bound to no class, the playground and requests without a key); returns the whole list. An unknown class returns 404 `PRIORITY_CLASS_NOT_FOUND` | JWT (administrator) |

## Count limits

An extension compiled into the server can push count limits per tenant (pushed table `count_limits`, [ADR 0102](../adr/0102-count-limits-and-resource-scope.md)): how many cards (optionally of one GPU model), how many MiB of GPU memory and how many deployments a tenant may hold. The core counts the usage itself: creating, cloning, scaling up and starting a deployment, and an edit that starts one or adds replicas, past a limit are answered 409 `LIMIT_EXCEEDED` (`params`: `dimension`, `level`, `limit`, `used`, `asked`, plus `gpu_model` for a per-model limit and `notice` when the pusher attached one), and a replica launch past a limit waits with the scheduler reason `count_limit_reached`; lowering a limit never stops running instances. Without limits none of this appears.

| Method | Path | Description | Auth |
|---|---|---|---|
| GET | `/api/v1/limits` | Each limit of the caller's tenant: `limits[]` (`dimension`: `cards`, `gpu_memory_mib` or `deployments`; `gpu_model` (only on a per-model `cards` limit); `level` (always `tenant` today); `limit`; `used` (including launches let through that no read has seen yet); `available` (how much more may be asked, 0 when over); `over_by` (how far the usage is over a lowered limit, otherwise 0); `notice` (the pusher's notice `code` and `params`, omitted when absent)), sorted by dimension and GPU model; `{"limits":[]}` without limits. While a limit that just came into force has not had its usage counted yet (or counting keeps failing), 503 `COUNT_LIMITS_NOT_READ` with `Retry-After: 1`; limits in force when the server starts are counted before it takes requests. In a control-plane cluster a follower forwards this read to the leader, so it answers from the same count that judges writes and launches. Members, tenant administrators and platform tokens see the same | JWT |

A cards limit lowered below the usage, and a deployments limit:

```json
{"limits":[{"dimension":"cards","level":"tenant","limit":4,"used":5,"available":0,"over_by":1,"notice":{"code":"ACME_SHARE","params":{"plan":"basic"}}},{"dimension":"deployments","level":"tenant","limit":3,"used":1,"available":2,"over_by":0}]}
```

## Platform Tokens (Platform API Tokens)

Platform API tokens replace login sessions when calling management APIs and MCP. They are distinct from the gateway keys above, which are used only for `/v1`. Plaintext tokens start with `gwp_` and appear only once, in the creation response. The server stores only SHA-256 hashes. Each user can view and manage only their own tokens, and can do so only within a login session.

After trimming leading and trailing whitespace, a name must be 1–128 UTF-8 bytes (not characters); otherwise, returns 400 `PLATFORM_TOKEN_NAME_INVALID`.

| Method | Path | Description | Authentication |
|---|---|---|---|
| GET | `/api/v1/platform-tokens` | Current user's tokens: `{items:[{id,name,prefix,scope,created_at,expires_at,last_used_at}], total}`; `last_used_at` updates at most once per minute | JWT (login session) |
| POST | `/api/v1/platform-tokens` | Create a token: `{name, scope?: read\|recoverable\|write, expires_in_days?: 0–3650}` (scope defaults to read; the three are reads, recoverable changes and all operations; 0 days means no expiration), returns 201 `{token, item}`; invalid `scope` returns 400 `PLATFORM_TOKEN_SCOPE_INVALID` | JWT (login session) |
| DELETE | `/api/v1/platform-tokens/{id}` | Revoke (delete) your own token, effective immediately; returns 204. Returns 404 if the token does not exist or belongs to someone else | JWT (login session) |

## Plugins

The management API of installed signed plugin packages (`.gwpkg`); see [Extension Points](../dev/extensions.md#管理接口). These are core routes: never feature-gated, and they work with every plugin down or removed. The AI assistant and MCP cannot read them, and every call writes an audit log record. When the server runs no plugin host, every route answers 503 `PLUGINS_UNAVAILABLE`.

| Method | Path | Description | Authentication |
|---|---|---|---|
| GET | `/api/v1/plugins` | Installed packages: `{items:[{id, version, publisher, trust, enabled, state, message?, since?, restarts, parts, isolation, roles, permissions, approve_hash, previous?, on_demand, pending?, features, actions}], check}`, sorted by `id`; `actions` are the actions the server offers, without `upgrade` on a control-plane cluster member; `check` is the `plugins` diagnostics check, `{id, status, message:{code, params, message}}`, absent with nothing installed; `permissions` is `[{name, risk}]`, sorted by `name`, where `risk` is `low`, `elevated` or `high` as the server classifies it ([Permissions](plugin-protocol.md#权限)) | `JWT(admin)` |
| POST | `/api/v1/plugins/install?approve=<approval>&enable=<bool>` | The request body is the `.gwpkg` itself (`application/octet-stream`). Without `approve`, or with a wrong one, it answers 409 `PLUGIN_APPROVAL_REQUIRED` whose `params` give `id`, `version`, `approve_hash` and the `permissions` and `roles` it covers (comma-separated), plus the diff from the installed version (from nothing on a first install): `from_version`; `permissions_added`/`permissions_removed` (`permission=risk`); an `_added`/`_removed` pair each for `roles`, `capabilities` (`name@version`), `features`, `routes` (`METHOD pattern access`), `host_setup` (`type vendor_id:product_id`) and `devices`; and `ui_mode` and `isolation` (`old->new` only when changed). Every key is present, empty when there is nothing to list. It installs nothing; with the right one it returns `{plugin, previous?, unchanged}`. `enable` defaults to `false`; installing over an enabled version keeps it enabled. On a control-plane cluster it answers 409 `PLUGIN_CLUSTER_UNSUPPORTED` (`params` are `{action:"install", id:""}`) without reading the body, and installs nothing ([ADR 0120](../adr/0120-member-local-data-in-a-cluster.md)'s amendment (2026-12-09)) | Management session, admin |
| POST | `/api/v1/plugins/{id}/enable` | Enable and start the server part, returning the package; a package that no longer verifies answers 409 `PLUGIN_BROKEN` | Management session, admin |
| POST | `/api/v1/plugins/{id}/disable` | Stop it and keep it from starting, returning the package; its pushed tables stay enforced and its grace runs as for a down plugin | Management session, admin |
| POST | `/api/v1/plugins/{id}/restart` | Stop the server part and start it again as a new instance, so its crash history and backoff start afresh; an on-demand package goes back to `idle` until its next call. Returns the package; a disabled package answers 409 `PLUGIN_DISABLED{id}`, one that no longer verifies or is revoked 409 `PLUGIN_BROKEN`, one without a server part 422 `PLUGIN_UNAVAILABLE` | Management session, admin |
| POST | `/api/v1/plugins/{id}/upgrade?approve=<approval>` | The request body is the new version's `.gwpkg`. Without `approve`, or with a wrong one, it answers 409 `PLUGIN_APPROVAL_REQUIRED` with the install's `params` plus the diff from the installed version: `from_version`, `permissions_added`/`_removed` (`permission=risk`), an `_added`/`_removed` pair for each of roles, capabilities, features, routes, host setup and devices, and `ui_mode` and `isolation` (`old->new` when changed); nothing changes. An unchanged approval hash needs no `approve` when the site sets `plugins.policy.auto_approve_unchanged`. Once approved it stops the old version, snapshots the data and starts the new one, and answers `{plugin, previous, auto_approved, unchanged}` once the new version has stayed up for 60 seconds; otherwise it rolls back automatically and answers 422 `PLUGIN_UPGRADE_ROLLED_BACK{id, version, previous, cause_code}` (`cause_code` is the failure's code, `PLUGIN_UPGRADE_CANCELLED` when a disable, an uninstall or the server's stop ended the gate early). It answers synchronously, in up to about 80 seconds. On a control-plane cluster it answers 409 `PLUGIN_CLUSTER_UNSUPPORTED{action:"upgrade", id}` without reading the body, and changes nothing | Management session, admin |
| POST | `/api/v1/plugins/{id}/rollback?restore_state=<bool>` | Go back to the previous version (the list's `previous`) and start it when enabled, returning the package. `restore_state=true` also restores that version's data and data marker from its snapshot | Management session, admin |
| DELETE | `/api/v1/plugins/{id}?purge=<bool>&confirm=<impact digest>` | Stop and uninstall, delete everything it pushed and reapply the holds; returns 204. `purge=true` also moves its data directory (snapshots included) to `.trash/` and deletes its data marker. `confirm` must be the `confirm` of the uninstall impact now (`GET …/impact`): without it, with a wrong one, or when the impact changed after the preview (the plugin pushed again, another version was installed), it answers 409 `PLUGIN_UNINSTALL_CONFIRM_REQUIRED` with `params` `{id, confirm, held_nodes, users_affected, caps_lifted, features_locked, banners, overrides}` (counts apart from `id` and `confirm`) and the body also carries `impact` (as `GET …/impact` answers it); nothing is removed. After an uninstall without purge the package directory and its data stay; uninstalling again with `purge=true` removes them. When this server's leadership term ends while what it pushed is deleted, it answers 500 `CLUSTER_WRITE_OUTCOME_UNKNOWN` with `refused_code` `PLUGIN_STATE_TERM_ENDED`: the plugin may already be stopped or partly removed, so read the plugin list first, then uninstall again on the current leader ([ADR 0147](../adr/0147-one-cluster-refusal-and-console-reconnect.md) decision 2) | Management session, admin |
| GET | `/api/v1/plugins/{id}/impact` | What uninstalling it would change now, read from memory, changing nothing: `{id, version?, confirm, tables:[{kind, entries}], nodes, features, caps, banners, overrides, users_affected}`. `tables` are the tables deleted; `nodes` the ids of the nodes whose hold is released (the nodes only it holds, and the nodes held for capacity when no cap is left; when another cap stays but loosens, the nodes it would free are not counted, and `caps` names that cap); `features` the feature keys that become `locked`; `caps` the fleet caps lifted or loosened (`max_nodes_with_cards`, `max_cards`); `banners` the number of its administrator banners shown now; `overrides` the ids of the overrides removed with it; `users_affected` the users its roles or mappings cover (no table kind of schema 1 has them, so 0); `confirm` is the digest of all this together with each table's generation and digest and the package version. It also answers for a package whose package is gone while its pushed rows remain (an uninstall that failed half way), or whose data directory an uninstall kept | `JWT(admin)` |
| GET | `/api/v1/plugins/{id}/state` | Its part of pushed state, read from memory: `{id, installed, verified, now, down_since?, grace_s, clamp_at?, tables:[{kind, schema, generation, digest, entries, pushed_at, next_step?}], overrides}`. Every instant is on the plugin clock (extclock); `down_since` and `clamp_at` (when its grants narrow) appear only while it is down; `next_step` is when one of the table's timelines next takes a step; `overrides` as in the override list. `installed` is `false` for a package whose package is gone while its rows remain | `JWT(admin)` |
| GET | `/api/v1/plugins/{id}/logs` | An SSE stream: first everything kept (the last 256 supervision events, one `state` frame `{seq, at, state, message?, truncated?}` each; the last 1 MiB of stderr, one `stderr` frame `{offset, text, truncated?}`), then each new event or output as it comes. `truncated` says that something before it was dropped. The stream ends when the login ends or loses its administrator role; the assistant cannot read it | Management session, admin |
| GET | `/api/v1/plugins/catalog` | The imported package indexes joined with the installed packages: `{items:[{id, publisher?, installed?, best_version?, min_core_hint?, installable, reason?, refused:[{version, min_core_hint?, message}]}], errors:[{publisher, message}]}`, sorted by `id`. `best_version` is the newest build this server can install; `installable` says it is not installed yet; `refused` are the newer builds this server will not install (such as `PLUGIN_NEEDS_NEWER_CORE`, `PLUGIN_PACKAGE_REVOKED` or `PLUGIN_BELOW_FLOOR`), newest first; with no installable update, `reason` is the refusal of the newest of them; on a control-plane cluster member `installable` is always `false` and `reason` is `PLUGIN_CLUSTER_UNSUPPORTED` (`action` is `install`, or `upgrade` with the `id` for an installed package); `errors` are the indexes that no longer verify and were left out | `JWT(admin)` |
| GET | `/api/v1/metrics/plugins` | The installed plugins' `gpuworks_plugin_*` metrics in the Prometheus text format (`text/plain; version=0.0.4`), for external Prometheus collection, without internal time-series persistence or stored-catalog entries; the metrics are in [Extension Points](../dev/extensions.md#健康横幅诊断检查与指标) | `JWT(admin)` |
| GET | `/api/v1/plugins/overrides` | The overrides in force: `{items:[{id, owner, kind, entry, generation, action, value?, by_user, at, reason}]}`, sorted by `id` | `JWT(admin)` |
| POST | `/api/v1/plugins/overrides` | Body `{owner, kind, entry, action, value?, reason}`: loosen one restriction plugin `owner` pushed; returns 201 with the override. `kind` is `node_holds` (`entry` is a node id in decimal, and `action` can only be `delete`) or `fleet_capacity` (`entry` is `max_nodes_with_cards` or `max_cards`, and `action` is `delete`, or `loosen` with the raised cap in `value`); `reason` is required, at most 1024 bytes. A missing or malformed field answers 400 `FIELD_INVALID`; an override that breaks a rule answers 422 `PLUGIN_OVERRIDE_REJECTED` (`params.rule`: `not_restrict`, `no_entry`, `action`, `not_looser`; `reason` for a reason over 1024 bytes; `superseded` when the plugin pushed that entry again before the override was stored); 500 `CLUSTER_WRITE_OUTCOME_UNKNOWN` with `refused_code` `PLUGIN_STATE_TERM_ENDED` when this server's leadership term ended before the commit: the override may or may not be stored, so read the overrides first and send it again to the current leader only if it is not there ([ADR 0147](../adr/0147-one-cluster-refusal-and-console-reconnect.md) decision 2) | Management session, admin |
| DELETE | `/api/v1/plugins/overrides/{oid}` | Withdraw an override, so the restriction its owner last pushed is enforced again; returns 204, or 404 `PLUGIN_OVERRIDE_NOT_FOUND` when none exists, or 500 `CLUSTER_WRITE_OUTCOME_UNKNOWN` with `refused_code` `PLUGIN_STATE_TERM_ENDED` when this server's leadership term ended before the commit: the override may or may not be withdrawn, so read the overrides first and withdraw it again from the current leader only if it is still there ([ADR 0147](../adr/0147-one-cluster-refusal-and-console-reconnect.md) decision 2) | Management session, admin |

Fields:

- `trust`: `project` (certified by a project root) or `host` (by an issuer `server.yaml` trusts); absent when the package no longer verifies.
- `state`: when the server part cannot run, `disabled`, `installed` (no server part), `broken` (no longer verifies), `revoked` (its build or certificate is revoked) or `needs_host_setup` (enabled, but root has not applied the host steps it declares on this host, or applied other steps; `message` is `PLUGIN_HOST_SETUP_REQUIRED{id, command}`, where `command` is what to run); otherwise the process state `starting`, `running`, `degraded`, `backoff`, `crashloop`, `stopping`, `stopped` or `failed`, and `idle` for an on-demand server part that is not running. `message` is the reason's code and params (such as `PLUGIN_CRASHLOOP`, `PLUGIN_HANDSHAKE_REFUSED` or `PLUGIN_FILE_MISMATCH`; `PLUGIN_MEMORY_EXCEEDED` with `id`, `rss_mib` and `limit_mib` when a plugin without a cgroup of its own was restarted for its memory), absent when nothing needs saying. A request-body stall restarts the plugin with `PLUGIN_STALLED{id, stalled_s}`; see [Extension Points](../dev/extensions.md#监管).
- `since`: when it entered its current process state, absent when not supervised; `restarts`: how many processes were started after the first.
- `parts`: the parts it carries, `server`, `node`, `ui`, `store`; `isolation`: `landlock` or `none`.
- `previous`: the newest unpacked version older than the current one, kept for rollback, absent when there is none; `on_demand`: the server part starts on demand; `pending`: a newer build the imported indexes offer, `{version}`, absent when none does; `features`: the feature keys the package declares, `[{key, availability}]` sorted by `key`, where `availability` is `full`, `read_only` or `locked` now.
- `actions`: the actions available now, computed by the server: `enable`, `disable`, `restart`, `uninstall`, `purge` (an uninstall with `purge=true`), `upgrade` (every installed package) and `rollback` (when there is a `previous`).
- `check`: `message` is the result's code and params; `status` is `fail` (`CHECK_PLUGINS_FAILING`: an enabled package is crashlooping, `failed`, `broken`, revoked or `needs_host_setup`), `warn` (`CHECK_PLUGINS_INCOMPATIBLE`: an enabled package needs a capability this server does not offer) or `pass` (`CHECK_PLUGINS_OK`); `message.params.ids` is the package ids, comma-separated.
- An override's `generation`: the owner's generation of the kind when the override was made; `by_user`: the user id of the administrator who made it; `value`: the raised cap of a `loosen`, absent for a `delete`. When a later push of the owner changes the entry, the override is superseded and deleted, and administrators see the banner `PLUGIN_OVERRIDE_SUPERSEDED` for 24 hours.

The codes of a failed plugin call (`PLUGIN_UNAVAILABLE`, `PLUGIN_BUSY`, `PLUGIN_TIMEOUT`, `PLUGIN_ROUTE_FAILED`) are in [Extension Points](../dev/extensions.md#调用与路由表). `PLUGIN_UNAVAILABLE` refused before the call reaches the plugin answers a retryable 503 (`Retry-After: 5`); a call of any method that fails after the host took a connection, before its request headers were written, answers 500 `CLUSTER_WRITE_OUTCOME_UNKNOWN` with `refused_code` `PLUGIN_UNAVAILABLE`; `PLUGIN_BUSY` answers 503 with `Retry-After: 1`; a plugin's own 503 passes to the client unchanged ([ADR 0147](../adr/0147-one-cluster-refusal-and-console-reconnect.md) decision 2).

The routes installed packages declare are mounted at `/api/v1/x/<id><pattern>`, authenticated by the route's `access` (`admin`, `admin_session`, `member`; `public` is not authenticated and is rate-limited per client address); see [Extension Points](../dev/extensions.md#插件路由). Besides the four codes above (answered 503 with `Retry-After: 5`, 503 with `Retry-After: 1`, 504 and 502): a path not in canonical form 400 `PLUGIN_ROUTE_PATH_INVALID`; a response the server will not pass on (HTML from a route that does not declare `html`, an invalid product error) 502 `PLUGIN_ROUTE_RESPONSE_INVALID{id}`; a body over the route's limit 413 `REQUEST_TOO_LARGE{max_bytes}`; a public route over its rate 429 `TOO_MANY_REQUESTS`; no matching route the core's 404 or 405.

Errors: not installed 404 `PLUGIN_NOT_INSTALLED`; approval needed, a broken package, the same version with other contents (`PLUGIN_VERSION_CONFLICT`), a declared feature key a compiled module or another installed package already provides (`PLUGIN_FEATURE_TAKEN{id, feature, owner}`, checked before approval) a package id matching a compiled module (`PLUGIN_ID_TAKEN{id}`, also checked before approval), plugin data newer than the build (`PLUGIN_STATE_TOO_NEW`), a restart of a disabled package (`PLUGIN_DISABLED`), an uninstall without the right impact digest (`PLUGIN_UNINSTALL_CONFIRM_REQUIRED`), an install of an id being upgraded (`PLUGIN_UPGRADE_IN_PROGRESS{id}`), a rollback without a previous version (`PLUGIN_NO_PREVIOUS_VERSION{id}`) or with `restore_state` and no snapshot of that version (`PLUGIN_SNAPSHOT_MISSING{id, version}`) 409; an upgrade package whose id is not the path's 422 `PLUGIN_UPGRADE_ID_MISMATCH{id, package_id}`; data that could not be snapshot before an upgrade 500 `PLUGIN_SNAPSHOT_FAILED{id}`; installing a package that declares host steps on a platform other than Linux 422 `PLUGIN_HOST_SETUP_UNSUPPORTED{id}`; a package too large 413 `PLUGIN_PACKAGE_TOO_LARGE`; any other refused package 422, with the codes in [Plugin Protocol and Wire Formats](plugin-protocol.md); `enable`, `purge` or `restore_state` not a boolean 400 `FIELD_INVALID`.

The host API that plugin processes call is not under `/api/v1`; its error codes (such as `PLUGIN_ROLE_REQUIRED`, `PLUGIN_HOST_NOT_PERMITTED` and `PLUGIN_HOST_ARGUMENT_INVALID`) are in [Host API clock, readiness, own state and derived keys](plugin-protocol.md#宿主接口的时钟就绪自有状态与派生密钥).

## Providers (Cloud Instance Rental)

| Method | Path | Description | Authentication |
|---|---|---|---|
| GET | `/api/v1/providers/kinds` | Supported cloud provider types, including each provider's credential fields (`credential_fields[].default_value` is an optional creation default for a non-sensitive field; `placeholder` is only a hint), default `server_dial` listening address, `server_dial_supported` (false for AutoDL: Pro instances expose only HTTP ports), `server_dial_auto_port` (true for Vast and RunPod: the driver automatically chooses the listening port and connection address according to the platform's port mappings), and `resources`: what the type connects, `[{type,product?}]`, where `type` is `vm`, `container`, `host`, `kubernetes` or `slurm` and `product` is the vendor's own product name (such as `ECS`, `ACK`, `E-HPC`), instances first, then Kubernetes, then Slurm last; `slurm` appears only for a type whose driver can list the account's HPC clusters (`can_list_hpc_clusters`; Alibaba Cloud's E-HPC), and `kubernetes` likewise follows `can_list_clusters`; `category` is the platform type the type's accounts are filed under (`public_cloud`, `private_cloud`), for a client to group by. The response is `{items,total,categories}`: `categories` are the platform types in the order the console shows them, each `{id,kinds,resources?,kube_cluster?}`, where `kinds` are the `kind`s filed under the type (in the order of `items`); a vendor platform type appears only when some kind is filed under it, and a kind that declares no platform type is filed under `other`; the `kubernetes` and `slurm` items always come last (`kubernetes` first): `kubernetes` has `kube_cluster` true and `resources` `[{type:"kubernetes"}]`, `slurm` has `cluster_kind` `slurm` and `resources` `[{type:"slurm"}]`, and both have `kinds` an empty array, meaning they are added as cluster entries (`POST /kube/clusters`, `POST /slurm/clusters`) rather than as a vendor's account; `states` are the values `GET /providers`'s `state` filter takes, in the order the external platforms page offers them: an account's own states first, then a cluster entry's enrollment states | JWT |
| GET | `/api/v1/providers` | List configured cloud provider accounts; filter by `state` (`valid`, `invalid`, and the cluster entries' enrollment states `active`, `pending`, `stalled`, `revoked`: an account is listed when it is itself in one of the states, or when a cluster entry connected from it is, as the rows of the external platforms page show it) and `category` (`public_cloud`, `private_cloud`), comma-separated values matching any of them, other values return 400 `LIST_FILTER_INVALID`; with `state` the response also has `standalone_entries` (see [Needs attention](#需要关注)); each item's `category` is the platform type its kind connects (`private_cloud` for ZStack Cloud, `public_cloud` for the public cloud vendors), derived from `kind` and not stored separately; `resources` is as in `/providers/kinds`; `instance_count` is the instances found by the last sync (not counting the nodes of managed Kubernetes clusters and the compute nodes of HPC clusters: once connected they are the cluster's nodes, not instances); `node_count` is the compute nodes that joined through the account (the nodes on its instances plus the nodes of its clusters, a machine counted once), the same nodes `GET /nodes?source=provider:<id>` lists; `synced_at` is when the account's instances were last listed successfully (RFC 3339), omitted for an account never synced and left unchanged by a failed sync | JWT |
| POST | `/api/v1/providers` | Add a cloud provider account | JWT |
| GET | `/api/v1/providers/{id}` | Read back for editing: saved endpoint/public_key and non-secret extra fields declared in the dictionary. Does not fill in provider defaults or return secrets. Credential read failures return 500; the list remains available | Login session (platform tokens and AI/MCP cannot read) |
| PUT | `/api/v1/providers/{id}` | Update a cloud provider account | JWT |
| DELETE | `/api/v1/providers/{id}` | Delete a cloud provider account with its instance records and cached Cloud host discovery snapshots in one transaction, rolling back on failure; the instances and clusters in the cloud are not released and the nodes that joined stay; cluster entries connected from it remain, without `source` and with `pool_ids` unchanged, and are treated as clusters connected on their own from then on (`can_apply` and `can_remove` false, `operation_blocked` `no_source`); an account that still has linked nodes or resource leases not confirmed released returns 409 `PROVIDER_IN_USE` (`reason` `linked_nodes` or `unreleased_leases`) | JWT |
| POST | `/api/v1/providers/{id}/sync` | Sync instances under this account: insert/update listed instances and remove records for instances no longer present in the cloud (retain associated nodes and set out-of-band recovery to `stopped`). The returned `count` and `instances` are as in the instance list and exclude the nodes of managed Kubernetes clusters and the compute nodes of HPC clusters. A successful sync records the current time as the account's `synced_at`. Listing failures return 424 and leave instance records and `synced_at` unchanged | JWT |
| POST | `/api/v1/providers/test` | Test credentials that are not saved yet: `{kind, endpoint?, api_key?, public_key?, private_key?, extra?}`. Check results are streamed over SSE one by one, and a failed test still answers 200; see [Provider Connection Test](#云平台连接测试). An unregistered `kind` returns 400 `PROVIDER_KIND_UNKNOWN` (`kind`) | JWT |
| POST | `/api/v1/providers/{id}/test` | Test a saved account. The body is optional; when given it is `{endpoint?, api_key?, public_key?, private_key?, extra?}`, and its non-empty fields replace the saved values for this test only (a secret left blank keeps the saved value, as when updating an account). Nothing is stored and saved secrets are never returned. The response is the same as above; see [Provider Connection Test](#云平台连接测试). An unknown account returns 404 | JWT |
| GET | `/api/v1/providers/{id}/clusters` | Managed Kubernetes clusters under this account, read live from the cloud provider and not stored: `{items:[{external_id,name,region,version,type?,type_label?,state,running,public_api,gpu_pools:[{id,name,gpu_model,gpu_count,nodes,vendor,in_entry}],entry?:{uuid,name},connectable,agent_image_source}],total}`; `connectable` says whether an entry can be made from it: the cluster is running, has GPU node pools, and has no entry yet; `type` is which of the vendor's products the cluster is (`ack_managed`, `ack_dedicated`, `ack_edge`, `ack_lingjun`, `ack_registered`, `doks`) and `type_label` its name in English and Chinese, both absent when the driver cannot tell; a cluster whose Pods run on virtual nodes (ACK Serverless, ACS) has no node an agent can run on and is not listed; `agent_image_source` is the agent image registry an entry made from it defaults to (by region); `entry` is the cluster entry already created from it, and `in_entry` says whether the node pool is already in that entry (the DaemonSet runs on its nodes). Returns 501 if the driver has no cluster capability, and 424 on a cloud provider error | JWT |
| GET | `/api/v1/providers/{id}/hpc-clusters` | HPC clusters (Alibaba Cloud E-HPC) under this account, read from the cloud and not stored. The regions are asked one by one, which takes seconds on cold connections, so the server keeps the last listing in memory (for up to 24 hours) and a request gets it at once, `listed_at` being when it was read; a listing older than 15 seconds is read again behind it (once per account at a time), waited for up to 1 second and answered when it is in by then, otherwise the old one is answered with `refreshing: true` and the console asks again 2 seconds later; with no listing yet the request waits for the read; `?fresh=1` waits for a new read (used after a sync). It sits beside the managed Kubernetes list (`/clusters`) rather than merging into it: they are different cloud products with their own permissions, fields and failures, and one failing does not affect the other. E-HPC is first asked in which regions it is offered (`ehpc:ListRegions`; when the key lacks that permission or the call fails, every region of the account is asked instead), then `ehpc:ListClusters` is read region by region on that region's own E-HPC endpoint only (every page; the answer of another region or of the central endpoint is never borrowed, because the response carries no region and a borrowed cluster would be filed under the region asked), a cluster is listed once, each region succeeding or failing on its own so one does not take the others down: a region without the E-HPC service, or where the account has not activated E-HPC (a code of the `NotActivated`/`NotOpen`/`NotEnabled` family), is skipped and has no clusters; when some regions fail (throttling, a RAM policy that does not allow that region, the network) the clusters of the others are returned with `partial`; only when every region fails does the whole listing fail. `{items:[{external_id,name,region,scheduler,scheduler_version,state,state_tone,vendor_state,running,compute_nodes?,gpu_nodes?,connectable,can_apply,unsupported_reason?,not_connectable_reason?,entry?:{uuid,name}}],total,access,permission?,code?,partial,failed_regions:[{region,code,message,permission?}]}` (by region, then ID): `access` is `ok`, `permission_missing` (no region could be read and all were refused by RAM: `permission` is the missing action `ehpc:ListClusters`, `items` is empty, not an error) or `not_activated` (no region could be read and the account has not activated E-HPC anywhere: `code` is the cloud's own word, `items` is empty); `partial` true means some regions were not read, they are in `failed_regions` (`code` and `message` are the cloud's, `permission` when RAM refused), and clusters in them may be missing from `items`: a cluster with no GPU node yet, or one not synced yet, is listed all the same; `name` is `external_id` when the cloud gave none; `scheduler` is the lower-case scheduler (`slurm`, `pbs`…) and `scheduler_version` the version the cloud reports; `state` is the cluster's state as a stable code (`uninit`, `creating`, `initing`, `pending`, `running`, `exception`, `stopping`, `stopped`, `releasing`, and `unknown` for a word the cloud does not document), which the client words in its language; `state_tone` is the colour meaning of the state (`success`, `info`, `neutral`, `danger`), `vendor_state` the cloud's own word, and `running` that it reports the cluster usable; `compute_nodes` is how many compute nodes the cloud lists in the cluster right now, in any state (creating, running, abnormal; the three `Nodes` counts of E-HPC `ListClusters` added up, from the same live read; absent when the listing carries no count: unknown, not 0), and since the cloud does not say which of them have a GPU it is not a GPU node count; `gpu_nodes` is the cluster's compute nodes with a GPU in the account's last instance sync, given only when there is no `compute_nodes` (a sync can be old, so the live count wins; also absent until a sync has listed the cluster); `connectable` says whether a Slurm entry can be made from it: the cluster runs, its scheduler is Slurm and it has no entry yet; `can_apply` says whether, once made, the platform can run the setup on the Slurm manager node through the cloud account (the driver can run commands on the Slurm manager node; the cluster's region and scheduler come from its nodes in the last sync and, with none, from the listing this response was made from, which reads the cloud once for the whole response, not once per cluster); `unsupported_reason` is why a cluster with no entry cannot be connected at all, for now only `scheduler_not_slurm` (its scheduler is not Slurm), which the client turns into its note instead of comparing schedulers itself (a cluster still being created whose scheduler the cloud has not named yet does not count); `not_connectable_reason` is why a Slurm cluster with no entry cannot be connected yet because of its state: `cluster_starting` (being created or initialized, connectable once it runs), `cluster_pending` (awaiting setup), `cluster_exception` (failed, to be dealt with in the E-HPC console first), `cluster_stopped` (stopped or stopping, to be started in the console first), `cluster_releasing` (being released) or `cluster_state_unknown`; at most one of it and `unsupported_reason` is given, the scheduler's first; `entry` is the Slurm entry already made from it. A driver without the HPC cluster capability answers 501, every region failing (other than by RAM refusal or non-activation) answers 424 | JWT |
| POST | `/api/v1/providers/{id}/instances` | Rent a new instance; cloud provider errors return 424 (501 if unsupported) | JWT |
| GET | `/api/v1/providers/{id}/instances` | List the account's own instances; the nodes of the account's managed Kubernetes clusters (which the cloud also lists as instances) are not included: they join with the cluster, and powering, releasing or resizing them returns 409 `PROVIDER_INSTANCE_IN_CLUSTER`; the compute nodes of the account's HPC clusters (Alibaba Cloud E-HPC) are not included either: they join with the Slurm cluster entry and are listed as clusters by `GET /providers/{id}/hpc-clusters`, and powering, releasing, resizing or installing on one returns 409 `PROVIDER_INSTANCE_IN_HPC_CLUSTER`; `actions` lists what the instance allows now (some of `power_on`, `power_off`, `install`, `delete`), and a client offers exactly those instead of deciding itself | JWT |
| DELETE | `/api/v1/providers/{id}/instances/{externalID}` | Release/delete an instance; remove its record after the cloud provider confirms. Cloud provider errors return 424 (501 if unsupported), leaving the instance record unchanged; a managed cluster node returns 409 `PROVIDER_INSTANCE_IN_CLUSTER` (`cluster`) and an HPC cluster's compute node 409 `PROVIDER_INSTANCE_IN_HPC_CLUSTER` (`cluster`), neither calling the cloud provider | JWT |
| POST | `/api/v1/providers/{id}/instances/{externalID}/power` | Power on/off; cloud provider errors return 424 (501 if unsupported); a managed cluster node returns 409 `PROVIDER_INSTANCE_IN_CLUSTER`, an HPC cluster's compute node 409 `PROVIDER_INSTANCE_IN_HPC_CLUSTER` | JWT |
| POST | `/api/v1/providers/{id}/instances/{externalID}/resize` | Change the instance specification; cloud provider errors return 424 (501 if unsupported); a managed cluster node returns 409 `PROVIDER_INSTANCE_IN_CLUSTER`, an HPC cluster's compute node 409 `PROVIDER_INSTANCE_IN_HPC_CLUSTER` | JWT |
| POST | `/api/v1/providers/{id}/install` | Install the agent on a rented instance; connection parameters are the same as for node creation. If the Pod needs to restart, returns 409 first and modifies it only after explicit permission. See [Cloud Instance Installation and Restart Confirmation](#云实例安装与重启确认); if the instance is a node of a managed Kubernetes cluster, returns 409 `PROVIDER_INSTANCE_IN_CLUSTER` (`cluster`); a compute node of an HPC cluster returns 409 `PROVIDER_INSTANCE_IN_HPC_CLUSTER` (`cluster`; they join with the cluster entry, not one by one) | JWT |

For cloud provider endpoints, any cloud provider API or instance SSH error returns 424 Failed Dependency, with the reason in the `{error}` body. These endpoints do not use 502/504: CDNs and tunnels such as Cloudflare replace origin 502/504 bodies with their own error pages, losing the reason.

### Provider Connection Test

`POST /api/v1/providers/test` and `POST /api/v1/providers/{id}/test` answer with SSE (`Content-Type: text/event-stream`).
A request that is itself wrong (unparseable JSON, an unregistered `kind`, an unknown account) gets an ordinary error before any event is sent. Once the stream starts, the HTTP status is always 200 and the outcome is in the events.

One `check` event is sent as each check finishes, then one `done` event:

```text
event: check
data: {"seq":4,"name":"tcp_connect","status":"failed","duration_ms":12,"code":"PROVIDER_TCP_REFUSED","hint":"tcp_refused"}

event: done
data: {"ok":false,"failed":["tcp_connect"]}
```

- `check`: `{seq, name, status, duration_ms, code?, detail?, hint?}`. `status` is `ok`, `failed` or `skipped`. `code` appears only on `failed` and is a stable error code. `hint` is the key a client picks its guidance text by. The keys of `detail` differ by check (see the table below). The cloud provider's own reply, credentials and the values of proxy variables never appear in an event; the cause of a failure is written to the server log with credential values replaced.
- `done`: `{"ok":true}`; `{"ok":false,"failed":[...]}` when checks failed, with `failed` listing the failed checks in the order they were sent; `{"ok":false,"code":"PROVIDER_TEST_UNAVAILABLE"}` when the test could not run to its end (the saved configuration cannot be read, the driver of that kind is not registered, or the whole test took longer than 2 minutes).
- A client that disconnects cancels the test, and no further events are sent.

Checks run in the order of the table below. When one fails, the checks that depend on it are `skipped` with `hint` `depends_failed`, and `detail.depends` names the check they depend on; the other checks still run.

| `name` | What it checks | `detail` when it passes | `code` when it fails (`hint`; `detail`) |
|---|---|---|---|
| `endpoint_format` | The endpoint is an http(s) address with no user name or query string; left empty, the default address of the kind is used | `scheme`, `host` | `PROVIDER_ENDPOINT_INVALID` (`endpoint_empty`, `endpoint_shape`) |
| `credentials_shape` | Every required credential field of the kind is filled in | `fields` (the number of required fields) | `PROVIDER_CREDENTIAL_MISSING` (`credential_missing`; `field`) |
| `dns_resolve` | The server can resolve the endpoint's host name | `ips`, plus `literal: true` when the endpoint is itself an IP | `PROVIDER_DNS_FAILED` (`dns`; `host`) |
| `tcp_connect` | The server can connect to the endpoint's port | `address`, `rtt_ms` | `PROVIDER_TCP_REFUSED` (`tcp_refused`), `PROVIDER_TCP_UNREACHABLE` (`tcp_unreachable`), `PROVIDER_TCP_TIMEOUT` (`tcp_timeout`) |
| `tls_handshake` | The TLS handshake and certificate verification of an https endpoint | `server_name`, `cert_days_left`; `mode: "plain_http"` for http | `PROVIDER_TLS_FAILED` (`tls`) |
| `proxy_detect` | The proxy environment variables of the server process, and whether requests to the endpoint go through a proxy | `proxy: "none"`, or `proxy: "env"`, `variables` (the names of the variables that are set, sorted) and `used` | `PROVIDER_PROXY_FAILED` (`proxy`): the proxy setting cannot be used |
| `clock_skew` | The `Date` of the endpoint's response is within 5 minutes of the server's clock | `skew_seconds`; `date_header: "absent"` or `"unparseable"` when there is no `Date` or it cannot be parsed | `PROVIDER_CLOCK_SKEW` (`clock_skew`; `skew_seconds`), `PROVIDER_HTTP_UNREACHABLE` (`http`) |
| `auth_request` | One validation request to the cloud provider with these credentials | None; `auth` and `hosts` for ZStack | `PROVIDER_AUTH_FAILED` (`auth`); `ZSTACK_*` error codes for ZStack |

When requests to the endpoint go through a proxy, what the server must reach is the proxy: `dns_resolve` and `tcp_connect` check the proxy's address instead, with `detail` `target: "proxy"` when they pass (`tcp_connect` also has `rtt_ms`) and `PROVIDER_PROXY_FAILED` (`proxy`; `target: "proxy"`) when they fail; `tls_handshake` is `skipped` with `hint` `via_proxy`; when the proxy refuses to connect to the endpoint, `clock_skew` fails with `PROVIDER_PROXY_FAILED`.

For a kind with no endpoint (Alibaba Cloud, whose driver picks addresses by region), `endpoint_format` and `dns_resolve` through `clock_skew` are `skipped` with `hint` `not_applicable`. Such a skip does not hold back later checks, and `auth_request` still runs.

ZStack Cloud has four more checks after `auth_request`, which fail with `ZSTACK_*` error codes:

| `name` | What it checks | `detail` |
|---|---|---|
| `protocol_shape` | Which generation of the GPU query protocol the Cloud speaks | `shape` (`modern`, `intermediate`, `legacy`, `gpu_query`; `unsupported` on failure), `allocation_field` (`present`, `absent`, `unobserved`), `cpu_reservation_config` (`bound`, `unbound`, `unprobed`, `error`); `missing` as well on failure |
| `api_endpoints` | Whether the read-only endpoints the product uses exist | `absent`, `denied`, `gpu_query: "pci_fallback"` (each only when it applies); `missing` or `endpoint` on failure |
| `read_permissions` | Whether the read-only queries the product actually sends are allowed | `queries: "all"`; on failure `denied` (with `hint` `zstack_permission`) or `query` |
| `resource_summary` | The number of resources read | `hosts`, `gpus`, `gpus_free` |

### Cloud Instance Installation and Restart Confirmation

`POST /api/v1/providers/{id}/install` installs the agent on a rented instance. Requirements and error codes for `server_url` are the same as for [node creation](#创建节点的连接参数).

`install_dir` defaults to `/opt/gpuworks` when omitted. An explicit value must be an absolute path beginning with `/` and must not be the root directory; `~` is not expanded. Otherwise, returns 400 `INSTALL_DIR_INVALID` (`dir`) before creating the node. If the specified directory is not writable, installation fails without fallback. The actual installation directory is recorded on the node for out-of-band restarts and reinstallation.

`no_systemd: true` makes the Linux agent use nohup without registering `gpuworks-agent.service`, following the same rules as [SSH Checks and Installation](#ssh-检查与安装).

- Vast and RunPod have `server_dial_auto_port=true`: when using `connect_mode=server_dial` with `server_dial_address` empty, an already mapped TCP port with no listener is selected automatically, and both the listening port and public connection address are saved.
  An explicit `server_dial_listen` takes precedence for port selection, but that port must already be mapped.
- AutoDL has `server_dial_supported=false` and does not support this mode.
- Alibaba Cloud Assistant does not handle `server_dial`; automatic selection uses SSH instead. When Cloud Assistant is online, it adds the platform public key to root's `authorized_keys` before installation through SSH.

When RunPod needs an exposed port or the platform public key, it first returns 409 `INSTANCE_RESTART_REQUIRED`; the Pod has not yet been modified.
`params.need` is `port`, `ssh_key`, or `ssh_key_port`; `agent_dial` may also require the public key to be added.
After confirmation, retry with `allow_instance_restart:true` to modify and restart the Pod. **All ports are renumbered**.
Installation failures return 424 `{error}`, with reasons requiring action, such as SSH login or instance authorization issues.

## Web Terminal

| Method | Path | Description | Authentication |
|---|---|---|---|
| GET | `/api/v1/nodes/{uuid}/terminal` | Open a web terminal session (WS upgrade; host or container target). Clients may send `{"type":"ping"}` keepalives, which the server answers with `{"type":"pong"}` without refreshing the idle timeout. When the session ends the server sends `{"type":"exit","code":…}`; when the shell did not exit by itself it also carries `cause` (`{code, message}`, `message` being the English fallback): `TERMINAL_AGENT_DISCONNECTED` (the connection to the node's agent was cut), `TERMINAL_INPUT_FAILED` (the shell on the node stopped taking input; the connection itself stands), `TERMINAL_ACCESS_ENDED` (the caller's sign-in or terminal permission ended during the session), or `TERMINAL_ACCESS_UNCHECKED` (the server could not re-check the caller's access for a moment; not a refusal); an idle timeout carries `reason`. A connection that closes without an exit is a lost connection to the control plane | Administrator login session (any platform token gets 403 `PLATFORM_TOKEN_NOT_ALLOWED`, a `write` token included) |
| GET | `/api/v1/nodes/{uuid}/terminal/settings` | Terminal capabilities and limits for this node (kill switch, concurrency limit, etc.) | JWT(admin) |
| GET | `/api/v1/terminal/sessions` | Terminal session audit records (metadata only; terminal content is not retained) | JWT(admin) |

## Networks

See [Configure Node Networks](../how-to/configure-networks.md).

| Method | Path | Description | Authentication |
|---|---|---|---|
| GET | `/api/v1/networks` | Network list (including attachments, resolved node count, and count of nodes with notices) and role/type dictionaries (`types`: `host_ethernet` / `host_rdma` / `accelerator_rdma` / `accelerator_hccs` / `accelerator_ub`; `type_roles`: roles each type can serve). The first entry is the management network (`id` 0, `builtin: true`). Its `carried_roles` lists the roles it carries on at least one node, or `[]` if none | JWT |
| POST | `/api/v1/networks` | Create a network (name, role, type, CIDR, and interface name wildcard). Accelerator RDMA, HCCS and UB can serve only the compute role; otherwise, returns `NETWORK_TYPE_ROLE_INVALID` | JWT(admin) |
| GET | `/api/v1/networks/{id}` | Network details: attachments, resolved nodes (interfaces/IPs/HCAs/hints and the nodes' user-defined `labels`), and the latest internal test. `id` 0 is the management network. Its `carried_roles` matches the list entry and each node can include `roles_off`; it cannot be modified, deleted, or attached (returns 404), but internal tests can be started | JWT |
| GET | `/api/v1/networks/{id}/search` | Search a network's resolved nodes (`kind=nodes`) or configured attachment targets (`kind=attachments`). Optional `q` matches a case-insensitive substring. For node searches, repeat `role` or `source` to match any selected value within each field. Role, source and keyword conditions apply together. Returns `{"ids":[...]}` with node UUIDs or attachment IDs as strings. With no keyword or filters, all IDs in the selected set are returned. | JWT |
| PATCH | `/api/v1/nodes/management-roles` | Batch-update management network roles: `{"node_uuids":[...],"allow":[...],"deny":[...]}`. Changes only the listed roles, with all nodes in one transaction; returns `{"updated":N}` (the number of nodes actually changed). Returns 404 `MANAGEMENT_ROLES_NODE_NOT_FOUND` if a node does not exist | JWT(admin) |
| PUT | `/api/v1/nodes/{uuid}/management-roles` | Set the roles that this node's management network does not serve (`{"roles_off":[...]}`); returns the node's network view. Applies only to new instances | JWT(admin) |
| PUT | `/api/v1/networks/{id}` | Modify a network | JWT(admin) |
| DELETE | `/api/v1/networks/{id}` | Delete a network and its attachments and test records (running instances are unaffected) | JWT(admin) |
| POST | `/api/v1/networks/{id}/attachments` | Attach to a node (optionally with interface/IP/HCA overrides) or a node label | JWT(admin) |
| PUT | `/api/v1/networks/{id}/attachments/{attachmentID}` | Modify overrides for a node attachment | JWT(admin) |
| PUT | `/api/v1/networks/{id}/attachments/{attachmentID}/label` | Update the label attachment’s `label_key` and `label_value`, preserving its ID and attachment time. Returns 400 for a direct node attachment, 404 when the attachment is missing or belongs to another network, and 409 when the network already has the requested selector | JWT(admin) |
| DELETE | `/api/v1/networks/{id}/attachments/{attachmentID}` | Remove an attachment | JWT(admin) |
| POST | `/api/v1/networks/{id}/tests/estimate` | Use the same request body without starting a test: returns the resolved node count and node-pair count. Card tests also return `card` (`rounds`, `probes`, maximum duration `seconds`, and limit `max_seconds`). Requests that would be rejected when starting a test are rejected here with the same errors | JWT(admin) |
| POST | `/api/v1/networks/{id}/tests` | Start an internal test (`kind`: tcp / rdma_tool / card_ping / card_matrix; rdma_tool requires a host RDMA network, while card_ping (pings between accelerator cards with matching indices) and card_matrix (a matrix of all cards) require an accelerator network. UB uses `-ub_ping` with the two facing EIDs. HCCS card tests use `hccn_tool -hccs_ping`; RoCE card tests use `-ping`. Returns `NETWORK_TEST_TOO_LONG` if rounds × 3 seconds exceeds 10 minutes. `scope`: all / nodes / label; `id` 0 tests the management network and supports only tcp). Returns 202 and a run record (`node_uuids` lists the tested nodes, fixed when the test starts and available during execution even before `pairs` exists). Executed by the controller | JWT(admin) |

In network details, `attachments[].unresolved` is true when the node targeted by a direct attachment is absent from the network’s resolved nodes.

The latest internal test reports failed node pairs in `latest_test.failed_count` and partially passing pairs in `partial_count`. On each pair, `rails[].passed` gives the outcome of each rail. The pair’s `rail_count` and `rail_passed_count` give the total and passing counts (omitted when zero). Card tests count only card pairs that were actually probed. For Host RDMA, `avg_rail_gbps` is the mean of successful rail measurements. Historical runs with only an aggregate have no mean. A passing pair whose measured bandwidth is below one tenth of the fastest valid reading in the run carries `slow: true`.

## Settings / Network Presets

| Method | Path | Description | Authentication |
|---|---|---|---|
| GET | `/api/v1/updates` | Check for updates to the server, image catalog, and template catalog. `refresh=true` forces a new check; without a forced check, `auto_check=false` reads only the previous result. Returns `update_available`; the server also includes `self_upgrade` and `self_upgrade_blocker`. Still returns 200 and `available=false` when no source is available, with `unavailable_reason` set to `unpublished/invalid/unreachable`; it is `no_channel`, and no source is queried, when the edition has no online channel. See [Update Check Results](#更新检查结果) | JWT(admin) |
| POST | `/api/v1/updates/prefetch` | The login page asks the server to start checking for updates in the background: requires no login, always returns an empty 204 response, and reveals no results. Does nothing if a recent check exists (a success within 1 hour or a failure within 5 minutes), a check is already running, automatic checks are disabled, or the edition has no online channel. The number of outbound checks made by the server therefore stays the same regardless of call frequency | None |
| PUT | `/api/v1/updates/channel` | Switch the update channel with `{"channel":"release"\|"nightly"}`: writes `update_channel` to `server.yaml` and takes effect immediately; returns `{channel}`. Returns 409 `UPDATE_CHANNEL_READ_ONLY` if server.yaml does not exist, 400 `UPDATE_CHANNEL_INVALID` for other values, or 409 `UPDATE_NO_CHANNEL` when the edition has no online channel | JWT(admin) |
| PUT | `/api/v1/updates/auto-check` | Enable or disable automatic checks for new versions with `{"enabled":true\|false}`: writes `auto_check_updates` to `server.yaml` (removes the key when enabled) and takes effect immediately; returns `{enabled}`. When disabled, `prefetch` no longer checks for updates or fetches notices. Automatic checks include the installation ID, server version, and agent version distribution; node counts and GPU models are included only when `usage_report` is enabled (see [Configuration](configuration.md#镜像目录与镜像拉取)). Returns 409 `UPDATE_AUTO_CHECK_READ_ONLY` if server.yaml does not exist, or 400 `UPDATE_AUTO_CHECK_INVALID` if the value is missing or null or the body is not valid JSON, and 400 `REQUEST_FIELD_TYPE` (`params.field` `enabled`) if it is not Boolean | JWT(admin) |
| GET | `/api/v1/usage-report` | User Experience Improvement Program status `{enabled, editable, last_day?, last_attempt?: {at, day, ok, error?}, next_due_at?}`: whether you participate (`usage_report` in `server.yaml`), whether you can change participation in the console, the UTC day covered by the most recently delivered report, this process's latest delivery attempt, and the estimated time of the next report ([User Experience Improvement Program](usage-report.md)) | JWT(admin) |
| PUT | `/api/v1/usage-report/enabled` | Join or leave with `{"enabled":true\|false}`: writes `usage_report` to `server.yaml` (removes the key when joining), takes effect immediately, and returns the status. Returns 409 `USAGE_REPORT_READ_ONLY` if server.yaml does not exist, or 400 `USAGE_REPORT_INVALID` if the value is missing or null or the body is not valid JSON, and 400 `REQUEST_FIELD_TYPE` (`params.field` `enabled`) if it is not Boolean | JWT(admin) |
| GET | `/api/v1/usage-report/preview` | Raw content of the next report (`application/json`, identical to the bytes actually sent, without consuming in-process counters). Returns 404 `USAGE_REPORT_UNAVAILABLE` if the server does not participate in the improvement program | JWT(admin) |
| GET | `/api/v1/diagnostics/debug-session` | The current (or last) debug collection `{session, limits}`: `session` is `{id, started_by, started_at, until, max_bytes, deployment_ids, nodes: [{uuid, name, state, reason?}], open, ended?, ended_at?, server_log_bytes, request_bytes, requests}`, `null` before the first; `limits` are the duration and size defaults and bounds. A node's `state` is `collecting`, `skipped` (`reason` `offline` or `unsupported`) or `failed`; `ended` is `deadline`, `size_limit`, `stopped`, `leader_change` (it ended with the leadership term it ran in, when a cluster changes leader) or `server_stopped` (a single server stopped); after a leader change the new leader shows the last session's record, and its files stay on the member that ran it | JWT(admin) |
| POST | `/api/v1/diagnostics/debug-session` | Start a debug collection `{duration_seconds?, max_bytes?, deployment_ids?, node_uuids?}` (omitted values take the defaults, 600 seconds and 10 GiB); returns 201 with the state. A duration outside 60–3600 seconds or a size outside 1 MiB–50 GiB returns 400 `DEBUG_SESSION_INVALID` (`params.field`, `params.max`); an unknown deployment or node 400 `DIAGNOSTICS_SCOPE_UNKNOWN`; a collection already running 409 `DEBUG_SESSION_OPEN`; a server without diagnostics 404 `DIAGNOSTICS_UNAVAILABLE` | JWT(admin) |
| DELETE | `/api/v1/diagnostics/debug-session` | Stop the debug collection and return the state; with none running, returns the last one's state | JWT(admin) |
| GET | `/api/v1/diagnostics/bundles` | The kept diagnostics collections `{bundles, limits, suggested_scope?}`, newest first; `suggested_scope` is returned only with `include=suggested_scope` and is the suggested scope of a new collection `{window_seconds, deployment_ids, failed_deployment_ids, node_uuids}`: the deployments that failed in the last 24 hours, or the active ones when none failed, with the nodes they are on and other recently active nodes; the instances of `deployment_ids` are at most `limits.max_instances` together, and `failed_deployment_ids` names every deployment that failed, those that do not fit included; each is `{id, requested_by, created_at, finished_at?, from, to, deployment_ids, instance_uuids, node_uuids, doctor, state, code?, error?, size_bytes, items: [{id, path, status, code?, params?, message?, evidence?, bytes}]}` with `state` `running`, `ready` or `failed`. A failed collection carries `code` when the reason is known, with `error` as its English text: `DIAGNOSTICS_COLLECTION_TERM_ENDED` (the leadership term it ran in ended, by a leader change or the server stopping, so it was stopped; start a new one), `DIAGNOSTICS_COLLECTION_INTERRUPTED` (the server process that ran it stopped before it finished); a failure without `code` has only its `error` text. Each item is a check: `path` is its place in the archive and `id` the kind of content (`server_log`, `server_host_identity`, `node_agent_log`, `node_dmesg_hardware`, `node_accelerator_links`, `node`, `records`, `summary`, on a control-plane cluster also `member`, `member_file`, `member_index`, `members`, and `server_member`, `server_role_events`, `server_leader_changes`, `server_cluster_status` for what is placed under `server/` when the membership cannot be read, ...); `status` is `pass` (collected whole), `warn` (cut at its size limit, `DIAGNOSTICS_ITEM_TRUNCATED`; with `path` `nodes`, the nodes removed instances were on exceed the bound of 64 and only some were collected), `skip` (not read: node offline `DIAGNOSTICS_NODE_OFFLINE`, or an agent too old for the read `DIAGNOSTICS_AGENT_UNSUPPORTED`) or `fail` (`DIAGNOSTICS_ITEM_READ_FAILED`, `DIAGNOSTICS_ITEM_STAGE_FAILED`, with the read's own error text in `evidence`; a control-plane cluster member that did not give its part is `DIAGNOSTICS_MEMBER_UNAVAILABLE` with `path` `members/<member>` and an `evidence` that starts with `unreachable`, `timeout`, `refused`, `unsupported`, `busy` or `failed`; the collection is still `ready`: a collection with such an item lacks that member's part; `DIAGNOSTICS_ITEM_READ_FAILED` with `path` `members` means this member's cluster membership could not be read and no other member was asked); collections written by an older server still list. On a control-plane cluster each member keeps the collections it made; they are not copied to the others (ADR 0120 decision 3): the list asks every member over the member route and merges the answers, each item with a `member` (the member that keeps it, named by its database address); members that did not answer are listed in `unavailable_members` with `partial: true`, and their collections are not in the list (both are absent when every member answered, and on a single server); when a member's answer cannot hold every item list, its oldest collections carry `items_omitted: true` and an empty `items`, while the archive holds them all | JWT(admin) |
| POST | `/api/v1/diagnostics/bundles` | Start collecting `{from?, to?, deployment_ids?, instance_uuids?, node_uuids?, startup?, doctor?}` (RFC 3339; both omitted is the last 24 hours; `doctor` defaults to `true`; with `startup` set to `true` the server chooses the instances and the omitted time range and nodes to cover the chosen deployments since their startup: from 10 minutes before their oldest present instance was created (the deployment, when it has no instance) until now, 1 hour to 7 days, with the instances removed since (the latest 32 of each deployment) and the nodes that are preparing the image or the models); returns 202 with the collection in `state: "running"`. An invalid window or one over 7 days, or more than 64 nodes or instances, returns 400 `DIAGNOSTICS_BUNDLE_INVALID`; an unknown deployment or node 400 `DIAGNOSTICS_SCOPE_UNKNOWN`; a collection already running 409 `DIAGNOSTICS_BUNDLE_RUNNING`; this server not within a leadership term right now (a leader change in progress, or stopping) 503 `DIAGNOSTICS_COLLECTION_TERM_ENDED`. The collection runs within the leadership term it was asked for in, not the request | JWT(admin) |
| GET | `/api/v1/diagnostics/bundles/{id}` | One collection's state (on a control-plane cluster with `member`; it may be one another member keeps); 404 `DIAGNOSTICS_BUNDLE_NOT_FOUND` when there is none; 503 `DIAGNOSTICS_BUNDLE_MEMBER_UNAVAILABLE` when this member does not keep it and a member did not answer (`params.member` is the member that did not answer, several joined with `, `), worth retrying once it is back | JWT(admin) |
| GET | `/api/v1/diagnostics/bundles/{id}/download` | Download a finished collection (`application/gzip`, `gpuworks-diagnostics-<id>.tar.gz`); on a control-plane cluster a collection another member keeps is streamed from it over the member route; a `read` token is answered `403 PLATFORM_TOKEN_READ_ONLY` (see [Secrets in the Launch Configuration](#启动配置里的密钥)); 404 `DIAGNOSTICS_BUNDLE_NOT_FOUND` when it is missing or not finished; 503 `DIAGNOSTICS_BUNDLE_MEMBER_UNAVAILABLE`, with the same parameters, when the member that keeps it (or may keep it) cannot be reached | JWT(admin) |
| GET | `/api/v1/experience` | Experience mode status `{enabled, ready, port, user, password?, error?}`: whether the experience environment runs, whether its console answers, its port (the console port +10), its account, and its password while it runs; `error` says why it stopped by itself. The environment is a separate process and data directory holding only simulated data. Returns 404 `EXPERIENCE_UNAVAILABLE` on the environment's own console and on a server without a data directory. On a control plane cluster this route and the three experience routes below return 409 `EXPERIENCE_CLUSTER_MEMBER` (`params.reason` `cluster_member`): a cluster does not offer the experience environment | JWT(admin) |
| PUT | `/api/v1/experience/enabled` | Turn the experience environment on or off with `{"enabled":true\|false}`: turning on clears the previous data, generates a new password and starts it (no change if it already runs); turning off stops the process. Returns the status; 400 `EXPERIENCE_INVALID` if the value is missing or null or the body is not valid JSON, 400 `REQUEST_FIELD_TYPE` (`params.field` `enabled`) if it is not Boolean, 409 `EXPERIENCE_PORT_IN_USE` (`params.port`) if another program holds the port, 409 `EXPERIENCE_FAILED` (`params.reason`) if it cannot start for another reason; 409 `EXPERIENCE_CLUSTER_MEMBER` on a cluster | JWT(admin) |
| POST | `/api/v1/experience/reset` | Clears the running environment's data and starts it again, keeping its password; 409 `EXPERIENCE_FAILED` if it is not running, 409 `EXPERIENCE_CLUSTER_MEMBER` on a cluster | JWT(admin) |
| POST | `/api/v1/experience/password` | Generates a new password for the running environment; sessions of the old one end. 409 `EXPERIENCE_FAILED` if it is not running, 409 `EXPERIENCE_CLUSTER_MEMBER` on a cluster | JWT(admin) |
| GET | `/api/v1/notices` | Header notification bell `{notices: [{id, severity, kind, title?, body?, url?, published_at, read}], unread}`: publisher-signed notices applicable to this installation (`kind` is `security` / `release` / `event`; `title`/`body` provide plain text by language). Sorted by urgency, then by time; `read` and `unread` are calculated per caller | JWT |
| POST | `/api/v1/notices/read` | Mark notices as read with `{"ids": [...]}` (1–128 IDs, each ≤64 bytes; otherwise, 400 `NOTICE_IDS_INVALID`). Records only the caller's own read status; repeated marking has no side effects. Returns 204 | JWT |
| GET | `/api/v1/console/manifest` | What the console shell shows beyond its own pages, `{edition, features, nav, banners, actions}`. The server decides every value and the console only renders it; see [Console manifest and extension routes](#控制台清单与扩展路由). A community server returns `{"edition":"community","features":[],"nav":[],"banners":[],"actions":[...]}`, where `actions` is the caller's role ceiling | JWT |
| POST | `/api/v1/updates/server` | Download a release package, back up and replace the server, and restart. On acceptance, returns 202 `{from,to,backup}`; confirms or rolls back on the next startup. See [Server Upgrade Restrictions](#服务端升级限制) | JWT(admin) |
| GET | `/api/v1/updates/server/versions` | Pass the saved `channel` to receive verified server versions, the host platform, Git commits when available, package digests and reasons a version cannot be installed. Records retain publication order; both same-channel and cross-channel lists keep only the current version and newer builds, and list every channel version when the running build is not one the channel published (`server.unpublished_build`). `latest` marks the channel head. A version reports `downgrades_schema: true` when it lacks a migration this server's database has applied (compared one by one when the index lists every migration; an older index that carries only the highest migration number is compared by that number); see [Server Upgrade Restrictions](#服务端升级限制). `reason` says why a version cannot be installed: `installed` (the current version), `arch` (no package for this platform) or `data` (this server's data needs a newer release; installing it is refused with `SERVER_RELEASE_TOO_OLD_FOR_DATA`). | JWT(admin) |
| POST | `/api/v1/updates/server/upload` | Same as above, but the request body is an uploaded release archive (512 MiB limit). Returns 400 `SERVER_UPGRADE_ARCHIVE_INVALID` if it is not a usable release package; returns 400 `SERVER_UPGRADE_CONSOLE_PROTOCOL_TOO_OLD` (`release`, `required`) if the release in it does not speak the console upgrade protocol required (versions predating console upgrades cannot confirm or roll back their own startup, so 1 is required; on a single-member replicated database 2 is required, because the new version completes the replica snapshot at its first start), advising `gpuworks upgrade --archive` instead | JWT(admin) |
| GET | `/api/v1/settings` | Current values of all settings (excluding `telemetry_export` and `branding`, which are read and written only through their dedicated endpoints, and the three internal scheduling fencing keys). When a stored value cannot be read (not JSON, or not of the key's type or outside the key's bounds; left by an older build, a restored backup or a direct database edit), that key's value is replaced by `{"error":{"code":"SETTING_JSON_INVALID","params":{"setting":"<key>"},"message":"…"}}` and the other settings are listed as usual; writing a valid value through `PUT` repairs it (`security` through `PATCH /api/v1/security/settings`) | JWT |
| PUT | `/api/v1/settings/{key}` | Modify a single setting; the three internal keys used for scheduling fencing, `scheduling.generation`, `scheduling.owner`, and `scheduling.confirmation`, cannot be written through this route and return 403 (other `scheduling.*` keys are unaffected); `telemetry_export`, `branding`, and `security` return 400 `SETTING_HAS_OWN_ROUTE` (`security` goes through `PATCH /api/v1/security/settings`, since a whole-object replace would silently clear switches the body does not name). Only administrators can modify `deployment` (pending scheduling timeout, instance startup timeout, and event retention; otherwise, 403 `ADMINISTRATOR_REQUIRED`). The request body overlays the current values and changes only the keys it contains. If the merged values are out of range, returns 400 `FIELD_INVALID` without writing; when the current value cannot be read nothing is written: a lost database connection returns 503, another database error 500. The body must be one JSON value (an empty body is refused too); a key the server reads must also be of that key's type: `orphan_cleanup` and `mcp.enabled` are JSON booleans, `storage_policy` is an object whose `reserve_free_bytes` is not negative, `container_resources` is an object whose `cpu_per_card_millis` and `memory_per_card_bytes` are non-negative whole numbers, `control_plane` is an object with an `id`, `usage_report_last_day` is a string, `official_catalogs` is an object, and `benchmark_queue` is an object whose `max_wait_s` is a whole number from 60 to 604800. Otherwise it returns 400 `SETTING_JSON_INVALID` (`params.setting` is the key) without writing; a valid value is stored without its whitespace | JWT(admin) |
| GET | `/api/v1/security/settings` | Security switches: `playground_preview_network` (whether the playground HTML preview can make network requests; defaults to `false`) and `inference_open_access` (whether `/v1` accepts requests without an API key; defaults to `false`. When on, a request without a key is served anonymously while a request that presents one is still verified; the gateway treats an unreadable setting as off), see [Gateway Authentication](openai-gateway.md#认证); `container_host_access` (whether a deployment's own docker arguments and mounts may take host access; defaults to `false`, and while it is off they are refused, see [Host Access from Inference Containers](security.md#推理容器的宿主访问)); storage read failure returns 500 `SECURITY_SETTINGS_UNAVAILABLE` rather than fabricated defaults | JWT |
| PATCH | `/api/v1/security/settings` | Modify the switches above, changing only fields present in the body; failure to read the current policy returns 500 `SECURITY_SETTINGS_UNAVAILABLE` without writing; success returns the committed policy | admin |
| GET | `/api/v1/branding` | Branding: `product_name`, `console_title`, `login_description`, and `logo` (a base64 `data:` URL, PNG/JPEG/WebP/SVG). All four fields are always present; an empty string uses the built-in default (the client renders default text in the UI language). When the stored branding cannot be read it returns 503 `BRANDING_UNAVAILABLE` (without the cause) rather than empty values, and the login page then uses the default look. No login is required because the login page must display these before login | None |
| PATCH | `/api/v1/branding` | Modify branding, changing only fields present in the body; an empty string restores that field's default. After trimming leading and trailing whitespace, `product_name` allows up to 32 characters, `console_title` up to 64, and `login_description` up to 200 (only this field allows line breaks); control characters are prohibited. The decoded `logo` is limited to 128 KiB. Invalid input returns 400 `FIELD_INVALID` (`field`, `detail`) without writing. When the stored value cannot be read nothing is written: a lost database connection returns 503, another database error 500. Returns all saved values | admin |
| GET | `/api/v1/telemetry/export` | OTLP export configuration and status for gateway traces: `enabled/endpoint/headers/sample_ratio/trace_link`; only header names are returned. `status` includes cumulative `exported/dropped/failed` since server startup, current `queued`, the latest error `last_error`, and the configuration error `setting_error`. See [Trace Export Settings and Status](#trace-导出设置与状态) | JWT |
| PUT | `/api/v1/telemetry/export` | Save the entire configuration and apply it immediately. Unlisted headers are deleted; missing or `null` header values retain their stored values. For fields and errors, see [Trace Export Settings and Status](#trace-导出设置与状态) | JWT(admin) |
| POST | `/api/v1/telemetry/export/test` | Send a test span named `gpuworks test span` using the draft settings in the request body (same as PUT; does not save and does not require `enabled`). Sends only once, without retries: 200 `{ok, trace_id, traces_url, error}`. If `ok=false`, `error` contains the Collector's response or a connection error. Invalid draft settings return the same 400 errors as PUT | JWT(admin) |
| GET | `/api/v1/pull/source-rules` | Source rules in application order: `{id, position, kind, match, endpoints[], allow_upstream, control_plane, note, node_requirements, matched_nodes}`. `kind` is derived from `match`: a value with `http://`/`https://` is a site rule `url` (a model site such as `https://huggingface.co`); otherwise, it is an image rule `image`. `control_plane` makes the control plane also use this rule to resolve addresses when fetching model metadata (available only for site rules) | JWT |
| POST | `/api/v1/pull/source-rules` | Create a source rule. `allow_upstream` is required; `control_plane` defaults to `false`. For a site rule, `match` is the site's root address (without a path), and endpoints are http(s) addresses that can include paths. Invalid rules return 400 `PULL_SETTING_INVALID` (`field`: `match`, `endpoints`, `control_plane`, `note`, `requirements`) | JWT(admin) |
| PUT | `/api/v1/pull/source-rules/{id}` | Replace an entire rule | JWT(admin) |
| PUT | `/api/v1/pull/source-rules/order` | Reorder: `{"ids":[...]}` lists every rule exactly once | JWT(admin) |
| DELETE | `/api/v1/pull/source-rules/{id}` | Delete a rule | JWT(admin) |
| POST | `/api/v1/pull/source-rules/test` | Test a site rule using a draft `{match,endpoints,allow_upstream,node_uuid,repo}` without saving. `repo` defaults to `Qwen/Qwen3-0.6B`; returns the status and elapsed time for each address. See [Source Rule Connectivity Test](#来源规则连通测试) | JWT(admin) |
| GET | `/api/v1/pull/sync-groups` | Sync group list: `{id, name, node_requirements, rate_limit_kib_s, matched_nodes}` | JWT |
| POST | `/api/v1/pull/sync-groups` | Create a sync group (node conditions select members; rate limiting is optional) | JWT(admin) |
| PUT | `/api/v1/pull/sync-groups/{id}` | Replace an entire sync group | JWT(admin) |
| DELETE | `/api/v1/pull/sync-groups/{id}` | Delete a sync group | JWT(admin) |
| GET | `/api/v1/pull/metadata-sources` | `?source=` takes `huggingface` or `modelscope`: addresses the console browser uses to read model metadata, consisting of candidates from site rules with “Used by the management node for model metadata” selected (in order, with the original site last unless the rule disables upstream fallback): `{source, bases[]}`. `bases` is empty if rules prohibit every address for the site. Other `source` values return 400 `FIELD_INVALID` | JWT |
| GET | `/api/v1/pull/proxies` | Proxy entries in matching order (a node uses the first entry that selects it): `{id, position, http_proxy, https_proxy, no_proxy, username, has_password, control_plane, note, node_requirements, matched_nodes}`. Addresses contain no login credentials, and passwords are never returned. `control_plane` routes the control plane's outbound requests through this proxy too (uses the first selected entry) | JWT |
| POST | `/api/v1/pull/proxies` | Create a proxy entry: `{http_proxy, https_proxy, no_proxy, username, password, control_plane, note, node_requirements}`, with at least one proxy address. Use scheme://host:port (`http`/`https`/`socks5`/`socks5h`; defaults to `http` if omitted); including login credentials in the address returns 400. `no_proxy` uses the same syntax as the NO_PROXY environment variable. Passwords are stored encrypted. Invalid input returns 400 `PULL_SETTING_INVALID`. After saving, each online node receives one update containing only the network portion | JWT(admin) |
| PUT | `/api/v1/pull/proxies/{id}` | Replace an entire proxy entry; omit `password` to retain the stored value, or supply an empty string to clear it | JWT(admin) |
| PUT | `/api/v1/pull/proxies/order` | Reorder: `{"ids":[...]}` lists every entry exactly once | JWT(admin) |
| DELETE | `/api/v1/pull/proxies/{id}` | Delete a proxy entry | JWT(admin) |
| GET | `/api/v1/pull/credentials` | Credentials (one entry per host): `{id, host, username, has_secret}`. Image registries use a username and password; model sites use only a token (`username` is empty, and the token is sent as `Authorization: Bearer` for downloads and metadata retrieval). Passwords and tokens are never returned | JWT(admin) |
| POST | `/api/v1/pull/credentials` | Create credentials (`host`, `username`, `secret`), stored encrypted. `host` is normalized to a host without a scheme or path (Docker Hub variants normalize to `docker.io`), with one entry per host | JWT(admin) |
| PUT | `/api/v1/pull/credentials/{id}` | Replace credentials; an empty `secret` retains the stored value | JWT(admin) |
| DELETE | `/api/v1/pull/credentials/{id}` | Delete credentials | JWT(admin) |
| POST | `/api/v1/pull/credentials/{id}/test` | Test credentials from the control plane (through its outbound proxy): credentials with a username log in to an image registry at `/v2/`; token-only credentials are validated with Hugging Face's `GET /api/whoami-v2`. Returns 200 `{ok, message}`; rejection returns 422 `CREDENTIAL_LOGIN_REJECTED` (`host`), and connection failure returns 502 `CREDENTIAL_LOGIN_FAILED` (`host`, `detail`) | JWT(admin) |
| GET | `/api/v1/pull/registry-credentials` | Removed: this route and its `POST`, `PUT/DELETE {id}`, and `POST {id}/test` return 410 `SETTING_REMOVED` (`route` is `/api/v1/pull/credentials`) | JWT(admin) |
| GET | `/api/v1/server/listen` | Server listen addresses: saved `console`/`agent`/`gateway` addresses, currently open `running` sockets, `restart_pending` (saved addresses require a restart to take effect), `config_path`, and `editable`/`overridden` (not editable if the server starts without server.yaml or is overridden by `--addr`) | JWT(admin) |
| PUT | `/api/v1/server/listen` | Save the listen addresses `{console, agent, gateway}` in server.yaml; they take effect after a restart. Returns the same body as GET. Invalid: 400 `SERVER_LISTEN_INVALID`; not an address of this machine: 400 `SERVER_LISTEN_NOT_LOCAL`; the address this request came on would no longer serve the console: 400 `SERVER_LISTEN_LOCKOUT`; no server.yaml or overridden by `--addr`: 409 `SERVER_LISTEN_READ_ONLY`. On a member of a control plane cluster: 409 `SERVER_SETTING_PER_MEMBER` (`setting` is `listen`, `config_path` is this member's server.yaml): the listen addresses are each member's own and the cluster decides which member a request reaches, so edit that member's server.yaml on its host and restart the members one at a time; nothing is changed | JWT(admin) |
| POST | `/api/v1/server/restart` | Have the service manager restart the server: 202 `{"status":"restarting"}`; with no service manager, 409 `SERVER_RESTART_MANUAL` (`command`). On a member of a control plane cluster: 409 `SERVER_SETTING_PER_MEMBER` (`setting` is `restart`, `config_path`): members are restarted one at a time through their own service units; no member is restarted | JWT(admin) |
| GET | `/api/v1/server/template-repository` | Read the template marketplace source, trusted Hub IDs, offline catalog and settings revision. Returns configuration metadata only | JWT(admin) |
| PUT | `/api/v1/server/template-repository` | Select `flitai`, `private` or `offline` with the current `revision`. Send JSON settings or multipart `config` and `catalog` to install a signed offline ZIP. Private repositories use private addresses directly without public fallback | JWT(admin) |
| GET | `/api/v1/server/outbound-policy` | Outbound private-host policy: configured `restrict_private_hosts` (false by default), `allow_private_hosts`, `editable`, and a `revision` based only on policy values; no other configuration fields are returned | JWT(admin) |
| PUT | `/api/v1/server/outbound-policy` | Atomically save the required `restrict_private_hosts`, `allow_private_hosts`, and `revision`, returning the updated policy. Changes persist to server.yaml and apply immediately. Returns 400 `SERVER_OUTBOUND_POLICY_INVALID`, 409 `SERVER_OUTBOUND_POLICY_CONFLICT` / `SERVER_OUTBOUND_POLICY_READ_ONLY`, or 500 `SERVER_OUTBOUND_POLICY_UNAVAILABLE`; unrelated settings and comments are preserved and files that cannot be edited safely are left unchanged | JWT(admin) |
| POST | `/api/v1/server/outbound-policy/check` | Read-only check of the bare hostnames or IP addresses in `{hosts:[]}`. Returns `{items:[{host,status}],total}`, with `allowed`, `needs_allow`, `blocked`, or `unresolved`. Limited to 32 entries, 253 bytes per entry, a 16 KiB body, and 10 seconds total. URLs, ports, CIDRs, and embedded credentials are rejected. Checks DNS and the current outbound policy without connecting to the upstream or writing the allowlist; it does not prove reachability. Invalid requests return 400 `SERVER_OUTBOUND_POLICY_INVALID`. DNS addresses and resolver details are not returned | JWT(admin) |
| GET | `/api/v1/access-address` | Read the platform access address setting (ADR 0153): `url`, 5-second cached itemized `check` result, VIP `holder`, pin count and last-change time, agent `convergence` summary (`known`/`total` and per-state buckets), and Kubernetes/Slurm `entries` | JWT(admin) |
| POST | `/api/v1/access-address/check` | Check `{url}` without saving: runs the 7-step verification (format, DNS lookup, member versions, not a member listener, 3x entry-proof, readiness, holder) and returns `{ok,url,checked_at,holder,items}` | JWT(admin) |
| PUT | `/api/v1/access-address` | Re-runs the 7-step check; returns 409 with itemized results without saving on failure. On pass, saves `access_address` and rewrites Kubernetes/Slurm entry URLs atomically in one transaction (never downgrading `https` entries to `http`) and starts agent convergence | JWT(admin) |
| DELETE | `/api/v1/access-address` | Clear the platform access address setting (204); agents and entries keep their current addresses | JWT(admin) |
| POST | `/api/v1/access-address/retry` | Batch-retry reverted nodes: accepts `{node_uuids}` or `{filter:"reverted",expected_total}` and returns per-node outcomes | JWT(admin) |

Sync-group create and rename require an exact case-sensitive unique name after trimming, up to 64 UTF-8 bytes. Duplicate names return 400 `PULL_SETTING_INVALID` with `params.field=name` and `params.reason=name_duplicate`. Validation errors carry a stable `reason` and arguments such as `max`; English `detail` remains for older clients and diagnostics. Clients localize by reason.

### Update Check Results

`GET /api/v1/updates` queries release sources concurrently and uses the first index whose signature passes verification. Results for the same channel are reused for 1 hour; `refresh=true` checks again immediately.

- `channel`, `channel_editable`: the current channel and whether switching is allowed.
- `has_channel`: whether the server's edition has an online channel. When `false`, no source is queried and nothing is reported, `channel_editable` is `false` and `unavailable_reason` is `no_channel`; the server and both catalogs are updated only by uploading files (or with `gpuworks upgrade --archive` on the host).
- `auto_check`: the automatic check switch. When `false`, returns only the result of the last manual check; if no check has ever run, returns an empty response without `sources` or `unavailable_reason`. A forced refresh still performs a check.
- Source information: the winning source and `{url,ok,latency_ms,error}` for sources that have responded. Slow sources that have not responded are omitted; the UI does not display source details.
- `server`, `image_catalog`, `template_catalog`: each includes `current`, `latest`, and `update_available`. `image_catalog` also has `uploaded: true` when the catalog in force was uploaded by hand, and `update_available` is then always `false`; when the channel's catalog differs from it there is also `replaces_upload: true`, meaning that applying the channel's catalog replaces the upload. Templates also include `compatible`; the server also includes `installable`, `self_upgrade`, `self_upgrade_blocker`, `install_dir` (the installation directory containing `server.yaml`; omitted when there is no such directory), and `upgrade_command` (the whole command that upgrades the server on its host when it cannot upgrade itself but can with the CLI: usually `sudo gpuworks upgrade`, and `sudo <install_dir>/gpuworks upgrade` for `shared_root`; with `--archive <file>` when there is no online channel. It is absent when the server upgrades itself, for `cluster_member`, and for `no_service_manager` with an installation directory, which is put under its service manager first. The console shows and copies it as is, builds no command of its own, and offers none without it), and `supervise_host_command` and `supervise_container_command` (only for `no_service_manager` with an installation directory: the two commands that put it under its service manager, `<install_dir>/gpuworks restart --dir <install_dir>` on its host, and `<install_dir>/gpuworks serve --supervise --config <install_dir>/server.yaml` as a container's start command; they do not depend on the online channel, and the console shows and copies them as is and builds neither itself).
- The optional `image_catalog.current_date` and `image_catalog.latest_date` fields give the catalog date (`YYYY-MM-DD`) recorded at channel import and advertised in the selected channel index, respectively. Absent dates are omitted. These fields are for display only and do not affect `update_available` or replacement of an upload.

The server marks `update_available` only when the channel version is newer. The two catalogs must also differ from the current content and have a release date no earlier than the current build, to avoid marking old catalogs as updates.

`server.unpublished_build: true` means the running build was built for this channel later than the channel's newest version, yet is not in the channel's version list (a branch build or a local build). Build time does not say which of the two is newer: `server.update_available` is then `false`, the console shows "Not a channel release" instead of "Up to date", and each catalog is marked `update_available` whenever it differs from the current content.

When no source is available, the response is still 200 with `available=false`; `unavailable_reason` distinguishes the cases:

- `unpublished`: a source is reachable, but the channel has no index.
- `invalid`: content fails signature verification or parsing, for example, because a login gateway intercepts it.
- `unreachable`: no source responds, for example, due to network, proxy, DNS, timeout, or server errors.
- `no_channel`: the server's edition has no online channel; no source was queried.

### Server Upgrade Restrictions

`POST /api/v1/updates/server` downloads the release package for the current platform, validates it against the signed index, backs up and replaces the server, and restarts. Returns 202 `{from,to,backup}`; confirms or rolls back on the next startup.

Online update checks, version choices and installation requests use the same ordering rule; changing channels does not permit older versions. When both IDs are formal `vX.Y.Z` versions, compare version numbers; otherwise compare build times. Unreadable times retain the original update-check behavior: a different version is treated as an update. The database migration number and list in the signed index are not an online installation requirement; a version choice only reports what they say as a fact (`downgrades_schema`). A release whose schema is older than this server's cannot open this database (startup refuses with "database schema is newer than supported version"); after three failed starts the start guard restores the pre-upgrade snapshot (the database, `server.yaml`, the master key and the previous binary) and records the upgrade as failed. A branch build's database may hold migrations the channel's releases do not, so this is most common when going back from an `unpublished_build` to a channel version. Uploaded packages keep their existing validation and are not subject to this online ordering restriction. A running build the channel did not publish (`server.unpublished_build`) has no order to compare: the version list holds every channel version, an installation request that names a `version` may install any of them, and a request that names none is still refused with the 409 below.

- 400 `SERVER_UPGRADE_CONSOLE_PROTOCOL_TOO_OLD`: the target release does not speak the console upgrade protocol `required` (1 on a SQLite main database, 2 on a single-member replicated database); nothing was changed. Use `gpuworks upgrade --archive` on the host instead.
- 400 `SERVER_UPGRADE_START_PREFLIGHT_FAILED`: the target release speaks protocol 3, but started once as a preflight with this server's start arguments and configuration, it did not get to its start guard (an argument it does not know, a refused configuration, an error while it initialises, and so on). `release` is the target release and `detail` its exit status with the start and the end of its stderr; nothing was changed and the service keeps running.
- 409 `SERVER_UPGRADE_UNAVAILABLE`: self-upgrade is unavailable; `reason` is `no_service_manager`, `not_installed`, `not_installed_binary`, `cluster_member` (a control-plane cluster member is not upgraded from the console), `shared_root` (installed in the agent's shared root `/opt/gpuworks`, see [Install Layout](install-layout.md#控制面装在-agent-共享根目录时); `GET /api/v1/updates` also gives `install_dir` and `upgrade_command`), or `not_writable` (another install directory the service account cannot write).
- 409 `SERVER_ALREADY_AT_RELEASE`: already at the target version; 409 `SERVER_NEWER_THAN_RELEASE`: the target build is not newer than the current version.
- 409 `SERVER_RELEASE_TOO_OLD_FOR_DATA`: a second tenant has existed (the database's `tenancy` marker is at `version` 2 or above) and the target is older than `needs` (v26.12.0): such a release reads no core version marker and would serve every tenant's accounts as one tenant's. Once the database keeps audit events (the `audit` marker is at `version` 1 or above), a target older than v26.12.0 is refused too, however many tenants there are; `marker` is then `audit` and `needs` the first release that knows that marker, also when both markers rule the target out. A build without a version number is judged by its build time: before the commit v26.12.0 was tagged from (2026-11-26) counts as older. Parameters `release`, `needs`, `marker` and `version`; refused before the backup, with nothing changed. When the database's markers cannot be read, these releases are not allowed either (500).
- 404 `UPDATE_NOT_PUBLISHED`: the channel has no package for the current platform.
- 409 `UPDATE_NO_CHANNEL`: the edition has no online channel; upload a release archive or use `gpuworks upgrade --archive` instead. `GET /api/v1/updates/server/versions` returns the same error.
- 502 `UPDATE_DOWNLOAD_FAILED`: no source provides a package matching the size and SHA-256 in the index. `file` identifies the file, and `detail` gives each source's failure reason; the running service is not replaced.

### Trace Export Settings and Status

`GET /api/v1/telemetry/export`

OTLP export settings and runtime status for gateway request traces: `enabled`, `endpoint` (the Collector's OTLP/HTTP address), `headers` (lists only `{name}`; values are never returned), `sample_ratio` (sampling ratio for traces initiated by the gateway, 0..1, defaulting to 1 if never set), and `trace_link` (a link to an external tracing system containing `{trace_id}`; can be empty).

`status`: `active`, `traces_url` (the actual destination address), cumulative `exported`/`dropped` (discarded because the queue is full)/`failed` (rejected or delivery failed) since server startup, `queued`, `last_error` and `last_error_at`, `last_export_at` (Unix milliseconds, or `null` if absent), and `setting_error` (why stored settings cannot be applied, such as decryption failure).

`PUT /api/v1/telemetry/export`: save all settings and apply them immediately: `{enabled, endpoint, headers:[{name, value}], sample_ratio, trace_link}`. A header without `value` (or with `null`) retains the stored value for the same name; stored headers not listed are deleted. Omitted `sample_ratio` defaults to 1. Header values are stored encrypted.

An invalid address returns 400 `TELEMETRY_ENDPOINT_INVALID`; an invalid, duplicate, or exporter-managed header name returns 400 `TELEMETRY_HEADER_INVALID` (`name`); a new header without a value returns 400 `TELEMETRY_HEADER_VALUE_REQUIRED` (`name`); an out-of-range ratio returns 400 `TELEMETRY_SAMPLE_RATIO_INVALID`; a link that is not an http(s) address containing `{trace_id}` returns 400 `TELEMETRY_TRACE_LINK_INVALID`. Unknown fields return 400.

### Source Rule Connectivity Test

`POST /api/v1/pull/source-rules/test` accepts `{match,endpoints,allow_upstream,node_uuid,repo}` to test a draft without saving it.
Each call targets one node; when you select 1–5 nodes in the console, it makes separate calls in parallel. `repo` defaults to `Qwen/Qwen3-0.6B`.

Probes use the same proxy, `no_proxy`, and credentials as actual downloads and access each address in parallel, with a 10-second timeout per address:

- Hugging Face-compatible sites: first fetch `/api/models/<repo>/revision/main`, then read the first byte of `/<repo>/resolve/main/config.json`; gated repositories may reject access only on the file request.
- `modelscope.cn`: access `/api/v1/models/<repo>`.

Returns `{source,repo,node_uuid,node_name,outcomes:[{base,status,code,latency_ms,error}]}`.
`status` is `ok`, `auth_required` (401/403; credentials required), `http_error`, or `unreachable`.
Invalid drafts return 400 `PULL_SETTING_INVALID`; a nonexistent node returns 404, and an offline node returns 409 `NODE_OFFLINE`.
If a node cannot execute the probe, returns 502 `SOURCE_PROBE_FAILED` (`detail`), for example, because the agent version is too old.

### Removed Settings Endpoints

`PUT /api/v1/settings/image_registry_rewrites`, `image_registry_mirrors`, and image acceleration preset settings return 410 `SETTING_REMOVED`; image sources are now expressed through `/pull/source-rules` (in the table above in this section). `PUT /api/v1/settings/network` and `network:<node-id>` also return 410 `SETTING_REMOVED` (`route` is `/api/v1/pull/proxies`): proxies are now entries selected by node labels, and URL rewrites are now site rules. During upgrades, old global and per-node settings are converted automatically (global rewrites become site rules without node restrictions that apply to the control plane; node overrides become rules and proxy entries restricted to that node and placed first, preserving each node's effective proxy). Network acceleration presets (`GET /api/v1/network/presets`) have been removed.

## Metrics / Logs

### Logs, Metrics, and Event Timelines

Logs and event timelines use cursors to query earlier records, while metrics use time ranges; the `page` pagination described above does not apply:

| Endpoint | Queries and Pagination |
|---|---|
| `GET /api/v1/logs/search` | `limit` defaults to 200, with a maximum of 5000; the next page passes the previous page's `cursor` (`cursor_ts` and `cursor_id` are the older form, reading on from one row); `with_total=1` includes the total number of matches |
| `GET /api/v1/metrics/query` | `range` is the query duration and `step` is the sampling interval, both in Go duration strings, defaulting to `6h` and `1m`, respectively. Filter by labels such as `node`, `gpu`, `gpu_uuid`, `instance`, `benchmark`, and `point` |

`GET /api/v1/instances/{uuid}/events` and `GET /api/v1/deployments/{id}/events` return historical event timelines,
sorted newest first, with the response `{"items": [...]}`. `limit` defaults to 100, with a maximum of 500; for the next page, pass
`before=<last-id-on-previous-page>`. An invalid cursor returns `400 EVENT_CURSOR_INVALID`; an invalid page size returns `400 EVENT_LIMIT_INVALID`.
The deployment timeline also takes `since` and `until` (RFC 3339, fractional seconds allowed, both ends included). With them it returns only the entries written in that time window, and the cursor pages within the window; without them it returns the newest page, as before. The log stream on the service monitoring page uses them to read the events of the same time range as its logs. A malformed time, or an `until` before `since`, returns `400 FIELD_INVALID`, with `params.field` naming the parameter.

Timelines **merge consecutive duplicate events when read**: for consecutive records within the same instance that have identical `kind`, `code`, `state`, and `phase`,
only the latest record is returned (with a time window, the latest within the window). Large numbers of repeated progress reports in older databases therefore appear as fewer state milestones.
Each record names the instance it belongs to in `instance_uuid`, which tells replicas apart in a deployment timeline that interleaves them, and the node that instance ran on in `node_uuid` and `node_name` (`node_name` is for display only, and is the name a node had when it was deleted for one deleted since). The node is saved with the record when it is written, so it is still known after the instance is deleted; an older record written before nodes were saved gets its instance's current node while the instance still exists, and no node once it has been deleted. Records for the deployment itself (such as a scheduling outcome before any instance existed) have none of these three fields. Records with `code` carry detailed values in `params` and no longer also return the raw `data`; historical records from before the code mechanism still include `data`. A record that enters `failed` carries the structured failure reason in `params.failure` (shaped like an instance's `runtime_failure`); `params.detail` remains the English fallback.


| Method | Path | Description | Authentication |
|---|---|---|---|
| GET | `/api/v1/metrics/query` | Query time-series metrics (`metric`, `range`, `step`, and `node`/`gpu`/`gpu_uuid`/`instance`/`benchmark`/`point`/`iface`/`hca`/`role` matchers). Returns `{"items": [{"labels": {…}, "points": [[unix_ms, value], …]}], "total"}`, with one series per label combination. On a control-plane cluster each member keeps only the samples it received (ADR 0120 decision 4.2): the query asks every member over the member route and merges the answers by the rules in [Monitoring Reads on a Control-Plane Cluster](#控制面集群上的监控读取). When a member does not answer, the answer adds `"partial": true` and `"unavailable_members": [members]` (members are named by their database address; `partial` without names means the membership could not be read and only this member's samples are in), and its stretch is a gap, not zeros; both are absent when every member answered, and on a single server. If no data exists and the metric name is absent from the metric catalog (`GET /api/v1/monitor/metrics`), returns 400 `METRIC_UNKNOWN` (not while a member did not answer); `params.similar` provides the closest registered names. A metric in the catalog with no data in the time window returns an empty result normally | JWT |
| GET | `/api/v1/logs/search` | Search/tail logs (`q`, `instance` (a complete instance UUID matches by equality, a shorter value as a prefix in any letter case), `instances` (a comma-separated set of exact UUID matches, up to 64, mutually exclusive with `instance`), `node`, `level`, `source`, `from`/`to`, `cursor`, `cursor_ts`/`cursor_id`, `limit`, `with_total`; paginated newest first by the time stamped on each line, and by row number within a millisecond: a line sent late after a disconnection stands at its own time, and a node whose clock is off sorts by the time it stamped. A full-text search with `q` is the exception: within a (UTC) day its lines come in the reverse of the order the server received them. An omitted time boundary leaves that direction unrestricted; when both are omitted, queries all logs that have not been cleaned up. The list and total use the same range; by default, the page explicitly passes the last 24h). Returns `{"items": [{"id", "instance", "node", "level", "source", "time_ms", "line", "member"}], "total", "total_capped", "truncated", "cursor", "partial", "unavailable_members"}` (all but `items` appear as needed). The next page passes the previous page's `cursor`; no `cursor` means there is no next page. `cursor_ts`/`cursor_id` read on from one row's time and row number (the rows after it in the page's order); `cursor` takes precedence, and one no page gave is 400 `LOGS_CURSOR_INVALID`. On a control-plane cluster each member keeps only the lines it received (ADR 0120 decision 4.2): the search asks every member over the member route and merges by time; `member` is the member that keeps the line (named by its database address; `id` is the line's row on that member; absent on a single server). `cursor` holds where each member was read to, so a page can hold fewer than `limit` lines and still have a next one. When a member does not answer, the page carries `partial: true` and `unavailable_members`; the member's position stays in `cursor` as it was, and the next page after it is back reads on from there. `total` sums the members that answered. A member's single answer is bounded by the member route's 64 KiB: a line too long for it is cut to its first 8 KiB, ending in `…` | JWT |
| GET | `/api/v1/logs/context` | Context window around a single match (`instance`, `ts`, `id`, and `before`/`after` from 0–1000; on a control-plane cluster also `member`: the line's `member` from the search), equivalent to grep -C. Returns `{"items": [log entries], "match_index"}`; the window is read from the member that keeps the line, and when it does not answer `items` is empty, `match_index` is `-1`, and `partial` and `unavailable_members` are set; `match_index` is the anchor row's index in `items`, or `-1` when the anchor is absent from that partition (already pruned by retention, or a `ts` from a different day than the `id`), in which case `items` still holds the real rows around that position and the endpoint still returns 200. Callers must check `match_index >= 0` before indexing, or only compare against it | JWT |
| GET | `/api/v1/logs/histogram` | Counts by time bucket × level (same filters as search, including `instances`, plus `bucket` in milliseconds, 1s–24h). Returns `{"items": [{"start_ms", "counts": {"error": N, …}}], "total"}`; buckets align to UTC. On a control-plane cluster the counts are summed over the members; when a member does not answer, `partial` and `unavailable_members` are set and its counts are left out (not zero) | JWT |
| GET | `/api/v1/monitor/overview` | Cluster snapshot for the monitoring center (`range` ∈ `15m\|1h\|6h\|24h\|168h`, default `1h`, or a custom `from`+`to` range as described below; signal rows report only facts—values, details, and recent trends, without severity; service table rows carry `placement` (see [Service Monitoring Response](#服务监控返回值)) and each deployment's `health` check, sorted by health: failed, timed out, no available replicas, checking, healthy, disabled, then by name within each category; `state_counts`, the service count per state: one entry for every state, zeros included, in the state summary's order; GPU memory bar, cluster tok/s, and capacity events) | JWT |
| GET | `/api/v1/monitor/deployments/{id}` | Service monitoring snapshot; `range` is `15m/1h/6h/24h/168h` (default `1h`), or use `from`+`to`. Includes requests, latency, replicas, `health`, `log_instances` for log queries, and metric `sources` (engine/gateway); PD also includes fallback, Prefill statistics, and `kv_transfer` under `pd`. Unknown deployments return 404; deleted deployments return 404 `MONITOR_DEPLOYMENT_DELETED` with `deployment_id`, `name`, and `served_name` in `params`. See [Service Monitoring Response](#服务监控返回值) | JWT |
| GET | `/api/v1/monitor/deployments/{id}/requests` | Per-request view: `view=live` (default) or `history`; `limit` is 1–500 (default 50 for live), with optional `key` and `instance` filters, and history may also be filtered by `priority_class`. History also supports `range` or paired `from`+`to` (Unix milliseconds), `cursor`, and `min_ms/max_ms`; `results` accepts `completed/length/client_closed/interrupted/error`, with multiple values separated by commas. Records include `result/segments/pd/trace_id` and `priority_class` (the class the gateway ran the request at; empty for records from before priority classes and for requests in flight); paginate with `next_cursor`. See [Per-Request Queries](#逐请求查询) | JWT |
| GET | `/api/v1/monitor/requests/lookup` | Find finished requests across deployments; specify exactly one of `trace_id` (32 hexadecimal characters) or `request_id`. Optional paired `from`+`to` (Unix milliseconds, up to 24 hours), and `limit` of 1–500 (default 100); returns `requests/deployments/window`. Without a time range, locates requests by the gateway trace time or searches the last hour; requests discarded by sampling cannot be found. See [Find Requests Across Deployments](#跨部署查找请求) | JWT |
| GET | `/api/v1/monitor/deployments/{id}/latency` | End-to-end latency, stage durations, and generation speeds for complete responses within `range`: `requests` is the count; `end_to_end` and `segments` include `mean_ms/p50_ms/p95_ms`; `speeds` includes `prefill_tok_s/thinking_tok_s/answering_tok_s/decode_tok_s`. Unaffected by log sampling. See [Latency Aggregation Rules](#延迟汇总口径) | JWT |
| GET | `/api/v1/monitor/deployments/{id}/signals` | Series for the deployment detail metrics panel: `from` (Unix ms, required), `to` (defaults to now), and `step` (such as `30s`, optional). The legacy `start`/`end` aliases remain accepted, including mixed pairs; when both names for a boundary are supplied, they must represent the same positive Unix millisecond value, otherwise the request is rejected. The window is not limited to the Monitor Center's fixed ranges; when it would hold more than 600 points, `step` is raised and the value used is in `step_ms`. Returns `{start_ms,end_ms,step_ms,sources,concurrency,kv,throughput}`; the three series groups carry `labels.metric` `running`/`waiting`, `usage_pct`, and `prompt_tok_s`/`generation_tok_s`. `running`, `prompt_tokens`, and `generation_tokens` each use the engine's values and fall back to the gateway's when the engine has no data; `sources` says which, with the same meaning as `sources` in service monitoring. Engine series carry an `instance` label; the gateway counts per deployment, not per instance, so a series taken from it has none. `waiting` and `usage_pct` can only come from the engine. Not cached. An invalid `from`, `to`, legacy alias, or `step` returns 400 `MONITOR_RANGE_INVALID` (`detail` names the accepted parameters); unknown or deleted deployments behave as in service monitoring | JWT |
| GET | `/api/v1/monitor/distributions` | Distribution of requests that finish within `range`: `{x, y, n}` for two grids, `input_output` (input bucket × output bucket) and `uncached_ttft` (uncached input bucket × time-to-first-token bucket); `token_buckets` gives bucket lower bounds and `ttft_bounds_ms` gives time-to-first-token bucket upper bounds. `coverage` gives the total request count, count with usage, and count reporting cache hits; `deployment` is optional and defaults to the entire cluster; unknown deployments return 404 | JWT |
| GET | `/api/v1/monitor/metrics` | Metric catalog; returns `{items:[{series,name,source,kind,unit,quantiles,labels,description}],total}`. `source` is `engine`, `gateway`, `gpu`, `dgpu`, `node`, `network`, `kv_disk`, or `benchmark`; inference histograms expand into quantile gauges (`quantiles:true`), `_sum`, and `_count`. See the [Inference Metric Glossary](inference-metrics.md) for field definitions | JWT |
| GET | `/api/v1/monitor/series` | Metric browser (`metric` required; `range` ∈ `15m\|1h\|6h\|24h\|168h`, default `1h`, or `from`+`to` (`step` defaults to approximately 240 points, in multiples of 10 seconds); `by` ∈ `node\|deployment\|instance\|gpu`; `fn` ∈ `avg\|sum\|max\|rate`, default `avg`; `step` defaults to a value derived from `range` and cannot be lower than that value; series with no point in the window (such as deleted deployments and instances, or ones that stopped reporting earlier) are left out and do not count toward the limits; returns 400 if results exceed the series/point limits; when all members answered, metrics with no data and absent from the current metric catalog return 400 `MONITOR_METRIC_INVALID`, with `params.metric` and sorted, deduplicated catalog names in `params.allowed` (comma-separated); known metrics with no data return an empty list; observed series remain queryable even if absent from the catalog). Series with a `node` label also carry a display-only `node_name`, and series with a `deployment` label carry `deployment_name`; for a deleted node or deployment these are the names it had when deleted, with `node_deleted` / `deployment_deleted` set to `"true"`; labels neither side recognizes are left unchanged | JWT |

Custom time ranges for monitoring charts: `overview`, `deployments/{id}`, `deployments/{id}/latency`, `distributions`, and `series` all accept paired `from`+`to` values (Unix milliseconds), mutually exclusive with `range`. The interval must be between 1 minute and 30 days, and `to` cannot be in the future; otherwise, returns 400 `MONITOR_RANGE_INVALID` (`detail`). Charts, distributions, latency breakdowns, and signals are calculated for the interval ending at `to`, without caching. Current state, including service lists, replicas, and health checks, still reflects the present.

### Monitoring Reads on a Control-Plane Cluster

On a control-plane cluster each member keeps only the metric samples it received and the request records its own gateway finished (ADR 0120 decision 4.2). The monitoring endpoints ask every member over the member route and merge the answers, so after a leader change the history the previous leader took in still reads:

- Coverage: `overview`, `deployments/{id}`, `deployments/{id}/signals`, `deployments/{id}/requests` (`history`), `deployments/{id}/latency`, `distributions`, `requests/lookup`, `series`, and `/metrics/query` carry `"partial": true` and `"unavailable_members": [members]` when a member does not answer (members are named by their database address; `partial` without names means the membership could not be read and only this member's data is in). The missing stretch is a gap: counts and distributions are the sum of the members that answered, and a series has no points there; it is not drawn as zero. Both fields are absent when every member answered, and on a single server.
- Series: a label combination is one series. When two members hold a sample in the same time bucket (the step at which the agents reconnected to the new leader), the merged series takes one member's real sample, neither the larger nor the sum: the member holding the series' next bucket (the one the agents moved to); with no next bucket, the member not holding the previous bucket; otherwise the lower member ID. A counter therefore stays monotonic across a leader change, and rates and sums are computed after the merge. The server's own series (`node` is `server`; each member's gateway writes its own) are not merged: they are kept apart by a `member` label naming the member that wrote them, and rates are taken per gateway and then added.
- Latest values: each series takes the newest sample among the members; a member that does not answer leaves its latest value unknown, not zero.
- Request records: `history` merges every member's records by receive time; `next_cursor` holds each member's own position, so a page may hold fewer than `limit` records and still have a next page. A member that does not answer keeps its position in the cursor, and the next page resumes it once it answers; a cursor no page gave returns 400. For `requests/lookup`, each member reads the caller's tenant scope from its own copy of the database and searches, and the merged answer takes `limit` records newest first by receive time. `range_total`, the `coverage` of `distributions`, and `latency` are sums over the members that answered.

### Service Monitoring Response

`GET /api/v1/monitor/deployments/{id}` returns request reconciliation, a time-to-first-token breakdown, charts, and replica information.
`range` supports `15m`, `1h` (default), `6h`, `24h`, and `168h`; alternatively, use paired `from`+`to` values. Unknown deployments return 404; deleted deployments return 404 `MONITOR_DEPLOYMENT_DELETED` (`params`: `deployment_id`, `name`, `served_name`).

- `deployment.placement` (same shape as `placement` on each row of the monitoring center's service table): where the deployment runs, as facts only with no display text; the UI formats them per language. `nodes` are node names in node-rank order (replicas listed one by one, each replica's leader first, every node once); `nnodes` is the node count of the widest replica, 1 for single-node; `gpus_per_node` is the most GPUs any one instance holds; `tensor_parallel` appears only when the engine's launch command states a tensor-parallel degree (`--tensor-parallel-size`, `--tp`, … for vLLM and SGLang). The platform does not know a callable recipe's parallel scheme, and omits the degree when instances state different ones (for example PD roles) rather than deriving it from GPU or node counts. With no instances yet, `nodes` is `[]` and both counts are 0.
- `deployment.no_ready_replica`: `true` when the deployment should be serving (more than 0 replicas desired, and its list state is neither asleep nor stopped) but no replica is ready; the service monitor page shows its "No replica is ready to serve requests" warning from it.
- `log_instances`: UUIDs of live replicas and replicas recently stopped within the window, up to 64; usable with `/logs/search?instances=...`.
- `live_instances`: UUIDs of the deployment's instances that exist now, the ones the deployments page can open; a UUID in `log_instances` but not here is a removed replica that only has logs left, and the UI gives it no instance link. Always a list, possibly empty.
- `sources`: indicates whether `ttft`, `e2e`, `prompt_tokens`, `generation_tokens`, `running`, `tpot`, `queue_time`, `prefill_time`, `decode_time`, and `kv_hit_rate` (prefix cache hit rate; the gateway value counts only requests that stated a cache hit count, see [Gateway Cache Hit Rate](inference-metrics.md#网关缓存命中率)) come from `engine` or `gateway`; signals without data are omitted. See [Inference Metrics](inference-metrics.md#网关指标) for definitions.
- `health`: same as the [health check](#健康检查) in deployment details.

The deployment detail metrics panel does not read this endpoint. It reads `GET /api/v1/monitor/deployments/{id}/signals` (see the table above) and picks a source per signal. When an engine reports only some metrics (for example running/waiting requests and cache usage, but no token counters), the panel's token throughput therefore comes from the gateway and agrees with `charts` here. The single-instance panel (the metrics page of instance details) shows only that instance's own engine series: the gateway does not count per instance, so the deployment-wide gateway figure is never presented as one instance's.

PD deployments also return `pd`:

- `effectiveness_pct`, `fallback_rate_pct`, `fallbacks` (counts by fallback reason), `prefill_waiting_avg`, and `avg_prompt_tokens`.
- `prefill_stage_avg_ms` and `prefill_stage_p95_ms`: mean and P95 time the gateway waits for prefill, both over the last 5 minutes; P95 comes from the request segment histogram.
- `kv_transfer.exposed`: whether the engine exports KV transfer metrics; for `vllm-ascend-mooncake-hccl` and `vllm-mooncake`, this is `false`, and all other transfer fields are `null`.
- Other `kv_transfer` fields: per-transfer `avg_ms`, `p95_ms`, and `avg_mb`; transfer speed `mb_per_s`; and counts of `failed` (decode pull failure) and `expired` (prefill KV lease expires without being pulled) within the window. Values are `null` when no data is available.

### Find Requests Across Deployments

For `GET /api/v1/monitor/requests/lookup`, specify exactly one of `trace_id` or `request_id`.
A trace ID is 32 hexadecimal characters, case-insensitive, and queries all requests in that trace; a request ID queries the corresponding request.
Only the caller's tenant's requests are searched: requests to the tenant's deployments (deleted ones included), and requests refused before a deployment was chosen that were sent with one of the tenant's API keys (for the default tenant, also those sent without a key); another tenant's requests are not found.
`limit` is 1–500, default 100; the time range is determined in this order:

1. If you provide `from` and `to`, queries use the received time. Provide both together (Unix milliseconds, no more than 24 hours apart).
2. If no range is specified and the gateway generated the trace, first search from 10 minutes before to 1 minute after the trace time; if no matches are found, search the last hour.
3. Otherwise, search the last hour.

Returns `{as_of,from_ms,to_ms,window,requests,deployments}`.
`window` identifies the window source: `requested`, `trace_time`, or `default`.
`requests` has the same structure as the per-request view, ordered by received time, newest first; `deployments` contains `{id,name,deleted}` for the associated deployments: `name` is the served model name; a deleted deployment has the name it had when deleted and `deleted: true`; old deployments deleted before names were kept have an empty name.
Normal requests discarded by sampling because they exceed the per-second log budget cannot be found. Invalid parameters return 400.

### Per-Request Queries

For `GET /api/v1/monitor/deployments/{id}/requests`, select a `view`:

- `live` (default): requests in progress, ordered by longest wait for the first token, then thinking, then answering. `counts` gives the `waiting`, `thinking`, and `answering` counts for all in-flight requests.
- `history`: finished requests returned newest first; pass `next_cursor` as `cursor` for the next page.
  Use `range` to query a period ending now, or provide paired `from` and `to` (Unix milliseconds).
  The response's `from_ms` and `to_ms` give the actual range; `range_total` is the total number of requests finished at the gateway within that range, counted in 5-minute buckets and unaffected by filters or log sampling.

Both views support `limit` (1–500, default 50 for live), `key` (a single API key), and `instance` (a single replica).
History also supports end-to-end duration filters `min_ms` and `max_ms`, time-to-first-token filters `min_ttft_ms` and `max_ttft_ms` (keeping only streamed replies that produced a first token), and comma-separated `results`:
`completed` for normal completion, `length` for length truncation, `client_closed` for client exit, `interrupted` for connection interruption, and `error` for errors.
Unknown deployments return 404; invalid parameters or cursors return 400.

Key fields in each record mean the following:

- `result` is the request outcome; `segments[{kind,ms,stage}]` gives stage durations, which sum to the end-to-end duration or elapsed in-flight duration; `stage` is the part a segment belongs to: `first_token` (before the first token, summing to `ttft_ms`), `decode` or `tail`; empty for a reply that does not stream and for a stream that ended without a token.
- `source` is `api`, `playground`, `batch` or `evaluation` (an evaluation measured from the server).
- `ttft_ms` is the time from receipt to the first generated output, reasoning included, `null` for a reply that does not stream, one still waiting, or one that ended without a token; `tpot_ms`, `prefill_tok_s` and `decode_tok_s` are the decode time per output token and the Prefill / Decode speeds (the engine's decode time over the output tokens when the engine reports it, otherwise the time from the first token to the last over the tokens after the first), `null` when a figure they need is missing or the request is in flight.
  See [Request Stages](request-timeline.md#2-阶段) for stage names, boundaries, and calculations.
- `pd` has a value only for PD requests and is `null` otherwise. It includes `prefill_instance_uuid`, `prefill_ms`, `prefill_queue_ms`, `prefill_compute_ms`, and `fallback`;
  on fallback, the prefill instance is empty, and unreported durations are `null`. With concurrent handoff, `prefill_ms` is `null`; with sequential handoff, it is also `null` while the request is still in prefill. Once forwarded to decode, this stage duration can be returned even if the request has not yet finished.
  Requests still in prefill appear in the live view with `dispatch_ms` set to `null`. See [PD Requests](request-timeline.md#6-pd-分离部署) for details.
- `trace_id` is a 32-character hexadecimal W3C trace ID: it inherits a valid `traceparent` from the caller, or is generated by the gateway otherwise. `deployment_id` identifies the deployment, and `weight` is the sampling weight.
- `received_ms` is an absolute Unix timestamp in milliseconds; all other timestamps are relative to when the gateway receives the request. Events that have not occurred or were not observed have `null` values. See [Timestamp Definitions](request-timeline.md#1-记录了哪些时间点).

### Latency Aggregation Rules

`GET /api/v1/monitor/deployments/{id}/latency` aggregates complete responses within `range` (normal completion or length truncation):

- `requests`: number of complete responses; `end_to_end{mean_ms,p50_ms,p95_ms}`: end-to-end duration, or `null` when there are no requests.
- `segments[]`: ordered by stage; each entry contains `kind`, `mean_ms`, `requests`, `p50_ms`, and `p95_ms`.
  Means include all complete responses, treating an absent stage as 0, so the stage means sum to the end-to-end mean; counts and quantiles include only requests with that stage, and quantiles use quarter-octave buckets.
- `speeds`: `prefill_tok_s`, `thinking_tok_s`, `answering_tok_s`, and `decode_tok_s`, calculated as total qualifying tokens divided by total duration, or `null` when no data is available.

Statistics are unaffected by log sampling; see [Latency and Speed Calculation Rules](request-timeline.md#4-汇总端到端延迟拆解与速度) for inclusion criteria.
Unknown deployments return 404; invalid `range` values return 400.

## Analytics (Usage Analysis)

For long-term statistics and data retention, see [ADR 0055](../adr/0055-long-term-statistics.md).

| Method | Path | Description | Authentication |
|---|---|---|---|
| GET | `/api/v1/data-retention` | Data retention settings: `{value, limits, server_time_zone}`. Fields in `value`: `metrics_hours` and `logs_hours` (raw metric samples and container logs); `request_log_days` and `request_log_max_mb` (per-request records in ux.db, cleaned up when either the age or capacity limit is reached; the current day is retained); `usage_hourly_days` and `usage_daily_days` (token usage in the main database); `stats_hourly_days` and `stats_daily_days` (service quality, GPU utilization, GPU-hours, and the scheduling activity in stats.db); the `quality`, `gpu`, and `gpu_time` switches (the scheduling activity is always counted and has none; `gpu_time` governs only the analytics card time in stats.db, while the metered card time in the main database, `card_time_hourly`, is always recorded, see [ADR 0103](../adr/0103-metering-facts.md)); and the statistics time zone, `time_zone` (an IANA name). `limits` gives `{min, max}` for each numeric field | JWT |
| PUT | `/api/v1/data-retention` | Replace all settings and apply them immediately: update the ux.db limits and run cleanup and daily aggregation once. The body must include every field in `value`: a missing field returns 400 `FIELD_INVALID`, an extra one 400 `REQUEST_FIELD_UNKNOWN` (`field`). Values outside `limits`, a daily retention period shorter than hourly retention, or an unknown time zone return 400 `FIELD_INVALID` (`field`, `detail`) without saving. Data outside shortened retention periods is deleted in background batches. Returns the same response as GET. `PUT /settings/data_retention` returns 400 `SETTING_HAS_OWN_ROUTE`; `GET /settings` excludes this setting | admin |
| GET | `/api/v1/data-retention/status` | Current data status: `stores[]` includes `kind` (`metrics`/`logs`/`requests`/`usage`/`quality`/`gpu`/`gpu_time`/`scheduling`), `file` (the containing file; `main` means the main database), `file_bytes` (file size; `null` for the main database; `quality`, `gpu`, `gpu_time`, and `scheduling` share stats.db and report the same size), `hourly_rows`/`daily_rows` (long-term statistics row counts; `null` for raw data), and `earliest_ms` (earliest queryable time). Also returns `live_since_ms` (when live accumulation began; earlier data comes from the one-time upgrade backfill), `backfill` (`usage_done`/`usage_through_ms`/`quality_done`/`quality_through_ms` for backfill progress), `retain`/`rollup` (`at_ms` and `error` for the latest cleanup and daily aggregation), and `usage_flush` (`at_ms`, `rows`, `ms`, and `error` for the latest token usage write, plus `late_rows`: token usage rows and card time rows this process has moved since it started from a closed metering period to the first open hour, card time being written only by the scheduling leader; `unresolved_writes`: this process's token writes whose outcome is unknown and not yet told committed or not, and `unresolved_since_ms`: when the oldest of them was made, both back to zero once a write succeeds and 0 when there is none; every process writes its token usage once a minute, also when no request came in), and `metering` (where the metering periods stand: `first_period_ms` is the start of the first metering period, the first whole hour after the upgrade or installation, before which hours are neither sampled nor closed; `closed_through_ms` is the start of the last closed hour, 0 before any closed; `hour_ms` the start of the hour now by the server's clock; `card_samples` the minutes of that hour the scheduling leader has sampled and written card time in so far, 0 before its first sample or before `first_period_ms`; `partial_samples` the minutes of that hour begun and not finished: a minute cut part-way recorded card time for only some deployments (a change of leader or a failed write, not written again), and the minute being written at that moment is included too; no card time row holds more minutes than the hour's `card_samples` and `partial_samples` together, and a minute in neither recorded no card time; `minute_key_lead_ms` how many milliseconds the hour's last minute key leads the server's clock (a previous scheduling leader's clock ran ahead), 0 when it does not, with a server log warning beyond 5 minutes. A close that stalls leaves `closed_through_ms` behind, and a sampler that stalls leaves `card_samples` behind the minutes of the hour gone by; `dropped_pending_rows` is the token usage rows writers dropped because whether they had committed could not be told, summed over the periods that recorded the drops, so the token usage is short by them; `dropped_latest_recorded_hour_ms` is the start of the newest period that recorded a drop, the hour the drop was recorded in and not the hour the dropped usage belonged to (that usage is of this hour or earlier ones); both are 0 when there is none, see refinement 8.8 of [ADR 0103](../adr/0103-metering-facts.md)) | JWT |

An example of the `usage_flush` and `metering` parts of the `data-retention/status` response (the other fields left out):

```json
{"usage_flush":{"at_ms":1765353660000,"rows":12,"ms":3,"late_rows":0,"unresolved_writes":0,"unresolved_since_ms":0},"metering":{"first_period_ms":1765162800000,"closed_through_ms":1765346400000,"hour_ms":1765353600000,"card_samples":1,"partial_samples":0,"minute_key_lead_ms":0,"dropped_pending_rows":0,"dropped_latest_recorded_hour_ms":0}}
```

Statistics queries require JWT authentication. The following time range parameters and `range` response fields apply to `usage`, `quality`, `gpus`, and `gpu-time`. The `key-usage` endpoint reports today and the last 7 days; it does not require `from` or `to` and does not return `range`. Common parameters for the four range-based endpoints are `from` and `to` (required, Unix milliseconds), and `granularity` (`hour` or `day`). When omitted, granularity is hourly for ranges of up to 2 days and daily for longer ranges. Hourly queries support at most 7 days; daily queries support at most 1825 days. Daily ranges expand to whole days in the statistics time zone. Aggregated days use daily data; days not yet aggregated (today, or days that elapsed while the server was stopped) are calculated from hourly data.

Each range-based response includes `range`: `from_ms`, `to_ms`, `granularity`, `time_zone`, `earliest_ms` (the earliest retained bucket at this granularity), `live_since_ms`, and `buckets` (bucket start times, corresponding one-to-one with `series`). Buckets before `live_since_ms` come from the one-time upgrade backfill: sampled rows are weighted, and historical `/v1/messages` and `/v1/responses` requests have no token counts because the gateway did not recognize their usage at that time. Invalid parameters return 400 `ANALYTICS_RANGE_INVALID`, `ANALYTICS_RANGE_TOO_LONG`, or `ANALYTICS_VALUE_INVALID` (`field`, `detail`).

| Method | Path | Description | Authentication |
|---|---|---|---|
| GET | `/api/v1/analytics/usage` | Token usage. Filters: `deployment` (deployment ID), `key` (API key ID; `none` for requests without a key), and `source` (`api`, `playground`, `batch`, the requests a batch sends, or `evaluation`, an evaluation measured from the server). `totals` and `series[]` contain counts: `requests`, `no_usage` (requests without usage), `prompt_tokens` (total input), `completion_tokens`, `reasoning_tokens` (reported by `reasoning_reported` requests), and `cached_tokens` (cache hits reported by `cache_reported` requests; hit rate = `cached_tokens` ÷ `cache_reported_prompt`). `rows[]` has one row per key × user × deployment × source, with `api_key_name`/`api_key_prefix`/`api_key_revoked`/`api_key_deleted` (keys deleted before revocation began retaining records), `user_name`, `deployment_name`/`served_name`/`deployment_deleted`, `source`, and `first_ms`/`last_ms` (first and last buckets used) | JWT |
| GET | `/api/v1/analytics/quality` | Service quality; optional `deployment` filter. `totals`, `series[]`, and `rows[]` (by deployment) include result counts (`completed`, `length`, `client_closed`, `interrupted`, `error`), `ttft_p50_ms`/`ttft_p95_ms` (time to first token for complete streaming responses), `e2e_p50_ms`/`e2e_p95_ms` (end-to-end time for complete responses), and `output_tokens_per_sec`. `classes[]` splits the totals by request priority class (`priority_class` with the same figures, most requests first; an empty `priority_class` holds requests recorded before priority classes, whose class is unknown). Quantiles are reconstructed from quarter-octave buckets, with approximately 10% error; missing values are `null` | JWT |
| GET | `/api/v1/analytics/gpus` | GPU utilization. `group_by` is `model` (default), `node`, or `gpu` and determines table and heatmap rows. `metric` is `util` (default), `power`, `temp`, or `mem` and selects the heatmap value, averaged within each bucket. Filters: repeatable `label=key=value` (same matching as the node list, against current user and system labels; deleted nodes no longer match) and `model` (GPU model). `card_count` and `by_model[]{model, cards}` give the current cards covered by the filters. With at most 256 cards, `detail: true` and `cards[]` has one row per card: `node_name`, `node_deleted` (the node is deleted; `node_name` is the name it had when deleted), `gpu_index`, `gpu_uuid`, `gpu_model`, `present` (still in the inventory, including when the node is offline), `deployments` (currently using it), `util_avg`/`util_max`, `mem_used_avg_bytes`/`mem_used_max_bytes`/`mem_total_bytes`, `power_avg_watts`, and `temp_avg_celsius`/`temp_max_celsius`. Above 256 cards, `detail: false` and `cards` is empty. Cards of nodes deleted within the time range are listed too. When grouped by model or node, `groups[]` has one row per group: `key`, `label`, `node_deleted` (when grouped by node, a deleted node; its `cards` and `nodes` are 0), `cards`, `nodes`, `models[]`, `deployments[]{name, cards}`, `unassigned` (cards not allocated to a deployment), and the same statistics, taken from node/model aggregates. `heat[]` contains `{key, label, node_deleted, values[]}`; when grouping more than 100 nodes, it includes only the 50 highest and 50 lowest nodes for the selected metric, while `heat_total` gives the total row count. Grouping by card with more than 256 cards returns 400 `ANALYTICS_TOO_MANY_CARDS` | JWT |
| GET | `/api/v1/analytics/gpu-time` | GPU-hours; optional `deployment` filter. `rows[]` has one row per deployment × GPU model: `gpu_hours` (dGPU usage weighted by its memory share), `whole_gpu_hours`, `avg_instances` (average replica count up to now), `max_instances`, `prompt_tokens`/`completion_tokens` for the deployment in the same period, and `gpu_hours_per_million_output`/`gpu_hours_per_million_tokens` (`null` without token data). `series[]` gives each deployment's GPU-hours per bucket. `capacity[]` gives each GPU model's `total_gpu_hours` (platform-usable cards on online nodes), `schedulable_gpu_hours`, and `allocated_gpu_hours` | JWT |
| GET | `/api/v1/analytics/key-usage` | Counts for each API key with usage today and in the last 7 days, including today: `{items:[{prefix, today, last_7_days}], time_zone}`. Used by the API Tokens page | JWT |

`key-usage` lists only the API keys of the caller's tenant and counts only that tenant's usage; another tenant's keys and usage never appear, even under the same key id. The tokens of `usage` and `gpu-time` are a view of the whole installation and count every tenant's usage.

## AI Helper (AI Assistant)

| Method | Path | Description | Authentication |
|---|---|---|---|
| GET | `/api/v1/ai/configs` | List AI Helper LLM connection configurations. Each row has `proxy_mode` (`management` for the management node outbound proxy, `direct`, or `custom`), `proxy_url` (`custom` only, login masked) and `image_input` (whether the model accepts images), and no key | JWT |
| GET | `/api/v1/ai/presets` | The preset dictionary: `presets[]{name, base_url, model, image_input}` in the console's order, ending with `custom`, and `proxy_modes`, the proxy choices. `image_input` only fills the switch of a new service | JWT |
| POST | `/api/v1/ai/configs` | Add an LLM connection configuration. `base_url` is filled up to `/v1`: trailing slashes and a pasted `/chat/completions` are dropped before storing, and an address that is not http(s) or has no host returns 400 `FIELD_INVALID` with `params.field` `base_url`. Without a `base_url`, a known `preset` supplies one; with neither, the configuration is still stored and the AI Helper reports it as unusable. `proxy_mode` defaults to `management`; `custom` requires a `proxy_url` (http, https, socks5 or socks5h, login allowed, stored encrypted), and a `proxy_url` with any other mode returns 400 `FIELD_INVALID`. Without `image_input`, the preset's value applies when the model also comes from the preset, otherwise `false` | JWT |
| PATCH | `/api/v1/ai/configs/{id}` | Partially update an LLM connection configuration: only the `name`/`preset`/`base_url`/`model`/`is_default`/`proxy_mode`/`proxy_url`/`image_input` in the request change. A missing `api_key` or an empty string keeps the stored key (including a legacy plaintext one); a non-empty one is encrypted and stored. `proxy_url` works the same way: empty keeps the stored proxy while the mode stays `custom`, and switching to another mode drops it. Changing only `preset` (without `model` or `image_input`) also changes the image switch to the preset's. Setting the default clears it on the others. Answers the same row the list shows (no key). 404 for a missing configuration, 400 `FIELD_INVALID` for an invalid value | JWT |
| DELETE | `/api/v1/ai/configs/{id}` | Delete an LLM connection configuration | JWT |
| POST | `/api/v1/ai/configs/test` | Try the unsaved `base_url`/`api_key`/`model` a form holds, storing nothing. A 10 second timeout, through the same outbound policy the assistant uses. Answers `{outcome, status, detail, base_url, latency_ms}`, where `outcome` separates `ok`, `connection` (DNS, dial or timeout), `blocked` (refused by the outbound policy), `auth` (401/403), `path` (a 404 that names no model: the wrong address), `model` (the endpoint does not serve that model) and `http` (any other status, or not a completion). `detail` is the endpoint's own words, shortened and with the key removed. An edit dialog sends its `id` with an empty `api_key` to reuse the stored key, only while `base_url` still matches the stored address. The call goes through the proxy `proxy_mode`/`proxy_url` name; `custom` with an empty `proxy_url` uses the stored proxy. With `check_image: true` and a successful text call, a small image is sent as well and `image` answers `accepted` (the answer names the image's color), `ignored` (answered without seeing the image, as when the upstream drops it silently), `rejected` (refused because of the image: 400/415/422 naming no model) or `unknown` (could not tell), with `image_status` and `image_detail` | JWT |
| GET | `/api/v1/ai/available` | Whether AI Helper is available (whether an LLM is configured): `{available, image_input, images?, permission_modes, default_permission_mode}`. When the AI service in use has "Accepts image input" on, `image_input` is `true` and `images:{per_message, per_request, max_bytes, max_side}` gives the images allowed per message and per request, the bytes of one image, and the longest side the console shrinks an image to. `permission_modes` are the permission modes an ask may name, in the console's order (`read_only`, `confirm`, `auto_recoverable`, `auto_all`), and `default_permission_mode` the one the console starts in (`confirm`) | JWT |
| POST | `/api/v1/ai/ask` | Ask AI Helper to perform a task; supports regular responses and SSE. See [AI Ask Request and Response](#ai-提问的请求与响应) for all fields and conditions | JWT |
| GET | `/api/v1/ai/instances/{uuid}/findings` | Known engine failures of a failed instance: `{items:[{code, evidence:[{line}]}], total}`; `code` is an UPPER_SNAKE `pkg/enginelog` failure code, and the frontend renders the text. An instance with a structured failure reason gets the `causes` its agent reported, without matching logs; only instances from older agents have their logs matched. No LLM required; returns 404 if the instance does not exist | JWT |
| GET | `/api/v1/ai/models/{id}/fit` | Physical fit of the model on each accelerator card type in the online cluster; does not represent currently free resources. Returns `weight_bytes`, `dtype`, and `rows` per card type: `cards/unusable` (usable/faulty card counts), `dtype_supported`, `fast_link_cards` (maximum number of cards in a high-speed interconnect group such as NVLink), `fits`, minimum `tp`, and remaining `headroom_bytes`; no LLM required; returns 404 if the model does not exist. See [Model Fit Results](#模型适配结果) | JWT |

### Model Fit Results

`GET /api/v1/ai/models/{id}/fit` evaluates the physical capabilities of each card type in the online cluster, not currently free resources; no LLM is required, and a nonexistent model returns 404.
Returns the model's `model_id`, `weight_bytes`, `dtype`, `gpu_memory_utilization`, and `rows[]`:

- Card type and capacity: `vendor`, `name`, `memory_bytes`, `nodes`, `cards` (usable card count), `unusable` (faulty card count based on UI health levels), and `max_cards_per_node`.
- Precision and interconnect: `dtype_supported` indicates whether the card supports computing at the model's precision, with optional explanation in `dtype_note`; `fast_link_cards` is the maximum number of cards in a high-speed interconnect group within a single node, where 1 means PCIe only and 0 means unknown. Up to 8 nodes are sampled for each card type.
- Placement estimate: `fits`, `tp`, `per_gpu_bytes`, `usable_bytes`, and `headroom_bytes`.
  `tp` is the smallest power of 2 needed to fit the weights and engine reservation within a single node; if they do not fit, `fits:false` and `tp:0`.

### AI Ask Request and Response

`POST /api/v1/ai/ask` asks AI Helper to perform a task. The `task` values and target fields are:

| `task` | Target Specified in the Request |
|---|---|
| `instance.diagnose` | `instance_uuid` |
| `model.fit` | `model_id` |
| `deployment.unscheduled` | `deployment_id` |
| `node.health` | `node_uuid` |
| `ask` | Requires `question` or `images`; optionally include one of the targets above |

Specify targets by reference; the server assembles the context. `question` is optional except for the `ask` task, where it is required (or images alone are sent). For follow-up questions, include `history:[{role:user|assistant,content,images?}]`, keeping at most the latest 10 rounds.

`images` are the images sent with the question, each a `data:image/(png|jpeg|webp|gif);base64,…` URL; a user turn in `history` may carry its own `images`, an assistant turn may not. They go to the AI service as OpenAI multi-part `content` (text plus `image_url`). The limits are those of `GET /api/v1/ai/available`: 4 per message, 8 per request in total, 2 MiB each once decoded, with content matching the declared type. Images are accepted only when the AI service in use has "Accepts image input" on.

After assembling the context, the server runs an agent loop with tools. The tools call this API in-process as the user asking the question: `call_api` reads GET endpoints and runs previews, `change_api` makes changes; see [Use AI Helper](../how-to/use-ai-helper.md). A regular response is `{answer, steps:[{tool,args,ms,error?}], calls, usage:{prompt_tokens,completion_tokens}, pending?}`.

`permission_mode` decides whether the assistant may change the platform itself: `read_only` (the default when absent; `change_api` is not offered), `confirm` (every change waits for confirmation), `auto_recoverable` (recoverable changes run, irreversible ones wait) or `auto_all` (all run); each endpoint's effect is in [ADR 0133](../adr/0133-assistant-and-token-changes-by-effect.md). A change that waits does not run; it is listed in the regular response's `pending:[{method,path,body?,effect,reason?}]` (an `action` event over SSE), and the answer ends. Once the user confirms, a follow-up in the same thread carries `confirm_actions:[{method,path,body?,reason?}]` (at most 5; `question` may be omitted): the server classifies each again, makes them in order as the asker, stops at the first that fails and reports the rest as not made, then hands the results to the model to go on. An `effect` the client sends is ignored. Credentials, accounts, plugins, platform security and outbound-data settings, SSH and node connections and the like are never changed by the assistant; such a change comes back to the model as a failed tool call.

With the `Accept: text/event-stream` request header, the response uses SSE streaming:

- `step`: `{id,tool,args,status:running|done|error,ms,error?}`, one event when each tool call starts and one when it ends.
- `text` / `reasoning`: `{delta}`.
- `action`: `{id,method,path,body?,effect,reason?}`, a change waiting for the user's confirmation, `id` numbered from 1 within the answer; it comes before `done` and has not run.
- The final event is `done` (`{calls,usage,first_text_ms,total_ms}`) or `error` (`{error, code?}`; `code` is `AI_IMAGE_REJECTED` when the AI service refused an ask because of its images, and `AI_UPSTREAM_STALLED` when the AI service sent nothing for 5 minutes in a row). An answer has no overall time limit; disconnecting cancels it.
- When idle, sends a `: ping` comment every 10s.

Failures before the model call, such as an unconfigured LLM or a nonexistent target, still return HTTP status codes. Error conditions are:

| Condition | Response |
|---|---|
| No LLM configured | 503 `AI_ENDPOINT_NOT_CONFIGURED` |
| Invalid `task` | 400 `AI_TASK_INVALID` |
| Missing target or multiple targets provided | 400 `AI_TARGET_REQUIRED` |
| The same user already has 2 questions being processed | 429 `AI_ASK_BUSY`; `params.limit` gives the limit |
| `permission_mode` is none of the four | 400 `AI_PERMISSION_MODE_INVALID`, `params.mode` |
| `confirm_actions` are not usable: the mode is `read_only`, more than 5, a method other than POST/PUT/PATCH/DELETE, a path not starting with `/api/v1/`, or a `body` that is not JSON | 400 `AI_CONFIRM_ACTIONS_INVALID`; `params.reason` is `read_only`/`too_many`/`method`/`path`/`body` (`too_many` carries `limit`) |
| An image is not usable: wrong format, content not matching its type, too large, too many, or on an assistant turn | 400 `AI_IMAGE_INVALID`; `params.reason` is `format`/`too_large`/`too_many`/`role`, `params.where` is `question`/`history`/`request` |
| The body exceeds every image allowed plus text | 413 |
| Images sent while the AI service in use does not have "Accepts image input" on | 409 `AI_IMAGE_INPUT_OFF`; the AI service is not called |
| The AI service refused the images (400/415/422 naming no model) | 422 `AI_IMAGE_REJECTED` |
| Instance, model, deployment, or node does not exist; a deployment or instance of another tenant is answered as a missing one | 404 |
| The AI service sent nothing for 5 minutes in a row | 504 `AI_UPSTREAM_STALLED` |
| LLM endpoint failure | 502 |

### MCP

| Method | Path | Description | Authentication |
|---|---|---|---|
| POST | `/api/v1/mcp` | MCP service (Streamable HTTP, JSON responses only, no SSE; `GET` returns 405). JSON-RPC 2.0, single messages; supports `initialize`, `ping`, `tools/list`, `tools/call`, and notifications (returning 202). Tools are the same tool set as AI Helper, calling this API as the caller with the same redaction and response shaping; with a `recoverable` or `write` token (or a login session) `change_api` is listed too (annotated `readOnlyHint: false, destructiveHint: true`), and every request it makes is checked against the token's scope; tool failures return a result with `isError: true`. Each user can have at most 4 concurrent tool calls. Returns 403 `MCP_DISABLED` when the service is disabled. See [Connect Through MCP](../how-to/use-mcp.md) | JWT or platform token (`read` is sufficient) |
| GET | `/api/v1/mcp/status` | MCP service status: `{enabled, path, protocol_version, tools}`; `tools` are the tools the caller gets | JWT |
| PUT | `/api/v1/mcp/settings` | Enable or disable the MCP service: `{enabled}`; returns the new status; disabled by default | JWT(admin) |

Deterministic estimator outputs remain fully available without an LLM configured; `ai/ask` is available only after an LLM is configured; MCP does not require an LLM.

## Playground

| Method | Path | Description | Authentication |
|---|---|---|---|
| GET | `/api/v1/playground/models` | List the tenant’s deployed models callable in Playground, excluding external AI Helper models in global settings. The catalog uses eligible replicas of the same served name to determine supported inputs, excludes draining replicas, and hides a deployment when all its replicas are draining. An omitted `input_modalities` means modality support is undeclared, while `[]` means there is no supported modality in common. Each model has `request_priority` (when true, a request may name any request priority class with `X-GPUWorks-Priority-Class`, the default without one, and the answer names the class it ran at) and `priority_scheduling` (whether the deployment runs priority scheduling; without it the class is recorded but does not change queue order); `html_preview.allow_network` is the HTML preview network policy (from security settings); each model has `sleeping` (boolean), and a sleeping model whose sleep a request ends (the deployment is sleepable and one of its sleeping instances is not held by an operator or a schedule) also has `wakes_on_request: true` (omitted otherwise): a request to such a model is held by the gateway and let through once it wakes, while a request to any other sleeping model answers 503 until it is woken; the Playground shows its notice from this | JWT |
| GET | `/api/v1/playground/openapi.json` | OpenAPI description of the Playground proxy | JWT |
| ANY | `/api/v1/playground/v1/*` | Internal Playground proxy (protected by management JWT, not a `/v1` gateway key) | JWT |

For the boundary between Playground and the `/v1` gateway, and external model naming `external:<config-id>:<model>`, see
[`openai-gateway.md`](openai-gateway.md).

## Batches

A batch runs the requests in one JSONL file asynchronously through the gateway and writes the results to an output file and an error file. It has two groups of endpoints:

- Management endpoints `/api/v1/batches`, used by the console and authenticated like the other routes in this document.
- OpenAI-compatible endpoints `/v1/files` and `/v1/batches`, which require an inference API key by default (a server with no key still refuses them unless an administrator turns on `inference_open_access`) and are usable directly from the official SDKs.

For the procedure, the result file format, and the retry rules, see [Run Batches](../how-to/batch-api.md).

### Console Endpoints `/api/v1/batches`

| Method | Path | Description | Authentication |
|---|---|---|---|
| GET | `/api/v1/batches` | List batches, newest first, as the paged structure `{items,page,page_size,total}`. `state` is one of the 8 statuses; separate several values with commas; an invalid value returns 400 `LIST_FILTER_INVALID`; `q` is not supported and also returns 400 `LIST_FILTER_INVALID`. Administrators see every user's batches; other users see only their own. List items do not include `input_filename` | JWT |
| GET | `/api/v1/batches/dictionary` | The dictionary for creating a batch: `priority_class` (the request priority class a batch created without one runs at, `batch`), `endpoints`, `completion_window_hours` (`min`/`max`/`default`), `max_file_bytes`, `max_file_lines`, `statuses` (in the order a list filters them), `output_retention_days`, and `models`: the served model names of the deployments not being deleted (stopped ones included) with their state and supported endpoints `{name, state, ready, endpoints}`. `ready` is computed by the server and is true only while serving or when a request can wake the model automatically. The console defaults to these choices; users can explicitly reveal models that require waiting. `state` matches the deployment list and, ordered by how soon the model can serve, is `running` (a replica is awake), `asleep` (asleep, a request wakes it), `starting` (being placed, pulling or starting), `asleep_held` (asleep by hand or by a schedule, a request does not wake it), `offline` (the replica's node is disconnected), `failed` (failed to start) or `stopped` (stopped); the list is sorted in this order and then by name. `endpoints` are the batch endpoints the model's inference API declaration opens (the gateway lets requests through by the same declaration). It is the same judgement as the model check at creation; a name several deployments share takes the state of the best of them and the union of their endpoints. The console's create dialog takes all its choices from here, and a client works none of them out itself | JWT |
| GET | `/api/v1/batches/{id}` | Batch details, including `input_filename`; a missing batch, or one that is not yours (administrators excepted), returns 404 `BATCH_NOT_FOUND` | JWT |
| GET | `/api/v1/batches/{id}/files/{kind}` | Download a batch file; `kind` is `input`, `output`, or `error`; the response is JSON Lines (`application/x-ndjson`, with an attachment filename); an invalid `kind` returns 400 `BATCH_REQUEST_INVALID`; a missing or deleted file returns 404 `BATCH_NOT_FOUND` | JWT |
| POST | `/api/v1/batches` | Create a batch: `multipart/form-data` with the field `file` (JSONL) and optionally `endpoint` (when absent, the `url` all lines share; lines with different `url`s return 400 `BATCH_FILE_INVALID` with `reason` `mixed_endpoints` and `line` the first line that differs from the first), `completion_window` (a whole number of hours from `1h` to `72h`, `24h` by default; an invalid one returns 400 `BATCH_REQUEST_INVALID` with `params.field` `completion_window`) and `model` (when set, the `body.model` of every request is replaced by it; it must be the served model name of a deployment not being deleted, otherwise 400 `BATCH_MODEL_UNKNOWN`; 400 `BATCH_MODEL_ENDPOINT` when its deployment does not support the batch's endpoint) and `priority_class` (the request priority class the batch's requests run at, not case-sensitive, the dictionary's `priority_class` when absent; one that does not exist returns 400 `PRIORITY_CLASS_NOT_FOUND`; the request priority classes are the platform's, so naming one also takes `priority_classes.assign`, and a caller without it (no administrator outside the default tenant has it) gets 403 `ACTION_NOT_ALLOWED` with `params.action` `priority_classes.assign` whether or not the class exists, and no batch is created); the file is validated line by line on upload, and success returns 201 and the batch object, with `warnings` when the chosen model (without `model`, the models of the file's lines) needs someone to act: a sleep by an operator's order (a request does not wake it) is `BATCH_MODEL_SLEEP_HELD` or `BATCH_FILE_MODELS_SLEEP_HELD`, and an offline node, a failed start or a stopped deployment is `BATCH_MODEL_WAITS` or `BATCH_FILE_MODELS_WAIT`. Without `model`, when the file names models that no deployment serves, it returns 400 `BATCH_FILE_MODELS_UNKNOWN` (`params` is `{models, more}`), and when some model does not support the batch's endpoint, 400 `BATCH_FILE_MODELS_ENDPOINT` (`params` is `{models, more, endpoint}`); in both cases no batch is created. The batch belongs to the signed-in user | JWT(admin) |
| POST | `/api/v1/batches/{id}/cancel` | Cancel a batch; returns the batch object with status `cancelling`; only `validating` and `in_progress` batches can be cancelled (`cancellable` of the object is `true`); a batch that has ended, or is `finalizing` (writing its result files), returns 409 `BATCH_NOT_CANCELLABLE` | JWT(admin) |

Reading (GET) works with a read platform token; writing needs the administrator role (otherwise 403 `ADMINISTRATOR_REQUIRED`) and a platform token whose scope reaches the change - `recoverable` creates a task, cancelling one needs `write` (otherwise 403 `PLATFORM_TOKEN_READ_ONLY` or `PLATFORM_TOKEN_RECOVERABLE_ONLY`).

The batch object (RFC3339 times; time fields not yet reached are omitted, as are `output_file_id`, `error_file_id`, and `failure`):

| Field | Meaning |
|---|---|
| `id`, `endpoint`, `status` | Batch ID, endpoint (one of `/v1/chat/completions`, `/v1/completions`, `/v1/embeddings`), and status |
| `status` | `validating`, `in_progress`, `finalizing`, `completed`, `failed`, `expired`, `cancelling`, `cancelled` |
| `cancellable` | Whether the cancel endpoint would accept it now: `true` while `validating` or `in_progress`, decided by the server; a client shows the cancel button by it and does not infer it from the status |
| `input_file_id`, `input_filename` | Input file ID; the file name appears only in detail, create, and cancel responses |
| `output_file_id`, `error_file_id` | Output and error file IDs, present once the file exists |
| `completion_window` | The completion window chosen at creation, a whole number of hours from `1h` to `72h`, `24h` by default |
| `model` | The model chosen at creation: every request is sent to it and the line's own `body.model` is replaced; absent when none was chosen and each line uses its own |
| `request_counts` | `{total, completed, failed}`, updated about every 5 seconds; a request being retried is counted in neither |
| `metadata` | An object of string to string, `{}` when there is none |
| `failure` | `{code, message}`, present only in the `failed` status |
| `output_expires_at` | When the output and error files are deleted (the end time of the batch plus the retention, 30 days by default, in days as `output_retention_days` of the dictionary); absent while the batch is running or when it wrote neither file, and a time before now means the files are gone |
| `warnings` | Findings at creation that do not stop the batch; present only in the create response, for example `[{"code":"BATCH_MODEL_SLEEP_HELD","params":{"model":"qwen3-offline"}}]`: the chosen model's deployment sleeps by an operator's or a schedule's order, which a request does not wake; with no model chosen, the models of the file that are like that are `BATCH_FILE_MODELS_SLEEP_HELD` with `params` `{models, more}`. A model whose node is offline, whose start failed or that is stopped gives `BATCH_MODEL_WAITS` (`params` is `{model, state}`) or `BATCH_FILE_MODELS_WAIT` (`{models, more, state}`), where `state` takes the model's state value from the dictionary; the requests are retried until the model serves again or the batch expires |
| `waiting` | Present only on a single batch (`GET`) and only when requests are waiting to be retried: one item per model, `{model, state, status, detail, since, requests}`, where `state` is the model's state right now (same values as the dictionary, omitted when the deployment is gone), `status` and `detail` are the HTTP status and original text of the gateway's latest answer (`status` is 0 when no answer was received), `since` is when these requests began to wait, and `requests` how many are waiting now. It lives only in the executor's memory and reappears with the next retry after a server restart |
| `user_id`, `api_key_id` | The creator; a batch created from the console has no `api_key_id` |
| `created_at`, `expires_at` | Creation time and expiry time (creation time plus the completion window) |
| `in_progress_at`, `finalizing_at`, `completed_at`, `failed_at`, `expired_at`, `cancelling_at`, `cancelled_at` | When each stage was reached |

```json
{"id":"batch_5a1e9d03c7b24f6e8d2a4b19","endpoint":"/v1/chat/completions","status":"in_progress","input_file_id":"file-3f9c2a7e1b6d4c8a90e5d721","input_filename":"requests.jsonl","completion_window":"24h","request_counts":{"total":1000,"completed":410,"failed":3},"metadata":{},"user_id":3,"created_at":"2026-10-28T09:00:00Z","expires_at":"2026-10-29T09:00:00Z","in_progress_at":"2026-10-28T09:00:02Z"}
```

Product error codes:

| Error code | Status | Meaning |
|---|---|---|
| `BATCH_NOT_FOUND` | 404 | The batch or file does not exist, or does not belong to the caller |
| `BATCH_NOT_CANCELLABLE` | 409 | The batch has ended, or is `finalizing` writing its result files, and no longer accepts cancelling |
| `BATCH_FILE_INVALID` | 400 | The input file is invalid; `params` is `{line, reason, detail}`, `line` 0 means the file as a whole, and `reason` is one of the validation error codes below |
| `BATCH_FILE_TOO_LARGE` | 413 | The file exceeds the limit; `params` is `{limit_mb}` |
| `BATCH_MODEL_UNKNOWN` | 400 | The `model` chosen at creation is served by no deployment, `params` is `{model}`. A deployment being deleted or already deleted does not count |
| `BATCH_MODEL_ENDPOINT` | 400 | The deployment of the `model` chosen at creation does not support the batch's endpoint, `params` is `{model, endpoint}` |
| `BATCH_FILE_MODELS_UNKNOWN` | 400 | With no `model` chosen, some of the models the lines of the input file name are served by no deployment; `params` is `{models, more}`, where `models` is the list of the first 5 names and `more` how many further ones there are (the lookups stop after a few dozen unknown models, so it may be a lower bound), and the client joins the names in the interface language. The matching warning code is `BATCH_FILE_MODELS_SLEEP_HELD`, with `params` of the same shape |
| `BATCH_FILE_MODELS_ENDPOINT` | 400 | With no `model` chosen, the deployments of some of the models the lines of the input file name do not support the batch's endpoint; `params` is `{models, more, endpoint}` |
| `BATCH_REQUEST_INVALID` | 400 | A field of the request is invalid; `params` is `{field, reason}`, for example not multipart, `file` missing, `endpoint` unsupported, or a given `endpoint` different from the `url` in the file |
| `BATCH_FILE_NOT_REPLICATED` | 503 | On a control-plane cluster, the uploaded file was not copied to a majority of the members in time and no file or task was recorded. `POST /v1/files` answers 503 with this code and can be sent again; creating a task on the console (`POST /api/v1/batches`) answers 500 `CLUSTER_WRITE_OUTCOME_UNKNOWN` with this code in `params.refused_code`: the bytes may have reached some members, so refresh to check, then upload again ([ADR 0120](../adr/0120-member-local-data-in-a-cluster.md), amendment (2026-12-11) at the end) |
| `BATCH_FILE_MEMBER_UNAVAILABLE` | 503 | On a control-plane cluster, no member that holds the file's content answers; the bytes are still there and it can be retried; `params` is `{file_id, members_tried}`, `members_tried` being the number of members tried |
| `BATCH_FILE_LOST` | 404 | On a control-plane cluster, no member holds the file's content (written before the cluster recorded content digests, and the member that had it no longer does); `params` is `{file_id}` |

Files are stored under `batch-files/` in the server data directory; on a control-plane cluster they are copied by content digest to a majority of the members, and the `/v1` routes answer the cases above with the same codes (`error.code`) and `params` ([ADR 0120](../adr/0120-member-local-data-in-a-cluster.md) decision 1).

### OpenAI-Compatible Files and Batches Endpoints

These routes are mounted under `/v1` together with the other gateway endpoints such as `/v1/chat/completions`, and authenticate with an inference API key (`Authorization: Bearer <key>`) by default, including when the server has no inference token at all; only after an administrator turns on `inference_open_access` in the security settings do they accept requests without one (see [Gateway Authentication](openai-gateway.md#认证)). A failed authentication returns 401 with the error code `invalid_api_key`. Files and batches belong to the user that owns the API key that created them: any key of the same user can access them, and other users get 404.

| Method | Path | Description |
|---|---|---|
| POST | `/v1/files` | Upload an input file, `multipart/form-data` with the fields `file` and `purpose` (only `batch`); success returns 200 and a file object |
| GET | `/v1/files` | List files; `purpose` is `batch` or `batch_output`, `limit` defaults to and is capped at 10000, `after` is the last file ID of the previous page, and only `order=desc` (newest first) is supported |
| GET | `/v1/files/{id}` | The file object |
| GET | `/v1/files/{id}/content` | The file content, `application/jsonl` |
| DELETE | `/v1/files/{id}` | Delete a file; returns `{"id","object":"file","deleted":true}`; while a batch that has not ended still reads it, returns 409 `file_in_use` |
| POST | `/v1/batches` | Create a batch; success returns 200 and the batch object |
| GET | `/v1/batches` | List batches, newest first; `limit` defaults to 20 and is capped at 100, `after` is the last batch ID of the previous page |
| GET | `/v1/batches/{id}` | The batch object |
| POST | `/v1/batches/{id}/cancel` | Cancel a batch; returns the batch object with status `cancelling`; a batch that has ended returns 409 `batch_not_cancellable` |

A list response is `{"object":"list","data":[...],"first_id","last_id","has_more"}`; when `data` is empty, `first_id` and `last_id` are `null`.

The file object:

```json
{"id":"file-3f9c2a7e1b6d4c8a90e5d721","object":"file","bytes":412,"created_at":1790000000,"filename":"requests.jsonl","purpose":"batch","status":"processed"}
```

`id` is `file-` plus 24 hexadecimal digits; `purpose` is `batch` (input) or `batch_output` (output and error files); `created_at` is Unix seconds.

The request body for creating a batch:

| Field | Requirement |
|---|---|
| `input_file_id` | Required. A file with `purpose` `batch` that the caller can see; otherwise 400 `file_not_found` (`param` is `input_file_id`) |
| `endpoint` | Required, one of `/v1/chat/completions`, `/v1/completions`, `/v1/embeddings`, and equal to the `url` of every line in the file; otherwise 400 `endpoint_mismatch` |
| `completion_window` | Required: `"24h"` (OpenAI's value) or a whole number of hours from `"1h"` to `"72h"` without leading zeros (a gpuworks extension); otherwise 400 `invalid_completion_window` (`param` is `completion_window`). `expires_at` is `created_at` plus this time |
| `metadata` | Optional, an object of string to string with at most 16 keys, keys of 1–64 characters, and values of at most 512 characters; otherwise 400 `invalid_metadata` |
| `model` | A gpuworks extension, optional. A served model name: every request is sent to it and the line's own `body.model` is replaced; omitted, each line uses its own model. It must be the served model name of a deployment not being deleted (stopped ones included), otherwise 400 `model_not_found` (`param` is `model`); 400 `model_endpoint_unsupported` when its deployment does not support the batch's endpoint. A deployment that sleeps by an operator's or a schedule's order (a request does not wake it), whose node is offline, whose start failed or that is stopped is still accepted, and the create response carries `warnings`; the requests are retried until the model serves again or the batch expires. When `model` is omitted, the platform reads the input file once at creation, and if it names a model that no deployment serves (one being deleted or already deleted does not count), it returns 400 `model_not_found` with `param` `input_file_id`; no batch is created and the file stays reusable. The error body is below, naming at most 5 models and ending with `, ...` when more: `{"error":{"message":"The input file names models that no deployment serves: A, B. Set a model to send every request to, or deploy these models first","type":"invalid_request_error","param":"input_file_id","code":"model_not_found"}}`; when some model does not support the batch's endpoint it is likewise 400 with `code` `model_endpoint_unsupported`. With `model` chosen the models in the file are not checked (an unknown `model` is still 400 `model_not_found` with `param` `model`); a model deleted after creation fails per request at run time, while the requests for a model stopped after creation wait for it to start again |

All times in the batch object are Unix seconds, and `null` when not yet reached:

```json
{"id":"batch_5a1e9d03c7b24f6e8d2a4b19","object":"batch","endpoint":"/v1/chat/completions","errors":null,"input_file_id":"file-3f9c2a7e1b6d4c8a90e5d721","completion_window":"24h","status":"in_progress","output_file_id":null,"error_file_id":null,"created_at":1790000010,"in_progress_at":1790000012,"expires_at":1790086410,"finalizing_at":null,"completed_at":null,"failed_at":null,"expired_at":null,"cancelling_at":null,"cancelled_at":null,"request_counts":{"total":1000,"completed":410,"failed":3},"metadata":null}
```

- A batch object created with a `model` has an extra `model` field (absent when none was chosen), and the create response has an extra `warnings` array `[{"code":"model_sleep_held","message":"…","param":"model"}]` (with no `model` chosen and the file's models under a held sleep, `param` is `input_file_id` and the message lists those models; a model whose node is offline, whose start failed or that is stopped is `model_waits`, one entry per state) when needed; other reads do not carry it. Both fields are gpuworks extensions that the official SDKs ignore.
- `id` is `batch_` plus 24 hexadecimal digits; `metadata` is `null` when there is none; `errors` is normally `null` and, in the `failed` status, is `{"object":"list","data":[{"code","message","param":null,"line":null}]}`.
- `status` values: `validating` (waiting for an execution slot; at most 32 batches run at once across the server), `in_progress`, `finalizing`, `completed`, `failed` (only because of a platform fault, such as the input file disappearing), `expired` (the completion window passed; requests without a result go to the error file with the code `batch_expired`), `cancelling`, `cancelled`.
- Cancellation: no new requests are sent, in-flight requests get up to 2 more minutes, and then the batch ends as `cancelled`, with the results so far kept in the output and error files.

**Input file validation**: the file is validated while it is received and the first error rejects it. The error carries `line`, its `message` starts with `Line N: `, and a rejected upload leaves no file behind.

| Item | Limit |
|---|---|
| File size | 200 MB; larger returns 413 `file_too_large` |
| Number of requests | At most 50000 non-blank lines; more returns 400 `too_many_requests` |
| Line length | 16 MiB; longer returns 400 `line_too_long` |
| Empty file | 400 `empty_file` |

Each non-blank line must be a JSON object. The validation error codes are:

| Error code | Meaning |
|---|---|
| `invalid_json_line` | The line is not a JSON object |
| `missing_custom_id` | `custom_id` is missing or not a non-empty string |
| `duplicate_custom_id` | `custom_id` is repeated in the file |
| `invalid_method` | `method` is not `POST` |
| `invalid_url` | `url` is not one of the three supported endpoints |
| `missing_body` | `body` is missing or not an object |
| `missing_model` | `body.model` is missing or not a non-empty string |
| `streaming_not_supported` | `body.stream` is `true` |

Errors of the upload request itself, all 400: `invalid_content_type`, `invalid_multipart`, `invalid_purpose` (`purpose` is not `batch`), and `missing_required_parameter` (`file` or `purpose` missing).

**Result files**: after a batch ends, `output_file_id` points to the output file of successful requests and `error_file_id` to the error file of requests that finally failed. Both are JSON Lines with `purpose` `batch_output`, one line per `custom_id`, in completion order. A line of the output file is `{"id":"batch_req_<hex>","custom_id","response":{"status_code":200,"request_id","body":{...}},"error":null}`, and a line of the error file is `{"id","custom_id","response":null|{"status_code","request_id","body"},"error":{"code","message"}}`. The output file exists only if at least one request succeeded, and the error file only if at least one request failed. Both are deleted 30 days after the batch ends and reading them afterwards returns 404 `file_not_found`; the batch keeps its counts. Input files are kept until the user deletes them.

**Which requests are retried**: when the answer is HTTP 200 but some choice has `finish_reason` `abort`, or is 503, 429, 408, any other 5xx, or a transport error, the request is retried with exponential backoff (starting at 2 seconds, doubling, capped at 60 seconds, honoring `Retry-After`, with jitter) until the batch expires and does not count as failed; any other 4xx is a final failure.

**Error format**: these routes return errors in OpenAI's format, and file validation errors carry an extra `line`:

```json
{"error":{"message":"Line 2: custom_id must be a non-empty string","type":"invalid_request_error","param":null,"code":"missing_custom_id","line":2}}
```

| Status | `code` | Scenario |
|---|---|---|
| 400 | `invalid_json`, `invalid_limit`, `invalid_order`, `invalid_endpoint`, `invalid_completion_window`, `invalid_metadata`, `endpoint_mismatch`, `file_not_found`, `invalid_purpose`, `model_not_found`, `model_endpoint_unsupported` | Invalid batch creation or list parameters; the input file validation codes are listed above |
| 401 | `invalid_api_key` | The API key is missing or invalid; `/v1` requires one by default, and a request without a key is accepted only when an administrator turned on `inference_open_access` |
| 403 | `user_disabled` | The key is valid, but the account it belongs to is disabled; it works again once an administrator enables the account |
| 403 | `tenant_disabled` | The key is valid, but the tenant of the account it belongs to is disabled; it works again once a platform administrator enables the tenant |
| 403 | `ACTION_NOT_ALLOWED` | The account that owns the key may not perform the route's action (`batches.read` for a read, `batches.submit` for a write): an [action restriction](#路由的动作) an extension pushed does not allow it; carries `params.action`, for example `{"error":{"message":"this API key's account may not take action batches.submit","type":"permission_error","param":null,"code":"ACTION_NOT_ALLOWED","params":{"action":"batches.submit"}}}`. It does not occur without restrictions |
| 404 | `file_not_found`, `batch_not_found`, `not_found` | The object does not exist or does not belong to the caller; unknown path |
| 405 | `method_not_allowed` | The path does not support the method |
| 409 | `file_in_use`, `batch_not_cancellable`, `tenant_disabled` | Deleting a file still read by a batch that has not ended; cancelling a batch that has ended; creating a batch after the key was checked, when the tenant was disabled meanwhile (batches already created run to the end) |
| 413 | `file_too_large` | The upload exceeds 200 MB |
| 503 | `service_unavailable` | A key was presented, but the server cannot read the key's record right now (for example, the control-plane database is changing leader), so it cannot check it; carries `Retry-After: 2`. Keep the key and send the request again |

**Execution and limits**: a batch's requests take the same gateway path as a client's request (routing by `body.model`, on-demand wake of sleeping deployments, usage counting, and request records attributed to the API key and user that created the batch). Each batch runs 8 requests at a time and all batches together have at most 64 requests in flight; progress is saved about every 5 seconds, and after a server restart unfinished batches resume from the latest checkpoint without sending again the requests that already have a result.

## Route Actions

Every core management route declares the action it performs ([ADR 0101](../adr/0101-action-authorization.md)). An action's scope is the data it acts on: `tenant` (a tenant's data), `catalog` (the platform catalog every tenant shares, used only for reads of models, images and templates) or `platform` (platform data or the installation as a whole). Its level is whether the caller must be an administrator: an administrator's action answers a member with `403 ADMINISTRATOR_REQUIRED`, which is `JWT(admin)` in the authentication column of the tables. Every route of one action has the same level.

The role ceiling decides which actions a caller may perform: an administrator in the default tenant may perform every action, and a member of the default tenant every member-level action (platform-scope ones included); an administrator of another tenant may perform only tenant- and catalog-scope actions, and a member only the member-level ones among them. When only the level is missing, the answer is `403 ADMINISTRATOR_REQUIRED`; when the action's scope is outside the caller's tenant, it is `403 ACTION_NOT_ALLOWED` with the action name in `params.action`. While there is only the default tenant and no action restriction, only the former occurs.

An extension compiled into the server can push action restrictions (the pushed table `actions.restrictions`), narrowing the role ceiling per tenant and per account: an account's effective actions are the ceiling ∩ its tenant's row ∩ its own row, no row leaves the ceiling, and several extensions' rows for the same key intersect. A restricted action is answered `403 ACTION_NOT_ALLOWED` (with `params.extension` on an extension route); a missing level is still answered `ADMINISTRATOR_REQUIRED` first. Platform administrators and the local administrator are not bound by restrictions. Restrictions apply alike to sessions, platform tokens, the assistant's and MCP's reads, and the API key on the `/v1` batch routes; the console manifest's `actions` are the core actions the caller may perform now.

The routes without an action are a closed list: routes outside management authentication (sign-in and its options, `readyz`, `GET /api/v1/branding`, the kube and slurm routes reached with an enrollment token, the agent connection, the install script, the `/v1/*` inference endpoints and the console files), the account's own routes (`auth/me`, `auth/activity`, `auth/password`, `auth/display-name`, `auth/mfa` with its enrollment and removal, reading notices and marking them read, `console/manifest`, `healthz`, `events`) and static dictionaries (`engines`, `accelerator-vendors`). A route with method `*` is mounted for every method. The `/v1` batch routes apply the same actions to the account that owns the API key. A few actions have no route of their own; a handler checks them on part of a request: `batches.read_all` (seeing everyone's batches), `apikeys.manage_all` (seeing and managing everyone's keys), `priority_classes.assign` for binding a priority class when creating a key or choosing one for a benchmark, and `images.manage` for a local image import.

<!-- route-actions:begin (make api-docs) -->

| Method | Path | Action | Scope | Level |
|---|---|---|---|---|
| DELETE | `/api/v1/access-address` | `server.configure` | platform | administrator |
| GET | `/api/v1/access-address` | `server.configure` | platform | administrator |
| PUT | `/api/v1/access-address` | `server.configure` | platform | administrator |
| POST | `/api/v1/access-address/check` | `server.configure` | platform | administrator |
| POST | `/api/v1/access-address/retry` | `server.configure` | platform | administrator |
| GET | `/api/v1/agent-upgrades` | `agent_upgrades.read` | platform | member |
| POST | `/api/v1/agent-upgrades` | `agent_upgrades.manage` | platform | administrator |
| POST | `/api/v1/agent-upgrades/preview` | `agent_upgrades.manage` | platform | administrator |
| GET | `/api/v1/agent-upgrades/summary` | `agent_upgrades.read` | platform | member |
| GET | `/api/v1/agent-upgrades/{id}` | `agent_upgrades.read` | platform | member |
| POST | `/api/v1/agent-upgrades/{id}/continue-preview` | `agent_upgrades.manage` | platform | administrator |
| GET | `/api/v1/agent-upgrades/{id}/items` | `agent_upgrades.read` | platform | member |
| POST | `/api/v1/agent-upgrades/{id}/items/{uuid}/release` | `agent_upgrades.manage` | platform | administrator |
| POST | `/api/v1/agent-upgrades/{id}/stop` | `agent_upgrades.manage` | platform | administrator |
| GET | `/api/v1/agent/rejects` | `nodes.read` | platform | member |
| GET | `/api/v1/agent/upgrade-errors` | `agent_upgrades.read` | platform | member |
| POST | `/api/v1/ai/ask` | `ai.ask` | tenant | member |
| GET | `/api/v1/ai/available` | `ai.ask` | tenant | member |
| GET | `/api/v1/ai/configs` | `ai.configure` | platform | member |
| POST | `/api/v1/ai/configs` | `ai.configure` | platform | member |
| POST | `/api/v1/ai/configs/test` | `ai.configure` | platform | member |
| DELETE | `/api/v1/ai/configs/{id}` | `ai.configure` | platform | member |
| PATCH | `/api/v1/ai/configs/{id}` | `ai.configure` | platform | member |
| GET | `/api/v1/ai/instances/{uuid}/findings` | `ai.ask` | tenant | member |
| GET | `/api/v1/ai/models/{id}/fit` | `ai.ask` | tenant | member |
| GET | `/api/v1/ai/presets` | `ai.configure` | platform | member |
| GET | `/api/v1/analytics/gpu-time` | `usage.read` | tenant | member |
| GET | `/api/v1/analytics/gpus` | `fleet.read` | platform | member |
| GET | `/api/v1/analytics/key-usage` | `usage.read_keys` | tenant | member |
| GET | `/api/v1/analytics/quality` | `usage.read` | tenant | member |
| GET | `/api/v1/analytics/usage` | `usage.read` | tenant | member |
| GET | `/api/v1/apikeys` | `apikeys.read` | tenant | member |
| POST | `/api/v1/apikeys` | `apikeys.manage` | tenant | member |
| DELETE | `/api/v1/apikeys/{prefix}` | `apikeys.manage` | tenant | member |
| PUT | `/api/v1/apikeys/{prefix}/priority` | `priority_classes.assign` | platform | administrator |
| PUT | `/api/v1/apikeys/{prefix}/scope` | `apikeys.manage` | tenant | member |
| GET | `/api/v1/batches` | `batches.read` | tenant | member |
| POST | `/api/v1/batches` | `batches.create` | tenant | administrator |
| GET | `/api/v1/batches/dictionary` | `batches.read` | tenant | member |
| GET | `/api/v1/batches/{id}` | `batches.read` | tenant | member |
| POST | `/api/v1/batches/{id}/cancel` | `batches.cancel` | tenant | administrator |
| GET | `/api/v1/batches/{id}/files/{kind}` | `batches.read` | tenant | member |
| GET | `/api/v1/benchmarks` | `benchmarks.read` | tenant | member |
| POST | `/api/v1/benchmarks` | `benchmarks.run` | tenant | member |
| POST | `/api/v1/benchmarks/datasets/import` | `benchmarks.run` | tenant | member |
| GET | `/api/v1/benchmarks/meta` | `benchmarks.read` | tenant | member |
| POST | `/api/v1/benchmarks/models` | `benchmarks.run` | tenant | member |
| POST | `/api/v1/benchmarks/probe` | `benchmarks.run` | tenant | member |
| POST | `/api/v1/benchmarks/tokenizers/import` | `benchmarks.run` | tenant | member |
| DELETE | `/api/v1/benchmarks/{id}` | `benchmarks.delete` | tenant | member |
| GET | `/api/v1/benchmarks/{id}` | `benchmarks.read` | tenant | member |
| POST | `/api/v1/benchmarks/{id}/cancel` | `benchmarks.run` | tenant | member |
| GET | `/api/v1/benchmarks/{id}/curve` | `benchmarks.read` | tenant | member |
| GET | `/api/v1/benchmarks/{id}/points/{seq}/detail` | `benchmarks.read` | tenant | member |
| GET | `/api/v1/benchmarks/{id}/points/{seq}/timeline` | `benchmarks.read` | tenant | member |
| GET | `/api/v1/benchmarks/{id}/report` | `benchmarks.read` | tenant | member |
| PATCH | `/api/v1/branding` | `settings.manage` | platform | administrator |
| GET | `/api/v1/community/copies` | `templates.read` | catalog | member |
| DELETE | `/api/v1/community/copies/{id}` | `templates.manage` | platform | administrator |
| POST | `/api/v1/community/copies/{id}/clone` | `templates.manage` | platform | administrator |
| POST | `/api/v1/community/imports` | `templates.manage` | platform | administrator |
| POST | `/api/v1/community/imports/preview` | `templates.manage` | platform | administrator |
| POST | `/api/v1/community/imports/resolve-link` | `templates.read` | catalog | member |
| GET | `/api/v1/community/plans` | `templates.read` | catalog | member |
| GET | `/api/v1/community/plans/{plan_id}` | `templates.read` | catalog | member |
| DELETE | `/api/v1/community/stages/{id}` | `templates.manage` | platform | administrator |
| GET | `/api/v1/dashboard/attention` | `fleet.read` | platform | member |
| GET | `/api/v1/dashboard/summary` | `fleet.read` | platform | member |
| GET | `/api/v1/data-retention` | `settings.read` | platform | member |
| PUT | `/api/v1/data-retention` | `settings.manage` | platform | administrator |
| GET | `/api/v1/data-retention/status` | `settings.read` | platform | member |
| GET | `/api/v1/deployments` | `deployments.read` | tenant | member |
| POST | `/api/v1/deployments` | `deployments.create` | tenant | member |
| POST | `/api/v1/deployments/preflight` | `deployments.create` | tenant | member |
| DELETE | `/api/v1/deployments/{id}` | `deployments.delete` | tenant | member |
| GET | `/api/v1/deployments/{id}` | `deployments.read` | tenant | member |
| PUT | `/api/v1/deployments/{id}` | `deployments.update` | tenant | member |
| GET | `/api/v1/deployments/{id}/candidates` | `deployments.read` | tenant | member |
| POST | `/api/v1/deployments/{id}/catalog-template` | `deployments.read` | tenant | member |
| POST | `/api/v1/deployments/{id}/clone` | `deployments.create` | tenant | member |
| PUT | `/api/v1/deployments/{id}/dgpu` | `deployments.update` | tenant | member |
| GET | `/api/v1/deployments/{id}/draft` | `deployments.update` | tenant | member |
| GET | `/api/v1/deployments/{id}/events` | `deployments.read` | tenant | member |
| GET | `/api/v1/deployments/{id}/example` | `deployments.read` | tenant | member |
| PUT | `/api/v1/deployments/{id}/health-check` | `deployments.update` | tenant | member |
| POST | `/api/v1/deployments/{id}/image-sources/refresh` | `deployments.update` | tenant | member |
| PUT | `/api/v1/deployments/{id}/node-replacement` | `deployments.update` | tenant | member |
| PUT | `/api/v1/deployments/{id}/pd` | `deployments.update` | tenant | member |
| PUT | `/api/v1/deployments/{id}/placement-mode` | `deployments.update` | tenant | member |
| PUT | `/api/v1/deployments/{id}/replicas` | `deployments.operate` | tenant | member |
| PUT | `/api/v1/deployments/{id}/requirements` | `deployments.update` | tenant | member |
| POST | `/api/v1/deployments/{id}/restart` | `deployments.operate` | tenant | member |
| PUT | `/api/v1/deployments/{id}/routing` | `deployments.update` | tenant | member |
| GET | `/api/v1/deployments/{id}/schedule` | `deployments.read` | tenant | member |
| POST | `/api/v1/deployments/{id}/schedule` | `deployments.update` | tenant | member |
| DELETE | `/api/v1/deployments/{id}/schedule/{sid}` | `deployments.update` | tenant | member |
| PUT | `/api/v1/deployments/{id}/schedule/{sid}` | `deployments.update` | tenant | member |
| POST | `/api/v1/deployments/{id}/sleep` | `deployments.operate` | tenant | member |
| POST | `/api/v1/deployments/{id}/start` | `deployments.operate` | tenant | member |
| POST | `/api/v1/deployments/{id}/stop` | `deployments.operate` | tenant | member |
| PUT | `/api/v1/deployments/{id}/tokenize` | `deployments.update` | tenant | member |
| POST | `/api/v1/deployments/{id}/units/retry` | `deployments.operate` | tenant | member |
| POST | `/api/v1/deployments/{id}/units/suggest` | `deployments.read` | tenant | member |
| POST | `/api/v1/deployments/{id}/wake` | `deployments.operate` | tenant | member |
| POST | `/api/v1/deployments/{id}/wake-on-request` | `deployments.operate` | tenant | member |
| DELETE | `/api/v1/deployments/{id}/wake-waiting` | `deployments.operate` | tenant | member |
| PUT | `/api/v1/deployments/{id}/yield-policy` | `deployments.update` | tenant | member |
| GET | `/api/v1/dgpus` | `fleet.read` | platform | member |
| GET | `/api/v1/diagnostics/bundles` | `diagnostics.manage` | platform | administrator |
| POST | `/api/v1/diagnostics/bundles` | `diagnostics.manage` | platform | administrator |
| GET | `/api/v1/diagnostics/bundles/{id}` | `diagnostics.manage` | platform | administrator |
| GET | `/api/v1/diagnostics/bundles/{id}/download` | `diagnostics.manage` | platform | administrator |
| DELETE | `/api/v1/diagnostics/debug-session` | `diagnostics.manage` | platform | administrator |
| GET | `/api/v1/diagnostics/debug-session` | `diagnostics.manage` | platform | administrator |
| POST | `/api/v1/diagnostics/debug-session` | `diagnostics.manage` | platform | administrator |
| POST | `/api/v1/evaluate` | `deployments.create` | tenant | member |
| GET | `/api/v1/experience` | `server.configure` | platform | administrator |
| PUT | `/api/v1/experience/enabled` | `server.configure` | platform | administrator |
| POST | `/api/v1/experience/password` | `server.configure` | platform | administrator |
| POST | `/api/v1/experience/reset` | `server.configure` | platform | administrator |
| GET | `/api/v1/gpus` | `fleet.read` | platform | member |
| DELETE | `/api/v1/image-series/{id}` | `images.manage` | platform | administrator |
| GET | `/api/v1/images` | `images.read` | catalog | member |
| GET | `/api/v1/images/community/browse` | `images.read` | catalog | member |
| GET | `/api/v1/images/community/repos` | `images.read` | catalog | member |
| GET | `/api/v1/images/engines` | `images.read` | catalog | member |
| POST | `/api/v1/images/import` | `images.manage` | platform | administrator |
| POST | `/api/v1/images/nodes/{uuid}/preview-archive-path` | `images.manage` | platform | administrator |
| GET | `/api/v1/images/nodes/{uuid}/runtime-images` | `images.manage` | platform | administrator |
| POST | `/api/v1/images/nodes/{uuid}/runtime-images/inspect` | `images.manage` | platform | administrator |
| POST | `/api/v1/images/preview-archive-url` | `images.manage` | platform | administrator |
| POST | `/api/v1/images/sync` | `images.manage` | platform | administrator |
| GET | `/api/v1/images/versions` | `images.read` | catalog | member |
| PATCH | `/api/v1/images/versions/{id}` | `images.manage` | platform | administrator |
| DELETE | `/api/v1/images/{id}` | `images.manage` | platform | administrator |
| GET | `/api/v1/images/{id}` | `images.read` | catalog | member |
| PATCH | `/api/v1/images/{id}` | `images.manage` | platform | administrator |
| DELETE | `/api/v1/images/{id}/nodes/{uuid}` | `images.manage` | platform | administrator |
| POST | `/api/v1/images/{id}/nodes/{uuid}/cancel` | `images.distribute` | platform | member |
| POST | `/api/v1/images/{id}/nodes/{uuid}/inspect` | `images.manage` | platform | administrator |
| POST | `/api/v1/images/{id}/nodes/{uuid}/sync` | `images.distribute` | platform | member |
| POST | `/api/v1/images/{id}/nodes/{uuid}/sync/probe` | `images.distribute` | platform | member |
| POST | `/api/v1/images/{id}/nodes/{uuid}/sync/retry` | `images.distribute` | platform | member |
| DELETE | `/api/v1/inference-templates` | `templates.manage` | platform | administrator |
| GET | `/api/v1/inference-templates` | `templates.read` | catalog | member |
| GET | `/api/v1/inference-templates/channels` | `templates.read` | catalog | member |
| GET | `/api/v1/inference-templates/channels/{channel}` | `templates.read` | catalog | member |
| POST | `/api/v1/inference-templates/channels/{channel}` | `templates.manage` | platform | administrator |
| GET | `/api/v1/inference-templates/channels/{channel}/spec` | `templates.read` | catalog | member |
| GET | `/api/v1/inference-templates/chips` | `templates.read` | catalog | member |
| GET | `/api/v1/inference-templates/chips/resolve` | `templates.read` | catalog | member |
| POST | `/api/v1/inference-templates/clone` | `templates.manage` | platform | administrator |
| POST | `/api/v1/inference-templates/evaluate` | `templates.manage` | platform | administrator |
| GET | `/api/v1/inference-templates/export` | `templates.manage` | platform | administrator |
| GET | `/api/v1/inference-templates/export/{digest}` | `templates.manage` | platform | administrator |
| POST | `/api/v1/inference-templates/import` | `templates.manage` | platform | administrator |
| GET | `/api/v1/inference-templates/index` | `templates.read` | catalog | member |
| GET | `/api/v1/inference-templates/model/*` | `templates.read` | catalog | member |
| GET | `/api/v1/inference-templates/my-chips` | `templates.read` | catalog | member |
| POST | `/api/v1/inference-templates/official` | `templates.manage` | platform | administrator |
| GET | `/api/v1/inference-templates/organizations` | `templates.read` | catalog | member |
| GET | `/api/v1/inference-templates/schema` | `templates.read` | catalog | member |
| DELETE | `/api/v1/inference-templates/spec` | `templates.manage` | platform | administrator |
| GET | `/api/v1/inference-templates/summary` | `templates.read` | catalog | member |
| POST | `/api/v1/inference-templates/sync` | `templates.manage` | platform | administrator |
| GET | `/api/v1/inference-templates/weight-models` | `templates.read` | catalog | member |
| GET | `/api/v1/inference-templates/weight-source-probe` | `templates.read` | catalog | member |
| GET | `/api/v1/inference-templates/yaml` | `templates.read` | catalog | member |
| GET | `/api/v1/instances` | `instances.read` | tenant | member |
| GET | `/api/v1/instances/{uuid}` | `instances.read` | tenant | member |
| GET | `/api/v1/instances/{uuid}/events` | `instances.read` | tenant | member |
| GET | `/api/v1/instances/{uuid}/launch-facts` | `instances.read` | tenant | member |
| GET | `/api/v1/instances/{uuid}/logs` | `logs.read` | tenant | member |
| POST | `/api/v1/instances/{uuid}/restart` | `instances.operate` | tenant | member |
| POST | `/api/v1/instances/{uuid}/sleep` | `instances.operate` | tenant | member |
| POST | `/api/v1/instances/{uuid}/wake` | `instances.operate` | tenant | member |
| GET | `/api/v1/kube/clusters` | `clusters.read` | platform | member |
| POST | `/api/v1/kube/clusters` | `clusters.manage` | platform | administrator |
| DELETE | `/api/v1/kube/clusters/{uuid}` | `clusters.manage` | platform | administrator |
| PUT | `/api/v1/kube/clusters/{uuid}` | `clusters.manage` | platform | administrator |
| POST | `/api/v1/kube/clusters/{uuid}/apply` | `clusters.manage` | platform | administrator |
| GET | `/api/v1/kube/clusters/{uuid}/manifest` | `clusters.manage` | platform | administrator |
| PUT | `/api/v1/kube/clusters/{uuid}/pools` | `clusters.manage` | platform | administrator |
| POST | `/api/v1/kube/clusters/{uuid}/remove` | `clusters.manage` | platform | administrator |
| POST | `/api/v1/kube/clusters/{uuid}/revoke` | `clusters.manage` | platform | administrator |
| GET | `/api/v1/kube/clusters/{uuid}/rollout` | `clusters.manage` | platform | administrator |
| GET | `/api/v1/kube/defaults` | `clusters.read` | platform | member |
| POST | `/api/v1/kube/precheck` | `clusters.manage` | platform | administrator |
| GET | `/api/v1/limits` | `limits.read` | tenant | member |
| GET | `/api/v1/logs/context` | `logs.read` | tenant | member |
| GET | `/api/v1/logs/histogram` | `logs.read` | tenant | member |
| GET | `/api/v1/logs/search` | `logs.read` | tenant | member |
| POST | `/api/v1/mcp` | `mcp.call` | tenant | member |
| PUT | `/api/v1/mcp/settings` | `mcp.configure` | platform | administrator |
| GET | `/api/v1/mcp/status` | `mcp.call` | tenant | member |
| GET | `/api/v1/metrics/plugins` | `plugins.read` | platform | administrator |
| GET | `/api/v1/metrics/query` | `fleet.read` | platform | member |
| GET | `/api/v1/models` | `models.read` | catalog | member |
| POST | `/api/v1/models` | `models.create` | platform | member |
| POST | `/api/v1/models/batch-delete` | `models.delete` | platform | administrator |
| GET | `/api/v1/models/catalog` | `models.read` | catalog | member |
| POST | `/api/v1/models/local` | `models.create` | platform | member |
| POST | `/api/v1/models/local/preview` | `models.create` | platform | member |
| GET | `/api/v1/models/presence` | `models.read` | catalog | member |
| POST | `/api/v1/models/preview-url` | `models.create` | platform | member |
| POST | `/api/v1/models/quick-register` | `models.create` | platform | member |
| POST | `/api/v1/models/register-url` | `models.create` | platform | member |
| DELETE | `/api/v1/models/{id}` | `models.delete` | platform | administrator |
| GET | `/api/v1/models/{id}` | `models.read` | catalog | member |
| PATCH | `/api/v1/models/{id}` | `models.update` | platform | member |
| POST | `/api/v1/models/{id}/copy` | `models.distribute` | platform | member |
| POST | `/api/v1/models/{id}/download` | `models.distribute` | platform | member |
| POST | `/api/v1/models/{id}/download/cancel` | `models.distribute` | platform | member |
| PATCH | `/api/v1/models/{id}/inference-config` | `models.update` | platform | member |
| GET | `/api/v1/models/{id}/logo` | `models.read` | catalog | member |
| POST | `/api/v1/models/{id}/metadata/refresh` | `models.update` | platform | member |
| DELETE | `/api/v1/models/{id}/nodes/{uuid}` | `models.delete` | platform | administrator |
| POST | `/api/v1/models/{id}/nodes/{uuid}/cache/retry` | `models.distribute` | platform | member |
| POST | `/api/v1/models/{id}/nodes/{uuid}/sync` | `models.distribute` | platform | member |
| POST | `/api/v1/models/{id}/nodes/{uuid}/sync/cancel` | `models.distribute` | platform | member |
| POST | `/api/v1/models/{id}/nodes/{uuid}/sync/probe` | `models.distribute` | platform | member |
| POST | `/api/v1/models/{id}/register-path` | `models.distribute` | platform | member |
| DELETE | `/api/v1/models/{id}/storages/{storage_id}` | `models.delete` | platform | administrator |
| GET | `/api/v1/monitor/deployments/{id}` | `monitor.read` | tenant | member |
| GET | `/api/v1/monitor/deployments/{id}/latency` | `monitor.read` | tenant | member |
| GET | `/api/v1/monitor/deployments/{id}/requests` | `monitor.read` | tenant | member |
| GET | `/api/v1/monitor/deployments/{id}/signals` | `monitor.read` | tenant | member |
| GET | `/api/v1/monitor/distributions` | `monitor.read` | tenant | member |
| GET | `/api/v1/monitor/metrics` | `monitor.read` | tenant | member |
| GET | `/api/v1/monitor/overview` | `fleet.read` | platform | member |
| GET | `/api/v1/monitor/requests/lookup` | `monitor.read` | tenant | member |
| GET | `/api/v1/monitor/series` | `monitor.read` | tenant | member |
| GET | `/api/v1/networks` | `networks.read` | platform | member |
| POST | `/api/v1/networks` | `networks.manage` | platform | administrator |
| DELETE | `/api/v1/networks/{id}` | `networks.manage` | platform | administrator |
| GET | `/api/v1/networks/{id}` | `networks.read` | platform | member |
| PUT | `/api/v1/networks/{id}` | `networks.manage` | platform | administrator |
| POST | `/api/v1/networks/{id}/attachments` | `networks.manage` | platform | administrator |
| POST | `/api/v1/networks/{id}/attachments/batch` | `networks.manage` | platform | administrator |
| DELETE | `/api/v1/networks/{id}/attachments/{attachmentID}` | `networks.manage` | platform | administrator |
| PUT | `/api/v1/networks/{id}/attachments/{attachmentID}` | `networks.manage` | platform | administrator |
| PUT | `/api/v1/networks/{id}/attachments/{attachmentID}/label` | `networks.manage` | platform | administrator |
| POST | `/api/v1/networks/{id}/hcas` | `networks.manage` | platform | administrator |
| GET | `/api/v1/networks/{id}/search` | `networks.read` | platform | member |
| POST | `/api/v1/networks/{id}/tests` | `networks.test` | platform | administrator |
| POST | `/api/v1/networks/{id}/tests/estimate` | `networks.test` | platform | administrator |
| GET | `/api/v1/nodes` | `nodes.read` | platform | member |
| POST | `/api/v1/nodes` | `nodes.enroll` | platform | administrator |
| GET | `/api/v1/nodes/facets` | `nodes.read` | platform | member |
| POST | `/api/v1/nodes/install` | `nodes.enroll` | platform | administrator |
| PATCH | `/api/v1/nodes/management-roles` | `networks.manage` | platform | administrator |
| POST | `/api/v1/nodes/precheck` | `nodes.enroll` | platform | administrator |
| DELETE | `/api/v1/nodes/{uuid}` | `nodes.delete` | platform | member |
| GET | `/api/v1/nodes/{uuid}` | `nodes.read` | platform | member |
| PATCH | `/api/v1/nodes/{uuid}/accelerator` | `nodes.update` | platform | member |
| POST | `/api/v1/nodes/{uuid}/connection-diagnostics` | `nodes.access` | platform | administrator |
| POST | `/api/v1/nodes/{uuid}/doctor` | `nodes.operate` | platform | member |
| POST | `/api/v1/nodes/{uuid}/evict` | `nodes.operate` | platform | member |
| GET | `/api/v1/nodes/{uuid}/fs` | `nodes.read` | platform | member |
| POST | `/api/v1/nodes/{uuid}/gpus/recheck` | `nodes.operate` | platform | member |
| PUT | `/api/v1/nodes/{uuid}/gpus/scheduling` | `nodes.operate` | platform | member |
| GET | `/api/v1/nodes/{uuid}/health-checks` | `nodes.read` | platform | member |
| GET | `/api/v1/nodes/{uuid}/health-checks/detail` | `nodes.read` | platform | member |
| GET | `/api/v1/nodes/{uuid}/health-records` | `nodes.read` | platform | member |
| PUT | `/api/v1/nodes/{uuid}/labels` | `nodes.update` | platform | member |
| PUT | `/api/v1/nodes/{uuid}/management-roles` | `networks.manage` | platform | administrator |
| PATCH | `/api/v1/nodes/{uuid}/name` | `nodes.update` | platform | member |
| GET | `/api/v1/nodes/{uuid}/network` | `nodes.read` | platform | member |
| PUT | `/api/v1/nodes/{uuid}/network` | `networks.manage` | platform | administrator |
| GET | `/api/v1/nodes/{uuid}/networks` | `networks.read` | platform | member |
| GET | `/api/v1/nodes/{uuid}/pull-proxy` | `pull.read` | platform | member |
| POST | `/api/v1/nodes/{uuid}/recovery/probe` | `nodes.access` | platform | administrator |
| GET | `/api/v1/nodes/{uuid}/replicas` | `nodes.read` | platform | member |
| PATCH | `/api/v1/nodes/{uuid}/runtime` | `nodes.update` | platform | member |
| POST | `/api/v1/nodes/{uuid}/runtime/restart` | `pull.manage` | platform | administrator |
| PUT | `/api/v1/nodes/{uuid}/scheduling` | `nodes.operate` | platform | member |
| PUT | `/api/v1/nodes/{uuid}/server-dial-address` | `nodes.access` | platform | administrator |
| PUT | `/api/v1/nodes/{uuid}/server-url` | `nodes.access` | platform | administrator |
| DELETE | `/api/v1/nodes/{uuid}/ssh` | `nodes.access` | platform | administrator |
| GET | `/api/v1/nodes/{uuid}/ssh` | `nodes.read` | platform | member |
| PUT | `/api/v1/nodes/{uuid}/ssh` | `nodes.access` | platform | administrator |
| GET | `/api/v1/nodes/{uuid}/terminal` | `nodes.terminal` | platform | administrator |
| GET | `/api/v1/nodes/{uuid}/terminal/settings` | `nodes.terminal` | platform | administrator |
| POST | `/api/v1/nodes/{uuid}/token/regenerate` | `nodes.access` | platform | administrator |
| POST | `/api/v1/nodes/{uuid}/upgrade` | `nodes.operate` | platform | member |
| GET | `/api/v1/peer-transfers` | `fleet.read` | platform | member |
| GET | `/api/v1/platform-tokens` | `platform_tokens.manage` | tenant | member |
| POST | `/api/v1/platform-tokens` | `platform_tokens.manage` | tenant | member |
| DELETE | `/api/v1/platform-tokens/{id}` | `platform_tokens.manage` | tenant | member |
| GET | `/api/v1/playground/models` | `playground.use` | tenant | member |
| GET | `/api/v1/playground/openapi.json` | `playground.use` | tenant | member |
| * | `/api/v1/playground/v1/*` | `playground.use` | tenant | member |
| GET | `/api/v1/plugins` | `plugins.read` | platform | administrator |
| GET | `/api/v1/plugins/catalog` | `plugins.read` | platform | administrator |
| POST | `/api/v1/plugins/install` | `plugins.manage` | platform | administrator |
| GET | `/api/v1/plugins/overrides` | `plugins.read` | platform | administrator |
| POST | `/api/v1/plugins/overrides` | `plugins.manage` | platform | administrator |
| DELETE | `/api/v1/plugins/overrides/{oid}` | `plugins.manage` | platform | administrator |
| DELETE | `/api/v1/plugins/{id}` | `plugins.manage` | platform | administrator |
| POST | `/api/v1/plugins/{id}/disable` | `plugins.manage` | platform | administrator |
| POST | `/api/v1/plugins/{id}/enable` | `plugins.manage` | platform | administrator |
| GET | `/api/v1/plugins/{id}/impact` | `plugins.read` | platform | administrator |
| GET | `/api/v1/plugins/{id}/logs` | `plugins.read` | platform | administrator |
| POST | `/api/v1/plugins/{id}/restart` | `plugins.manage` | platform | administrator |
| POST | `/api/v1/plugins/{id}/rollback` | `plugins.manage` | platform | administrator |
| GET | `/api/v1/plugins/{id}/state` | `plugins.read` | platform | administrator |
| POST | `/api/v1/plugins/{id}/upgrade` | `plugins.manage` | platform | administrator |
| GET | `/api/v1/priority-classes` | `priority_classes.read` | platform | member |
| POST | `/api/v1/priority-classes` | `priority_classes.manage` | platform | administrator |
| DELETE | `/api/v1/priority-classes/{name}` | `priority_classes.manage` | platform | administrator |
| PUT | `/api/v1/priority-classes/{name}` | `priority_classes.manage` | platform | administrator |
| PUT | `/api/v1/priority-classes/{name}/default` | `priority_classes.manage` | platform | administrator |
| GET | `/api/v1/providers` | `providers.read` | platform | member |
| POST | `/api/v1/providers` | `providers.manage` | platform | member |
| GET | `/api/v1/providers/kinds` | `providers.read` | platform | member |
| POST | `/api/v1/providers/test` | `providers.manage` | platform | member |
| DELETE | `/api/v1/providers/{id}` | `providers.manage` | platform | member |
| GET | `/api/v1/providers/{id}` | `providers.read` | platform | member |
| PUT | `/api/v1/providers/{id}` | `providers.manage` | platform | member |
| GET | `/api/v1/providers/{id}/clusters` | `providers.read` | platform | member |
| GET | `/api/v1/providers/{id}/hpc-clusters` | `providers.read` | platform | member |
| POST | `/api/v1/providers/{id}/install` | `providers.instances` | platform | member |
| GET | `/api/v1/providers/{id}/instances` | `providers.read` | platform | member |
| POST | `/api/v1/providers/{id}/instances` | `providers.instances` | platform | member |
| DELETE | `/api/v1/providers/{id}/instances/{externalID}` | `providers.instances` | platform | member |
| POST | `/api/v1/providers/{id}/instances/{externalID}/power` | `providers.instances` | platform | member |
| POST | `/api/v1/providers/{id}/instances/{externalID}/resize` | `providers.instances` | platform | member |
| POST | `/api/v1/providers/{id}/sync` | `providers.manage` | platform | member |
| POST | `/api/v1/providers/{id}/test` | `providers.manage` | platform | member |
| GET | `/api/v1/pull/credentials` | `pull_credentials.manage` | platform | administrator |
| POST | `/api/v1/pull/credentials` | `pull_credentials.manage` | platform | administrator |
| DELETE | `/api/v1/pull/credentials/{id}` | `pull_credentials.manage` | platform | administrator |
| PUT | `/api/v1/pull/credentials/{id}` | `pull_credentials.manage` | platform | administrator |
| POST | `/api/v1/pull/credentials/{id}/test` | `pull_credentials.manage` | platform | administrator |
| GET | `/api/v1/pull/metadata-sources` | `pull.read` | platform | member |
| GET | `/api/v1/pull/proxies` | `pull.read` | platform | member |
| POST | `/api/v1/pull/proxies` | `pull.manage` | platform | administrator |
| PUT | `/api/v1/pull/proxies/order` | `pull.manage` | platform | administrator |
| DELETE | `/api/v1/pull/proxies/{id}` | `pull.manage` | platform | administrator |
| PUT | `/api/v1/pull/proxies/{id}` | `pull.manage` | platform | administrator |
| GET | `/api/v1/pull/registry-credentials` | `pull_credentials.manage` | platform | administrator |
| POST | `/api/v1/pull/registry-credentials` | `pull_credentials.manage` | platform | administrator |
| DELETE | `/api/v1/pull/registry-credentials/{id}` | `pull_credentials.manage` | platform | administrator |
| PUT | `/api/v1/pull/registry-credentials/{id}` | `pull_credentials.manage` | platform | administrator |
| POST | `/api/v1/pull/registry-credentials/{id}/test` | `pull_credentials.manage` | platform | administrator |
| GET | `/api/v1/pull/source-rules` | `pull.read` | platform | member |
| POST | `/api/v1/pull/source-rules` | `pull.manage` | platform | administrator |
| PUT | `/api/v1/pull/source-rules/order` | `pull.manage` | platform | administrator |
| POST | `/api/v1/pull/source-rules/test` | `pull.manage` | platform | administrator |
| DELETE | `/api/v1/pull/source-rules/{id}` | `pull.manage` | platform | administrator |
| PUT | `/api/v1/pull/source-rules/{id}` | `pull.manage` | platform | administrator |
| GET | `/api/v1/pull/sync-groups` | `pull.read` | platform | member |
| POST | `/api/v1/pull/sync-groups` | `pull.manage` | platform | administrator |
| DELETE | `/api/v1/pull/sync-groups/{id}` | `pull.manage` | platform | administrator |
| PUT | `/api/v1/pull/sync-groups/{id}` | `pull.manage` | platform | administrator |
| GET | `/api/v1/routing-policies` | `deployments.read` | tenant | member |
| GET | `/api/v1/scheduling/activity` | `fleet.read` | platform | member |
| GET | `/api/v1/scheduling/board` | `fleet.read` | platform | member |
| GET | `/api/v1/scheduling/history` | `fleet.read` | platform | member |
| GET | `/api/v1/scheduling/overview` | `fleet.read` | platform | member |
| GET | `/api/v1/scheduling/timeline` | `fleet.read` | platform | member |
| GET | `/api/v1/scheduling/yield-policies` | `deployments.read` | tenant | member |
| GET | `/api/v1/security/settings` | `settings.read` | platform | member |
| PATCH | `/api/v1/security/settings` | `settings.manage` | platform | administrator |
| GET | `/api/v1/server/listen` | `server.configure` | platform | administrator |
| PUT | `/api/v1/server/listen` | `server.configure` | platform | administrator |
| GET | `/api/v1/server/outbound-policy` | `server.configure` | platform | administrator |
| PUT | `/api/v1/server/outbound-policy` | `server.configure` | platform | administrator |
| POST | `/api/v1/server/outbound-policy/check` | `server.configure` | platform | administrator |
| POST | `/api/v1/server/restart` | `server.configure` | platform | administrator |
| GET | `/api/v1/server/template-repository` | `server.configure` | platform | administrator |
| PUT | `/api/v1/server/template-repository` | `server.configure` | platform | administrator |
| GET | `/api/v1/settings` | `settings.read` | platform | member |
| PUT | `/api/v1/settings/{key}` | `settings.manage` | platform | administrator |
| GET | `/api/v1/slurm/clusters` | `clusters.read` | platform | member |
| POST | `/api/v1/slurm/clusters` | `clusters.manage` | platform | administrator |
| DELETE | `/api/v1/slurm/clusters/{uuid}` | `clusters.manage` | platform | administrator |
| PUT | `/api/v1/slurm/clusters/{uuid}` | `clusters.manage` | platform | administrator |
| POST | `/api/v1/slurm/clusters/{uuid}/apply` | `clusters.manage` | platform | administrator |
| POST | `/api/v1/slurm/clusters/{uuid}/remove` | `clusters.manage` | platform | administrator |
| POST | `/api/v1/slurm/clusters/{uuid}/revoke` | `clusters.manage` | platform | administrator |
| GET | `/api/v1/slurm/clusters/{uuid}/script` | `clusters.manage` | platform | administrator |
| GET | `/api/v1/slurm/clusters/{uuid}/setup` | `clusters.manage` | platform | administrator |
| GET | `/api/v1/slurm/defaults` | `clusters.read` | platform | member |
| GET | `/api/v1/ssh-key` | `nodes.read` | platform | member |
| PUT | `/api/v1/ssh-key` | `nodes.access` | platform | administrator |
| POST | `/api/v1/ssh-key/rotate` | `nodes.access` | platform | administrator |
| GET | `/api/v1/storages` | `storages.read` | platform | member |
| POST | `/api/v1/storages` | `storages.manage` | platform | administrator |
| POST | `/api/v1/storages/probe` | `storages.manage` | platform | administrator |
| GET | `/api/v1/storages/settings` | `storages.read` | platform | member |
| PATCH | `/api/v1/storages/settings` | `storages.manage` | platform | administrator |
| GET | `/api/v1/storages/usage` | `storages.read` | platform | member |
| DELETE | `/api/v1/storages/{id}` | `storages.manage` | platform | administrator |
| GET | `/api/v1/storages/{id}` | `storages.read` | platform | member |
| PATCH | `/api/v1/storages/{id}` | `storages.manage` | platform | administrator |
| DELETE | `/api/v1/storages/{id}/cache` | `storages.manage` | platform | administrator |
| POST | `/api/v1/storages/{id}/cache/reconcile` | `storages.manage` | platform | administrator |
| GET | `/api/v1/storages/{id}/control-planes` | `storages.read` | platform | member |
| DELETE | `/api/v1/storages/{id}/files` | `storages.files` | platform | administrator |
| GET | `/api/v1/storages/{id}/files` | `storages.files` | platform | administrator |
| GET | `/api/v1/storages/{id}/files/download` | `storages.files` | platform | administrator |
| POST | `/api/v1/storages/{id}/files/mkdir` | `storages.files` | platform | administrator |
| POST | `/api/v1/storages/{id}/files/rename` | `storages.files` | platform | administrator |
| PUT | `/api/v1/storages/{id}/files/upload` | `storages.files` | platform | administrator |
| POST | `/api/v1/storages/{id}/import` | `storages.manage` | platform | administrator |
| GET | `/api/v1/storages/{id}/model-files` | `storages.read` | platform | member |
| PATCH | `/api/v1/storages/{id}/node-overrides` | `storages.manage` | platform | administrator |
| POST | `/api/v1/storages/{id}/remount` | `storages.manage` | platform | administrator |
| POST | `/api/v1/storages/{id}/scan` | `storages.manage` | platform | administrator |
| GET | `/api/v1/telemetry/export` | `settings.read` | platform | member |
| PUT | `/api/v1/telemetry/export` | `settings.manage` | platform | administrator |
| POST | `/api/v1/telemetry/export/test` | `settings.manage` | platform | administrator |
| GET | `/api/v1/tenants` | `tenants.manage` | platform | administrator |
| POST | `/api/v1/tenants` | `tenants.manage` | platform | administrator |
| GET | `/api/v1/tenants/{id}` | `tenants.manage` | platform | administrator |
| PATCH | `/api/v1/tenants/{id}` | `tenants.manage` | platform | administrator |
| POST | `/api/v1/tenants/{id}/disable` | `tenants.manage` | platform | administrator |
| POST | `/api/v1/tenants/{id}/enable` | `tenants.manage` | platform | administrator |
| GET | `/api/v1/terminal/sessions` | `nodes.terminal` | platform | administrator |
| GET | `/api/v1/updates` | `server.upgrade` | platform | administrator |
| PUT | `/api/v1/updates/auto-check` | `server.upgrade` | platform | administrator |
| PUT | `/api/v1/updates/channel` | `server.upgrade` | platform | administrator |
| POST | `/api/v1/updates/server` | `server.upgrade` | platform | administrator |
| GET | `/api/v1/updates/server/result` | `server.upgrade` | platform | administrator |
| POST | `/api/v1/updates/server/upload` | `server.upgrade` | platform | administrator |
| GET | `/api/v1/updates/server/versions` | `server.upgrade` | platform | administrator |
| GET | `/api/v1/usage-report` | `server.configure` | platform | administrator |
| PUT | `/api/v1/usage-report/enabled` | `server.configure` | platform | administrator |
| GET | `/api/v1/usage-report/preview` | `server.configure` | platform | administrator |
| GET | `/api/v1/users` | `users.read` | tenant | administrator |
| POST | `/api/v1/users` | `users.manage` | tenant | administrator |
| POST | `/api/v1/users/{id}/disable` | `users.manage` | tenant | administrator |
| PUT | `/api/v1/users/{id}/display-name` | `users.manage` | tenant | administrator |
| POST | `/api/v1/users/{id}/enable` | `users.manage` | tenant | administrator |
| POST | `/api/v1/users/{id}/grant-admin` | `users.manage` | tenant | administrator |
| GET | `/api/v1/users/{id}/identities` | `users.read` | tenant | administrator |
| POST | `/api/v1/users/{id}/identities` | `users.manage` | tenant | administrator |
| DELETE | `/api/v1/users/{id}/identities/{identityID}` | `users.manage` | tenant | administrator |
| POST | `/api/v1/users/{id}/lock` | `users.manage` | tenant | administrator |
| POST | `/api/v1/users/{id}/mfa/reset` | `users.manage` | tenant | administrator |
| POST | `/api/v1/users/{id}/password` | `users.manage` | tenant | administrator |
| POST | `/api/v1/users/{id}/revoke-admin` | `users.manage` | tenant | administrator |
| POST | `/api/v1/users/{id}/revoke-api-keys` | `users.manage` | tenant | administrator |
| POST | `/api/v1/users/{id}/unlock` | `users.manage` | tenant | administrator |
| GET | `/v1/batches` | `batches.read` | tenant | member |
| POST | `/v1/batches` | `batches.submit` | tenant | member |
| GET | `/v1/batches/{id}` | `batches.read` | tenant | member |
| POST | `/v1/batches/{id}/cancel` | `batches.submit` | tenant | member |
| GET | `/v1/files` | `batches.read` | tenant | member |
| POST | `/v1/files` | `batches.submit` | tenant | member |
| DELETE | `/v1/files/{id}` | `batches.submit` | tenant | member |
| GET | `/v1/files/{id}` | `batches.read` | tenant | member |
| GET | `/v1/files/{id}/content` | `batches.read` | tenant | member |

<!-- route-actions:end -->

## Out of Scope

- For data plane `/v1/*` endpoints (OpenAI-compatible chat/embeddings/rerank/audio/image/video/realtime endpoints, etc.), see
  [`openai-gateway.md`](openai-gateway.md); they are not repeated here, except `/v1/files` and `/v1/batches`, which are in [Batches](#batches批处理任务).
- Agent-side yamux subprotocols (`ctrl`/`telemetry`/`logtail`/`tunnel`/`model.read`/`model.write`/
  `image.read`/`image.write`/`terminal` and others; `proto.LaneFor` has the full list and their lanes) are not HTTP routes. They belong to the `internal/proto` control plane protocol and are outside this document's scope.

## Route and Contract Maintenance

The following conventions maintain the endpoint inventory; they are not prerequisites for calling the API:

- Management routes are registered by `internal/server/api.Router` using the chi router.
  `TestRouterInventoryMatchesCompleteContract` in `internal/server/api/router_inventory_test.go` asserts each entry in the actual route tree;
  update this test whenever you add or remove a route.
- Management authentication is checked by `managementAuth` in `internal/server/api/auth.go`; after it, each route passes the check of its action (`action_check.go`),
  answered by `RoleCeiling` in `internal/server/auth`.
  Each core route's action is in `internal/server/api/route_actions_table.go`, and the routes without an action are in the closed list in `route_actions.go`;
  registering a route binds the check to it from the table, and a core route in neither fails when the router is built. The [Route Actions](#路由的动作) section is generated from that table by `make api-docs`; do not edit it by hand.
  `testdata/route_answers.golden` records each route's status and code for an administrator and a member of the default tenant, and must not change when role checks change.
  Product errors use `messages.ProductError`; 130+ stable error codes are defined in `internal/server/api/errors*.go` and are not listed individually here.
- `make check-api-conventions` checks field naming and list structures at the type level; see [API Conventions](api-conventions.md).
- During production assembly, `internal/server/app` always injects non-nil
  `ProxyV1`, `ProxyModels`, and `PlaygroundV1` handlers for `/v1/*`, `/v1/models`, and `/api/v1/playground/v1/*`. The route inventory test supplies every conditionally mounted handler (the agent connection, the install script,
  these gateway routes and the SPA fallback `/*`), so all of them are in its assertions.

### Console manifest and extension routes

A separately built server can mount its own management routes under `/api/v1/x/<name>/` (`api.Deps.Extensions`). The community server mounts no extension routes, and its route inventory is exactly the same as with no extensions.

- **Namespace and collisions**: an extension name must match `[a-z][a-z0-9_]{1,31}`; a route (relative to `/api/v1`) must be `/x/<name>` or start with `/x/<name>/`. The core registers no route under `/api/v1/x/`, so an extension name may equal a core path segment (such as `nodes`), and `/api/v1/nodes` stays the core route. `Router` panics at startup on a route outside its namespace or a method and path registered twice.
- **Authentication**: extension routes use the same management authentication as core routes (including the session's origin check and renewal). Each declares one of four levels: `read` (any signed-in user and platform token; a read token only for GET/HEAD/OPTIONS), `admin` (also requires an administrator, otherwise `403 ADMINISTRATOR_REQUIRED`), `admin-session` (an administrator with a login session only; a platform token gets `403 PLATFORM_TOKEN_NOT_ALLOWED`), or `public` (no authentication; the chain neither reads nor renews a session, and the handler never learns who calls; limited per client address, 60 a minute with bursts of 30 by default, and over that `429 TOO_MANY_REQUESTS` with `Retry-After`; never readable by the AI assistant). Except for `public`, a route's action is judged at the scope it declares ([ADR 0101](../adr/0101-action-authorization.md) decision 7). With none declared it is platform scope: an account outside the default tenant, administrator or member, gets `403 ACTION_NOT_ALLOWED` with the route's `action` and `extension` in `params`. A route of tenant scope (`RouteScopeTenant` in a compiled module, `scope: tenant` in plugin manifest schema 2) is open to the accounts of every tenant at the levels above, and gives only the caller's own tenant's data. A caller who lacks only the level gets `403 ADMINISTRATOR_REQUIRED` before the feature gate; a refusal for the scope comes after it, so a hidden feature's route answers 404 first. A plugin route of `access: role` (manifest schema 2) is open only to platform administrators while no package grants roles; every other caller gets `403 ACTION_NOT_ALLOWED` after the feature gate.
- **Feature availability**: every extension route either belongs to one feature or is explicitly marked as a community route, never both. A feature's availability is `full`, `read_only`, `locked`, or `hidden`, enforced on the server: under `read_only` only reads pass (plus routes declared writable while read-only) and writes get `403 FEATURE_READ_ONLY`; under `locked` the route returns `403 FEATURE_UNAVAILABLE`; under `hidden` it returns `404 FEATURE_UNAVAILABLE`. When nothing answers for availability, the feature counts as unavailable and returns `FEATURE_PROVIDER_ABSENT`. The error's `params.feature` is the feature name.
- **Availability of the whole server**: a separately built server can set the whole server to `read_only` or `locked`. While `read_only`, reads, `/v1/*` and `/api/v1/playground/v1/*` work as usual and changes get `403 PLATFORM_READ_ONLY`; while `locked`, reads work as usual, as do signing in, health checks, the console manifest, the connection of machines that already joined, plugin package management, the server's upgrade, diagnostics bundles, the account operations that only take access away (disabling an account and removing one of its external identity links; enabling an account and adding a link are still refused as changes) and the routes of the extension that set the limit, and changes and `/v1/*` get `403 PLATFORM_LOCKED`. Writes that only reduce usage work while read-only and while locked: stopping a deployment, deleting a deployment, fewer replicas for a single-node deployment, deleting a node, setting a node `cordoned` or `draining`, setting a card `stopped`; where the effect depends on the body it is judged from the body, and one that cannot be read or is not a reduction is refused as a change; creating, starting, scaling up, adding a node and making schedulable again stay refused ([ADR 0091](../adr/0091-reducing-writes-under-a-platform-limit.md)). Upkeep writes work only while read-only and answer `403 PLATFORM_LOCKED` while locked: waking a deployment or a replica, `wake-on-request`, withdrawing the wakes that wait for room, every settings write (`/settings/{key}`, `/security/settings`, `/branding`, `/data-retention`, `/telemetry/export` and its test, `/mcp/settings`, `/storages/settings`, `/pull/source-rules` and `/pull/proxies`), and creating, deleting, scoping and prioritising API keys (ADR 0091, amendment of 2026-12-04). An extension route that needs no sign-in follows its method: a read works as usual, and a change gets 403 with the limit's code at once while read-only or locked, without authentication first; only a route the extension declares part of signing in works under any limit. A request under `/api/v1` is authenticated before it is refused, so one that is not signed in still gets 401; a refusal on `/v1/*` has the gateway's error shape with the same code. Installing or upgrading a plugin package is refused like a change. A separately built server can also refuse only the growth writes while fully available ([ADR 0131](../adr/0131-growth-refused-platform-limit.md)): creating, cloning, starting and restarting a deployment or a replica, retrying units, evicting a node, an edit that scales up, adds cards per replica, changes the node, carries `start` or places the replicas again, a PD update giving a role more units or cards, making a node or a card schedulable again, adding a node and enrolling clusters or cloud machines (resizes included), handing out enrollment material, and a Slurm cluster apply without `dry_run: true` get 403 with the code that server gives; every other request works as usual. While the whole server is limited, a schedule action that adds replicas is skipped, and a scheduled wake is skipped too while locked; a skip records `SCHEDULE_ACTION_SKIPPED`. While limited, `GET /api/v1/console/manifest` carries `platform` (`access` is `read_only`, `locked` or `growth_refused`, `message`, and `link` for an administrator only); the community server is never limited and its manifest has no such field.
- **AI assistant and MCP**: extension GET routes are closed to the AI assistant and MCP by default; only explicitly marked routes appear in the readable route list and can be read.
- **Route inventory**: `api.RouteInventory` lists one route per line; a core route adds `[action=…]` (a route without an action adds nothing); an extension route adds `[access=…] [action=…] [feature=…]` (`[community]` for a community route), and a sign-in route adds `[sign-in]` last; an extension route that neither belongs to a feature nor is marked community fails the inventory.

Fields of `GET /api/v1/console/manifest`:

| Field | Description |
|---|---|
| `edition` | Build name, for display only |
| `features[]` | Current availability of each declared feature (those compiled modules declare together with those the plugin packages installed now declare, changing as soon as a plugin is installed or uninstalled), sorted by `key`: `{key, access, presentation, link?, message?, limits}`. `access` is `full` / `read_only` / `locked` / `hidden`; `presentation` is `promote` (shown as locked with `link` when unavailable) or `hidden` (hidden entirely when unavailable, so locked is returned as `hidden`); `message` is a product message `{code, params?, message}` explaining the current availability; `limits` is `[{dim, max}]`, where a `null` `max` means unlimited |
| `nav[]` | Menu entries extensions add to the console `{id, group, label_key, icon?, route, feature?}`; entries whose feature is `hidden` are not returned; empty for a caller outside the default tenant |
| `actions[]` | The core [actions](#路由的动作) the caller may perform now, in vocabulary order: its role ceiling less the action restrictions extensions pushed; a platform administrator's are every action. They are there for the console to hide the entries it may not use without a rule of its own; the console does not read them yet |
| `banners[]` | Notices shown at the top of every page `{id, severity, message, link?, ack_key?}`; `severity` is `info` / `warning` / `danger` (any other value is returned as `info`), and `message` is a product message `{code, params?, message}`; a notice with `ack_key` can be acknowledged by the user, the console remembers the acknowledged keys per user and no longer shows a notice with the same key, and a new key from the source shows it again (`ack_key` is letters, digits and `._:-`, at most 128 characters; one that does not match is not returned) |
| `experience_available` | Boolean (omitted when `false`); `true` when this server offers the experience environment. Omitted (`false`) on control-plane cluster members or builds without an experience launcher, so the console hides the Settings card without probing `/api/v1/experience` |
| `tenants_available` | Boolean (omitted when `false`); `true` when the caller has `tenants.manage` and a tenant can be created now or a tenant besides the default exists. The console offers the tenants menu and page by it; omitted while no extension sets a tenant capacity and only the default tenant exists |
| `tenant_shown` | Boolean (omitted when `false`); `true` when the caller is outside the default tenant, or a tenant can be created now, or a tenant besides the default exists, whatever the role. The console shows by it the caller's tenant (the `tenant` of `/auth/me`) in the account menu; omitted while no extension sets a tenant capacity and only the default tenant exists |
| `leader_change_notice` | Boolean (omitted when `false`); `true` for a platform administrator when the latest leader change of a control-plane cluster was unplanned and is at most 24 hours old by the server's clock; always omitted on a single server. Only while it is `true` does the console open `GET /api/v1/events` for the leader-change notice; the change itself is `leader_change` in the first frame |

### Whether GPU capacity is known

Node GPU and `/api/v1/gpus` physical-card DTOs both return the boolean `memory_capacity_known`. It is derived from inventory capacity and not persisted. When false, `memory_total_bytes` must not render as a known zero-GB capacity. Measured zero usage remains a valid metric. Only the compatibility boundary for old APIs without the field uses the legacy zero-capacity sentinel.

An unknown `target_vendor` on `/api/v1/engines` returns 400. If custom-command features cannot be determined and the target declares launch-feature restrictions, evaluation/creation returns `LAUNCH_FEATURES_UNKNOWN` with parameter `vendor`; the scheduler uses `launch_features_unknown`. Re-evaluate with a recognized engine entrypoint and structured parameters.

<!-- translation-source-sha256: 6afe2639959adce6d0cd8a2ac72970e0be68444f550c7aed620d08806b5021cd # Complete REST API Routes -->

<!-- translation-source-sha256: e051ec0ecf8fc5027d13fd4f167a593d9a49317c02dccee13f4f188d483ff72e ## Authentication Model -->

<!-- translation-source-sha256: 27715e542090e35f7a58c1ac958b5f745de687a01d3406ed5c1d61e4b48f8e3d ### Distinguish Credential Purposes First -->

<!-- translation-source-sha256: 9b66bd3077814c3e6833d753b4069e12eff90a27ee4080980ac40d4fea1a91d3 ### The Authentication Column in Route Tables -->

<!-- translation-source-sha256: a57e64d5caa5fb360f1faddc8f93ef491273d7d06c3cfe858524cbdea8bbf21f ### Additional Restrictions on Platform API Tokens -->

<!-- translation-source-sha256: 4de591bd514d5217e84278a38396f09c4b265fa40e4dafc8ee48c380d4294284 ### Public Installation and Health Check Endpoints -->

<!-- translation-source-sha256: 941e8b0121ee9545d578500b430d51dede7c87a5c885722a1d588102d1d5a8bb ## Error and Response Conventions -->

<!-- translation-source-sha256: b800a03ab8d388ff374983e970c96499cbd1d6ba26bfd5a3a1f34890aed3d738 ### JSON Fields and List Structure -->

<!-- translation-source-sha256: a5858d91e1c4eba669657ee25d54358c070f8aff5f6e7048230e5a553564cfca ### Reading Error Responses -->

<!-- translation-source-sha256: 06631f83b0adb24ba6491245dfef917f9c19764c2234cf226cb743c253e3a8c2 ### Nodes and Deployments: Pages, Filters, and Sorting -->

<!-- translation-source-sha256: 3f98b34f762861b9a3c0a418115c1a71c88baedbc1dcc99e075e2d14c26f155e ### Real-Time Event Streams and Response Compression -->

<!-- translation-source-sha256: e84017100ea5bd395dd6f4ddc000ef7b85d4ce62c29e008d613c0bf11ff9495b ### How Setting Changes Reach Nodes -->

<!-- translation-source-sha256: 6c1c4ffdcd2ce748b6e293bb64d0f1868d77955521e080d357698626c8ab7ef5 ## Auth -->

<!-- translation-source-sha256: 2bf51db6b2996b7e126cf0bb09e84dc8bc229e1e478a807ad57a79a329d00dd6 ### Login Request and Response -->

<!-- translation-source-sha256: 9a398464a9b58a281881d490bfc01b23d8761ad2389a7fda4cfa922c7c399852 ### Two-Factor Authentication -->

<!-- translation-source-sha256: d30c56a294de9a70ef34455d907c77ccc030fbf6ed55d6cdb5d3a278c22d5a0e ### Signing In Through an Identity Connector -->

<!-- translation-source-sha256: 4e3252e6085229aa8f38caf4f754984454c58e9a3031aefdebd412893990155f ### Change Password -->

<!-- translation-source-sha256: 7ac9191ab303cb106b46a14bd985a4e774a68c74b26fdc33d7807f7e653a21fe ### When Sessions Expire -->

<!-- translation-source-sha256: 60f52e5578eaeb214401ce94f2639e999f5f048d60dfef2ae192cdc06720c4af ### Login Endpoint Errors and Origin Checks -->

<!-- translation-source-sha256: bbbe469de1d14a8d621dde7b7c10a47e685671607045b98ccd8cc7b7228d4405 ## Accounts (Accounts and External Identities) -->

<!-- translation-source-sha256: b4e93da57ddc82754c6a3a0d155018bb8a7112e792ab17f88fdaf8d67281d3ba ### The account's state fields -->

<!-- translation-source-sha256: d7b8c565993febbdb2a8ad2f3dfa244ca866e8e352f32a3ddd2436db4cd1fadb ### Display names -->

<!-- translation-source-sha256: ec81f385255e4585a22ffc10824c6412998615971128cfbb13794b29ff38ab52 ## Tenants (Tenants) -->

<!-- translation-source-sha256: 48a0c94b53207706c7017f75767e0bd759b2bcc47956e2c6b81c5e49f04bdabf ### Disabling and enabling a tenant -->

<!-- translation-source-sha256: 6aad146cb10f3d26a05fc7c640ea7d4c493b70304f45abb44ec99c6d17144cef ## Nodes (Node Connection) -->

<!-- translation-source-sha256: 361a459894c941a54fc504bbad1a5808c2ba6c7ea3855005b398451b894c5926 ### Bulk Agent Upgrades -->

<!-- translation-source-sha256: a85d7ec252cf64daefb3de7b679f146e91724083426b38d758e429fcdc5389eb ### Node List Filters and Response Fields -->

<!-- translation-source-sha256: 5cbc41e3db2b2140cf4de6083271d425ace9f2101f59ec95a7daf1ed758eb953 ### Dashboard Summary Response Fields -->

<!-- translation-source-sha256: d2312562723f9c4da6da1cf0f6a40ecec12992034cc9da48b43ba765245317a7 ### Needs attention -->

<!-- translation-source-sha256: 53df696a7779573e4d238d09736ace75d8504acc51646d2fdf88f93f273ee14c ### Node Connection Diagnostics -->

<!-- translation-source-sha256: 0e91626c9bbddd83c53c3302196572740ef93407e91db8579d75eaf158bb2979 ### Connection Parameters for Node Creation -->

<!-- translation-source-sha256: 7e0e5ac2a4d5d4d48a7a029e0d2800a700aa47c593c4d6abaf43f8e2b30a13a9 ### Change the Management Node Address -->

<!-- translation-source-sha256: 96787df8c0b929736a27c091821dc3f9357db3edc9c8205d82fb5faf2b93db61 ### Change the Address of a Server-Dialed Node -->

<!-- translation-source-sha256: fce169a4cb7bee2f56727bb980cfdae24b94c38dfa145e356f59cd220e7c594a ### SSH Checks and Installation -->

<!-- translation-source-sha256: 3feea0dd76d78c360ce21da895c2c463c002ff578cb88c1834a64b1f2aed9787 ### Node Scheduling and Accelerator Switching -->

<!-- translation-source-sha256: 1934a1cc6444bd93cb742e31030cc4f6edae15964d8d78e56440bf24ece52278 ### Node Labels: Written and Generated -->

<!-- translation-source-sha256: 3b58bda423a9713537ebaf7bdde31e72b980a01563c63ac69bce9ec367bb9577 ## Kubernetes (Cluster Connection) -->

<!-- translation-source-sha256: 60ffa83cb6cffd7ec3fb3a92a2bd49c80b526e58e40a6ac6f623c4ac447a08f2 ## Slurm (Cluster Connection) -->

<!-- translation-source-sha256: c633bfbcbfe26d6a772100472e777c4125943ad8bb397560868b7b53203ea176 ## Models -->

<!-- translation-source-sha256: 9f5e1e6102ccd4195cebf5013a10c0c9f3b20c56369b30e19f823c8ffd28412d ### List Filtering and Presence Summary -->

<!-- translation-source-sha256: 987d5264a94446775325e4465016b1e889a71e67430fa6c98ee0a947b24d13a1 ### Register an Existing Node Path -->

<!-- translation-source-sha256: bc6155fe3f22a3f7d6993294cc3cd4c02894a24a07b739298f12e3486781be4c ## Images / Storages (Image Catalog and Storage Policies) -->

<!-- translation-source-sha256: 5a937a0329b1aabd619bac36afbe45ff963584a7031b8588b3c6d1c9ebabdbe0 ### Register an image already on a node -->

<!-- translation-source-sha256: 04f403145369bea2e0886af6fd3a84add59d07299152c9a53cc09ef3d598fdf0 ### Storage Configuration and Cache Status -->

<!-- translation-source-sha256: 2e4d8e829cd0c09e9e19024537779253106fec4bbb6e3a329b1b50dafa08d309 ### Storage File Operation Scope and Errors -->

<!-- translation-source-sha256: 09957f6a1c9209f203b9220be6c96030a30849927f933178f29ee16833d2ad46 ### Catalog Import Results -->

<!-- translation-source-sha256: dde2437c1e4fee0db44874c1eec9b22dcf4238d44c57c0d00e2f580167cc0810 ## Inference Templates (Inference Catalog/Templates) -->

<!-- translation-source-sha256: 6738a82c0f3a37079b24d072debf0caa8f3d1ff8ac818848dfe0d5d13c5d7375 ### Offline Preview of Signed Marketplace Templates -->

<!-- translation-source-sha256: 28b6cb9d48cfd3ec9022d66fc2919d1a566e736064f63425b28ba6e64c968d9e ### Risk Rules of Templates and Managed Deployments -->

<!-- translation-source-sha256: 4b7e28c06adfbce76189556587fc94653baf4749acae30f34cec3772bf431f37 ### Pre-Import Checks -->

<!-- translation-source-sha256: 9234049338ee175357481c8238b3c28ad890b39f9e00a50d47535d4e1d9102f5 ## Deployments / Instances (Deployments and Instances) -->

<!-- translation-source-sha256: 906ec49b3ae3f6e4cb3ca04dc185cd3c92c39bbcb464d9d45533de65edc3f867 ### Save as an Inference Template -->

<!-- translation-source-sha256: cf44b0c7d1806c14036ee867b2e88ecc1a344af016a91a106376982380ae0086 ### Deployment List Filters and Response Fields -->

<!-- translation-source-sha256: 05e58514cdb94ef6ea2d4f7f04b20357d7fddaceb45e24afad02d4a16558c8f4 ### Query Deployment Details -->

<!-- translation-source-sha256: e3ce46f0914b9b3c2d279244d804da397e2cb12f7ac1d7b06ef98ff210c47f52 ### Deployment Sleep State (`state`, `asleep_replicas`, `sleep_level`) -->

<!-- translation-source-sha256: df36dcd2a36134ffcf559784263272ca22672ba639f387be636a64fd8aaff8bf ### Query the Candidate Pool -->

<!-- translation-source-sha256: a35d3c97d8b8ef06e68d0d0447f6b97d02f138e5abb5ec64b4c1b6d3bba619d6 ### Secrets in the Launch Configuration -->

<!-- translation-source-sha256: 82d3b6a7d636fee59f1a8852f24b8be0a9b71cdd26eafbeb65a0b249b588114a ### Edit a Deployment -->

<!-- translation-source-sha256: 87fa2929e5a7c7cf0fddcafe8c7b6e1f686f8af22a1f28b88c1241cf9781386f ### Modify Node Requirements -->

<!-- translation-source-sha256: 4d84620768f7334d6cfd9a5bdc9ed1360dff841208da5342b4162bdd5424339e ### Adjust the GPU Memory Limit -->

<!-- translation-source-sha256: 7b3f7296ca76c39ca77a286b7fcaa02b91d889acf33dd181f7a0d3b6d664487b ### Suggest Nodes for a Multi-Node Replica -->

<!-- translation-source-sha256: 96aee6f77e4fb26d3190164eb2988180be2d354154ca6bd5931d5600c2f817b7 ### Restart Strategies -->

<!-- translation-source-sha256: 648b77dc4a20296098aad93fa1fcd285291c676daa07d00045362cc5ed8f64c1 ### Waiting Wakes and Yielding Wakes -->

<!-- translation-source-sha256: 7a3dfe510f4ff3ca5455bc809ea1d2a6857034c74ad1471f2879ec324a424a5a ### Yield Policy -->

<!-- translation-source-sha256: c4ccfcdf9aba569f30fef80195fedf6bfea949ac0e85c172a65179834a222914 ### Schedules -->

<!-- translation-source-sha256: c4a7172711a0b5be1e0554d9f7cebcdbf63b233978824fec033008301170d4f9 ### Scheduling Board -->

<!-- translation-source-sha256: 7ca55e54e1dbb4a5c6fa8545beafe46f7e83be691f604854140d24a28ee08f1d ### Scheduling Overview -->

<!-- translation-source-sha256: a7d29b78e156a4d1b532197264538ec524451fdb7669a3c1b6d33ee5e7deec82 ### Residency Timeline -->

<!-- translation-source-sha256: e348ba8392a9e2470f489d21a0681b4647954b8ab06e93275271cf4f823aafd3 ### Scheduling Activity -->

<!-- translation-source-sha256: 24626fd357f82b267bf0a6de989b6e2d8e156452caf4b755e41fad25e8ce9cf3 ### 调度记录 -->

<!-- translation-source-sha256: 3290e2d2a8e972887577f4872ab58eee62b6bf367c9621390fc9d32f31c5847d ### Adjust Replicas for Regular Deployments -->

<!-- translation-source-sha256: 28893edabf0dbfe08765aa84edc49de4fd68169b214a0eba685078c419f633f1 ### Configuration Fields for Evaluation and Creation -->

<!-- translation-source-sha256: 0f0a082457b71b7b84fc5ccfbc720519dfaadc866643d2f9b66c82663bc1e829 ### Health Checks -->

<!-- translation-source-sha256: 5cf9280d2949834831e5dde5fde2aa52d6a4cc5fcf9d580b674ec523011c8227 ### Automatically Placed Multi-Node and PD Deployments -->

<!-- translation-source-sha256: 4746449fc90f7cb2d9e16e5561c9f3741478453fa0b9ef38fbeb11182ab55bf9 ### Evaluation Requests and Acquisition Estimates -->

<!-- translation-source-sha256: 663ef3e1f067ef57945a2fa1846c1084e818d6c93f13556a611024ae90fcff30 ### Evaluation Field Errors (`errors[]`) and `ok=false` Semantics -->

<!-- translation-source-sha256: 84997dd429729f4f7b5bb25280c83c46b9dd6c6404feed30fcbe7ddb70dbeb34 ### PD Disaggregation Deployments (`placement.pd`) -->

<!-- translation-source-sha256: 4385071cd2b590bdd60e8318bb537b85fcc433199e3708afaeaf4a9b0ff25bf2 ## Benchmarks -->

<!-- translation-source-sha256: 84652d40bc172b6c093dd6c082ca8a1d7202c9ac8e074e93dd8d181e6b8f7e29 ### Load origin -->

<!-- translation-source-sha256: efbf359534454e5c8e63e27ba2370d065ca45bad59ef32e6e41a2c20831aef1e ### Benchmark conflicts and the queue -->

<!-- translation-source-sha256: 75bd0821056095dc8ac1872a2abeb3ff27c935361ea11a2c578248d4b6092680 ## Profiles / GPUs (Estimation Calibration and GPU Inventory) -->

<!-- translation-source-sha256: 48628a718c9db673cc48d8f9bbe797dd13b5746efd64a3a4922d3646e8d02357 ### GPU Filters and Allocation States -->

<!-- translation-source-sha256: d40f171ada9c0ed903cdf98a251938954e258141f7f733457736e80ec36712d1 ## API Keys (Gateway Keys) -->

<!-- translation-source-sha256: d652c1718ec21580936547639ae5bcf49486da631ad2fffc3de2dbe210ea8bdd ## Priority Classes (Request Priority) -->

<!-- translation-source-sha256: 9ee6bf8e8a1fc6fd4385e90f89aba100776098d3886a833c987518ec59782e4d ## Count limits -->

<!-- translation-source-sha256: 875231f0b31e14a8fa3ca31092f6e917460cfecdc7bfdb9a8b61008f48b0462b ## Platform Tokens (Platform API Tokens) -->

<!-- translation-source-sha256: b05d34b8e4697edfce372b473a850dca69014060168c611ae0808ffebff174e4 ## Plugins -->

<!-- translation-source-sha256: d3ae04146a5935dcce178a97edec9618668c9a9dbb99eae0a3a1bdd3f3feaded ## Providers (Cloud Instance Rental) -->

<!-- translation-source-sha256: 943c135b4dd17cb7a5163ff1ef96f31bfe4cc8daf3b1332d2dae254d1ff3a973 ### Provider Connection Test -->

<!-- translation-source-sha256: 4a41e54a2a7691fc464f2c3bff6c62ff401cee25b2e8ede1d1511164ab86791e ### Cloud Instance Installation and Restart Confirmation -->

<!-- translation-source-sha256: 9a8b7e5e822f67106dfab9d6f9199a0c911262027157eeeca57f3ea446b82c87 ## Web Terminal -->

<!-- translation-source-sha256: 67bb8828ee5d3466a3d7573708eb16610d32c69ad9a4aa5e777aaa2e29e989f5 ## Networks -->

<!-- translation-source-sha256: 512edbcb9d87040a692ad53635dfd6669ec7c237eb1e06f388c6f06078239385 ## Settings / Network Presets -->

<!-- translation-source-sha256: 3e01a2b659cc217358522b051716f9b95a37233a5a5bc3f6eede32926f362c5c ### Update Check Results -->

<!-- translation-source-sha256: 28349578154909143d9a8b0f1b2ea417c9f3ecc5b0cb5007ae3ec204695ed01c ### Server Upgrade Restrictions -->

<!-- translation-source-sha256: 407e22173bef80c6affe537b15efce4491e1e75938bc45fc92a2c73d4679d528 ### Trace Export Settings and Status -->

<!-- translation-source-sha256: 63ec2229bea726b68dd009f914f6f8e306163df675d1f05e3c10b6615073a778 ### Source Rule Connectivity Test -->

<!-- translation-source-sha256: 56f04dff8dd311893b721ecd43218c92e9c3c7678bd8f1200d8507f7a051c5ec ### Removed Settings Endpoints -->

<!-- translation-source-sha256: d8f9488df6a35ad975dcfc452f0f163de4cc794f6dc8a9c618024a5cb892edcc ## Metrics / Logs -->

<!-- translation-source-sha256: 85868ef93dfec2eac14b725369d36952d7ca44253f380281a85fa79aab254ef7 ### Logs, Metrics, and Event Timelines -->

<!-- translation-source-sha256: ceda5f892082fc2e47646b6ff297be2b905de175372f688d3e5b706896532b82 ### Monitoring Reads on a Control-Plane Cluster -->

<!-- translation-source-sha256: ba5651e43373890999c85e29f73c351e6a3b91f91b44186b3742dab1718f5099 ### Service Monitoring Response -->

<!-- translation-source-sha256: 0bdfd51481530acc6259df936fac9bf77e91b4a08e8621bab5e54dbdce504a5c ### Find Requests Across Deployments -->

<!-- translation-source-sha256: 909217ceee4a6d4598149501677e551fbd3af0eb6decb1dec4de54d97aabda4e ### Per-Request Queries -->

<!-- translation-source-sha256: 9f324281249cb8d28d339dc165940ef0bcf0f1c535ce67068975be3f128d50b4 ### Latency Aggregation Rules -->

<!-- translation-source-sha256: 00c795c000652ab06804f130140aafc3da8d4b606671a4a4c043e4f20165c0b4 ## Analytics (Usage Analysis) -->

<!-- translation-source-sha256: 3106033257c7a0fb62d6324d11aa9b27a2a24df47a9a76fee4f0125c1fe430b6 ## AI Helper (AI Assistant) -->

<!-- translation-source-sha256: cc96478af8cba8876b10d8d992d3b2a84827297cbc405f43f3c1a2305033c425 ### Model Fit Results -->

<!-- translation-source-sha256: 6cf7cf65fcb78f7b4dc5fcd99f1d53ef7d4170216c6c46068fb40f1e16ce79e6 ### AI Ask Request and Response -->

<!-- translation-source-sha256: b2e5f0670c9a4caed02c24b8d1cdcc588ffba84c7e37ef5da460c9e5ae14d72c ### MCP -->

<!-- translation-source-sha256: ff5797a3d04482efa2c06acfc5a372983dec0f75e90a295a1747718070c98f3e ## Playground -->

<!-- translation-source-sha256: 792b7c7e84d325c8be066e460eeb7dc836b7fcc46a1a22fdc8c308f227b40b16 ## Batches -->

<!-- translation-source-sha256: f327e7603ac1db56ce6922d77057dd106298078c50fc1077febcd8434b31d609 ### Console Endpoints `/api/v1/batches` -->

<!-- translation-source-sha256: 97f596d07a3431a2a65f3f83ccc0ab64ac789db14a30d97e9ed5aeb41cea05f6 ### OpenAI-Compatible Files and Batches Endpoints -->

<!-- translation-source-sha256: 3c5f9595c8f020a43134963ca9b9f500df9187f3c93ef79be8c73c1e7fb85fa2 ## Route Actions -->

<!-- translation-source-sha256: a896a5dab1c99b94dd8ffc62b82650f6309812d3ef0bf90b28daeb38d7cc2c25 ## Out of Scope -->

<!-- translation-source-sha256: d165e28fac9686bd08a6e4968e9add5a71fd8bf776c2829702a9e1fe306253c2 ## Route and Contract Maintenance -->

<!-- translation-source-sha256: 7af03269fbdc9375ceee56d0e9c559a5b2a37512ff9acac17da656f363dfcb99 ### Console manifest and extension routes -->

<!-- translation-source-sha256: 3b39ae121cdbd7a4964c45d1deacffa4a4772f5ddd32c4530ca202ffcd247aef ### Whether GPU capacity is known -->
