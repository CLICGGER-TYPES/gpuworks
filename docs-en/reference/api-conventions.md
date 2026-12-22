# HTTP API Conventions

All endpoints under `/api/v1` follow the conventions in this document. Follow them when adding or modifying endpoints. `make check-api-conventions`
(`scripts/apiconv`) checks the aspects that can be determined from types. For individual endpoint descriptions, see [api.md](api.md).

```mermaid
flowchart LR
    subgraph Mgmt["Control Plane Management API (/api/v1/*)"]
        M1["Web Console Session Cookie"]
        M2["Login JWT (/api/v1/auth/login)"]
        M3["Platform API Token gwp_... (read / recoverable / write scope)"]
        M1 --> MAPI["Nodes / Storage / Models / Deployments / Evaluations"]
        M2 --> MAPI
        M3 --> MAPI
    end
    subgraph Infer["OpenAI-Compatible Gateway (/v1/* & /serve/<name>/*)"]
        I1["Inference Token gw-... (tenant / deployment scope / priority class)"]
        I1 --> IAPI["Chat / Embeddings / Rerank / Batch / Tokenize"]
    end
```

> [!WARNING]
> **Do not mix credentials**: Management JWTs and platform tokens (`gwp_...`) work only on `/api/v1/*` and cannot call the `/v1/*` gateway; inference tokens (`gw-...`) work only on `/v1/*` and `/serve/*` and cannot call management APIs.

## Example: Sign In and Query the Inference Service List

GPUWorks groups inference service configuration and running instances under deployments. Use `GET /api/v1/deployments` to query the deployment list.
The results also include deployments that are preparing, stopped, or failed. This differs from [`GET /v1/models`](openai-gateway.md), which inference clients use to select models.

Run the following example on a machine that can reach the console. You need **Bash, curl 7.76 or later, jq**, and an account that can sign in to the console.
The commands use the JWT returned by sign-in (a management session token), not an inference token (for example, `gw-…`).

### 1. Set the address and sign in

Replace the example address with your actual **console address**, keeping the protocol and port. Remove page paths such as `/dashboard` and the trailing `/`.
The default installation port is `8800`. If you use a custom listen address or reverse proxy, use the address you access in your browser.

```bash
API_URL='http://192.0.2.10:8800'
USERNAME='admin'
read -r -s -p 'GPUWorks password: ' PASSWORD
printf '\n'

TOKEN=''
LOGIN_RESPONSE=$(jq -n --arg username "$USERNAME" --arg password "$PASSWORD" \
  '{username: $username, password: $password}' |
  curl --fail-with-body -sS "$API_URL/api/v1/auth/login" \
    -H 'Content-Type: application/json' --data-binary @-) &&
TOKEN=$(printf '%s' "$LOGIN_RESPONSE" | jq -er '.token')
unset PASSWORD
```

Set `USERNAME` to your console username. A successful sign-in returns `token` and `user`. The command stores `token` in a variable for subsequent requests.
If sign-in fails, run `printf '%s\n' "$LOGIN_RESPONSE"` to inspect `error` and `code` (see [Errors](#错误)). Resolve the error before querying.

### 2. Query the deployment list

After signing in successfully, run the following in the same terminal:

```bash
curl --fail-with-body -sS \
  "$API_URL/api/v1/deployments?page=1&page_size=20" \
  -H "Authorization: Bearer $TOKEN"
```

A successful response returns HTTP `200`. The following example shows key fields. The actual response also includes fields for the model, node, health status, and more:

```json
{
  "items": [
    {
      "id": 7,
      "name": "qwen3-chat",
      "served_name": "qwen3",
      "desired_state": "active",
      "runtime_state": "running",
      "replicas": 1,
      "ready_replicas": 1
    }
  ],
  "page": 1,
  "page_size": 20,
  "total": 1
}
```

| Field | How to Interpret It |
|---|---|
| `items` | Deployment records on this page. `[]` means that the current page has no records. |
| `page` / `page_size` / `total` | Current page, records per page, and total matching deployments. There is another page when `page × page_size < total`. |
| `id` | Deployment ID, used to query management endpoints such as `GET /api/v1/deployments/{id}`. |
| `name` / `served_name` | `name` is the display name in the management UI. `served_name` is the `model` name to specify in inference requests. |
| `desired_state` / `runtime_state` | Desired state and current runtime state, respectively. To determine whether a deployment can serve requests, also check its ready replicas; do not rely only on `active`. |
| `replicas` / `ready_replicas` | The deployment's replica and ready replica counts. Prefill/decode (PD) disaggregation deployments sum the units of each role, with the same names and values as the list row; the details response also has `pd.roles` giving the same numbers split by role; do not treat an omitted value as `0`. |

`page` starts at `1`, and `page_size` ranges from `1`–`200`. Without pagination parameters, the response returns all matching deployments, with more complete individual records than the paginated list.
An empty list also returns HTTP `200`. A failed request returns an error object, which must not be treated as an empty list.

### 3. Query deployment details

Replace `7` with an actual `id` from `items` in the previous step:

```bash
curl --fail-with-body -sS "$API_URL/api/v1/deployments/7" \
  -H "Authorization: Bearer $TOKEN"
```

The details response is the deployment object itself, without an `items` wrapper. It includes the deployment's configuration and instance information. To call the model, use
`served_name` and follow the authentication and request format in [OpenAI-Compatible Gateway](openai-gateway.md).

## Field Naming

- Use snake_case for all JSON field names: `node_uuid`, `memory_total_bytes`, `time_ms`. Go struct fields must have
  a `json` tag. Do not rely on the default encoding of field names, which produces names such as `TimeMS` and `Entries`.
- This restriction does not apply to map keys that represent data, such as label names, environment variable names, or metric labels.
- Include units in numeric field names: `_bytes`, `_gib`, `_ms`, `_seconds`, `_pct`.
- End timestamps with `_at` (RFC 3339 string) or `_ms` (Unix milliseconds). Do not mix these two forms for the same type of timestamp within an endpoint.

## Collections

An endpoint that returns a collection of objects of the same type returns an object with the elements in `items`. **Do not return a bare array**:

```json
{"items": [{"uuid": "…", "name": "gpu3"}], "total": 1}
```

- `total` is the total number of matches. Without pagination, it equals the length of `items`. With pagination, it is the total number of matches after filtering, not just the count on this page.
- Paginated responses (`page`/`page_size`) also include `page` and `page_size`, corresponding to `dto.ListPage`. Non-paginated responses correspond to `dto.List`.
- Cursor pagination (event timelines and log searches) cannot always provide `total`. It can return only `items`, together with the cursor fields or instructions needed to navigate pages.
- Information related to the entire collection but not to any individual element, such as summaries and filter options, belongs in sibling fields of `items`. Examples include
  `overview` in `GET /api/v1/gpus` and `labels` in `GET /api/v1/nodes?page=1`.
- An empty collection is `"items": []`, not `null`, and must not be omitted.
- Filtering and sorting parameters take effect with or without pagination and **must not be silently ignored**. Return 400 (`LIST_FILTER_INVALID`) for filter values that the endpoint does not support,
  rather than returning the entire unfiltered collection.
- The criterion is whether the main response content is a collection of objects of the same type. Arrays within an object's own properties, such as `points` in a curve or
  `gpus` in a node, are part of that object and are not subject to this restriction.

## Opaque Fields

The check script cannot inspect field names inside response fields typed as `any`, `map[string]any`, or `json.RawMessage`.
Use these fields only for complete snapshots passed through unchanged, such as a deployment's `catalog_selection_snapshot`. The snapshot itself must also follow snake_case.
Prefer named DTOs for new endpoints. The existing count is constrained by the `api_opaque_response_fields` budget in `scripts/arch-constraints.txt`, which can only decrease, never increase.

## Request Bodies

The JSON bodies of management API writes (`POST`, `PUT`, `PATCH`) are read by one set of rules (the trade-offs and reasons are in [ADR 0114](../adr/0114-management-request-body-contract.md)):

- A body is one JSON value within the endpoint's limit (the general limit is 1 MiB). A body that is not valid JSON, holds several
  concatenated values, or is missing where the endpoint requires one is answered 400 `FIELD_INVALID` with `params.field` `body`; one over the limit is answered 413 with the same code. Some endpoints answer such a body with their own code
  (for example `EXPERIENCE_INVALID` and `USAGE_REPORT_INVALID` on the on/off switches), as the [API reference](api.md) states for each; a problem with a field (an unknown key, a wrong type, a key stated twice) is still answered with the codes below.
- **Unknown fields are not accepted**: a key the endpoint does not declare is answered 400 `REQUEST_FIELD_UNKNOWN`, with `params.field` the key's path in the body:
  object keys joined by `.`, array elements written `[i]`, for example `deployment.wake_on_request` or `roles.prefill.units[0].node`.
  Key names match case-insensitively, as when decoding. Such a key is neither dropped silently nor reported as a body that is not JSON. When a request carries several unknown fields,
  only the first in key order is reported. `params.accepted` lists every key the object holding it takes (sorted), and when one key is plainly close
  `params.did_you_mean` gives its full path (for example `template_spec_name` for `spec_name`: the one key that ends with or contains it as a whole word,
  else the one within an edit distance of a third of its length, with no tie); the English fallback ends by asking too. A caller corrects the request from it without looking anything up.
- **A field of the wrong type** is answered with its path too: 400 `REQUEST_FIELD_TYPE`, with `params.field` the path and `params.expected` the JSON type the endpoint takes there
  (`string`, `number`, `boolean`, `array`, `object`); `integer` where a whole number is taken and the body has a fraction.
- **A key stated twice** is refused too, never read as its last value: 400 `REQUEST_FIELD_DUPLICATE`, with `params.field` the path of
  the second statement, at any depth. A field the endpoint declares is compared case-insensitively, as decoding matches it (`tp` and
  `TP` are the same field); the keys of a map (such as the variable names of `container_overrides.env`) and of an open field are compared as written. Bodies agents send (below) are not checked.
- A sub-object with a named type is read by the same rules at every level, such as a deployment's `placement`:
  `placement.nnodes` is answered `REQUEST_FIELD_UNKNOWN`, and `placement.pd.roles.decode.replicas` carries its full path too.
  A deployment's `container_overrides` is read the same way: `container_overrides.extra_mounts[0].readonly` is answered
  `REQUEST_FIELD_UNKNOWN` (it is written `read_only`), and a `container_overrides.env.FLAG` value that is not a string is
  answered `REQUEST_FIELD_TYPE`; in an edit request the paths start with `deployment.`. Evaluate returns these problems as
  field errors (`ok: false`); create and edit answer 400 with the same code and path. Stored deployments are read as they
  are, and the draft echoes only what these fields mean, so writing it back unchanged is still accepted.
- Fields typed `any`, `map[string]any` or `json.RawMessage` are open (such as a deployment's `quick_params`): the endpoint judges the keys inside them by its own rules. A key in the wrong place is answered
  400 `REQUEST_FIELD_MISPLACED`. The `params.field` value names its path in the request, and `params.use` names the supported field:
  `quick_params.tensor_parallel_size`, for example, is written `placement.tp`, and `quick_params.served_model_name` is written `served_name`.
  If the operation has a dedicated endpoint, `params.use` can give its HTTP method and path, such as `PUT /api/v1/deployments/{id}/yield-policy`.
- **Read-only fields are not written back**: not every response field may appear in a request. `id`, `created_at` and derived state (such as a deployment's `sleep_wakes_on_request` and
  `sleep_held`) belong to no write request, and sending them back is refused as an unknown field. Endpoints designed for "read, modify, write back"
  return the write request's shape from their read endpoint, which can be sent back unchanged: a deployment edit, for example, uses the `deployment` of `GET /deployments/{id}/draft` as the
  `deployment` of `PUT /deployments/{id}`, and the draft and the edit request are one type.
- Bodies an agent sends to the server (`/kube/enroll`, `/slurm/enroll`, `/slurm/gpu-nodes`) are the exception: a newer agent may carry fields an older server
  does not know, which are ignored; a field of the wrong type is still refused.

## Errors

Every management API error response is a JSON object containing `error` and a stable `code`, with optional `params`.
For example, an incorrect username or password during sign-in returns HTTP `401`:

```json
{"error": "invalid username or password", "code": "INVALID_CREDENTIALS"}
```

| Field | Purpose |
|---|---|
| `error` | A human-readable error description in English. Do not build handling branches by matching this text. |
| `code` | A stable error identifier that programs can use to distinguish causes. Every error has one. |
| `params` | Context such as the fields and values involved in the error. Clients can use it with `code` for localized messages. Omitted when not provided. |

When the server gives no specific cause for an error, it fills in a **generic code** by HTTP status:

| HTTP Status | Generic `code` | HTTP Status | Generic `code` |
|---|---|---|---|
| `400` | `BAD_REQUEST` | `422` | `UNPROCESSABLE` |
| `401` | `UNAUTHORIZED` | `424` | `FAILED_DEPENDENCY` |
| `403` | `FORBIDDEN` | `429` | `TOO_MANY_REQUESTS` |
| `404` | `NOT_FOUND` | `500` | `INTERNAL_ERROR` |
| `405` | `METHOD_NOT_ALLOWED` | `501` | `NOT_IMPLEMENTED` |
| `408` | `REQUEST_TIMEOUT` | `502` | `BAD_GATEWAY` |
| `409` | `CONFLICT` | `503` | `SERVICE_UNAVAILABLE` |
| `410` | `GONE` | `504` | `GATEWAY_TIMEOUT` |
| `413` | `REQUEST_TOO_LARGE` | `507` | `INSUFFICIENT_STORAGE` |
| `415` | `UNSUPPORTED_MEDIA_TYPE` | `416` | `RANGE_NOT_SATISFIABLE` |

Any other 4xx uses `BAD_REQUEST`, and anything else uses `INTERNAL_ERROR`. A generic code states only the category; the specifics are in `error`, for example:

```json
{"error": "deployment 7 not found", "code": "NOT_FOUND"}
```

The console shows a generic code as the localized category followed by the original `error` text (such as "Not found: deployment 7 not found"), and a specific code with its own text.

### Common HTTP Statuses and Error Codes

The following table lists common management API cases. The HTTP status indicates the error category, while `code` indicates the specific cause. They do not have a one-to-one mapping.

| HTTP Status | Common `code` | Meaning and Action |
|---|---|---|
| `400` | `FIELD_INVALID` | A request field or the JSON request body does not meet requirements. Check `params.field` and `error`. |
| `400` | `REQUEST_FIELD_UNKNOWN` / `REQUEST_FIELD_TYPE` / `REQUEST_FIELD_DUPLICATE` | The body carries a field the endpoint does not take, a field of the wrong JSON type, or a key stated twice; see [Request Bodies](#请求体). `params.field` is the field's path |
| `400` | `LIST_PAGE_INVALID` / `LIST_FILTER_INVALID` | Invalid pagination parameters, filter values, or sort fields. Adjust them to the range supported by the endpoint. |
| `401` | `INVALID_CREDENTIALS` | The sign-in username or password is incorrect. Check the credentials. |
| `401` | `AUTHENTICATION_REQUIRED` | Management credentials are missing, invalid, or expired. Sign in again or use a valid platform token. |
| `403` | `ADMINISTRATOR_REQUIRED` | The operation requires the administrator role. Use an account with the required permissions. |
| `403` | `ACTION_NOT_ALLOWED` | The action (`params.action`, plus `params.extension` for an extension's action) is outside the caller's role ceiling for a reason other than being an administrator, or an action restriction an extension pushed refuses it; see [Route Actions](api.md#路由的动作). It does not occur while there is only the default tenant and no restriction. |
| `403` | `PLATFORM_TOKEN_READ_ONLY` / `PLATFORM_TOKEN_NOT_ALLOWED` | A read-only platform token cannot write, or this endpoint allows only signed-in sessions. Use credentials that meet the endpoint's requirements. |
| `403` | `MANAGEMENT_ORIGIN_REJECTED` | Origin validation failed for the management request. Check the browser entry point and reverse proxy configuration. |
| `404` / `405` | A specific code, or the generic `NOT_FOUND` / `METHOD_NOT_ALLOWED` | The resource or route does not exist / the HTTP method is not supported. Check the address, resource ID, and method. |
| `409` | Depends on the operation | The resource's current state or a concurrent change prevents the operation. Read the error details first and query the resource state again. |
| `409` | `LIMIT_EXCEEDED` | Creating, cloning, scaling up or starting a deployment would pass a count limit an extension pushed for the caller's tenant; `params` has `dimension`, `level`, `limit`, `used` and `asked`, plus `gpu_model` for a per-model limit and `notice` when the pusher attached one. Nothing was written; scale down or delete other deployments first, or ask whoever pushes the limit to raise it, see [count limits](api.md#计数上限). Without limits it never appears |
| `413` | Endpoints using generic JSON decoding return `FIELD_INVALID` | The request body exceeds the endpoint's limit. The generic management JSON request body limit is 1 MiB. Upload and similar endpoints follow their own limits. |
| `429` | `LOGIN_THROTTLED` | Sign-in attempts are too frequent. Wait for the number of seconds specified by the `Retry-After` response header before retrying. |
| `500` / `503` | Depends on the failure; `INTERNAL_ERROR` / `SERVICE_UNAVAILABLE` when there is no specific cause | An internal service error occurred / the service is currently unavailable. Retain the error content and check the control plane logs. `AUTH_NOT_CONFIGURED` means management authentication is not configured (`503`). |

### Refusals of Something Still in Use

Deleting a resource that other objects still use returns `409` with the resource's own `code` (such as `NODE_IN_USE`, `MODEL_IN_USE`, `STORAGE_IN_USE`, `IMAGE_IN_USE`), and `params` give the users by kind ([ADR 0138](../adr/0138-one-set-delete-per-resource.md) decision 4):

| Parameter | Meaning |
|---|---|
| `<kind>s` | The users the caller can see, each `{id, name}` (a deployment also carries `state` and `instances`), at most 20; only objects of the caller's tenant and platform objects are listed. A kind that is only counted has no list |
| `<kind>_count` | How many users there are, in every tenant; a count above the list's length means there are users the caller cannot see |
| `deletable_with_<kind>s` | Whether the caller may delete those users together with the resource (such as the stopped deployments of a node or a model: all stopped with no instance record, and all in the caller's tenant or the caller is a platform administrator); present only on codes that offer it |

For example, a model still referenced by one stopped deployment:

```json
{"error": "The model is referenced by a deployment. Delete the related deployments first.", "code": "MODEL_IN_USE", "params": {"count": 1, "deletable_with_deployments": true, "deployment_count": 1, "deployments": [{"id": 12, "instances": 0, "name": "chat", "state": "stopped"}]}}
```

`NODE_IN_USE`, `MODEL_IN_USE` and `SLURM_CLUSTER_NODES_IN_USE` also keep `count` (how many deployments the caller's tenant has; the list holds at most 20) and `other_tenants` (how many deployments other tenants have, absent when there are none) for older clients. Whether to refuse is decided only inside the deletion's write transaction.

Clients first check the HTTP status, then read `code` and `params`. For a generic or unrecognized code, they must still retain and display `error`.
These conventions apply to the management API. For the inference gateway's error format, see [OpenAI-Compatible Gateway](openai-gateway.md). Error codes are defined in
`internal/server/api/errors.go`, the per-area `errors_<area>.go` files (such as `errors_images.go` for the image catalog and update sources), and `internal/server/messages` (generic codes in `messages/http.go`). Individual endpoints may also return business-specific error codes.

Platform access-address verification and convergence use the following error and warning codes (see [ADR 0153](../adr/0153-access-address-is-a-replicated-setting.md)): `ENTRY_PROOF_NONCE_INVALID` (400, invalid `nonce` on `/api/v1/entry-proof`); 7-step check failure codes `ACCESS_ADDRESS_INVALID`, `ACCESS_ADDRESS_LOOKUP_FAILED`, `ACCESS_ADDRESS_IS_MEMBER`, `ACCESS_ADDRESS_MEMBERS_MIXED`, `ACCESS_ADDRESS_UNREACHABLE`, `ACCESS_ADDRESS_NOT_THIS_PLATFORM`, `ACCESS_ADDRESS_HOLDER_NOT_READY`, `ACCESS_ADDRESS_VIP_NOT_HELD`, `ACCESS_ADDRESS_VIP_HELD_BY_SEVERAL`, `ACCESS_ADDRESS_HOLDER_UNSTABLE`, and `ACCESS_ADDRESS_CHECK_INCOMPLETE` (`PUT /api/v1/access-address` returns 409 when verification fails); warning codes `ACCESS_ADDRESS_SEVERAL_KEYS` and `ACCESS_ADDRESS_HTTPS_NODES_STAY`; and agent convergence/doctor codes `AGENT_ACCESS_ADDRESS_NOT_PERSISTABLE`, `AGENT_ACCESS_ADDRESS_DOWNGRADE_REFUSED`, `AGENT_ACCESS_ADDRESS_PROBE_FAILED`, `AGENT_ACCESS_ADDRESS_REVERTED`, and `AGENT_ACCESS_ADDRESS_STRANDED` (defined in `internal/proto/access_address.go`).

The cluster enrollment listener also uses `CLUSTER_TLS_REQUIRED` (426, enrollment requires a completed HTTPS handshake), `CLUSTER_REQUEST_INVALID` (400), `CLUSTER_INVITATION_REQUIRED` (401, enrollment needs the invitation bearer), `CLUSTER_IDENTITY_MISMATCH` (409), `CLUSTER_ADMISSION_REJECTED` (403), and `CLUSTER_UNAVAILABLE` (503: the enrollment identity is unavailable and the request did not run; 500: a cluster operation failed for a reason nothing classifies and may have run, so query the existing admission before retrying). The member route on which a member renews its certificate answers `CLUSTER_CERTIFICATE_RENEWAL_REFUSED` (403: the member is revoked, or its admission does not match the certificate it presented; retrying does not help, see [ADR 0119](../adr/0119-member-certificate-renewal.md)) when it refuses. Issuing an invitation uses the existing management session; a non-administrator still receives `ADMINISTRATOR_REQUIRED`. While a control-plane cluster upgrades its schema, every member answers business requests (including `/api/v1/readyz`) with 503 `CLUSTER_UPGRADE_IN_PROGRESS` and `Retry-After`; the request was not processed, and the members recover on their own when the upgrade ends. A member that does not lead and whose clock differs from the leader's by more than 30 seconds answers business requests, agent connections and `/api/v1/readyz` with 503 `CLUSTER_CLOCK_SKEW`, with `Retry-After` and the parameters `offset_ms` and `limit_ms`; the request was not processed, and the member recovers on its own once the offset is back within 5 seconds (see [ADR 0109](../adr/0109-member-serving-state.md) decision 12). A member whose data is superseded by a restore of the cluster (it has seen a higher generation of the same cluster) answers business requests, agent connections and `/api/v1/readyz` with 503 `CLUSTER_DATA_SUPERSEDED`, without `Retry-After`, with the parameters `generation`, `superseding_generation` and `peer`; the member does not recover on its own: stop it, delete its old data directory and join it again (see [ADR 0137](../adr/0137-membership-and-cluster-generation.md)).

A member of a control-plane cluster answers 503 if and only if the request did not run: no write was committed, and no node RPC or outbound call that changes something was sent. The cluster entry may send it to another member, and a client may send it again after `Retry-After`. A failure that may have run is never a 503 (see [ADR 0147](../adr/0147-one-cluster-refusal-and-console-reconnect.md) decision 2). One known exception: the OpenAI-compatible upload `POST /v1/files` answers 503 `BATCH_FILE_NOT_REPLICATED` when no majority of the members takes the file, although before that answer the file was written on this member and its bytes were sent to other members (the product owner's decision, see [ADR 0120](../adr/0120-member-local-data-in-a-cluster.md)). An inference engine's own 503 that the gateway passes back is not one of these; see [OpenAI-compatible gateway](openai-gateway.md).

A member's refusal is such a 503: `Content-Type: application/json`, body `{"code":…,"error":…,"params":{…},"retry":true|false}` (`params` left out when there are none). `retry` `true` says the state ends by itself, and the answer carries `Retry-After` (whole seconds, at least 1); `false` says someone has to act, there is no `Retry-After`, and a client does not send the request again by itself. The `X-Gpuworks-Refusal` header gives the diagnostic refusal code (it may change between releases and is not in the body), and the answer carries `Cache-Control: no-store` and `X-Content-Type-Options: nosniff`. A member that has not opened business answers business paths (`/api/v1/readyz` included) this way with `CLUSTER_MEMBER_NOT_READY`, for example:

```json
{"code": "CLUSTER_MEMBER_NOT_READY", "error": "member business service is not ready", "retry": true}
```

A state that ends by itself carries `Retry-After: 2`; a state an operator has to end (refusal codes such as `member_revoked`, `cluster_identity_conflict`, `target_not_current`) has `retry` `false`. When only the member holding the scheduling leadership can commit a write and this member is not that one, or the cluster database is changing its leader (no leader at the dial, or the connection was lost on a read, a `BEGIN` or a statement of a transaction whose `COMMIT` was not sent), the statement did not run and the member answers 503 `CLUSTER_LEADER_CHANGING` with `Retry-After: 1`; when waiting before work begins (writer admission queue, pool connection acquisition, leader search, or `BEGIN`) reaches its upper bound, nothing was written and the member answers 503 `CLUSTER_DATABASE_BUSY` with `Retry-After: 2`, `retry: true`, and param `waited_ms`; when this member's business writes are closed it answers 503 `CLUSTER_MEMBER_NOT_READY` with `Retry-After: 2` and the refusal code `business_writes_closed`; when the database leader refused a statement for its checkpoint for longer than the wait it answers 503 `CLUSTER_DATABASE_CHECKPOINT_BUSY` with the params `statement`, `attempts` and `waited_ms`, and `retry` `false`. Only a server built with the cluster runtime answers these codes; a single server's database errors are as they were (see [ADR 0147](../adr/0147-one-cluster-refusal-and-console-reconnect.md) decisions 3 and 4).

A write that fails after it may have taken effect answers 500 `CLUSTER_WRITE_OUTCOME_UNKNOWN`, without `Retry-After` or the refusal header: the entry does not send it elsewhere, and a client reads the result back before deciding whether to do it again. So does a `COMMIT` that was sent and whose answer was lost, and a refusal that comes after the route's handler already committed a write, or sent a node RPC or an outbound call that may change something; the original code is in the param `refused_code`. Only read routes, routes whose every send is proven to be recorded, and (route, code) pairs registered as refused before any work still answer 503 when the handler sent nothing. A request whose client went away is answered nothing, and the access log records it as `client_closed`.

When a control-plane member does not yet hold a data-tier material file needed by a request (catalog package, runtime asset, offline image, benchmark detail, or model logo) and no reachable holder answers, only that request answers 503 `MATERIAL_NOT_ON_THIS_MEMBER` (with `Retry-After`, `retry: true`, params `class` and `digest`) while the member stays ready; a server-origin benchmark run that cannot fetch its managed tokenizer after waiting up to two full sync intervals fails persistently before sending requests with `BENCHMARK_TOKENIZER_UNAVAILABLE` (param `tokenizer_ref`), see [ADR 0148](../adr/0148-data-materials-degrade-trust-roots-close.md) decision 5.

## /api/v1 Compatibility and Deprecation Policy

`/api/v1` is the stable external contract of the management control plane (consumed by the console, platform API tokens, scripts, and MCP clients). Within `/api/v1`, changes follow an **additive-only** guarantee:

- **Non-breaking changes (permitted directly within `/api/v1`)**:
  - Adding new routes or supporting additional HTTP methods;
  - Adding optional query parameters or optional request-body fields with well-defined backward-compatible defaults;
  - Adding new fields to response objects (clients must ignore unknown response fields);
  - Adding new business error codes, warning codes, or enum values outside the five fixed check states (clients must fall back to displaying `error` for unrecognized codes; see [Errors](#错误));
  - Relaxing input validation or widening accepted parameter bounds.
- **Breaking changes (prohibited within `/api/v1` without a deprecation window)**:
  - Removing or renaming existing routes, query parameters, request fields, or response fields;
  - Changing the JSON type, unit, or established semantics of an existing request or response field;
  - Turning a previously optional request field into a required one, or tightening validation so previously valid requests are rejected without prior deprecation;
  - Changing the meaning of or removing an existing stable error code (refining a generic code into a more specific stable code within the same HTTP status class is permitted).
  - Note: write request bodies strictly reject unknown fields and response read-only fields cannot be sent back verbatim (see [Request Bodies](#请求体) and [ADR 0114](../adr/0114-management-request-body-contract.md)); sending undeclared request fields is therefore outside the compatibility guarantee.

### Deprecation Notice and Removal Window

When an `/api/v1` route, field, or parameter must be replaced or removed, its compatibility lifecycle aligns with the **N-2 release-line support window** of [ADR 0122](../adr/0122-compat-code-support-window.md):

1. **Advance notice and replacement**: mark the old route, field, or parameter as deprecated in the [API reference](api.md) and the corresponding release notes, documenting its replacement and the latest release line that still depends on the old form; attach `Deprecation` / `Sunset` response headers when appropriate to signal callers to migrate.
2. **N-2 retention and compatibility markers**: keep server-side compatibility handling in place until the old form leaves the support window, annotated with `compat: until vYY.M` on the owning Go declaration and listed in `scripts/compat-sites.txt` (where `vYY.M` is the latest registered release line in `scripts/release-lines.txt` that still depends on it).
3. **Scheduled removal**: once `vYY.M` falls earlier than the oldest line in the current N-2 window, remove the compatibility code and update the documentation in the release-line registration change enforced by `make check-compat-markers`, leaving no indefinite compatibility branches in the codebase.
4. **Incompatible protocol changes**: changes that cannot be expressed additively within `/api/v1` require an ADR and either a new major version prefix (such as `/api/v2`) or an explicitly announced migration path in the release notes.

## Checks

`make check-api-conventions` performs type checks on `internal/server/api`, identifies the value written by every `writeJSON` / `writeSSE`
call, and reports:

- `envelope`: The value written is a slice or array and should be changed to `dto.List` / `dto.ListPage`.
- `snake_case`: Reachable struct fields or keys in map literals written inline do not encode as snake_case.

This check is included in `make test-unit`.

<!-- translation-source-sha256: a441b2524882d15be0e448de4665dced57470b216c0c7d3b79e5a064f9da4b19 # HTTP API Conventions -->

<!-- translation-source-sha256: 4eedc84c97a083698f30bb59136ba3a9e08cd89a5611541a493d9654395a8762 ## Example: Sign In and Query the Inference Service List -->

<!-- translation-source-sha256: 8d2742a2083cf96a822ce3c5a005fb3891cf9e0f527914ade32b9fe192f518bb ### 1. Set the address and sign in -->

<!-- translation-source-sha256: ddbb1404108c865cad52751d004f8438237ad649fdbaca37901f25fcdfdbd356 ### 2. Query the deployment list -->

<!-- translation-source-sha256: f98a51cc0720b18e83462d778d5ddef4dc184a1f124804888469462360d88af3 ### 3. Query deployment details -->

<!-- translation-source-sha256: b2b28f9336d8fdf644052737b8bc8b5ee59c2c607cfd8436b6e796987801f4fa ## Field Naming -->

<!-- translation-source-sha256: 91f772294d3153eda1852c479296e5d88259cadd4a779ade09b249f546cda4f2 ## Collections -->

<!-- translation-source-sha256: f48d1e262baadf4e58cd76b542e243659f052e731b0b0c9089ff9ec9f5f92d51 ## Opaque Fields -->

<!-- translation-source-sha256: 8256c1a082c151f2cd040d0f5ed05a726f1ae1f73d84274537d228692e505fc9 ## Request Bodies -->

<!-- translation-source-sha256: 45246930eb15fb28bdee8f1e45cdc066df26656c641684fb62651b59316c2f53 ## Errors -->

<!-- translation-source-sha256: 81caebc1fd4a638b7a52ff820004191e4bc9e63fec045bab81ae9da3cb67a461 ### Common HTTP Statuses and Error Codes -->

<!-- translation-source-sha256: 9dcefba58aa05930a19b9707e76eee223c420d8050bdaf600ad77d0a12470918 ### Refusals of Something Still in Use -->

<!-- translation-source-sha256: 42c52e4f06510212c79250bf1453c9adee6ba20ef36fcc973fe8ee0d75a9498f ## /api/v1 Compatibility and Deprecation Policy -->

<!-- translation-source-sha256: 471fd920a2e35de825a7fd4c953ef8129ae1843845e9b2b8bc7229a16267f747 ### Deprecation Notice and Removal Window -->

<!-- translation-source-sha256: bdd75ee5112cec32ed080569cff9a49c8a785efea72efb8951bb812243add9a4 ## Checks -->

<!-- translation-localized-code-block: 467261b8e80caf36ac28fc7120dfdfa15bbb77b0ec496fff3fd31a6701089591 d6ae8d03c59b356f09f8df23c4f7380d385b726bdcd6ecf4538c971fbb5608c1 -->

<!-- translation-localized-code-block: bae0e4c7d262a34ee3ef790d5e20acb056000102304e33d31fffd72989b4b11c 575be17f25555cdcb9a913a995f63b3814eab0f2391908631ca49f5fa2d37787 Translate password input prompt -->
